package card

import (
	"fmt"
	"unicode/utf8"
)

type ButtonInteractionCard struct {
	Source                *CardSource             `json:"source,omitempty"`
	MainTitle             *CardTitle              `json:"main_title,omitempty"`
	TaskID                string                  `json:"-"` // 仅兼容业务方输入，组装协议帧时忽略。
	ActionMenu            *CardActionMenu         `json:"action_menu,omitempty"`
	QuoteArea             *CardQuoteArea          `json:"quote_area,omitempty"`
	HorizontalContentList []CardHorizontalContent `json:"horizontal_content_list,omitempty"`
	SubTitleText          string                  `json:"sub_title_text,omitempty"`
	ButtonSelection       *CardSelectionItem      `json:"button_selection,omitempty"`
	ButtonList            []CardButton            `json:"button_list"`
	CardAction            *CardAction             `json:"card_action,omitempty"`
}

func (*ButtonInteractionCard) kind() Type          { return ButtonInteraction }
func (c *ButtonInteractionCard) interactive() bool { return true }
func (c *ButtonInteractionCard) validate() error {
	if err := common(c.Source, c.MainTitle, "", c.ActionMenu, c.HorizontalContentList); err != nil {
		return err
	}
	if !utf8.ValidString(c.SubTitleText) {
		return invalid("sub_title_text")
	}
	if len(c.ButtonList) < 1 || len(c.ButtonList) > 6 {
		return invalid("button_list")
	}
	keys := make(map[string]bool)
	for i, b := range c.ButtonList {
		if !ValidEventKey(b.Key) || keys[b.Key] {
			return invalid(fmt.Sprintf("button_list[%d].key", i))
		}
		if !validCardText(b.Text) || b.Style < 0 || b.Style > 4 {
			return invalid(fmt.Sprintf("button_list[%d]", i))
		}
		keys[b.Key] = true
	}
	if c.ButtonSelection != nil {
		if err := c.ButtonSelection.validate("button_selection"); err != nil {
			return err
		}
	}
	return actions(c.QuoteArea, nil, c.CardAction, false)
}
