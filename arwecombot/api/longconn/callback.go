package longconn

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/alcoraven/ar-go-tool/arwecombot/api/longconn/internal/reliability"
)

type handler func(*Client, Message) error
type job struct {
	msg      Message
	handlers []handler
}
type delivery struct {
	handlers      [kinds][]handler
	queue         chan job
	channel       chan Message
	callbacksDone sync.WaitGroup
}

func register[M Message](c *Client, k messageKind, fn func(*Client, M) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != ClientInitialized {
		return c.statusErrorLocked()
	}
	if fn == nil {
		return ErrInvalidArgument
	}
	c.handlers[k] = append(c.handlers[k], func(c *Client, msg Message) error { return fn(c, msg.(M)) })
	return nil
}

// OnText 注册文本处理方法。所有业务回调均无强制时限，调用方须自行处理取消和资源回收，保证方法退出。
func (c *Client) OnText(fn func(*Client, *TextMessage) error) error { return register(c, textKind, fn) }

// OnEnterChat 只通知进入会话，不自动发送欢迎语。
func (c *Client) OnEnterChat(fn func(*Client, *EnterChatEvent) error) error {
	return register(c, enterKind, fn)
}

// OnTemplateCard 注册按钮、投票、多项选择和菜单的统一事件处理方法。
func (c *Client) OnTemplateCard(fn func(*Client, *TemplateCardEvent) error) error {
	return register(c, cardKind, fn)
}

// Callbacks 首次调用需在 Dial 前。此通道与业务回调独立，两处同时处理可产生重复业务操作。
func (c *Client) Callbacks() (<-chan Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.channel == nil {
		if c.status != ClientInitialized {
			return nil, c.statusErrorLocked()
		}
		c.channel = make(chan Message, c.cfg.channelBufferSize)
	}
	return c.channel, nil
}

func (c *Client) startDeliveryLocked() {
	if c.connectedAt.IsZero() {
		for _, h := range c.handlers {
			if len(h) > 0 {
				c.queue = make(chan job, c.cfg.callbackQueueSize)
				c.callbacksDone.Add(c.cfg.callbackConcurrency)
				for i := 0; i < c.cfg.callbackConcurrency; i++ {
					go c.process()
				}
				break
			}
		}
		c.manager.Add(1)
		go c.cleanRecords()
	}
}

func (c *Client) cleanRecords() {
	defer c.manager.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopping:
			return
		case now := <-ticker.C:
			c.dedup.Clean(now)
			c.limiter.Clean(now)
		}
	}
}

// 帧头损坏时单独读取路由字段，不依赖 json.Unmarshal 出错后部分填充的结构体。
// 此路径只报告可识别的订阅类型，不能认领 ACK、触发顶替或交付业务回调。
func (c *Client) receiveMalformed(raw []byte) {
	var route struct {
		Cmd     string          `json:"cmd"`
		Headers json.RawMessage `json:"headers"`
		Body    json.RawMessage `json:"body"`
	}
	if json.Unmarshal(raw, &route) != nil || (route.Cmd != cmdMessage && route.Cmd != cmdEvent) {
		return
	}
	var b envelope
	_ = json.Unmarshal(route.Body, &b)
	if c.routes(b.kind(route.Cmd), b.BotID) != 0 {
		e := ErrorEvent{Type: ErrorParse, Err: errPayload, MsgID: b.MsgID}
		var h headers
		if json.Unmarshal(route.Headers, &h) == nil && validID(h.ReqID) {
			e.ReqID = h.ReqID
		}
		c.report(e)
	}
}

// 订阅表在上线后固定。正常帧和错误通知共用相同的身份、类型及订阅范围。
func (c *Client) routes(kind messageKind, botID string) reliability.Route {
	if kind == ignored || botID != "" && botID != c.cfg.botID {
		return 0
	}
	var routes reliability.Route
	if len(c.handlers[kind]) > 0 {
		routes |= reliability.Callback
	}
	if c.channel != nil {
		routes |= reliability.Channel
	}
	return routes
}

func (c *Client) receive(s *session, f frame, raw []byte, at time.Time) {
	var b envelope
	envelopeErr := json.Unmarshal(f.Body, &b)
	kind := b.kind(f.Cmd)
	routes := c.routes(kind, b.BotID)
	if routes == 0 {
		return
	}
	handlers := c.handlers[kind]
	if envelopeErr != nil {
		c.report(ErrorEvent{Type: ErrorParse, Err: errPayload, MsgID: b.MsgID, ReqID: f.Headers.ReqID})
		return
	}
	m, err := parseMessage(f, b, kind, raw, at)
	if err != nil {
		c.report(ErrorEvent{Type: ErrorParse, Err: err, MsgID: b.MsgID, ReqID: f.Headers.ReqID})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != ClientConnected || c.current != s || s.ctx.Err() != nil {
		return
	}
	c.dedup.Deliver(b.MsgID, at, routes, func(route reliability.Route, first time.Time) bool {
		// 只修正卡片补投的时间。不能修改已入队的对象，原始帧仍取本次推送。
		msg := m
		if card, ok := m.(*TemplateCardEvent); ok && card.ReceivedAt != first {
			v := *card
			v.ReceivedAt = first
			msg = &v
		}
		event := ErrorEvent{MsgID: b.MsgID, ReqID: f.Headers.ReqID}
		if route == reliability.Callback {
			select {
			case c.queue <- job{msg, handlers}:
				return true
			default:
				c.drops.Callback++
				event.Type = ErrorCallbackQueueFull
				event.Err = errCallbackFull
			}
		} else {
			select {
			case c.channel <- cloneMessage(msg):
				return true
			default:
				c.drops.Channel++
				event.Type = ErrorChannelFull
				event.Err = errChannelFull
			}
		}
		c.reportLocked(event)
		return false
	})
}

func (c *Client) process() {
	defer c.callbacksDone.Done()
	for j := range c.queue {
		b := j.msg.Base()
		for _, fn := range j.handlers {
			c.invoke(b.MsgID, b.ReqID, func() {
				if err := fn(c, cloneMessage(j.msg)); err != nil {
					c.report(ErrorEvent{Type: ErrorCallback, Err: err, MsgID: b.MsgID, ReqID: b.ReqID})
				}
			})
		}
	}
}

func cloneMessage(m Message) Message {
	var out Message
	switch v := m.(type) {
	case *TextMessage:
		copy := *v
		if v.Quote != nil {
			q := *v.Quote
			if q.File != nil {
				f := *q.File
				q.File = &f
			}
			copy.Quote = &q
		}
		out = &copy
	case *EnterChatEvent:
		copy := *v
		out = &copy
	case *TemplateCardEvent:
		copy := *v
		copy.SelectedItems = append([]SelectedItem(nil), v.SelectedItems...)
		for i, item := range copy.SelectedItems {
			copy.SelectedItems[i].OptionIDs = append([]string(nil), item.OptionIDs...)
		}
		out = &copy
	}
	out.Base().RawJSON = append(json.RawMessage(nil), m.Base().RawJSON...)
	return out
}
