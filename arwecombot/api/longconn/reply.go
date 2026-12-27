package longconn

import (
	"context"
	"fmt"
	"time"
)

var errReplyExpired = fmt.Errorf("%w: reply window expired", ErrInvalidArgument)

// prepareReply 只做预检。文件准备期间不占用 ReqID，实际写入前由 session 再检查。
func (c *Client) prepareReply(ctx context.Context, msg Message) (SendResult, time.Time) {
	var r SendResult
	text, ok := msg.(*TextMessage)
	if !ok || text == nil {
		r.Err = ErrUnsupportedMessage
		return r, time.Time{}
	}
	r.ReqID = text.ReqID
	r.Target = ChatTarget{ChatType: text.ChatType, ChatID: text.ChatID}
	until := text.ReceivedAt.Add(24 * time.Hour)
	switch {
	case !validID(r.ReqID) || !r.Target.valid() || text.BotID != "" && text.BotID != c.cfg.botID:
		r.Err = ErrInvalidArgument
	case !time.Now().Before(until):
		r.Err = errReplyExpired
	default:
		r.Err = c.checkRequest(ctx, r.ReqID)
		if r.Err == nil && c.limited(r.Target) {
			r.Err = ErrRateLimited
		}
	}
	return r, until
}

func (c *Client) reply(ctx context.Context, r SendResult, until time.Time, body map[string]any) SendResult {
	r.Err = c.dispatch(ctx, request{cmd: cmdReply, id: r.ReqID, body: body, reusable: true, charge: &r.Target, until: until, expired: errReplyExpired}, false).err
	return r
}
