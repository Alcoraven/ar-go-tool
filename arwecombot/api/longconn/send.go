package longconn

import (
	"context"
	"sync"
)

func User(id string) ChatTarget  { return ChatTarget{ChatType: SingleChat, ChatID: id} }
func Group(id string) ChatTarget { return ChatTarget{ChatType: GroupChat, ChatID: id} }
func ValidChatID(id string) bool { return validID(id) }
func (t ChatTarget) valid() bool {
	return (t.ChatType == SingleChat || t.ChatType == GroupChat) && ValidChatID(t.ChatID)
}

// SendResult.Err 为 nil 表示平台确认接受。未生成的标识为空。
type SendResult struct {
	Target ChatTarget
	ReqID  string
	TaskID string
	Err    error
}

type buildMessage func() (body map[string]any, taskID string)

// planBatch 在等待连接、占用并发名额或上传共用文件前，逐目标检查资格。
func (c *Client) planBatch(ctx context.Context, targets []ChatTarget) ([]SendResult, bool, error) {
	if len(targets) == 0 || ctx == nil {
		return nil, false, ErrInvalidArgument
	}
	if err := c.checkRequest(ctx, ""); err != nil && ctx.Err() == nil {
		return nil, false, err
	}
	results := make([]SendResult, len(targets))
	eligible := false
	for i, target := range targets {
		r := &results[i]
		r.Target = target
		switch {
		case ctx.Err() != nil:
			r.Err = ctx.Err()
		case !target.valid():
			r.Err = ErrInvalidArgument
		case c.limited(target):
			r.Err = ErrRateLimited
		default:
			eligible = true
		}
	}
	return results, eligible, nil
}

func (c *Client) batch(ctx context.Context, targets []ChatTarget, build buildMessage) ([]SendResult, error) {
	results, _, err := c.planBatch(ctx, targets)
	if err != nil {
		return nil, err
	}
	return c.sendBatch(ctx, results, build)
}

// sendBatch 在取得 Client 共享名额后才启动每个目标的工作。返回顺序由下标决定。
func (c *Client) sendBatch(ctx context.Context, results []SendResult, build buildMessage) ([]SendResult, error) {
	var wg sync.WaitGroup
	for i := range results {
		r := &results[i]
		if r.Err != nil {
			continue
		}
		if c.limited(r.Target) {
			r.Err = ErrRateLimited
			continue
		}
		if err := c.schedule(ctx); err != nil {
			for j := i; j < len(results); j++ {
				if results[j].Err == nil {
					results[j].Err = err
				}
			}
			break
		}
		wg.Add(1)
		go func(r *SendResult) {
			defer wg.Done()
			body, taskID := build()
			body["chat_type"] = r.Target.ChatType
			body["chatid"] = r.Target.ChatID
			r.TaskID = taskID
			r.ReqID = newID()
			r.Err = c.dispatch(ctx, request{cmd: cmdSend, id: r.ReqID, body: body, charge: &r.Target}, true).err
		}(r)
	}
	wg.Wait()
	return results, nil
}

func (c *Client) schedule(ctx context.Context) error {
	for {
		_, wake, err := c.online()
		if err != nil {
			return err
		}
		if wake != nil {
			if err = c.waitFor(ctx, wake); err != nil {
				return err
			}
			continue
		}
		if err = c.takeSlot(ctx); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			<-c.slots
			return err
		}
		return nil
	}
}
