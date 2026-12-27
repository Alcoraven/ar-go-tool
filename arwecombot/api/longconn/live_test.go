//go:build awb_live

package longconn

// 此用例会向指定测试会话发消息，仅在获准的专用机器人上手动运行。
// 默认 go test 不编译本文件。日志不输出凭证、下载 URL、原始载荷或实际会话 ID。
import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func liveResult(action string, err error) bool {
	var api *APIError
	switch {
	case err == nil:
		fmt.Println(action, "OK")
		return true
	case errors.As(err, &api):
		fmt.Println(action, "QW code", api.Code)
	case errors.Is(err, ErrUnconfirmed):
		fmt.Println(action, "UNCONFIRMED")
	case errors.Is(err, context.DeadlineExceeded):
		fmt.Println(action, "DEADLINE")
	case errors.Is(err, ErrInvalidArgument):
		fmt.Println(action, "INVALID ARGUMENT")
	default:
		fmt.Printf("%s failed (%T)\n", action, err)
	}
	return false
}

func reconnectLive(t *testing.T, ctx context.Context, c *Client, restored <-chan bool) {
	t.Helper()
	c.mu.Lock()
	current := c.current
	c.mu.Unlock()
	if current == nil || current.ctx.Err() != nil {
		t.Fatal("no active connection for reconnect test")
	}
	_ = current.ws.Close() // 只关闭本用例自己的物理连接
	wait, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	for {
		select {
		case <-restored:
		case <-wait.Done():
			t.Fatal("reconnect timeout")
		}
		c.mu.Lock()
		ready := c.current != nil && c.current != current && c.status == ClientConnected
		c.mu.Unlock()
		if ready {
			return
		}
	}
}

