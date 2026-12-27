// 模板卡片各组件约束见 https://developer.work.weixin.qq.com/document/path/101032 。
// 限制协议规定的长度，展示建议不作为拒绝依据。
package card

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type TemplateCard interface {
	kind() Type
	validate() error
	interactive() bool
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

type CardActionMenu struct {
	Desc       string         `json:"desc"`
	ActionList []CardMenuItem `json:"action_list"`
}
type CardMenuItem struct {
	Text string `json:"text"`
	Key  string `json:"key"`
}
type CardImage struct {
	URL         string   `json:"url"`
	AspectRatio *float64 `json:"aspect_ratio,omitempty"`
}
type CardImageTextArea struct {
	CardAction
	ImageURL string `json:"image_url"`
	Title    string `json:"title,omitempty"`
	Desc     string `json:"desc,omitempty"`
}
type CardButton struct {
	Text  string `json:"text"`
	Key   string `json:"key"`
	Style int    `json:"style,omitempty"`
}
type CardSelectionItem struct {
	QuestionKey string       `json:"question_key"`
	Title       string       `json:"title,omitempty"`
	Disable     bool         `json:"disable,omitempty"`
	SelectedID  string       `json:"selected_id,omitempty"`
	OptionList  []CardOption `json:"option_list"`
}
type CardOption struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}
type CardCheckbox struct {
	QuestionKey string               `json:"question_key"`
	Mode        int                  `json:"mode,omitempty"`
	Disable     bool                 `json:"disable,omitempty"`
	OptionList  []CardCheckboxOption `json:"option_list"`
}
type CardCheckboxOption struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	IsChecked bool   `json:"is_checked,omitempty"`
}
type CardSubmitButton struct {
	Text string `json:"text"`
	Key  string `json:"key"`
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
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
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

func invalid(path string) error {
	return fmt.Errorf("template_card.%s: invalid or missing field", path)
}
func keyOK(s string) bool { return validCardText(s) && len(s) <= 1024 }

// ValidEventKey 统一校验按钮、菜单、提交键和回调中的 event_key。
func ValidEventKey(s string) bool {
	return keyOK(s) && !strings.ContainsRune(s, utf8.RuneError)
}

func common(src *CardSource, title *CardTitle, sub string, menu *CardActionMenu, rows []CardHorizontalContent) error {
	if src != nil {
		if src.DescColor < 0 || src.DescColor > 3 {
			return invalid("source.desc_color")
		}
		if src.IconURL != "" && !ValidCardURL(src.IconURL) {
			return invalid("source.icon_url")
		}
		if !utf8.ValidString(src.Desc) {
			return invalid("source.desc")
		}
	}
	if !utf8.ValidString(sub) {
		return invalid("sub_title_text")
	}
	if title != nil && (!utf8.ValidString(title.Title) || !utf8.ValidString(title.Desc)) {
		return invalid("main_title")
	}
	if (title == nil || !validCardText(title.Title)) && !validCardText(sub) {
		return invalid("main_title.title")
	}
	if menu != nil {
		if !validCardText(menu.Desc) {
			return invalid("action_menu.desc")
		}
		if len(menu.ActionList) < 1 || len(menu.ActionList) > 3 {
			return invalid("action_menu.action_list")
		}
		keys := make(map[string]bool)
		for i, it := range menu.ActionList {
			if !ValidEventKey(it.Key) || keys[it.Key] {
				return invalid(fmt.Sprintf("action_menu.action_list[%d].key", i))
			}
			if !validCardText(it.Text) {
				return invalid(fmt.Sprintf("action_menu.action_list[%d]", i))
			}
			keys[it.Key] = true
		}
	}
	if len(rows) > 6 {
		return invalid("horizontal_content_list")
	}
	for i, row := range rows {
		if !row.valid() {
			return invalid(fmt.Sprintf("horizontal_content_list[%d]", i))
		}
	}
	return nil
}

func actions(quote *CardQuoteArea, jumps []CardJumpAction, action *CardAction, required bool) error {
	if quote != nil && (!quote.CardAction.valid() || !utf8.ValidString(quote.QuoteText) || !utf8.ValidString(quote.Title)) {
		return invalid("quote_area")
	}
	if len(jumps) > 3 {
		return invalid("jump_list")
	}
	for i, jump := range jumps {
		if !jump.valid() {
			return invalid(fmt.Sprintf("jump_list[%d]", i))
		}
	}
	if required && (action == nil || action.Type == 0) || action != nil && !action.valid() {
		return invalid("card_action")
	}
	return nil
}

func (s CardSelectionItem) validate(path string) error {
	if !keyOK(s.QuestionKey) {
		return invalid(path + ".question_key")
	}
	if !utf8.ValidString(s.Title) {
		return invalid(path + ".title")
	}
	if len(s.OptionList) < 1 || len(s.OptionList) > 10 {
		return invalid(path + ".option_list")
	}
	ids := make(map[string]bool)
	for i, o := range s.OptionList {
		if !validCardText(o.ID) || len(o.ID) > 128 || ids[o.ID] || !validCardText(o.Text) {
			return invalid(fmt.Sprintf("%s.option_list[%d]", path, i))
		}
		ids[o.ID] = true
	}
	if s.SelectedID != "" && !ids[s.SelectedID] {
		return invalid(path + ".selected_id")
	}
	return nil
}
func (s CardSubmitButton) validate() error {
	if !ValidEventKey(s.Key) {
		return invalid("submit_button.key")
	}
	if !validCardText(s.Text) {
		return invalid("submit_button.text")
	}
	return nil
}
