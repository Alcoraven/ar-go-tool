package longconn

import (
	"context"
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

// Escape inline Markdown, block markers, table separators and WeCom tags.
// Preserve literal template markup, including formatting around a placeholder.
var plainText = strings.NewReplacer(
	"\\", "\\\\", "&", "&amp;", "<", "&lt;", ">", "&gt;",
	"*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~", "|", "\\|",
	"[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)", "!", "\\!",
	"#", "\\#", "+", "\\+", "-", "\\-", ".", "\\.", "=", "\\=",
)

// EscapeMarkdown quotes a literal text value while preserving line breaks.
func EscapeMarkdown(text string) string { return plainText.Replace(text) }

// SendMarkdown 按输入顺序返回结果，不自动拆分或转义。
func (c *Client) SendMarkdown(ctx context.Context, targets []ChatTarget, content string) ([]SendResult, error) {
	if !ValidMarkdown(content) {
		return nil, ErrInvalidArgument
	}
	return c.batch(ctx, targets, func() (map[string]any, string) { return markdownBody(content), "" })
}

// ReplyMarkdown 沿用原回调 ReqID，已确认后可以再次回复。
func (c *Client) ReplyMarkdown(ctx context.Context, msg Message, content string) SendResult {
	result, until := c.prepareReply(ctx, msg)
	if result.Err != nil {
		return result
	}
	if !ValidMarkdown(content) {
		result.Err = ErrInvalidArgument
		return result
	}
	return c.reply(ctx, result, until, markdownBody(content))
}
