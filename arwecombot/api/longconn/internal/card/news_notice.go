package card

import (
	"fmt"
	"unicode/utf8"
)

type NewsNoticeCard struct {
	Source                *CardSource             `json:"source,omitempty"`
	MainTitle             *CardTitle              `json:"main_title,omitempty"`
	TaskID                string                  `json:"-"` // 仅兼容业务方输入，组装协议帧时忽略。
	ActionMenu            *CardActionMenu         `json:"action_menu,omitempty"`
	QuoteArea             *CardQuoteArea          `json:"quote_area,omitempty"`
	HorizontalContentList []CardHorizontalContent `json:"horizontal_content_list,omitempty"`
	JumpList              []CardJumpAction        `json:"jump_list,omitempty"`
	CardAction            CardAction              `json:"card_action"`
	CardImage             *CardImage              `json:"card_image,omitempty"`
	ImageTextArea         *CardImageTextArea      `json:"image_text_area,omitempty"`
	VerticalContentList   []CardTitle             `json:"vertical_content_list,omitempty"`
}

func (*NewsNoticeCard) kind() Type          { return NewsNotice }
func (c *NewsNoticeCard) interactive() bool { return c.ActionMenu != nil }
func (c *NewsNoticeCard) validate() error {
	if err := common(c.Source, c.MainTitle, "", c.ActionMenu, c.HorizontalContentList); err != nil {
		return err
	}
	if c.CardImage == nil && c.ImageTextArea == nil {
		return invalid("card_image")
	}
	if img := c.CardImage; img != nil {
		if !ValidCardURL(img.URL) {
			return invalid("card_image.url")
		}
		if ratio := img.AspectRatio; ratio != nil && !(*ratio > 1.3 && *ratio < 2.25) {
			return invalid("card_image.aspect_ratio")
		}
	}
	if area := c.ImageTextArea; area != nil && (!area.CardAction.valid() || !ValidCardURL(area.ImageURL) || !utf8.ValidString(area.Title) || !utf8.ValidString(area.Desc)) {
		return invalid("image_text_area")
	}
	if len(c.VerticalContentList) > 4 {
		return invalid("vertical_content_list")
	}
	for i, v := range c.VerticalContentList {
		if !validCardText(v.Title) || !utf8.ValidString(v.Desc) {
			return invalid(fmt.Sprintf("vertical_content_list[%d]", i))
		}
	}
	return actions(c.QuoteArea, c.JumpList, &c.CardAction, true)
}
