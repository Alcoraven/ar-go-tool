package wecombot

import (
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	endpoint   = "wss://openws.work.weixin.qq.com"
	ackTimeout = 5 * time.Second
)

type Config struct {
	BotID, Secret string
	// Endpoint is not exposed in the PTS XML. Plain WS is for loopback tests only.
	Endpoint string
}

type Client struct {
	conn       *websocket.Conn
	ctx        context.Context
	cancel     context.CancelCauseFunc
	done       chan struct{}
	callbacks  chan Callback
	dropped    atomic.Uint64
	writeGate  chan struct{}
	uploadGate chan struct{}
	mu         sync.Mutex
	pending    map[string]chan ackResult
	// A bounded history belongs only to this connection. A late 846609
	// retires it for new writes while already written requests drain.
	timedOut    [256]string
	nextTimeout int
	retiring    atomic.Bool
	// Reply IDs are supplied by callbacks. Reserve them for the full
	// 24-hour reply window on this connection, even after a timeout.
	replies   map[string]time.Time
	nextPrune time.Time
}

// Dial returns only after subscription. ctx bounds setup, not the lifetime of the client.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	return dial(ctx, cfg, 30*time.Second)
}

func dial(ctx context.Context, cfg Config, heartbeat time.Duration) (*Client, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = endpoint
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || cfg.BotID == "" || cfg.Secret == "" ||
		!(u.Scheme == "wss" || (u.Scheme == "ws" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return nil, ErrConfig
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	// Gorilla's HTTP upgrade read has a deadline but does not observe early
	// cancellation. Keep the close hook only for the lifetime of setup.
	dialer := *websocket.DefaultDialer
	var stopClose func() bool
	dialer.NetDialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		conn, e := (&net.Dialer{}).DialContext(dialCtx, network, addr)
		if e == nil {
			stopClose = context.AfterFunc(ctx, func() { _ = conn.Close() })
		}
		return conn, e
	}
	conn, _, err := dialer.DialContext(ctx, cfg.Endpoint, nil)
	if stopClose != nil {
		stopClose()
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("wecombot: websocket handshake failed")
	}
	conn.SetReadLimit(1 << 20)
	lifetime, stop := context.WithCancelCause(context.Background())
	c := &Client{
		conn: conn, ctx: lifetime, cancel: stop,
		done:       make(chan struct{}),
		callbacks:  make(chan Callback, 64),
		writeGate:  make(chan struct{}, 1),
		uploadGate: make(chan struct{}, 1),
		pending:    make(map[string]chan ackResult),
		replies:    make(map[string]time.Time),
	}

	readerDone := make(chan struct{})
	go func(botID string) {
		c.stop(c.readLoop(botID))
		close(c.callbacks)
		close(readerDone)
	}(cfg.BotID)
	err = c.request(ctx, "aibot_subscribe", newID(), map[string]string{"bot_id": cfg.BotID, "secret": cfg.Secret})
	if err != nil {
		c.stop(err)
		<-readerDone
		return nil, err
	}
	go func() {
		c.keepAlive(heartbeat)
		<-readerDone
		close(c.done)
	}()
	return c, nil
}

func (c *Client) Callbacks() <-chan Callback { return c.callbacks }
func (c *Client) Done() <-chan struct{}      { return c.done }
func (c *Client) Err() error {
	if err := context.Cause(c.ctx); err != nil {
		return err
	}
	if c.retiring.Load() {
		return &APIError{Code: 846609}
	}
	return nil
}
func (c *Client) Dropped() uint64 { return c.dropped.Load() }

func (c *Client) stop(err error) {
	c.cancel(err)
	// Closing the transport releases both a blocked read and a blocked write.
	_ = c.conn.Close()
}

func (c *Client) Close() error {
	c.stop(ErrClosed)
	<-c.done
	return nil
}

func (c *Client) keepAlive(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			if c.retiring.Load() {
				return
			}
			if err := c.request(c.ctx, "ping", newID(), nil); err != nil {
				if !c.retiring.Load() {
					c.stop(err)
				}
				return
			}
		}
	}
}

func (c *Client) readLoop(botID string) error {
	for {
		var f frame
		if err := c.conn.ReadJSON(&f); err != nil {
			return errors.New("wecombot: read failed")
		}
		if f.Cmd == "" && f.ErrCode != nil {
			if err := c.acceptACK(f.Headers.ReqID, ackResult{Code: *f.ErrCode, Body: f.Body}); err != nil {
				return err
			}
			continue
		}
		cb, ok, err := f.callback(botID)
		if err != nil {
			return err
		}
		if ok && !c.retiring.Load() {
			// Never block the only reader behind a handler that is waiting for an ACK.
			select {
			case c.callbacks <- cb:
			default:
				c.dropped.Add(1)
			}
		}
	}
}

// acceptACK and the timeout path decide ownership under the same lock.
func (c *Client) acceptACK(id string, result ackResult) error {
	if id == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if waiter := c.pending[id]; waiter != nil {
		c.pending[id] = nil // keep reserved until request returns
		waiter <- result
		if invalidSubscription(result.Code) {
			// Publish the terminal result before a concurrent EOF or write.
			err := &APIError{Code: result.Code}
			c.cancel(err)
			return err
		}
		return nil
	}
	if i := slices.Index(c.timedOut[:], id); i >= 0 {
		c.timedOut[i] = "" // only the first late ACK counts
		if result.Code == 846609 {
			c.retiring.Store(true)
			if len(c.pending) == 0 {
				return &APIError{Code: result.Code}
			}
		}
	}
	return nil
}
