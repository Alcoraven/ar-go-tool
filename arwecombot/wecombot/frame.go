// Package wecombot handles one authenticated WeCom bot connection.
// The caller owns reconnection and business dispatch.
package wecombot

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	ErrReplaced = errors.New("wecombot: connection replaced")
	ErrClosed   = errors.New("wecombot: connection closed")
	ErrConfig   = errors.New("wecombot: invalid configuration")
)

// APIError excludes errmsg, which may include sensitive upstream data.
type APIError struct{ Code int }

func (e *APIError) Error() string { return fmt.Sprintf("wecombot: errcode %d", e.Code) }

type headers struct {
	ReqID string `json:"req_id"`
}
type frame struct {
	Cmd     string          `json:"cmd"`
	Headers headers         `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode *int            `json:"errcode,omitempty"`
}

// Callback carries either text or a validated single-choice submission.
// ChatID is the sender for a private chat and the group ID for a group chat.
type Callback struct {
	ReqID, MsgID, BotID      string
	ChatKind, ChatID, UserID string
	Text                     string
	TaskID, ChoiceID         string
	ReceivedAt               time.Time
}

func (f frame) callback(botID string) (Callback, bool, error) {
	var b struct {
		BotID    string `json:"aibotid"`
		MsgID    string `json:"msgid"`
		MsgType  string `json:"msgtype"`
		ChatType string `json:"chattype"`
		ChatID   string `json:"chatid"`
		From     struct {
			UserID string `json:"userid"`
		} `json:"from"`
		Text struct {
			Content string `json:"content"`
		} `json:"text"`
		Event struct {
			Type string `json:"eventtype"`
			Card struct {
				Type     string `json:"card_type"`
				TaskID   string `json:"task_id"`
				Key      string `json:"event_key"`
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
		Compat json.RawMessage `json:"compat_info"`
	}
	if json.Unmarshal(f.Body, &b) != nil || b.BotID != botID {
		return Callback{}, false, nil
	}
	if f.Cmd == "aibot_event_callback" && b.Event.Type == "disconnected_event" {
		return Callback{}, false, ErrReplaced
	}
	if len(b.Compat) > 0 || !ValidChatID(b.MsgID) || !ValidChatID(b.From.UserID) || !ValidChatID(f.Headers.ReqID) {
		return Callback{}, false, nil
	}
	cb := Callback{ReqID: f.Headers.ReqID, MsgID: b.MsgID, BotID: b.BotID, UserID: b.From.UserID,
		ChatKind: b.ChatType, ChatID: b.ChatID, ReceivedAt: time.Now()}
	switch {
	case f.Cmd == "aibot_msg_callback" && b.MsgType == "text" && b.Text.Content != "":
		cb.Text = b.Text.Content
	case f.Cmd == "aibot_event_callback" && b.MsgType == "event" && b.Event.Type == "template_card_event":
		card := b.Event.Card
		if card.Type != choiceType || !ValidChatID(card.TaskID) || card.Key != choiceSubmit || len(card.Selected.Items) != 1 {
			return Callback{}, false, nil
		}
		item := card.Selected.Items[0]
		if item.Question != choiceQuestion || len(item.Options.IDs) != 1 || item.Options.IDs[0] == "" {
			return Callback{}, false, nil
		}
		cb.TaskID, cb.ChoiceID = card.TaskID, item.Options.IDs[0]
		// Some event frames omit chat metadata. Bind these by the original task only.
		if b.ChatType == "" {
			return cb, true, nil
		}
	default:
		return Callback{}, false, nil
	}
	switch b.ChatType {
	case "single":
		cb.ChatID = b.From.UserID
	case "group":
		if !ValidChatID(b.ChatID) {
			return Callback{}, false, nil
		}
	default:
		return Callback{}, false, nil
	}
	return cb, true, nil
}
