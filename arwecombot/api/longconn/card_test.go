package longconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func exampleCard() *TextNoticeCard {
	return &TextNoticeCard{MainTitle: &CardTitle{Title: "title"}, CardAction: CardAction{Type: 1, URL: "https://example.org"}, TaskID: "provided"}
}
func TestCardBatchAndUpdate(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	q, err := c.Callbacks()
	check(t, err)
	p := dialTest(t, c, m)
	ctx := context.Background()
	v := exampleCard()
	v.ActionMenu = &CardActionMenu{Desc: "choose", ActionList: []CardMenuItem{{Text: "OK", Key: "ok"}}}
	ch := batchCall(func() ([]SendResult, error) { return c.SendTemplateCard(ctx, []ChatTarget{Group("g"), Group("g")}, v) })
	ids := map[string]string{}
	for i := 0; i < 2; i++ {
		in := m.next(t, cmdSend)
		b := decode[map[string]any](t, in.Body)
		id := b["template_card"].(map[string]any)["task_id"].(string)
		if id == "" || len(id) > 128 || id == "provided" || ids[id] != "" {
			t.Fatal(id)
		}
		ids[id] = in.Headers.ReqID
		check(t, in.ack(0, nil))
	}
	batch := take(t, ch)
	check(t, batch.err)
	for _, r := range batch.results {
		if ids[r.TaskID] != r.ReqID || r.Err != nil {
			t.Fatal(r)
		}
	}
	if v.TaskID != "provided" {
		t.Fatal("changed input")
	}
	body := cardEvent("callback", CardTextNotice)
	task := batch.results[0].TaskID
	body["event"].(map[string]any)["template_card_event"].(map[string]any)["task_id"] = task
	p.push(t, cmdEvent, "eventID", body)
	e := take(t, q).(*TemplateCardEvent)
	for _, users := range [][]string{{"u"}, nil} {
		result := async(func() SendResult { return c.UpdateTemplateCard(ctx, e, v, users...) })
		in := m.next(t, cmdUpdate)
		b := decode[map[string]any](t, in.Body)
		if b["response_type"] != "update_template_card" || b["template_card"].(map[string]any)["task_id"] != task || in.Headers.ReqID != "eventID" {
			t.Fatal(b)
		}
		if users != nil {
			if b["userids"].([]any)[0] != "u" {
				t.Fatal(b)
			}
			check(t, in.ack(0, nil))
			check(t, take(t, result).Err)
		} else {
			if _, ok := b["userids"]; ok {
				t.Fatal("should omit users")
			}
			check(t, in.ack(403, nil))
			var api *APIError
			if !errors.As(take(t, result).Err, &api) {
				t.Fatal("expected API error")
			}
		}
	}
	mustIs(t, c.UpdateTemplateCard(ctx, e, v, "").Err, ErrInvalidArgument)
	e.ChatType = SingleChat
	mustIs(t, c.UpdateTemplateCard(ctx, e, v, "u").Err, ErrInvalidArgument)
	c.mu.Lock()
	s := c.current
	c.mu.Unlock()
	s.write <- struct{}{}
	e.ReceivedAt = time.Now().Add(-4900 * time.Millisecond)
	r := c.UpdateTemplateCard(ctx, e, v)
	<-s.write
	mustIs(t, r.Err, ErrInvalidArgument)
	if len(m.recv) != 0 {
		t.Fatal("sent after deadline")
	}
}

