package longconn

import (
	"context"
	"errors"
	"time"
)

func (c *Client) signalLocked() {
	if c.changed != nil {
		close(c.changed)
	}
	c.changed = make(chan struct{})
}

// manage 是每个已上线 Client 唯一的恢复入口。session.stop 只发布第一次断线原因。
func (c *Client) manage(s *session) {
	defer c.manager.Done()
	for s != nil {
		<-s.ctx.Done()
		at := time.Now()
		cause := context.Cause(s.ctx)
		c.mu.Lock()
		if c.status != ClientConnected || c.current != s {
			c.mu.Unlock()
			return
		}
		c.notifyLocked(onDisconnected, LifecycleEvent{Time: at, Err: cause})
		if !c.cfg.autoReconnect || errors.Is(cause, ErrReplaced) {
			c.terminateLocked(cause)
			c.mu.Unlock()
			return
		}
		c.status = ClientReconnecting
		c.signalLocked()
		c.mu.Unlock()
		s.workers.Wait()
		s = c.reconnect(at)
	}
}

func doubled(d, limit time.Duration) time.Duration {
	if d >= limit-d {
		return limit
	}
	return 2 * d
}

func (c *Client) reconnect(at time.Time) *session {
	delay := c.cfg.reconnectInitial
	consecutiveBusy := 0
	for {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-c.stopping:
			timer.Stop()
			return nil
		}
		c.mu.Lock()
		if c.status != ClientReconnecting {
			c.mu.Unlock()
			return nil
		}
		c.reconnectCount++
		c.totalReconnectCount++
		attempt := c.reconnectCount
		c.notifyLocked(onReconnecting, LifecycleEvent{Attempt: attempt})
		c.mu.Unlock()
		s, err := c.connect(context.Background())
		c.mu.Lock()
		if c.status != ClientReconnecting {
			c.mu.Unlock()
			return nil
		}
		if err == nil {
			c.publishLocked(s, at)
			c.mu.Unlock()
			return s
		}
		last := attempt == c.cfg.maxReconnectAttempts || errors.Is(err, ErrReplaced)
		var api *APIError
		switch {
		case !errors.As(err, &api):
			consecutiveBusy = 0
		case api.Code == -1:
			// 订阅首次繁忙后最多再试三次，仍计入本轮总次数。
			consecutiveBusy++
			last = last || consecutiveBusy >= 4
		default:
			last = true
		}
		delay = doubled(delay, c.cfg.reconnectMax)
		e := LifecycleEvent{Attempt: attempt, Err: err}
		if !last {
			e.NextDelay = delay
		}
		c.notifyLocked(onReconnectFailed, e)
		if last {
			c.terminateLocked(err)
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()
	}
}
