package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// session 只服务一条物理连接。旧 reader 永远只能访问本连接的等待表。
type session struct {
	id      uint64
	ws      socket
	cfg     config
	ctx     context.Context
	cancel  context.CancelCauseFunc
	write   chan struct{}
	mu      sync.Mutex
	pending map[string]*attempt
	workers sync.WaitGroup
}

func newSession(id uint64, ws socket, cfg config) *session {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &session{
		id: id, ws: ws, cfg: cfg, ctx: ctx, cancel: cancel,
		write: make(chan struct{}, 1), pending: make(map[string]*attempt),
	}
}

type request struct {
	cmd, id    string
	body       any
	reusable   bool
	ackTimeout time.Duration
	queueCtx   context.Context
	until      time.Time
	expired    error
	charge     *ChatTarget
	// 只允许包内短操作。开始写入前检查限流，流状态在释放 ReqID 之前同步。
	begin   func() error
	observe func(outcome)
}

type outcome struct {
	body    json.RawMessage
	err     error
	pending bool
	// 仅写前的实际传输准备失败才消耗重试次数。纯排队换连接不算一次尝试。
	prewriteFailed bool
}

// done 同时唤醒应答等待者和同一 ReqID 的排队者。未确认时保留条目直至迟到 ACK 或断线。
type attempt struct {
	done     chan struct{}
	writing  bool
	reusable bool
	observe  func(outcome)
	result   outcome
}

func (s *session) reserve(ctx context.Context, r request) (*attempt, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if err := s.offline(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		prev := s.pending[r.id]
		if prev == nil {
			a := &attempt{done: make(chan struct{}), reusable: r.reusable, observe: r.observe}
			s.pending[r.id] = a
			s.mu.Unlock()
			return a, nil
		}
		if prev.result.pending {
			s.mu.Unlock()
			return nil, ErrRequestPending
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-prev.done:
		}
	}
}

func (s *session) isPending(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.pending[id]
	return a != nil && a.result.pending
}

func (s *session) offline() error {
	if err := context.Cause(s.ctx); err != nil {
		if errors.Is(err, ErrClosed) || errors.Is(err, ErrReplaced) {
			return err
		}
		// 不能把其他请求导致断线的 APIError 误报为当前调用的应答。
		return errDisconnected
	}
	return nil
}

var errDisconnected = errors.New("longconn: connection lost")

// resolveLocked 只交付一次调用结果。迟到应答可以更新流，但不能覆盖已返回的结果。
func (s *session) resolveLocked(id string, a *attempt, o outcome) {
	if a.writing && a.observe != nil {
		a.observe(o)
	}
	if !o.pending {
		delete(s.pending, id)
	}
	if !a.result.pending {
		a.result = o
		close(a.done)
	}
}

func (s *session) accept(f frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := f.Headers.ReqID
	if a := s.pending[id]; a != nil && a.writing {
		s.resolveLocked(id, a, outcome{body: f.Body, err: f.apiError()})
	}
}

func (s *session) stop(cause error) {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.cancel(cause)
	offline := s.offline()
	// 连接保留完整原因。心跳的超时或拒绝不属于其他请求，传输错误仍保留原因。
	var api *APIError
	if cause == nil || errors.Is(cause, errHeartbeatFailed) || errors.As(cause, &api) {
		cause = offline
	}
	unconfirmed := errors.Join(ErrUnconfirmed, cause)
	for id, a := range s.pending {
		err := offline
		if a.writing {
			err = unconfirmed
		}
		s.resolveLocked(id, a, outcome{err: err})
	}
	s.mu.Unlock()
	_ = s.ws.Close()
}

// interrupt 与 accept、stop 以相同锁决定归属。已经确认的结果优先。
func (s *session) interrupt(id string, a *attempt, err error) outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[id] == a && !a.result.pending {
		if a.writing {
			err = errors.Join(ErrUnconfirmed, err)
		}
		s.resolveLocked(id, a, outcome{err: err, pending: a.writing && a.reusable})
	}
	return a.result
}

func (s *session) start(ctx context.Context, r request, a *attempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.offline(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.begin != nil {
		if err := r.begin(); err != nil {
			return err
		}
	}
	a.writing = true
	return nil
}

func (s *session) send(ctx context.Context, r request) outcome {
	data, err := encode(r.cmd, r.id, r.body)
	if err != nil {
		return outcome{err: err}
	}
	wait := r.queueCtx
	if wait == nil {
		wait = ctx
	}
	a, err := s.reserve(wait, r)
	if err != nil {
		return outcome{err: err}
	}
	select {
	case <-wait.Done():
		return s.interrupt(r.id, a, wait.Err())
	case <-a.done:
		return a.result
	case s.write <- struct{}{}:
	}
	if err = wait.Err(); err == nil {
		err = s.offline()
	}
	if err == nil {
		deadline := time.Now().Add(s.cfg.writeTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err = s.ws.SetWriteDeadline(deadline); err != nil {
			s.stop(err)
			<-s.write
			out := s.interrupt(r.id, a, err)
			out.prewriteFailed = true
			return out
		}
	}
	if err == nil {
		err = s.start(wait, r, a)
	}
	if err != nil {
		<-s.write
		return s.interrupt(r.id, a, err)
	}
	err = s.ws.WriteMessage(websocket.TextMessage, data)
	written := time.Now()
	if err != nil {
		// 部分帧可能已上网，不能让后续写者继续使用此连接。
		s.stop(err)
	}
	<-s.write
	if err != nil {
		out := a.result
		if errors.Is(out.err, ErrUnconfirmed) {
			out.err = errors.Join(out.err, err, ctx.Err())
		}
		return out
	}
	timeout := r.ackTimeout
	if timeout == 0 {
		timeout = s.cfg.ackTimeout
	}
	timer := time.NewTimer(time.Until(written.Add(timeout)))
	defer timer.Stop()
	select {
	case <-a.done:
		return a.result
	case <-ctx.Done():
		return s.interrupt(r.id, a, ctx.Err())
	case <-timer.C:
		return s.interrupt(r.id, a, ErrACKTimeout)
	}
}
