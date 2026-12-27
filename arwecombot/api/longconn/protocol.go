package longconn

import (
	"encoding/json"
	"time"

	"github.com/alcoraven/ar-go-tool/artracer"
)

const (
	cmdSubscribe = "aibot_subscribe"
	cmdPing      = "ping"
	cmdMessage   = "aibot_msg_callback"
	cmdEvent     = "aibot_event_callback"
	cmdSend      = "aibot_send_msg"
	cmdReply     = "aibot_respond_msg"
	cmdUpdate    = "aibot_respond_update_msg"
)

func newID() string { return artracer.GetUniqueTraceId() }

type headers struct {
	ReqID string `json:"req_id"`
}
type frame struct {
	Cmd     string          `json:"cmd,omitempty"`
	Headers headers         `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode *int            `json:"errcode,omitempty"`
	ErrMsg  string          `json:"errmsg,omitempty"`
}

func encode(cmd, id string, body any) ([]byte, error) {
	f := frame{Cmd: cmd, Headers: headers{id}}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		f.Body = b
	}
	return json.Marshal(f)
}

// 只允许带明确错误码的应答认领等待项。推送本身也携带 req_id。
func (f frame) isACK() bool {
	return f.Cmd == "" && f.Headers.ReqID != "" && f.ErrCode != nil
}

func (f frame) apiError() error {
	if f.ErrCode != nil && *f.ErrCode != 0 {
		return &APIError{Code: *f.ErrCode, Msg: f.ErrMsg}
	}
	return nil
}

// socket 保持单读、单写约束，测试可在设置写时限和实际写帧两个边界控制故障。
type socket interface {
	ReadMessage() (int, []byte, error)
	SetWriteDeadline(time.Time) error
	WriteMessage(int, []byte) error
	Close() error
}
