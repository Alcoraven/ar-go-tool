package longconn

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type StreamStatus uint8

const (
	StreamActive StreamStatus = iota
	StreamPending
	StreamFinished
	StreamExpired
	StreamInvalid
)

const streamLife = 10 * time.Minute

// Stream 由调用方持有。op 只串行修改操作，mu 只保护可查询的短时快照。
type Stream struct {
	client    *Client
	id        string
	reqID     string
	target    ChatTarget
	created   time.Time
	op        chan struct{}
	mu        sync.Mutex
	status    StreamStatus
	content   string
	confirmed bool
}

func (s *Stream) ID() string           { return s.id }
func (s *Stream) CreatedAt() time.Time { return s.created }

// Content 返回最后确认成功的内容，不包括待确认的修改。
func (s *Stream) Content() string { s.mu.Lock(); defer s.mu.Unlock(); return s.content }
func (s *Stream) Status() StreamStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	return s.status
}

func (s *Stream) expireLocked() {
	if (s.status == StreamActive || s.status == StreamPending) && time.Since(s.created) >= streamLife {
		s.status = StreamExpired
	}
}

// ReplyStream 首发已写入但结果未知时仍返回对象。不得据超时直接重发。
func (c *Client) ReplyStream(ctx context.Context, msg Message, content string) (*Stream, SendResult) {
	result, until := c.prepareReply(ctx, msg)
	if result.Err != nil {
		return nil, result
	}
	s := &Stream{client: c, id: newID(), reqID: result.ReqID, target: result.Target, op: make(chan struct{}, 1)}
	result = s.submit(ctx, content, false, true, until)
	if result.Err != nil && !errors.Is(result.Err, ErrUnconfirmed) {
		return nil, result
	}
	return s, result
}

// Update 全量提交。首次创建未确认即断线时，只允许从此方法恢复。
func (s *Stream) Update(ctx context.Context, content string, finish bool) SendResult {
	return s.change(ctx, content, false, finish)
}

// Append 基于最后确认的内容追加，协议仍发送完整文本。
func (s *Stream) Append(ctx context.Context, delta string, finish bool) SendResult {
	return s.change(ctx, delta, true, finish)
}

// Finish 使用最后确认的内容结束，不补发未确认的修改。
func (s *Stream) Finish(ctx context.Context) SendResult { return s.change(ctx, "", true, true) }

func streamStateError(status StreamStatus) error {
	switch status {
	case StreamPending:
		return ErrRequestPending
	case StreamFinished:
		return ErrStreamFinished
	case StreamInvalid:
		return ErrStreamInvalid
	case StreamExpired:
		return ErrStreamExpired
	}
	return nil
}

// 等待前一个修改时也受流有效期约束。已发出的操作仍按自己的 ACK 时限结算。
func (s *Stream) acquire(ctx context.Context) error {
	if err := streamStateError(s.Status()); err != nil {
		return err
	}
	select {
	case s.op <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(time.Until(s.created.Add(streamLife)))
	defer timer.Stop()
	select {
	case s.op <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.client.stopping:
		return ErrClosed
	case <-timer.C:
		if err := streamStateError(s.Status()); err != nil {
			return err
		}
		return ErrStreamExpired
	}
}

func (s *Stream) change(ctx context.Context, content string, appendToLast, finish bool) SendResult {
	r := SendResult{Target: s.target, ReqID: s.reqID}
	if ctx == nil {
		r.Err = ErrInvalidArgument
		return r
	}
	if r.Err = s.acquire(ctx); r.Err != nil {
		return r
	}
	defer func() { <-s.op }()
	s.mu.Lock()
	s.expireLocked()
	r.Err = streamStateError(s.status)
	if r.Err == nil && appendToLast {
		if !s.confirmed || len(content) > MaxMarkdownBytes {
			r.Err = ErrInvalidArgument
		} else {
			content = s.content + content
		}
	}
	s.mu.Unlock()
	if r.Err != nil {
		return r
	}
	return s.submit(ctx, content, finish, false, s.created.Add(streamLife))
}

func (s *Stream) submit(ctx context.Context, content string, finish, first bool, until time.Time) SendResult {
	result := SendResult{Target: s.target, ReqID: s.reqID}
	if !utf8.ValidString(content) || len(content) > MaxMarkdownBytes {
		result.Err = ErrInvalidArgument
		return result
	}
	body := map[string]any{"msgtype": "stream", "stream": map[string]any{"id": s.id, "content": content, "finish": finish}}
	r := request{cmd: cmdReply, id: s.reqID, body: body, reusable: true, until: until, expired: ErrStreamExpired}
	if first {
		r.charge = &s.target
		r.expired = errReplyExpired
		r.begin = func() error { s.created = time.Now(); return nil }
	}
	// 仅当前等待项保留提案。超时后由同一连接的 ACK 或 stop 决定后续状态。
	r.observe = func(o outcome) { s.resolve(o, content, finish, first) }
	result.Err = s.client.dispatch(ctx, r, false).err
	return result
}

func (s *Stream) resolve(o outcome, content string, finish, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	expired := s.status == StreamExpired
	switch {
	case o.pending:
		if !expired {
			s.status = StreamPending
		}
	case o.err == nil:
		s.content = content
		s.confirmed = true
		// 有效期内写出的结束请求以成功回执为准。普通刷新跨期确认只提交内容。
		if finish {
			s.status = StreamFinished
		} else if !expired {
			s.status = StreamActive
		}
	case expired:
		return
	case errors.Is(o.err, ErrUnconfirmed):
		// 原连接已结束。保留已确认版本，不自动重发。下一次写入会等待恢复。
		s.status = StreamActive
	case first || invalidStream(o.err):
		s.status = StreamInvalid
	default:
		s.status = StreamActive
	}
}

func invalidStream(err error) bool {
	var api *APIError
	if !errors.As(err, &api) {
		return false
	}
	msg := strings.ToLower(api.Msg)
	// https://developer.work.weixin.qq.com/document/path/90313
	// 请求过期、无效或流已超时。普通频率和内容拒绝仍允许修改。
	switch api.Code {
	case 846604, 846605, 846608:
		return true
	}
	return strings.Contains(msg, "invalid stream_id") || strings.Contains(msg, "invalid req_id") || strings.Contains(msg, "stream expired")
}
