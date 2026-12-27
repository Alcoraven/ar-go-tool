package longconn

import (
	"errors"
	"fmt"
	"time"
)

// 用 errors.Is 判断本地错误。一次失败可能同时匹配未确认和具体原因。
var (
	errCallbackFull       = errors.New("longconn: callback queue full")
	errChannelFull        = errors.New("longconn: message channel full")
	ErrConfig             = errors.New("longconn: invalid configuration")
	ErrInvalidArgument    = errors.New("longconn: invalid argument")
	ErrNotConnected       = errors.New("longconn: not connected")
	ErrAlreadyConnected   = errors.New("longconn: already connected")
	ErrConnecting         = errors.New("longconn: connecting")
	ErrReconnecting       = errors.New("longconn: reconnecting")
	ErrClosing            = errors.New("longconn: closing")
	ErrClosed             = errors.New("longconn: closed")
	ErrReplaced           = errors.New("longconn: connection replaced")
	ErrRateLimited        = errors.New("longconn: rate limited")
	ErrACKTimeout         = errors.New("longconn: ACK timeout")
	ErrUnconfirmed        = errors.New("longconn: delivery unconfirmed")
	ErrRequestPending     = errors.New("longconn: request awaiting late ACK")
	ErrStreamFinished     = errors.New("longconn: stream finished")
	ErrStreamExpired      = errors.New("longconn: stream expired")
	ErrStreamInvalid      = errors.New("longconn: stream invalid")
	ErrUnsupportedMessage = errors.New("longconn: unsupported message")
	ErrFileExists         = errors.New("longconn: file already exists")
)

// APIError 保留平台原文。Error 只返回错误码，避免将敏感信息写入日志。
type APIError struct {
	Code int
	Msg  string
}

func (e *APIError) Error() string { return fmt.Sprintf("longconn: errcode %d", e.Code) }

// ErrorType 区分异步异常来源。
type ErrorType uint8

const (
	ErrorParse ErrorType = iota + 1
	ErrorCallback
	ErrorPanic
	ErrorCallbackQueueFull
	ErrorChannelFull
)

// ErrorEvent 是通知的独立快照。仅 panic 事件携带 Stack。
type ErrorEvent struct {
	Type  ErrorType
	Err   error
	MsgID string
	ReqID string
	Stack []byte
	Time  time.Time
}

// DropStats 按投递路径累计丢弃次数，重连不清零。
type DropStats struct {
	Callback   uint64
	Channel    uint64
	ErrorEvent uint64
}
