package wecombot

import (
	"context"
	"errors"
 "strings"
	"unicode/utf8"
)

const MaxMarkdownBytes = 20480

func ValidMarkdown(content string) bool {
	return content != "" && len(content) <= MaxMarkdownBytes && utf8.ValidString(content)
}

func markdownBody(content string) map[string]any {
	return map[string]any{
		"msgtype": "markdown", "markdown": map[string]string{"content": content},
	}
}

// SendMarkdown sends to one chat with a fresh req_id. A nil error or APIError
// is a definitive ACK. ErrUnconfirmed marks all failures after starting a write.
func (c *Client) SendMarkdown(ctx context.Context, kind ChatType, id, content string) error {
	if (kind != SingleChat && kind != GroupChat) || !ValidChatID(id) || !ValidMarkdown(content) {
		return errors.New("wecombot: invalid markdown push")
	}
	body := markdownBody(content)
	body["chat_type"] = kind
	body["chatid"] = id
	return c.request(ctx, "aibot_send_msg", newID(), body)
}

// Reply sends one complete Markdown response using the inbound req_id.
// Never retry automatically after a timeout: the server may have accepted the reply.
func (c *Client) Reply(ctx context.Context, reqID, markdown string) error {
	if reqID == "" || !ValidMarkdown(markdown) {
		return errors.New("wecombot: invalid reply")
	}
	return c.request(ctx, "aibot_respond_msg", reqID, markdownBody(markdown))
}

// Escape inline Markdown, block markers, table separators and WeCom tags.
// Preserve literal template markup, including formatting around a placeholder.
var plainText = strings.NewReplacer(
	"\\", "\\\\", "&", "&amp;", "<", "&lt;", ">", "&gt;",
	"*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~", "|", "\\|",
	"[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)", "!", "\\!",
	"#", "\\#", "+", "\\+", "-", "\\-", ".", "\\.", "=", "\\=",
)

// EscapeMarkdown quotes a literal text value while preserving line breaks.
func EscapeMarkdown(text string) string{return plainText.Replace(text)}
