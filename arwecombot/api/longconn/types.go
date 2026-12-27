package longconn

import "time"

// ClientStatus 表示逻辑 Client 当前所处的阶段。
type ClientStatus uint8

const (
	ClientInitialized ClientStatus = iota
	ClientConnecting
	ClientConnected
	ClientReconnecting
	ClientClosing
	ClientClosed
)

// LifecycleEvent 的 Attempt 从 1 开始。仅存在下次重试时设置 NextDelay。
type LifecycleEvent struct {
	Time      time.Time
	Err       error
	Attempt   int
	NextDelay time.Duration
	Downtime  time.Duration
}
