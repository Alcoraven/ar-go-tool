// Package card 维护长连接模板卡片的协议模型。
package card

type Type string

const (
	TextNotice          Type = "text_notice"
	NewsNotice          Type = "news_notice"
	ButtonInteraction   Type = "button_interaction"
	VoteInteraction     Type = "vote_interaction"
	MultipleInteraction Type = "multiple_interaction"
)