func TestCardRedeliveryWindow(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		callbackFull, channelFull, reconnect bool
	}{
		{"channel", false, true, false},
		{"callback", true, false, false},
		{"both", true, true, false},
		{"reconnect", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mockServer(t)
			c := newTestClient(t, m, WithCallbackConcurrency(1), WithCallbackQueueSize(1),
				WithChannelBufferSize(1), WithReconnectInterval(time.Millisecond, time.Millisecond))
			q, err := c.Callbacks()
			check(t, err)
			callbacks := make(chan *TemplateCardEvent, 8)
			release := make(chan struct{}, 1)
			defer close(release)
			check(t, c.OnTemplateCard(func(_ *Client, e *TemplateCardEvent) error {
				callbacks <- e
				if e.MsgID == "hold" {
					<-release
				}
				return nil
			}))
			p := dialTest(t, c, m)
			// 注入读取时刻，避免依赖真实等待五秒。两路仍走正式解析与投递。
			push := func(id string, at time.Time) {
				f, _, raw := sample(t, cmdEvent, cardEvent(id, CardTextNotice))
				c.mu.Lock()
				s := c.current
				c.mu.Unlock()
				c.receive(s, f, raw, at)
			}
			first := time.Now().Add(-5 * time.Second)
			if tc.callbackFull {
				push("hold", first)
				take(t, callbacks)
				take(t, q)
			}
			push("filler", first)
			if !tc.callbackFull {
				take(t, callbacks)
			}
			if !tc.channelFull {
				take(t, q)
			}
			push("old", first)
			drops := c.Dropped()
			if (drops.Callback == 1) != tc.callbackFull || (drops.Channel == 1) != tc.channelFull {
				t.Fatal(drops)
			}
			if tc.callbackFull {
				release <- struct{}{}
				take(t, callbacks)
			}
			if tc.channelFull {
				take(t, q)
			}
			if tc.reconnect {
				check(t, p.Close())
				check(t, m.next(t, cmdSubscribe).ack(0, nil))
				fence(t, c, m)
			}
			push("old", time.Now())
			cb, ch := take(t, callbacks), take(t, q).(*TemplateCardEvent)
			if cb.MsgID != "old" || ch.MsgID != "old" || cb.ReceivedAt != first || ch.ReceivedAt != first {
				t.Fatalf("first=%v callback=%v channel=%v", first, cb.ReceivedAt, ch.ReceivedAt)
			}
			ctx := context.Background()
			for _, e := range []*TemplateCardEvent{cb, ch} {
				mustIs(t, c.UpdateTemplateCard(ctx, e, exampleCard()).Err, ErrInvalidArgument)
			}
			// 已投递的路径不再尝试。相同 TaskID 的新 MsgID 有独立窗口。
			push("old", time.Now())
			now := time.Now()
			push("new", now)
			next, other := take(t, callbacks), take(t, q).(*TemplateCardEvent)
			if next.MsgID != "new" || other.MsgID != "new" || next.TaskID != cb.TaskID ||
				next.ReceivedAt != now || other.ReceivedAt != now || c.Dropped() != drops || len(m.recv) != 0 {
				t.Fatal("duplicate delivery, unexpected update or wrong window")
			}
			update := async(func() SendResult { return c.UpdateTemplateCard(ctx, next, exampleCard()) })
			check(t, m.next(t, cmdUpdate).ack(0, nil))
			check(t, take(t, update).Err)
		})
	}
}

func TestFiveCardsOnWire(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx := context.Background()
	for _, raw := range []string{
		`{"card_type":"text_notice","sub_title_text":"ok","card_action":{"type":1,"url":"https://example.org"}}`,
		`{"card_type":"news_notice","main_title":{"title":"t"},"card_image":{"url":"https://example.org/i"},"card_action":{"type":2,"appid":"app"}}`,
		`{"card_type":"button_interaction","main_title":{"title":"t"},"button_list":[{"key":"k","text":"t"}]}`,
		`{"card_type":"vote_interaction","main_title":{"title":"t"},"checkbox":{"question_key":"k","option_list":[{"id":"a","text":"A"}]},"submit_button":{"text":"go","key":"s"}}`,
		`{"card_type":"multiple_interaction","main_title":{"title":"t"},"select_list":[{"question_key":"q","option_list":[{"id":"a","text":"A"}]}],"submit_button":{"text":"go","key":"s"}}`,
	} {
		v, err := ParseTemplateCard([]byte(raw))
		check(t, err)
		result := async(func() SendResult { return c.ReplyTemplateCard(ctx, original("r"), v) })
		in := m.next(t, cmdReply)
		b := decode[map[string]any](t, in.Body)["template_card"].(map[string]any)
		check(t, in.ack(0, nil))
		r := take(t, result)
		check(t, r.Err)
		if !strings.Contains(raw, b["card_type"].(string)) || strings.Contains(raw, "interaction") != (r.TaskID != "") {
			t.Fatal(b)
		}
		if r.TaskID != "" && b["task_id"] != r.TaskID {
			t.Fatal(b)
		}
		if text, ok := v.(*TextNoticeCard); ok {
			text.CardAction.Type = 0
			_, err = c.SendTemplateCard(ctx, []ChatTarget{User("u")}, v)
			mustIs(t, err, ErrInvalidArgument)
		}
	}
}