func TestAWBLive(t *testing.T) {
	if os.Getenv("AWB_LIVE") != "allow-test-chats" {
		t.Skip("requires explicit opt-in")
	}
	mode := os.Getenv("AWB_PROBE")
	switch mode {
	case "subscribe", "full", "files", "listen":
	default:
		t.Fatal("specify subscribe, full, files or listen before dialing")
	}
	// 只在测试主协程使用。任何一步失败立即停止后续发送，不把日志输出当作断言。
	requireOK := func(action string, err error) {
		t.Helper()
		if !liveResult(action, err) {
			t.FailNow()
		}
	}
	uid, gid := os.Getenv("AWB_TEST_USER"), os.Getenv("AWB_TEST_GROUP")
	if !ValidChatID(uid) || !ValidChatID(gid) {
		t.Fatal("test targets required")
	}
	c, err := NewClient(WithCredentials(os.Getenv("AWB_BOT_ID"), os.Getenv("AWB_SECRET")), WithMaxReconnectAttempts(3), WithDialTimeout(15*time.Second), WithACKTimeout(10*time.Second))
	check(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	q, err := c.Callbacks()
	check(t, err)
	restored := make(chan bool, 4)
	check(t, c.OnReconnected(func(e LifecycleEvent) {
		fmt.Println("RECONNECTED", e.Attempt)
		select {
		case restored <- true:
		default:
		}
	}))
	check(t, c.OnDisconnected(func(e LifecycleEvent) { liveResult("DISCONNECTED", e.Err) }))
	check(t, c.OnError(func(_ *Client, e *ErrorEvent) { fmt.Println("ASYNC ERROR", e.Type) }))
	defer func() {
		c.Close()
		wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		check(t, c.Wait(wait))
	}()
	requireOK("SUBSCRIBE", c.Dial(ctx))
	if mode == "subscribe" {
		return
	}
	targets := []ChatTarget{User(uid), Group(gid)}
	labels := []string{"private", "group"}
	trusted := func(b *MessageBase) int {
		if b.UserID != uid {
			return -1
		}
		if b.ChatType == SingleChat && b.ChatID == uid {
			return 0
		}
		if b.ChatType == GroupChat && b.ChatID == gid {
			return 1
		}
		return -1
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "AWB-test.txt")
	mediaID := ""
	task := ""
	if mode == "full" || mode == "files" {
		const sample = "AWB20\n"
		check(t, os.WriteFile(path, []byte(sample), 0600))
		mediaID, err = c.UploadFile(ctx, path, "")
		requireOK("UPLOAD 6 bytes", err)
		rs, err := c.SendFile(ctx, targets, UploadedFile(mediaID))
		requireOK("FILE batch", err)
		if len(rs) != len(targets) {
			t.Fatal("missing file results")
		}
		for i, r := range rs {
			requireOK("FILE "+labels[i], r.Err)
		}
	}
	if mode == "full" {
		v := &ButtonInteractionCard{
			MainTitle:  &CardTitle{Title: "AWB 联调测试", Desc: "仅供指定测试成员操作，其他成员请忽略。"},
			ActionMenu: &CardActionMenu{Desc: "联调测试", ActionList: []CardMenuItem{{Text: "验证菜单", Key: "menu"}}},
			ButtonList: []CardButton{{Text: "验证按钮", Key: "confirm", Style: 1}},
		}
		rs, err := c.SendTemplateCard(ctx, targets[1:], v)
		requireOK("CARD batch", err)
		if len(rs) != 1 {
			t.Fatal("missing card result")
		}
		requireOK("CARD group", rs[0].Err)
		task = rs[0].TaskID
		if task == "" {
			t.Fatal("missing card task")
		}
	}
	fmt.Println("READY")
	var seen [2]bool
	menu, clicked := false, false
	for {
		select {
		case <-ctx.Done():
			if mode != "listen" {
				t.Fatal("session timed out before verification completed")
			}
			fmt.Println("SESSION END")
			return
		case msg, open := <-q:
			if !open {
				liveResult("CLOSED", c.Err())
				t.Fatal("connection closed before verification completed")
			}
			idx := trusted(msg.Base())
			if idx < 0 {
				continue
			}
			label := labels[idx]
			switch v := msg.(type) {
			case *TextMessage:
				if !strings.Contains(strings.ToUpper(v.Content), "AWB") {
					continue
				}
				if strings.Contains(v.Content, "AWB结束") {
					t.Skip("stopped by authorized user")
				}
				info := v.Quote != nil && v.Quote.MsgType == "file" && v.Quote.File != nil
				fmt.Println("TEXT", label, "quoted file", info)
				if mode == "listen" || !info || seen[idx] {
					continue
				}
				f := v.Quote.File
				fmt.Println("QUOTE", label, "URL", f.URL != "", "AESKey", f.AESKey != "")
				if !strings.HasPrefix(f.URL, "https://") || f.AESKey == "" {
					continue
				}
				op, stop := context.WithTimeout(ctx, 20*time.Second)
				dest := filepath.Join(dir, label+".txt")
				err := DownloadFile(op, f.URL, f.AESKey, dest)
				stop()
				requireOK("DOWNLOAD "+label, err)
				data, err := os.ReadFile(dest)
				if err != nil || strings.TrimSpace(string(data)) != "AWB20" {
					t.Fatal("sample differs", label)
				}
				seen[idx] = true
				fmt.Println("VERIFIED", label)
				if idx == 0 {
					requireOK("REPLY markdown", c.ReplyMarkdown(ctx, v, "【AWB 联调】私聊引用文件已核对。").Err)
					requireOK("REPLY file", c.ReplyFile(ctx, v, UploadedFile(mediaID)).Err)
					s, r := c.ReplyStream(ctx, v, "【AWB 联调】流 1")
					requireOK("STREAM 1", r.Err)
					requireOK("STREAM append", s.Append(ctx, " · 已刷新", false).Err)
					requireOK("STREAM finish", s.Finish(ctx).Err)
					second, r := c.ReplyStream(ctx, v, "【AWB 联调】流 2")
					requireOK("STREAM 2", r.Err)
					if s.ID() == second.ID() {
						t.Fatal("reused stream ID")
					}
					if os.Getenv("AWB_RECONNECT") == "yes" {
						reconnectLive(t, ctx, c, restored)
					}
					requireOK("STREAM 2 update", second.Update(ctx, "【AWB 联调】流 2 更新完成", true).Err)
				}
			case *TemplateCardEvent:
				if idx != 1 || task == "" || v.TaskID != task {
					continue
				}
				if v.EventKey == "menu" && !menu {
					menu = true
					fmt.Println("MENU received")
					continue
				}
				if v.EventKey != "confirm" || clicked {
					continue
				}
				clicked = true
				fmt.Println("BUTTON received")
				updated := &TextNoticeCard{MainTitle: &CardTitle{Title: "AWB 联调完成", Desc: "指定成员卡片已更新。"}, CardAction: CardAction{Type: 1, URL: "https://work.weixin.qq.com/"}}
				requireOK("CARD targeted update", c.UpdateTemplateCard(ctx, v, updated, uid).Err)
			}
			if seen[0] && seen[1] && (clicked || task == "") {
				fmt.Println("COMPLETE menu", menu)
				return
			}
		}
	}
}
