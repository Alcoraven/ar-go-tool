package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/gorilla/websocket"
)

// Dial 返回成功时已经认证。ctx 仅约束本次连接，不决定上线后的寿命。
func (c *Client) Dial(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidArgument
	}
	c.mu.Lock()
	if c.status != ClientInitialized {
		err := c.statusErrorLocked()
		c.mu.Unlock()
		return err
	}
	c.startNotificationsLocked()
	c.status = ClientConnecting
	c.manager.Add(1)
	c.mu.Unlock()
	defer c.manager.Done()
	s, err := c.connect(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != ClientConnecting {
		return ErrClosed
	}
	if err != nil {
		c.status = ClientInitialized
		c.notifyLocked(onConnectFailed, LifecycleEvent{Err: err})
		return err
	}
	c.publishLocked(s, time.Time{})
	c.manager.Add(1)
	go c.manage(s)
	return nil
}

// connect 串行调用。客户端关闭时取消本次握手，包括 HTTP Upgrade 和订阅等待。
func (c *Client) connect(parent context.Context) (*session, error) {
	ctx, cancel := context.WithTimeout(parent, c.cfg.dialTimeout)
	defer cancel()
	c.mu.Lock()
	if c.status >= ClientClosing {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.dialCancel = cancel
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.dialCancel = nil; c.mu.Unlock() }()
	ws, err := dialSocket(ctx, c.cfg.endpoint)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(1 << 20)
	s := newSession(id, ws, c.cfg)
	sub := request{cmd: cmdSubscribe, id: newID(), body: map[string]string{"bot_id": c.cfg.botID, "secret": c.cfg.secret}}
	ready := make(chan struct{})
	s.workers.Add(1)
	go c.readLoop(s, sub.id, ready)
	result := s.send(ctx, sub)
	if result.err != nil || ctx.Err() != nil {
		err = result.err
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		s.stop(err)
		s.workers.Wait()
		if errors.Is(context.Cause(s.ctx), ErrReplaced) {
			return nil, ErrReplaced
		}
		return nil, err
	}
	// 成功交接之前先在 Client 中登记，避免并发 Close 遗漏刚建好的连接。
	c.mu.Lock()
	if c.status >= ClientClosing {
		c.mu.Unlock()
		s.stop(ErrClosed)
		s.workers.Wait()
		return nil, ErrClosed
	}
	c.current = s
	c.ready = ready
	c.mu.Unlock()
	return s, nil
}

// Go 1.20 中显式回收取消监视器，避免成功拨号后原 Context 误关 socket。
func dialSocket(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	d := *websocket.DefaultDialer
	d.HandshakeTimeout = 0
	finished, joined := make(chan struct{}), make(chan struct{})
	var transport net.Conn
	d.NetDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		transport = conn
		go func() {
			defer close(joined)
			select {
			case <-ctx.Done():
				_ = conn.Close()
			case <-finished:
			}
		}()
		return conn, nil
	}
	ws, resp, err := d.DialContext(ctx, endpoint, nil)
	close(finished)
	if transport != nil {
		<-joined
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if ctx.Err() != nil {
		if ws != nil {
			ws.Close()
		}
		return nil, ctx.Err()
	}
	return ws, err
}

func (c *Client) publishLocked(s *session, disconnected time.Time) {
	c.status = ClientConnected
	c.startDeliveryLocked()
	c.connectedAt = time.Now()
	e := LifecycleEvent{Time: c.connectedAt, Attempt: c.reconnectCount}
	c.reconnectCount = 0
	if disconnected.IsZero() {
		c.notifyLocked(onConnected, e)
	} else {
		e.Downtime = e.Time.Sub(disconnected)
		c.notifyLocked(onReconnected, e)
	}
	close(c.ready)
	c.signalLocked()
	s.workers.Add(1)
	go s.heartbeat()
}

func (c *Client) readLoop(s *session, subID string, ready <-chan struct{}) {
	defer s.workers.Done()
	for {
		_, data, err := s.ws.ReadMessage()
		if err != nil {
			s.stop(err)
			return
		}
		at := time.Now()
		var f frame
		if err = json.Unmarshal(data, &f); err != nil {
			if subID == "" {
				c.receiveMalformed(data)
			}
			continue
		}
		if f.isACK() {
			s.accept(f)
			if f.Headers.ReqID == subID {
				// 避免订阅 ACK 后紧接的第一条推送早于 Connected。
				select {
				case <-ready:
					subID = ""
				case <-s.ctx.Done():
					return
				}
			}
			continue
		}
		// 顶替是连接级控制事件。订阅尚未确认时，必须明确匹配本机器人的身份。
		if f.Cmd == cmdEvent && c.replaced(f, subID == "") {
			s.stop(ErrReplaced)
			return
		}
		if subID == "" && (f.Cmd == cmdMessage || f.Cmd == cmdEvent) {
			c.receive(s, f, data, at)
		}
	}
}

// Close 可由回调发起，多次调用等待同一关闭结果。内部回调由 Wait 单独等待。
func (c *Client) Close() error {
	c.mu.Lock()
	if c.status < ClientClosing {
		c.terminateLocked(nil)
	}
	c.mu.Unlock()
	<-c.closed
	return nil
}

func (c *Client) terminateLocked(cause error) {
	c.startNotificationsLocked()
	c.status = ClientClosing
	close(c.stopping)
	if c.dialCancel != nil {
		c.dialCancel()
	}
	s := c.current
	go func() {
		if s != nil {
			s.stop(ErrClosed)
			s.workers.Wait()
		}
		c.manager.Wait()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.current = nil
		if c.queue != nil {
			close(c.queue)
		}
		if c.channel != nil {
			close(c.channel)
		}
		c.status = ClientClosed
		c.finalErr = cause
		c.notifyLocked(onClosed, LifecycleEvent{Err: cause})
		close(c.closed)
	}()
}

// Wait 等待内部工作排空。不要在当前 Client 的回调里同步等待自身。
func (c *Client) Wait(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidArgument
	}
	select {
	case <-c.drained:
		return nil
	default:
	}
	select {
	case <-c.drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
