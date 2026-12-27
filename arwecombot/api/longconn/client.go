package longconn

import (
	"context"
	"sync"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/reliability"
)

// Client 管理一个机器人的逻辑生命周期。只能通过 NewClient 构造，禁止复制。
type Client struct {
	cfg                 config
	mu                  sync.Mutex
	status              ClientStatus
	connectedAt         time.Time
	reconnectCount      int
	totalReconnectCount uint64
	finalErr            error
	notifications
	slots  chan struct{}
	upload chan struct{}
	delivery
	dedup      reliability.Dedup
	limiter    reliability.Limiter
	current    *session
	ready      chan struct{}
	changed    chan struct{}
	nextID     uint64
	dialCancel context.CancelFunc
	manager    sync.WaitGroup
	stopping   chan struct{}
	closed     chan struct{}
	drained    chan struct{}
}

// NewClient 应用配置并校验。此时不拨号，也不启动后台工作。
func NewClient(opts ...Option) (*Client, error) {
	cfg := defaults()
	for _, apply := range opts {
		if apply == nil {
			return nil, ErrConfig
		}
		apply(&cfg)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Client{
		cfg: cfg, status: ClientInitialized,
		slots: make(chan struct{}, 10), upload: make(chan struct{}, 1),
		stopping: make(chan struct{}), closed: make(chan struct{}), drained: make(chan struct{}),
	}, nil
}

func (c *Client) Status() ClientStatus { c.mu.Lock(); defer c.mu.Unlock(); return c.status }
func (c *Client) Connected() bool      { return c.Status() == ClientConnected }

// ConnectedAt 返回最近一次认证成功的时间，从未成功时返回零值。
func (c *Client) ConnectedAt() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.connectedAt }

// ReconnectCount 返回本轮连续尝试次数，恢复成功时归零。
func (c *Client) ReconnectCount() int { c.mu.Lock(); defer c.mu.Unlock(); return c.reconnectCount }
func (c *Client) TotalReconnectCount() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalReconnectCount
}

// Err 返回最终关闭原因，主动关闭时为 nil。
func (c *Client) Err() error { c.mu.Lock(); defer c.mu.Unlock(); return c.finalErr }

func (c *Client) statusErrorLocked() error {
	switch c.status {
	case ClientConnecting:
		return ErrConnecting
	case ClientConnected:
		return ErrAlreadyConnected
	case ClientReconnecting:
		return ErrReconnecting
	case ClientClosing:
		return ErrClosing
	case ClientClosed:
		return ErrClosed
	default:
		return ErrNotConnected
	}
}
