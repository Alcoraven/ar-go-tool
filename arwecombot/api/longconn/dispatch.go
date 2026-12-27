package longconn

import (
	"context"
	"errors"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/reliability"
)

// ChatTarget 以类型和 ID 共同标识一个会话。
type ChatTarget struct {
	ChatType ChatType
	ChatID   string
}

func (t ChatTarget) quotaKey() reliability.Target {
	return reliability.Target{Kind: uint8(t.ChatType), ID: t.ChatID}
}

func (c *Client) limited(t ChatTarget) bool {
	return !c.limiter.Available(t.quotaKey(), time.Now())
}

func (c *Client) checkRequest(ctx context.Context, id string) error {
	if ctx == nil {
		return ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	s := c.current
	if c.status != ClientConnected && c.status != ClientReconnecting {
		err := c.statusErrorLocked()
		if c.status == ClientConnecting {
			err = ErrNotConnected
		}
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()
	if id != "" && s != nil && s.isPending(id) {
		return ErrRequestPending
	}
	return nil
}

func (c *Client) takeSlot(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopping:
		return ErrClosed
	case c.slots <- struct{}{}:
		return nil
	}
}

func (c *Client) online() (*session, <-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.status {
	case ClientConnected:
		if c.current.ctx.Err() == nil {
			return c.current, nil, nil
		}
	case ClientReconnecting:
	case ClientInitialized, ClientConnecting:
		return nil, nil, ErrNotConnected
	default:
		return nil, nil, ErrClosed
	}
	return nil, c.changed, nil
}

func (c *Client) waitFor(ctx context.Context, wake <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopping:
		return ErrClosed
	case <-wake:
		return nil
	}
}

// dispatch 接管批量发送已经取得的名额。在重连或退避期间都不占用名额。
// until 只限制发起时间，已发出的请求仍按独立 ACK 超时判定。
func (c *Client) dispatch(ctx context.Context, r request, batch bool) (result outcome) {
	held := batch
	release := func() {
		if held {
			<-c.slots
			held = false
		}
	}
	defer release()
	wait := ctx
	if !r.until.IsZero() {
		var cancel context.CancelFunc
		wait, cancel = context.WithDeadline(ctx, r.until)
		defer cancel()
		defer func() {
			if errors.Is(result.err, context.DeadlineExceeded) && ctx.Err() == nil && !errors.Is(result.err, ErrUnconfirmed) {
				result.err = r.expired
			}
		}()
	}
	r.queueCtx = wait
	begin := r.begin
	r.begin = func() error {
		select {
		case <-c.stopping:
			return ErrClosed
		default:
		}
		now := time.Now()
		if !r.until.IsZero() && !now.Before(r.until) {
			return r.expired
		}
		if r.charge != nil && !c.limiter.Allow(r.charge.quotaKey(), now) {
			return ErrRateLimited
		}
		if begin != nil {
			return begin()
		}
		return nil
	}
	retries := 0
	for {
		if err := wait.Err(); err != nil {
			return outcome{err: err}
		}
		if r.charge != nil && c.limited(*r.charge) {
			return outcome{err: ErrRateLimited}
		}
		s, wake, err := c.online()
		if err != nil {
			return outcome{err: err}
		}
		if wake != nil {
			release()
			if err = c.waitFor(wait, wake); err != nil {
				return outcome{err: err}
			}
			continue
		}
		if batch && !held {
			if err = c.takeSlot(wait); err != nil {
				return outcome{err: err}
			}
			held = true
			continue // 等名额期间可能已切换连接
		}
		result = s.send(ctx, r)
		disconnected := errors.Is(result.err, errDisconnected)
		unconfirmed := errors.Is(result.err, ErrUnconfirmed)
		if disconnected && !unconfirmed && !result.prewriteFailed {
			// 等待同 ID 或写入权时连接已换代。释放名额并重新走上线、期限和额度检查。
			release()
			continue
		}
		delay, ok := reliability.Retry(disconnected, unconfirmed, retries, c.cfg.maxSendRetries)
		if !ok {
			return result
		}
		retries++
		release()
		// 连接管理已经独立开始恢复，退避结束后只等待剩余的恢复时间。
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-wait.Done():
			timer.Stop()
			return outcome{err: wait.Err()}
		case <-c.stopping:
			timer.Stop()
			return outcome{err: ErrClosed}
		}
	}
}