func TestCardEventKeyParity(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	title := &CardTitle{Title: "test"}
	for _, key := range []string{"审批-1", "order\uFFFD1", strings.Repeat("a", 1024), strings.Repeat("a", 1025)} {
		menu := exampleCard()
		menu.ActionMenu = &CardActionMenu{Desc: "menu", ActionList: []CardMenuItem{{Text: "go", Key: key}}}
		submit := CardSubmitButton{Text: "submit", Key: key}
		for _, tc := range []struct {
			kind CardType
			card TemplateCard
			path string
		}{
			{CardTextNotice, menu, "action_menu.action_list[0].key"},
			{CardButtonInteraction, &ButtonInteractionCard{MainTitle: title, ButtonList: []CardButton{{Text: "go", Key: key}}}, "button_list[0].key"},
			{CardVoteInteraction, &VoteInteractionCard{MainTitle: title, SubmitButton: submit, Checkbox: CardCheckbox{QuestionKey: "q", OptionList: []CardCheckboxOption{{ID: "a", Text: "A"}}}}, "submit_button.key"},
			{CardMultipleInteraction, &MultipleInteractionCard{MainTitle: title, SubmitButton: submit, SelectList: []CardSelectionItem{{QuestionKey: "q", OptionList: []CardOption{{ID: "a", Text: "A"}}}}}, "submit_button.key"},
		} {
			raw, err := json.Marshal(tc.card)
			check(t, err)
			fields := decode[map[string]any](t, raw)
			fields["card_type"] = tc.kind
			raw, err = json.Marshal(fields)
			check(t, err)
			_, parseErr := ParseTemplateCard(raw)
			event := cardEvent("msg", tc.kind)
			event["event"].(map[string]any)["template_card_event"].(map[string]any)["event_key"] = key
			frame, env, data := sample(t, cmdEvent, event)
			msg, receiveErr := parseMessage(frame, env, cardKind, data, time.Now())
			if len(key) <= 1024 && !strings.ContainsRune(key, '\uFFFD') {
				check(t, parseErr)
				check(t, receiveErr)
				if msg.(*TemplateCardEvent).EventKey != key {
					t.Fatal("event key changed")
				}
				continue
			}
			if receiveErr == nil {
				t.Fatal("accepted invalid inbound event key")
			}
			results, sendErr := c.SendTemplateCard(ctx, []ChatTarget{User("u")}, tc.card)
			if results != nil {
				t.Fatal("invalid card produced target results")
			}
			for _, err := range []error{parseErr, sendErr} {
				mustIs(t, err, ErrInvalidArgument)
				if !strings.Contains(err.Error(), tc.path) {
					t.Fatal(tc.path, err)
				}
			}
		}
	}
	if len(m.recv) != 0 {
		t.Fatal("invalid event key reached wire")
	}
}

func TestCardURLPortBoundaries(t *testing.T) {
	m := mockServer(t)
	c := newTestClient(t, m)
	dialTest(t, c, m)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, tc := range []struct {
		host string
		ok   bool
	}{
		{"example.org", true}, {"example.org:1", true}, {"example.org:65535", true},
		{"[::1]", true}, {"[::1]:443", true}, {"[::1]:65536", false},
		{"example.org:", false}, {"example.org:0", false}, {"example.org:65536", false},
		{"example.org:999999999999999999999", false}, {"example.org:abc", false},
	} {
		link := "https://" + tc.host + "/path"
		if ValidCardURL(link) != tc.ok {
			t.Errorf("URL check %s", link)
		}
		v := exampleCard()
		v.CardAction.URL = link
		raw := fmt.Sprintf(`{"card_type":"text_notice","sub_title_text":"ok","card_action":{"type":1,"url":%q}}`, link)
		_, err := ParseTemplateCard([]byte(raw))
		if tc.ok {
			check(t, err)
			_, err = prepareCard(v)
			check(t, err)
			continue
		}
		mustIs(t, err, ErrInvalidArgument)
		results, err := c.SendTemplateCard(ctx, []ChatTarget{User("u")}, v)
		mustIs(t, err, ErrInvalidArgument)
		if results != nil || len(m.recv) != 0 {
			t.Fatalf("sent invalid URL %s", link)
		}
	}
}
