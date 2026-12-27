package longconn_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn"
)

// run 由应用传入凭证和生命周期。业务回调应自行约束执行时间。
func run(ctx context.Context, botID, secret string) error {
	c, err := longconn.NewClient(longconn.WithCredentials(botID, secret))
	if err != nil {
		return err
	}
	defer c.Close()
	stopped := make(chan struct{})
	if err = c.OnClosed(func(longconn.LifecycleEvent) { close(stopped) }); err != nil {
		return err
	}
	if err = c.OnText(func(client *longconn.Client, msg *longconn.TextMessage) error {
		if msg.Content != "状态" {
			return nil
		}
		op, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return client.ReplyMarkdown(op, msg, "服务在线").Err
	}); err != nil {
		return err
	}
	if err = c.Dial(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-stopped:
	}
	if err = c.Close(); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = c.Wait(wait); err != nil {
		return err
	}
	return c.Err()
}

func ExampleNewClient() {
	c, err := longconn.NewClient(longconn.WithCredentials("example", "placeholder"))
	if err != nil {
		return
	}
	fmt.Println(c.Status() == longconn.ClientInitialized, c.Connected())
	_ = c.Close()
	_ = c.Wait(context.Background())
	// Output: true false
}

func ExampleClient_Callbacks() {
	c, err := longconn.NewClient(longconn.WithCredentials("example", "placeholder"))
	if err != nil {
		return
	}
	defer c.Close()
	messages, err := c.Callbacks()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err = c.Dial(ctx); err != nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case msg, ok := <-messages:
		if ok {
			if text, ok := msg.(*longconn.TextMessage); ok && text.Content == "状态" {
				result := c.ReplyMarkdown(ctx, text, "服务在线")
				fmt.Println(result.Err == nil)
			}
		}
	}
}

func notify(ctx context.Context, c *longconn.Client) error {
	targets := []longconn.ChatTarget{longconn.User("user"), longconn.Group("group")}
	results, err := c.SendMarkdown(ctx, targets, "报表已生成")
	if err != nil {
		return err
	}
	for i, result := range results {
		var api *longconn.APIError
		switch {
		case result.Err == nil:
			fmt.Println(i, "平台已接收")
		case errors.Is(result.Err, longconn.ErrUnconfirmed):
			fmt.Println(i, "未确认，请先核对")
		case errors.As(result.Err, &api):
			fmt.Println(i, api.Code)
		default:
			fmt.Println(i, "发送失败")
		}
	}
	return nil
}

func ExampleParseTemplateCard() {
	v, err := longconn.ParseTemplateCard([]byte(`{"card_type":"text_notice","main_title":{"title":"报表已生成"},"card_action":{"type":1,"url":"https://example.org/report"}}`))
	if err != nil {
		return
	}
	fmt.Println(v.(*longconn.TextNoticeCard).MainTitle.Title)
	// Output: 报表已生成
}

func registerCard(c *longconn.Client, allowed func(task, user string) bool) error {
	return c.OnTemplateCard(func(c *longconn.Client, e *longconn.TemplateCardEvent) error {
		if !allowed(e.TaskID, e.UserID) || e.EventKey != "confirm" {
			return nil
		}
		v := &longconn.TextNoticeCard{
			MainTitle:  &longconn.CardTitle{Title: "已确认"},
			CardAction: longconn.CardAction{Type: 1, URL: "https://example.org/report"},
		}
		ctx, cancel := context.WithDeadline(context.Background(), e.ReceivedAt.Add(5*time.Second))
		defer cancel()
		if e.ChatType == longconn.GroupChat {
			return c.UpdateTemplateCard(ctx, e, v, e.UserID).Err
		}
		return c.UpdateTemplateCard(ctx, e, v).Err
	})
}

func sendCard(ctx context.Context, c *longconn.Client, target longconn.ChatTarget) (string, error) {
	card := &longconn.ButtonInteractionCard{
		MainTitle:  &longconn.CardTitle{Title: "确认报表"},
		ButtonList: []longconn.CardButton{{Key: "confirm", Text: "确认"}},
	}
	rs, err := c.SendTemplateCard(ctx, []longconn.ChatTarget{target}, card)
	if err != nil {
		return "", err
	}
	return rs[0].TaskID, rs[0].Err
}

func files(ctx context.Context, c *longconn.Client, msg *longconn.TextMessage, path string, allowed bool) error {
	if !allowed || msg.Quote == nil || msg.Quote.MsgType != "file" || msg.Quote.File == nil {
		return nil
	}
	f := msg.Quote.File
	if err := longconn.DownloadFile(ctx, f.URL, f.AESKey, path); err != nil {
		return err
	}
	id, err := c.UploadFile(ctx, path, "")
	if err != nil {
		return err
	}
	return c.ReplyFile(ctx, msg, longconn.UploadedFile(id)).Err
}

func progress(ctx context.Context, c *longconn.Client, msg longconn.Message) (*longconn.Stream, error) {
	s, result := c.ReplyStream(ctx, msg, "开始处理")
	if result.Err != nil {
		return s, result.Err
	}
	if r := s.Update(ctx, "已处理一半", false); r.Err != nil {
		return s, r.Err
	}
	if r := s.Append(ctx, "，即将完成", false); r.Err != nil {
		return s, r.Err
	}
	return s, s.Finish(ctx).Err
}
