package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TemplateCard is a WeCom protocol card. Each concrete card supplies its
// own card_type. Callers provide the content and any task ID.
type TemplateCard interface {
	Validate() error
	HasTaskID() bool
	cardType() string
}

type CardSource struct {
	IconURL   string `json:"icon_url,omitempty"`
	Desc      string `json:"desc,omitempty"`
	DescColor int    `json:"desc_color,omitempty"` // 0 gray, 1 black, 2 red, 3 green
}

type CardTitle struct {
	Title string `json:"title,omitempty"`
	Desc  string `json:"desc,omitempty"`
}

// CardAction is the destination of a card or a quote area.
type CardAction struct {
	Type     int    `json:"type"` // 0 none, 1 URL, 2 mini program
	URL      string `json:"url,omitempty"`
	AppID    string `json:"appid,omitempty"`
	PagePath string `json:"pagepath,omitempty"`
}

type CardQuoteArea struct {
	CardAction
	Title     string `json:"title,omitempty"`
	QuoteText string `json:"quote_text,omitempty"`
}

type CardHorizontalContent struct {
	Type    int    `json:"type,omitempty"` // 0 text, 1 URL, 3 member profile
	KeyName string `json:"keyname"`
	Value   string `json:"value,omitempty"`
	URL     string `json:"url,omitempty"`
	UserID  string `json:"userid,omitempty"`
}

type CardJumpAction struct {
	Type     int    `json:"type,omitempty"` // 0 text, 1 URL, 2 mini program, 3 question
	Title    string `json:"title"`
	URL      string `json:"url,omitempty"`
	AppID    string `json:"appid,omitempty"`
	PagePath string `json:"pagepath,omitempty"`
	Question string `json:"question,omitempty"`
}

// SendTemplateCard pushes one card to one chat. As with SendMarkdown, a
// write without a definitive ACK returns an error matching ErrUnconfirmed.
func (c *Client) SendTemplateCard(ctx context.Context, kind ChatType, id string, card TemplateCard) error {
	if (kind != SingleChat && kind != GroupChat) || !ValidChatID(id) {
		return errors.New("wecombot: invalid card target")
	}
	body, err := templateCardBody(card)
	if err != nil {
		return err
	}
	body["chat_type"] = kind
	body["chatid"] = id
	return c.request(ctx, "aibot_send_msg", newID(), body)
}

// ReplyTemplateCard replies once using the original message's req_id.
func (c *Client) ReplyTemplateCard(ctx context.Context, reqID string, card TemplateCard) error {
	if !validCardText(reqID) {
		return errors.New("wecombot: invalid card reply ID")
	}
	body, err := templateCardBody(card)
	if err != nil {
		return err
	}
	return c.request(ctx, "aibot_respond_msg", reqID, body)
}

func templateCardBody(card TemplateCard) (map[string]any, error) {
	if card == nil {
		return nil, errors.New("wecombot: missing template card")
	}
	if err := card.Validate(); err != nil {
		return nil, err
	}
	return map[string]any{"msgtype": "template_card", "template_card": card}, nil
}

func validCardText(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s)
}

// ValidCardURL checks both rendered template links and directly supplied card links.
func ValidCardURL(raw string) bool {
	if !utf8.ValidString(raw) || strings.Contains(raw, "\\") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return false
	}
	_, err = url.QueryUnescape(u.RawQuery)
	return err == nil
}

func (a CardAction) valid() bool {
	switch a.Type {
	case 0:
		return a.URL == "" && a.AppID == "" && a.PagePath == ""
	case 1:
		return ValidCardURL(a.URL) && a.AppID == "" && a.PagePath == ""
	case 2:
		return a.URL == "" && validCardText(a.AppID) && utf8.ValidString(a.PagePath)
	default:
		return false
	}
}

func (row CardHorizontalContent) valid() bool {
	if !validCardText(row.KeyName) || !utf8.ValidString(row.Value) {
		return false
	}
	switch row.Type {
	case 0:
		return row.URL == "" && row.UserID == ""
	case 1:
		return ValidCardURL(row.URL) && row.UserID == ""
	case 3:
		return row.URL == "" && validCardText(row.UserID)
	default:
		return false
	}
}

func (jump CardJumpAction) valid() bool {
	if !validCardText(jump.Title) {
		return false
	}
	if jump.Type == 3 {
		return validCardText(jump.Question) && len(jump.Question) <= 200 &&
			jump.URL == "" && jump.AppID == "" && jump.PagePath == ""
	}
	action := CardAction{Type: jump.Type, URL: jump.URL, AppID: jump.AppID, PagePath: jump.PagePath}
	return jump.Question == "" && action.valid()
}

