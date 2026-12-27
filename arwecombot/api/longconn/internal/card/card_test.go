package card

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func examples() []TemplateCard {
	title := &CardTitle{Title: "title"}
	a := CardAction{Type: 1, URL: "https://example.org"}
	selection := CardSelectionItem{QuestionKey: "q", OptionList: []CardOption{{ID: "o", Text: "ok"}}}
	submit := CardSubmitButton{Text: "OK", Key: "submit"}
	return []TemplateCard{
		&TextNoticeCard{SubTitleText: "x", CardAction: a, TaskID: "ignored"},
		&NewsNoticeCard{MainTitle: title, CardAction: a, CardImage: &CardImage{URL: a.URL}},
		&ButtonInteractionCard{MainTitle: title, ButtonList: []CardButton{{Text: "go", Key: "go"}}, ButtonSelection: &selection},
		&VoteInteractionCard{MainTitle: title, Checkbox: CardCheckbox{QuestionKey: "q", OptionList: []CardCheckboxOption{{Text: "t", ID: "o"}}}, SubmitButton: submit},
		&MultipleInteractionCard{MainTitle: title, SelectList: []CardSelectionItem{selection}, SubmitButton: submit},
	}
}
func TestFiveModels(t *testing.T) {
	for i, c := range examples() {
		p, err := Prepare(c)
		if err != nil || p.Interactive != (i >= 2) {
			t.Fatal(i, err)
		}
		body := p.Render("")
		if _, ok := body["task_id"]; ok {
			t.Fatal("injected task_id")
		}
		body["task_id"] = json.RawMessage(`{"ignored":true}`)
		data, _ := json.Marshal(body)
		parsed, err := Parse(data)
		if err != nil || parsed.kind() != c.kind() {
			t.Fatal(i, err)
		}
		again, err := Prepare(parsed)
		if err != nil {
			t.Fatal(err)
		}
		x, _ := json.Marshal(again.Render("fresh"))
		y, _ := json.Marshal(p.Render("fresh"))
		if string(x) != string(y) {
			t.Fatal(i, string(x), string(y))
		}
	}
}
func TestStrictCardPaths(t *testing.T) {
	for _, p := range []struct{ input, path string }{
		{`{"template_card":{"card_type":"text_notice"}}`, "card_type"},
		{`{"card_type":"text_notice","sub_title_text":"x"}`, "card_action"},
		{`{"card_type":"text_notice","sub_title_text":"x","card_action":{"url":"https://x.org","type":1,"appid":"forbidden"}}`, "card_action"},
		{`{"card_type":"button_interaction","button_list":[{"key":"ok","extra":false}]}`, "button_list[0].extra"},
		{`{"card_type":"vote_interaction","checkbox":{"option_list":[{"text":123}]}}`, "checkbox.option_list[0].text"},
		{`{"card_type":"multiple_interaction","select_list":[{"option_list":[{"ID":"o"}]}]}`, "select_list[0].option_list[0].ID"},
		{`{"card_type":"text_notice","source":null}`, "source"},
		{`{"card_type":"text_notice","card_type":"news_notice"}`, "card_type"},
		{`{"card_type":"text_notice","card_action":{"type":1,"type":2}}`, "card_action.type"},
		{`{"card_type":"text_notice","quote_area":{"type":3},"sub_title_text":"x"}`, "quote_area"},
	} {
		if _, err := Parse([]byte(p.input)); err == nil || !strings.Contains(err.Error(), p.path) {
			t.Errorf("want %s got %v", p.path, err)
		}
	}
}
func TestComponentLimits(t *testing.T) {
	valid := func(c TemplateCard, want bool) {
		t.Helper()
		if _, err := Prepare(c); (err == nil) != want {
			t.Fatalf("got %v want valid=%v", err, want)
		}
	}
	cards := examples()
	text := cards[0].(*TextNoticeCard)
	text.ActionMenu = &CardActionMenu{Desc: "menu", ActionList: []CardMenuItem{{Text: "t", Key: strings.Repeat("a", 1024)}}}
	valid(text, true)
	if !text.interactive() {
		t.Fatal("menu must generate TaskID")
	}
	text.ActionMenu.ActionList[0].Key += "a"
	valid(text, false)
	text.ActionMenu = nil
	text.JumpList = []CardJumpAction{{Type: 3, Title: "t", Question: strings.Repeat("a", 200)}}
	valid(text, true)
	text.JumpList[0].Question += "a"
	valid(text, false)
	news := cards[1].(*NewsNoticeCard)
	news.CardImage = nil
	valid(news, false)
	news.ImageTextArea = &CardImageTextArea{ImageURL: "https://example.org/i"}
	valid(news, true)
	button := cards[2].(*ButtonInteractionCard)
	for i := 1; i <= 7; i++ {
		button.ButtonList = append(button.ButtonList, CardButton{Text: "b", Key: fmt.Sprint(i)})
		valid(button, i < 6)
	}
	button.ButtonList = button.ButtonList[:2]
	button.ButtonList[1].Key = "go"
	valid(button, false)
	vote := cards[3].(*VoteInteractionCard)
	for i := 1; i <= 20; i++ {
		vote.Checkbox.OptionList = append(vote.Checkbox.OptionList, CardCheckboxOption{Text: "o", ID: fmt.Sprint(i)})
		valid(vote, i < 20)
	}
	vote.Checkbox.OptionList = vote.Checkbox.OptionList[:2]
	vote.Checkbox.OptionList[0].IsChecked = true
	vote.Checkbox.OptionList[1].IsChecked = true
	valid(vote, false)
	vote.Checkbox.Mode = 1
	valid(vote, true)
	multi := cards[4].(*MultipleInteractionCard)
	for i := 1; i <= 10; i++ {
		multi.SelectList[0].OptionList = append(multi.SelectList[0].OptionList, CardOption{ID: fmt.Sprint(i), Text: "x"})
		valid(multi, i < 10)
	}
	multi.SelectList[0].OptionList = multi.SelectList[0].OptionList[:1]
	for i := 1; i < 4; i++ {
		s := multi.SelectList[0]
		s.QuestionKey = fmt.Sprint(i)
		multi.SelectList = append(multi.SelectList, s)
		valid(multi, i < 3)
	}
	valid((*NewsNoticeCard)(nil), false)
	for _, raw := range []string{"javascript:bad", "https://a b", "https://x:pass@host", "https://example.org/?a=%XX"} {
		if ValidCardURL(raw) {
			t.Fatal(raw)
		}
	}
}
