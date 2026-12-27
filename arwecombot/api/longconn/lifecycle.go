package longconn

import (
	"fmt"
	"runtime/debug"
	"time"
)

type lifecycle uint8

const (
	onConnected lifecycle = iota
	onConnectFailed
	onDisconnected
	onReconnecting
	onReconnectFailed
	onReconnected
	onClosed
	eventCount
)

type notice struct {
	event    LifecycleEvent
	handlers []func(LifecycleEvent)
}

type notifications struct {
	listeners [eventCount][]func(LifecycleEvent)
	backlog   []notice
	wake      chan struct{}
	errors    chan errorNotice
	onError   []func(*Client, *ErrorEvent)
	drops     DropStats
}

type errorNotice struct {
	event    ErrorEvent
	handlers []func(*Client, *ErrorEvent)
}

func (c *Client) listen(kind lifecycle, fn func(LifecycleEvent)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != ClientInitialized {
		return c.statusErrorLocked()
	}
	if fn == nil {
		return ErrInvalidArgument
	}
	c.listeners[kind] = append(c.listeners[kind], fn)
	return nil
}

func (c *Client) OnConnected(handler func(LifecycleEvent)) error {
	return c.listen(onConnected, handler)
}
func (c *Client) OnConnectFailed(handler func(LifecycleEvent)) error {
	return c.listen(onConnectFailed, handler)
}
func (c *Client) OnDisconnected(handler func(LifecycleEvent)) error {
	return c.listen(onDisconnected, handler)
}
func (c *Client) OnReconnecting(handler func(LifecycleEvent)) error {
	return c.listen(onReconnecting, handler)
}
func (c *Client) OnReconnectFailed(handler func(LifecycleEvent)) error {
	return c.listen(onReconnectFailed, handler)
}
func (c *Client) OnReconnected(handler func(LifecycleEvent)) error {
	return c.listen(onReconnected, handler)
}
func (c *Client) OnClosed(handler func(LifecycleEvent)) error { return c.listen(onClosed, handler) }

// OnError 注册异步异常处理。处理器自身 panic 不再递归报告。
func (c *Client) OnError(handler func(*Client, *ErrorEvent)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != ClientInitialized {
		return c.statusErrorLocked()
	}
	if handler == nil {
		return ErrInvalidArgument
	}
	c.onError = append(c.onError, handler)
	return nil
}

func (c *Client) Dropped() DropStats { c.mu.Lock(); defer c.mu.Unlock(); return c.drops }

// 首次 Dial 或 Close 时调用。手动重拨保留同一组消费者。
func (c *Client) startNotificationsLocked() {
	if c.wake != nil {
		return
	}
	c.wake = make(chan struct{}, 1)
	c.errors = make(chan errorNotice, 64)
	go c.runLifecycle()
	go c.runErrors()
}

// 与状态切换同锁发布，按发生顺序排队。只捕获发布当时已注册的处理器。
func (c *Client) notifyLocked(kind lifecycle, e LifecycleEvent) {
	if handlers := c.listeners[kind]; len(handlers) > 0 {
		if e.Time.IsZero() {
			e.Time = time.Now()
		}
		c.backlog = append(c.backlog, notice{e, handlers})
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Client) runLifecycle() {
	for {
		c.mu.Lock()
		if len(c.backlog) == 0 {
			c.backlog = nil
			closed := c.status == ClientClosed
			c.mu.Unlock()
			if closed {
				break
			}
			<-c.wake
			continue
		}
		n := c.backlog[0]
		c.backlog[0] = notice{}
		c.backlog = c.backlog[1:]
		c.mu.Unlock()
		for _, fn := range n.handlers {
			c.invoke("", "", func() { fn(n.event) })
		}
	}
	c.callbacksDone.Wait()
	close(c.errors)
}

func (c *Client) report(e ErrorEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reportLocked(e)
}

func (c *Client) reportLocked(e ErrorEvent) {
	if len(c.onError) == 0 {
		return
	}
	e.Time = time.Now()
	select {
	case c.errors <- errorNotice{e, c.onError}:
	default:
		c.drops.ErrorEvent++
	}
}

func (c *Client) invoke(msgID, reqID string, fn func()) {
	// Go 1.20 中 panic(nil) 可使 recover 返回 nil，仍需报告并继续下一项。
	returned := false
	defer func() {
		if !returned {
			v := recover()
			c.report(ErrorEvent{Type: ErrorPanic, Err: fmt.Errorf("longconn: callback panic: %v", v), MsgID: msgID, ReqID: reqID, Stack: debug.Stack()})
		}
	}()
	fn()
	returned = true
}

func (c *Client) runErrors() {
	defer close(c.drained)
	for n := range c.errors {
		for _, fn := range n.handlers {
			func() {
				defer func() { _ = recover() }()
				e := n.event
				e.Stack = append([]byte(nil), n.event.Stack...)
				fn(c, &e)
			}()
		}
	}
}
