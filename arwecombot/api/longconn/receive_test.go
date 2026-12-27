package longconn

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func sample(t *testing.T, cmd string, body any) (frame, envelope, []byte) {
	t.Helper()
	data, err := encode(cmd, "req", body)
	check(t, err)
	f := decode[frame](t, data)
	return f, decode[envelope](t, f.Body), data
}
func textBody(id string) map[string]any {
	return map[string]any{"aibotid": "bot", "msgid": id, "msgtype": "text", "chattype": "single", "from": map[string]string{"userid": "u"}, "text": map[string]string{"content": "run"}}
}
func cardEvent(id string, kind CardType) map[string]any {
	b := textBody(id)
	delete(b, "text")
	b["msgtype"] = "event"
	b["chattype"] = "group"
	b["chatid"] = "g"
	b["event"] = map[string]any{"eventtype": "template_card_event", "template_card_event": map[string]any{"card_type": kind, "event_key": "key", "task_id": "task", "selected_items": map[string]any{"selected_item": []any{
		map[string]any{"question_key": "q1", "option_ids": map[string]any{"option_id": []string{"x", "y"}}},
		map[string]any{"question_key": "q2", "option_ids": map[string]any{"option_id": []string{"z"}}},
	}}}}
	return b
}
func TestParseText(t *testing.T) {
	at := time.Now()
	for _, group := range []bool{false, true} {
		for _, quote := range []bool{false, true} {
			body := textBody("id")
			target := "u"
			if group {
				body["chattype"] = "group"
				body["chatid"] = "g"
				target = "g"
			}
			if quote {
				body["quote"] = map[string]any{"msgtype": "file", "file": map[string]string{"url": "url", "aeskey": "key"}}
			}
			f, b, raw := sample(t, cmdMessage, body)
			msg, err := parseMessage(f, b, b.kind(f.Cmd), raw, at)
			check(t, err)
			text := msg.(*TextMessage)
			if text.ChatID != target || text.UserID != "u" || text.ReqID != "req" || text.Content != "run" || text.ReceivedAt != at || string(text.RawJSON) != string(raw) {
				t.Fatal(text)
			}
			if (text.Quote != nil) != quote || quote && (*text.Quote.File != (QuoteFile{"url", "key"})) {
				t.Fatal(text.Quote)
			}
		}
	}
	for _, kind := range []string{"image", "mixed", "voice", "file", "video", "unknown"} {
		if (envelope{MsgType: kind}).kind(cmdMessage) != ignored {
			t.Fatal(kind)
		}
	}
}
func TestParseEvents(t *testing.T) {
	for _, kind := range []CardType{CardTextNotice, CardNewsNotice, CardButtonInteraction, CardVoteInteraction, CardMultipleInteraction} {
		f, b, raw := sample(t, cmdEvent, cardEvent("id", kind))
		msg, err := parseMessage(f, b, b.kind(f.Cmd), raw, time.Now())
		check(t, err)
		e := msg.(*TemplateCardEvent)
		if e.CardType != kind || e.TaskID != "task" || e.EventKey != "key" || !reflect.DeepEqual(e.SelectedItems, []SelectedItem{{"q1", []string{"x", "y"}}, {"q2", []string{"z"}}}) {
			t.Fatal(e)
		}
	}
	var b envelope
	check(t, json.Unmarshal([]byte(`{"event":{"eventtype":"feedback_event"}}`), &b))
	if b.kind(cmdEvent) != ignored {
		t.Fatal("feedback")
	}
	f, b, data := sample(t, cmdEvent, map[string]any{"msgid": "id", "event": map[string]string{"eventtype": "enter_chat"}})
	m, err := parseMessage(f, b, b.kind(cmdEvent), data, time.Now())
	check(t, err)
	if m.(*EnterChatEvent).ChatID != "" || m.Base().ChatType != 0 {
		t.Fatal("invented chat")
	}
}
