package wecombot

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

var _ TemplateCard = (*NewsNoticeCard)(nil)

type CardImage struct {
	URL         string   `json:"url"`
	AspectRatio *float64 `json:"aspect_ratio,omitempty"` // nil uses the client's default
}

type CardImageTextArea struct {
	CardAction
	ImageURL string `json:"image_url"`
	Title    string `json:"title,omitempty"`
	Desc     string `json:"desc,omitempty"`
}

// NewsNoticeCard requires a main title and at least one of CardImage and
// ImageTextArea. Vertical items use CardTitle with a required title.
type NewsNoticeCard struct {
	Source                *CardSource             `json:"source,omitempty"`
	MainTitle             *CardTitle              `json:"main_title"`
	CardImage             *CardImage              `json:"card_image,omitempty"`
	ImageTextArea         *CardImageTextArea      `json:"image_text_area,omitempty"`
	VerticalContentList   []CardTitle             `json:"vertical_content_list,omitempty"`
	HorizontalContentList []CardHorizontalContent `json:"horizontal_content_list,omitempty"`
	JumpList              []CardJumpAction        `json:"jump_list,omitempty"`
	CardAction            CardAction              `json:"card_action"`
	TaskID                string                  `json:"task_id,omitempty"`
}

func (NewsNoticeCard) cardType() string { return "news_notice" }

func (card *NewsNoticeCard) HasTaskID() bool { return card != nil && card.TaskID != "" }

func (card NewsNoticeCard) MarshalJSON() ([]byte, error) {
	type fields NewsNoticeCard
	return json.Marshal(struct {
		Type string `json:"card_type"`
		fields
	}{card.cardType(), fields(card)})
}

func (card *NewsNoticeCard) Validate() error {
	if card == nil || card.MainTitle == nil || !validCardText(card.MainTitle.Title) || !utf8.ValidString(card.MainTitle.Desc) {
		return errors.New("wecombot: news notice requires a valid main_title")
	}
	if card.CardImage == nil && card.ImageTextArea == nil {
		return errors.New("wecombot: news notice requires card_image or image_text_area")
	}
	if img := card.CardImage; img != nil {
		if !ValidCardURL(img.URL) {
			return errors.New("wecombot: invalid card_image.url")
		}
		if r := img.AspectRatio; r != nil && !(*r > 1.3 && *r <= 2.25) {
			return errors.New("wecombot: invalid card_image.aspect_ratio")
		}
	}
	if area := card.ImageTextArea; area != nil {
		if !area.CardAction.valid() || !ValidCardURL(area.ImageURL) ||
			!utf8.ValidString(area.Title) || !utf8.ValidString(area.Desc) {
			return errors.New("wecombot: invalid image_text_area")
		}
	}
	if len(card.VerticalContentList) > 4 {
		return errors.New("wecombot: vertical_content_list exceeds 4 entries")
	}
	for i, row := range card.VerticalContentList {
		if !validCardText(row.Title) || !utf8.ValidString(row.Desc) {
			return fmt.Errorf("wecombot: invalid vertical_content_list[%d]", i)
		}
	}
	return validateNotice(card.Source, card.HorizontalContentList, card.JumpList, card.CardAction, card.TaskID)
}