var cardTaskID = regexp.MustCompile(`^[a-zA-Z0-9_@-]{1,128}$`)

func validateNotice(source *CardSource, rows []CardHorizontalContent, jumps []CardJumpAction, action CardAction, taskID string) error {
	if source != nil {
		if source.DescColor < 0 || source.DescColor > 3 || !utf8.ValidString(source.Desc) ||
			(source.IconURL != "" && !ValidCardURL(source.IconURL)) {
			return errors.New("wecombot: invalid card source")
		}
	}
	if !action.valid() {
		return errors.New("wecombot: invalid card_action")
	}
	if taskID != "" && !cardTaskID.MatchString(taskID) {
		return errors.New("wecombot: invalid card task_id")
	}
	if len(rows) > 6 {
		return errors.New("wecombot: horizontal_content_list exceeds 6 rows")
	}
	for i, row := range rows {
		if !row.valid() {
			return fmt.Errorf("wecombot: invalid horizontal_content_list[%d]", i)
		}
	}
	if len(jumps) > 3 {
		return errors.New("wecombot: jump_list exceeds 3 entries")
	}
	for i, jump := range jumps {
		if !jump.valid() {
			return fmt.Errorf("wecombot: invalid jump_list[%d]", i)
		}
	}
	return nil
}

const (
	choiceType     = "vote_interaction"
	choiceQuestion = "pts_choice"
	choiceSubmit   = "pts_view"
)

// ChoiceCard uses one-based option IDs so numeric replies select the same item.
type ChoiceCard struct {
	Title, Description string
	Labels             []string
}

type cardButton struct {
	Text string `json:"text"`
	Key  string `json:"key"`
}

type choiceOption struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type choiceBox struct {
	Question string         `json:"question_key"`
	Mode     int            `json:"mode"`
	Options  []choiceOption `json:"option_list"`
}

type choiceMessage struct {
	Type     string      `json:"card_type"`
	TaskID   string      `json:"task_id"`
	Title    CardTitle   `json:"main_title"`
	Checkbox *choiceBox  `json:"checkbox,omitempty"`
	Submit   *cardButton `json:"submit_button,omitempty"`
}

func (choices ChoiceCard) Valid() bool {
	if !validCardText(choices.Title) || !utf8.ValidString(choices.Description) || len(choices.Labels) < 1 || len(choices.Labels) > 20 {
		return false
	}
	for _, label := range choices.Labels {
		if !validCardText(label) {
			return false
		}
	}
	return true
}

func (choices ChoiceCard) message(taskID string) choiceMessage {
	card := choiceMessage{
		Type: choiceType, TaskID: taskID, Title: CardTitle{Title: choices.Title, Desc: choices.Description},
		Checkbox: &choiceBox{Question: choiceQuestion, Mode: 0},
		Submit:   &cardButton{Text: "查看详情", Key: choiceSubmit},
	}
	for i, label := range choices.Labels {
		key := strconv.Itoa(i + 1)
		card.Checkbox.Options = append(card.Checkbox.Options, choiceOption{ID: key, Text: key + ". " + label})
	}
	return card
}

// JSON returns the exact card payload used in a choice reply.
func (choices ChoiceCard) JSON(taskID string) ([]byte, error) {
	return json.Marshal(choices.message(taskID))
}

func (c *Client) ReplyChoices(ctx context.Context, reqID, taskID string, choices ChoiceCard) error {
	if reqID == "" || taskID == "" || !choices.Valid() {
		return errors.New("wecombot: invalid choice card")
	}
	return c.request(ctx, "aibot_respond_msg", reqID, map[string]any{"msgtype": "template_card", "template_card": choices.message(taskID)})
}

// UpdateChoice replaces the card only for the user who clicked it.
func (c *Client) UpdateChoice(ctx context.Context, cb Callback, title, description string) error {
	if cb.ReqID == "" || cb.TaskID == "" || !ValidChatID(cb.UserID) || title == "" {
		return errors.New("wecombot: invalid choice update")
	}
	card := choiceMessage{Type: textNoticeType, TaskID: cb.TaskID, Title: CardTitle{Title: title, Desc: description}}
	return c.request(ctx, "aibot_respond_update_msg", cb.ReqID, map[string]any{
		"response_type": "update_template_card", "userids": []string{cb.UserID}, "template_card": card,
	})
}
