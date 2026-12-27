package card

import (
	"unicode/utf8"
)

type TextNoticeCard struct {
	Source                *CardSource             `json:"source,omitempty"`
	MainTitle             *CardTitle              `json:"main_title,omitempty"`
	TaskID                string                  `json:"-"` // 仅兼容业务方输入，组装协议帧时忽略。
	ActionMenu            *CardActionMenu         `json:"action_menu,omitempty"`
	QuoteArea             *CardQuoteArea          `json:"quote_area,omitempty"`
	HorizontalContentList []CardHorizontalContent `json:"horizontal_content_list,omitempty"`
	JumpList              []CardJumpAction        `json:"jump_list,omitempty"`
	CardAction            CardAction              `json:"card_action"`
	EmphasisContent       *CardTitle              `json:"emphasis_content,omitempty"`
	SubTitleText          string                  `json:"sub_title_text,omitempty"`
}

func (*TextNoticeCard) kind() Type          { return TextNotice }
func (c *TextNoticeCard) interactive() bool { return c.ActionMenu != nil }
func (c *TextNoticeCard) validate() error {
	if err := common(c.Source, c.MainTitle, c.SubTitleText, c.ActionMenu, c.HorizontalContentList); err != nil {
		return err
	}
	if e := c.EmphasisContent; e != nil && (!utf8.ValidString(e.Title) || !utf8.ValidString(e.Desc)) {
		return invalid("emphasis_content")
	}
	return actions(c.QuoteArea, c.JumpList, &c.CardAction, true)
}
