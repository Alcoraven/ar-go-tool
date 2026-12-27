package longconn

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type config struct {
	botID, secret                  string
	reconnectInitial, reconnectMax time.Duration
	endpoint                       string
	dialTimeout                    time.Duration
	heartbeatInterval              time.Duration
	heartbeatACKTimeout            time.Duration
	heartbeatFailureThreshold      int
	autoReconnect                  bool
	maxReconnectAttempts           int
	writeTimeout                   time.Duration
	ackTimeout                     time.Duration
	maxSendRetries                 int
	callbackConcurrency            int
	callbackQueueSize              int
	channelBufferSize              int
	uploadTimeout                  time.Duration
}

func defaults() config {
	return config{
		endpoint:                  "wss://openws.work.weixin.qq.com",
		dialTimeout:               8 * time.Second,
		heartbeatInterval:         30 * time.Second,
		heartbeatACKTimeout:       5 * time.Second,
		heartbeatFailureThreshold: 2,
		autoReconnect:             true,
		maxReconnectAttempts:      -1,
		reconnectInitial:          time.Second,
		reconnectMax:              time.Minute,
		writeTimeout:              5 * time.Second,
		ackTimeout:                5 * time.Second,
		maxSendRetries:            3,
		callbackConcurrency:       20,
		callbackQueueSize:         64,
		channelBufferSize:         64,
		uploadTimeout:             120 * time.Second,
	}
}

// Option 按调用顺序在 NewClient 中应用，最后统一检查。
type Option func(*config)

// WithCredentials 指定长连接机器人的 BotID 和 Secret。
func WithCredentials(botID, secret string) Option {
	return func(c *config) { c.botID, c.secret = botID, secret }
}

// WithReconnectInterval 设置重连的初始等待时间及倍增上限。
func WithReconnectInterval(initial, maximum time.Duration) Option {
	return func(c *config) { c.reconnectInitial, c.reconnectMax = initial, maximum }
}

// WithEndpoint 指定服务地址。明文 ws 只允许本机回环地址。
func WithEndpoint(v string) Option {
	return func(c *config) { c.endpoint = v }
}

// WithDialTimeout 设置每次连接和认证的总时限。
func WithDialTimeout(v time.Duration) Option {
	return func(c *config) { c.dialTimeout = v }
}

// WithHeartbeatInterval 设置心跳间隔。
func WithHeartbeatInterval(v time.Duration) Option {
	return func(c *config) { c.heartbeatInterval = v }
}

// WithHeartbeatACKTimeout 设置单次心跳的应答时限。
func WithHeartbeatACKTimeout(v time.Duration) Option {
	return func(c *config) { c.heartbeatACKTimeout = v }
}

// WithHeartbeatFailureThreshold 设置触发断线处理的连续心跳失败次数。
func WithHeartbeatFailureThreshold(v int) Option {
	return func(c *config) { c.heartbeatFailureThreshold = v }
}

// WithAutoReconnect 控制异常断线后的自动恢复。
func WithAutoReconnect(v bool) Option {
	return func(c *config) { c.autoReconnect = v }
}

// WithMaxReconnectAttempts 限制每轮重连总次数，-1 表示不设总上限。
// 重连订阅连续收到系统繁忙（-1）时，首次繁忙后最多再试三次。
func WithMaxReconnectAttempts(v int) Option {
	return func(c *config) { c.maxReconnectAttempts = v }
}

// WithWriteTimeout 设置单次实际写入的时限。
func WithWriteTimeout(v time.Duration) Option {
	return func(c *config) { c.writeTimeout = v }
}

// WithACKTimeout 设置写入完成后等待业务应答的时限。
func WithACKTimeout(v time.Duration) Option {
	return func(c *config) { c.ackTimeout = v }
}

// WithMaxSendRetries 限制明确未写入时的额外尝试次数，0 禁用重试。
func WithMaxSendRetries(v int) Option {
	return func(c *config) { c.maxSendRetries = v }
}

// WithCallbackConcurrency 限制并发执行的消息回调链数。
func WithCallbackConcurrency(v int) Option {
	return func(c *config) { c.callbackConcurrency = v }
}

// WithCallbackQueueSize 设置等待业务回调处理的消息容量。
func WithCallbackQueueSize(v int) Option {
	return func(c *config) { c.callbackQueueSize = v }
}

// WithChannelBufferSize 设置可选外部消息通道的容量。
func WithChannelBufferSize(v int) Option {
	return func(c *config) { c.channelBufferSize = v }
}

// WithUploadTimeout 设置上传整个文件的时限。
func WithUploadTimeout(v time.Duration) Option {
	return func(c *config) { c.uploadTimeout = v }
}

func validID(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, utf8.RuneError)
}

func validEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(endpoint, "#") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if s := u.Port(); s != "" {
		p, err := strconv.ParseUint(s, 10, 16)
		if err != nil || p == 0 {
			return false
		}
	}
	return u.Scheme == "wss" || (u.Scheme == "ws" && (net.ParseIP(u.Hostname()).IsLoopback() || strings.EqualFold(u.Hostname(), "localhost")))
}

func (c config) validate() error {
	var field string
	switch {
	case !validID(c.botID) || !validID(c.secret):
		field = "credentials"
	case !validEndpoint(c.endpoint):
		field = "endpoint"
	case c.dialTimeout <= 0:
		field = "dial timeout"
	case c.heartbeatInterval <= 0 || c.heartbeatACKTimeout <= 0 || c.heartbeatFailureThreshold <= 0:
		field = "heartbeat"
	case c.maxReconnectAttempts == 0 || c.maxReconnectAttempts < -1 || c.reconnectInitial <= 0 || c.reconnectInitial > c.reconnectMax:
		field = "reconnect policy"
	case c.writeTimeout <= 0 || c.ackTimeout <= 0 || c.maxSendRetries < 0:
		field = "request policy"
	case c.callbackConcurrency <= 0 || c.callbackQueueSize <= 0 || c.channelBufferSize <= 0:
		field = "delivery policy"
	case c.uploadTimeout <= 0:
		field = "upload timeout"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrConfig, field)
}
