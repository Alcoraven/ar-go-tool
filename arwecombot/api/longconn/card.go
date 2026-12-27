package longconn

import (
	"context"
	"fmt"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/card"
)

// 模板卡片及组件均通过主包使用。构造具体卡片后传指针，TaskID 由包管理。
type (
	TemplateCard            = card.TemplateCard
	CardSource              = card.CardSource
	CardTitle               = card.CardTitle
	CardAction              = card.CardAction
	CardQuoteArea           = card.CardQuoteArea
	CardHorizontalContent   = card.CardHorizontalContent
	CardJumpAction          = card.CardJumpAction
	CardActionMenu          = card.CardActionMenu
	CardMenuItem            = card.CardMenuItem
	CardImage               = card.CardImage
	CardImageTextArea       = card.CardImageTextArea
	CardButton              = card.CardButton
	CardSelectionItem       = card.CardSelectionItem
	CardOption              = card.CardOption
	CardCheckbox            = card.CardCheckbox
	CardCheckboxOption      = card.CardCheckboxOption
	CardSubmitButton        = card.CardSubmitButton
	TextNoticeCard          = card.TextNoticeCard
	NewsNoticeCard          = card.NewsNoticeCard
	ButtonInteractionCard   = card.ButtonInteractionCard
	VoteInteractionCard     = card.VoteInteractionCard
	MultipleInteractionCard = card.MultipleInteractionCard
)

// ParseTemplateCard 只接收 template_card 内层 JSON。忽略外部 task_id，严格校验其余字段。
func ParseTemplateCard(data []byte) (TemplateCard, error) {
	parsed, err := card.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return parsed, nil
}

func ValidCardURL(raw string) bool { return card.ValidCardURL(raw) }

func prepareCard(v TemplateCard) (buildMessage, error) {
	p, err := card.Prepare(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return func() (map[string]any, string) {
		var id string
		if p.Interactive {
			id = newID()
		}
		return map[string]any{"msgtype": "template_card", "template_card": p.Render(id)}, id
	}, nil
}

// SendTemplateCard 对每个交互目标独立生成 TaskID，重复目标也不合并。
func (c *Client) SendTemplateCard(ctx context.Context, targets []ChatTarget, v TemplateCard) ([]SendResult, error) {
	build, err := prepareCard(v)
	if err != nil {
		return nil, err
	}
	return c.batch(ctx, targets, build)
}

func (c *Client) ReplyTemplateCard(ctx context.Context, msg Message, v TemplateCard) SendResult {
	r, until := c.prepareReply(ctx, msg)
	if r.Err != nil {
		return r
	}
	build, err := prepareCard(v)
	if err != nil {
		r.Err = err
		return r
	}
	body, id := build()
	r.TaskID = id
	return c.reply(ctx, r, until, body)
}

// UpdateTemplateCard 须在首次收到该 MsgID 后五秒内开始写入。补投、排队或重连不续期。
// 已写入的更新继续等待应答。群聊省略 userIDs 会更新所有成员。
func (c *Client) UpdateTemplateCard(ctx context.Context, event *TemplateCardEvent, v TemplateCard, userIDs ...string) SendResult {
	if event == nil {
		return SendResult{Err: ErrInvalidArgument}
	}
	r := SendResult{Target: ChatTarget{event.ChatType, event.ChatID}, ReqID: event.ReqID, TaskID: event.TaskID}
	until := event.ReceivedAt.Add(5 * time.Second)
	if !validID(r.ReqID) || !validID(r.TaskID) || !time.Now().Before(until) ||
		event.BotID != "" && event.BotID != c.cfg.botID || len(userIDs) > 0 && event.ChatType != GroupChat {
		r.Err = ErrInvalidArgument
		return r
	}
	for _, user := range userIDs {
		if !ValidChatID(user) {
			r.Err = ErrInvalidArgument
			return r
		}
	}
	if r.Err = c.checkRequest(ctx, r.ReqID); r.Err != nil {
		return r
	}
	p, err := card.Prepare(v)
	if err != nil {
		r.Err = fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		return r
	}
	body := map[string]any{"response_type": "update_template_card", "template_card": p.Render(r.TaskID)}
	if len(userIDs) > 0 {
		body["userids"] = userIDs
	}
	r.Err = c.dispatch(ctx, request{cmd: cmdUpdate, id: r.ReqID, body: body, reusable: true, until: until, expired: ErrInvalidArgument}, false).err
	return r
}
