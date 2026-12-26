package wecombot

import (
	"encoding/json"
	"errors"
	"unicode/utf8"
)

const textNoticeType = "text_notice"

var _ TemplateCard = (*TextNoticeCard)(nil)

// TextNoticeCard displays a notification without interactive controls.
// The zero CardAction means no jump. TaskID, when supplied, must be unique
// for this bot; the caller owns uniqueness across sends and restarts.
type TextNoticeCard struct {
	Source                *CardSource             `json:"source,omitempty"`
	MainTitle             *CardTitle              `json:"main_title,omitempty"`
	EmphasisContent       *CardTitle              `json:"emphasis_content,omitempty"`
	QuoteArea             *CardQuoteArea          `json:"quote_area,omitempty"`
	SubTitleText          string                  `json:"sub_title_text,omitempty"`
	HorizontalContentList []CardHorizontalContent `json:"horizontal_content_list,omitempty"`
	JumpList              []CardJumpAction        `json:"jump_list,omitempty"`
	CardAction            CardAction              `json:"card_action"`
	TaskID                string                  `json:"task_id,omitempty"`
}

func (TextNoticeCard) cardType() string { return textNoticeType }

func (card *TextNoticeCard) HasTaskID() bool { return card != nil && card.TaskID != "" }

// MarshalJSON adds the protocol discriminator without modifying the caller's card.
func (card TextNoticeCard) MarshalJSON() ([]byte, error) {
	type fields TextNoticeCard
	return json.Marshal(struct {
		Type string `json:"card_type"`
		fields
	}{card.cardType(), fields(card)})
}

// Validate enforces protocol limits, leaving suggested display lengths to callers.
func (card *TextNoticeCard) Validate() error {
	if card == nil {
		return errors.New("wecombot: missing text notice card")
	}
	if (card.MainTitle == nil || !validCardText(card.MainTitle.Title)) && !validCardText(card.SubTitleText) {
		return errors.New("wecombot: text notice requires main_title.title or sub_title_text")
	}
	if !utf8.ValidString(card.SubTitleText) {
		return errors.New("wecombot: invalid sub_title_text")
	}
	for _, title := range []*CardTitle{card.MainTitle, card.EmphasisContent} {
		if title != nil && (!utf8.ValidString(title.Title) || !utf8.ValidString(title.Desc)) {
			return errors.New("wecombot: invalid card title or description")
		}
	}
	if q := card.QuoteArea; q != nil {
		if !q.CardAction.valid() || !utf8.ValidString(q.Title) || !utf8.ValidString(q.QuoteText) {
			return errors.New("wecombot: invalid quote_area")
		}
	}
	return validateNotice(card.Source, card.HorizontalContentList, card.JumpList, card.CardAction, card.TaskID)
}
