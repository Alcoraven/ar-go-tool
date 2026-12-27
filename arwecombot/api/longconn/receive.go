package longconn

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/card"
)

type ChatType uint8

const (
	SingleChat ChatType = 1
	GroupChat  ChatType = 2
)

type CardType = card.Type

const (
	CardTextNotice          = card.TextNotice
	CardNewsNotice          = card.NewsNotice
	CardButtonInteraction   = card.ButtonInteraction
	CardVoteInteraction     = card.VoteInteraction
	CardMultipleInteraction = card.MultipleInteraction
)

// Message 的 Base 返回当前副本的公共字段。回复应使用收到的原始消息。
type Message interface{ Base() *MessageBase }

// MessageBase 中 ReceivedAt 为收到帧的时刻。卡片事件在去重期内补投时沿用该 MsgID 的首次接收时间。
// RawJSON 含本次完整帧，可能带文件下载地址与密钥，请勿直接记录。
type MessageBase struct {
	MsgID      string
	ReqID      string
	BotID      string
	ChatType   ChatType
	ChatID     string
	UserID     string
	ReceivedAt time.Time
	RawJSON    json.RawMessage
}

func (b *MessageBase) Base() *MessageBase { return b }

type TextMessage struct {
	MessageBase
	Content string
	Quote   *Quote
}
type Quote struct {
	MsgType string     `json:"msgtype"`
	File    *QuoteFile `json:"file"`
}
type QuoteFile struct {
	URL    string `json:"url"`
	AESKey string `json:"aeskey"`
}

type messageKind uint8

const (
	ignored messageKind = iota
	textKind
	enterKind
	cardKind
	kinds
)

type envelope struct {
	BotID   string `json:"aibotid"`
	MsgID   string `json:"msgid"`
	MsgType string `json:"msgtype"`
	Event   struct {
		Type string `json:"eventtype"`
	} `json:"event"`
}

// https://developer.work.weixin.qq.com/document/path/100719
// 六类普通消息中 text（文本）接入，含可选引用。image（图片）、mixed（图文混排）、
// voice（语音）、file（直接文件）、video（视频）均忽略，引用文件不自动下载。
// 长连接资源及 aeskey 见 https://developer.work.weixin.qq.com/document/path/101463 。
func (b envelope) kind(cmd string) messageKind {
	if cmd == cmdMessage && b.MsgType == "text" {
		return textKind
	}
	if cmd == cmdEvent {
		switch b.Event.Type {
		case "enter_chat":
			return enterKind
		case "template_card_event":
			return cardKind
		}
	}
	return ignored
}

var errPayload = errors.New("longconn: invalid callback payload")

func parseMessage(f frame, b envelope, kind messageKind, raw []byte, at time.Time) (Message, error) {
	var payload struct {
		ChatType string `json:"chattype"`
		ChatID   string `json:"chatid"`
		From     struct {
			User string `json:"userid"`
		} `json:"from"`
	}
	if json.Unmarshal(f.Body, &payload) != nil || !validID(b.MsgID) || !validID(f.Headers.ReqID) {
		return nil, errPayload
	}
	base := MessageBase{
		MsgID: b.MsgID, ReqID: f.Headers.ReqID, BotID: b.BotID,
		ChatID: payload.ChatID, UserID: payload.From.User,
		ReceivedAt: at, RawJSON: raw,
	}
	switch payload.ChatType {
	case "single":
		base.ChatType = SingleChat
		base.ChatID = base.UserID
	case "group":
		base.ChatType = GroupChat
	case "":
	default:
		return nil, errPayload
	}
	switch kind {
	case textKind:
		var body struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
			Quote *Quote `json:"quote"`
		}
		if json.Unmarshal(f.Body, &body) != nil || body.Text.Content == "" || !validID(base.UserID) || base.ChatType == 0 || !validID(base.ChatID) {
			return nil, errPayload
		}
		if body.Quote != nil && body.Quote.MsgType != "file" {
			body.Quote.File = nil
		}
		return &TextMessage{MessageBase: base, Content: body.Text.Content, Quote: body.Quote}, nil
	case enterKind:
		return &EnterChatEvent{MessageBase: base}, nil
	case cardKind:
		return parseCardEvent(f.Body, base)
	}
	return nil, errPayload
}
