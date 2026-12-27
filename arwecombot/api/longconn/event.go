package longconn

import (
	"encoding/json"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/card"
)

type EnterChatEvent struct{ MessageBase }
type TemplateCardEvent struct {
	MessageBase
	CardType      CardType
	TaskID        string
	EventKey      string
	SelectedItems []SelectedItem
}
type SelectedItem struct {
	QuestionKey string
	OptionIDs   []string
}

// https://developer.work.weixin.qq.com/document/path/101032
// 四类交互均经 template_card_event 投递，button_interaction 按钮、vote_interaction 投票提交、
// multiple_interaction 多项提交、action_menu 菜单项。选择器改变本身不算提交。
func parseCardEvent(data []byte, base MessageBase) (Message, error) {
	var b struct {
		Event struct {
			Card struct {
				Type     CardType `json:"card_type"`
				Task     string   `json:"task_id"`
				Key      string   `json:"event_key"`
				Selected struct {
					Items []struct {
						Question string `json:"question_key"`
						Options  struct {
							IDs []string `json:"option_id"`
						} `json:"option_ids"`
					} `json:"selected_item"`
				} `json:"selected_items"`
			} `json:"template_card_event"`
		} `json:"event"`
	}
	if json.Unmarshal(data, &b) != nil {
		return nil, errPayload
	}
	v := b.Event.Card
	if v.Type == "" || !validID(v.Task) || !card.ValidEventKey(v.Key) {
		return nil, errPayload
	}
	e := &TemplateCardEvent{MessageBase: base, CardType: v.Type, TaskID: v.Task, EventKey: v.Key}
	for _, item := range v.Selected.Items {
		e.SelectedItems = append(e.SelectedItems, SelectedItem{QuestionKey: item.Question, OptionIDs: item.Options.IDs})
	}
	return e, nil
}

// https://developer.work.weixin.qq.com/document/path/101027
// https://developer.work.weixin.qq.com/document/path/101463
// enter_chat（进入会话）只接收，template_card_event（卡片交互）交给业务回调，
// feedback_event（反馈）暂不接入，disconnected_event（被顶替）只交连接管理。
func (c *Client) replaced(f frame, subscribed bool) bool {
	var b struct {
		BotID string `json:"aibotid"`
		Event struct {
			Type string `json:"eventtype"`
		} `json:"event"`
	}
	return json.Unmarshal(f.Body, &b) == nil && b.Event.Type == "disconnected_event" &&
		(b.BotID == c.cfg.botID || subscribed && b.BotID == "")
}
