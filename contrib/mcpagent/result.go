package mcpagent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/mcp"
)

// Option 配置桥接工具如何把 MCP 调用结果转成交给模型的文本。
// 用于 Tools / ToolFrom / NewCatalog。
type Option func(*bridge)

type bridge struct {
	content  func(ctx context.Context, tool string, c mcp.Content) (string, error)
	onResult func(ctx context.Context, tool string, res *mcp.CallToolResult)
}

func newBridge(opts []Option) *bridge {
	b := &bridge{}
	for _, o := range opts {
		o(b)
	}
	return b
}

// WithContentHandler 自定义非文本内容块(图片、音频、资源链接、内嵌资源)的转换,
// 如把图片存到对象存储后返回可引用的地址。fn 返回空串时使用默认描述;返回错误则本次调用失败。
// 默认描述形如 "[image: image/png, 2048 bytes]",让模型知道返回了什么而不是静默丢弃。
func WithContentHandler(fn func(ctx context.Context, tool string, c mcp.Content) (string, error)) Option {
	return func(b *bridge) { b.content = fn }
}

// WithOnResult 在每次调用拿到原始结果后回调(含 IsError 的结果),
// 用于把图片等原始内容直接展示给用户、记录审计。
func WithOnResult(fn func(ctx context.Context, tool string, res *mcp.CallToolResult)) Option {
	return func(b *bridge) { b.onResult = fn }
}

func (b *bridge) call(ctx context.Context, sess *mcp.ClientSession, name string, args json.RawMessage) (string, error) {
	var arguments any
	if len(args) > 0 && string(args) != "null" {
		arguments = args // json.RawMessage 原样序列化为 JSON,直接作为 MCP 入参
	}
	res, err := sess.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return "", err
	}
	if b.onResult != nil {
		b.onResult(ctx, name, res)
	}
	text, err := b.render(ctx, name, res)
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", fmt.Errorf("mcp tool %q: %s", name, text)
	}
	return text, nil
}

// render 把内容块逐个转成文本并以换行连接;没有任何文本块时用结构化结果的 JSON。
func (b *bridge) render(ctx context.Context, tool string, res *mcp.CallToolResult) (string, error) {
	var parts []string
	hasText := false
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			hasText = true
			parts = append(parts, tc.Text)
			continue
		}
		s := ""
		if b.content != nil {
			var err error
			if s, err = b.content(ctx, tool, c); err != nil {
				return "", fmt.Errorf("mcpagent: convert %q result: %w", tool, err)
			}
		}
		if s == "" {
			s = describe(c)
		}
		parts = append(parts, s)
	}
	if !hasText && res.StructuredContent != nil {
		if js, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append([]string{string(js)}, parts...)
		}
	}
	return strings.Join(parts, "\n"), nil
}

// describe 给非文本内容块生成默认描述;内嵌的文本资源直接给出内容。
func describe(c mcp.Content) string {
	switch v := c.(type) {
	case *sdk.ImageContent:
		return fmt.Sprintf("[image: %s, %d bytes]", v.MIMEType, len(v.Data))
	case *sdk.AudioContent:
		return fmt.Sprintf("[audio: %s, %d bytes]", v.MIMEType, len(v.Data))
	case *sdk.ResourceLink:
		s := fmt.Sprintf("[resource: %s <%s>]", cmp.Or(v.Title, v.Name), v.URI)
		if v.Description != "" {
			s += " " + v.Description
		}
		return s
	case *sdk.EmbeddedResource:
		r := v.Resource
		if r == nil {
			return "[resource]"
		}
		if r.Text != "" {
			return fmt.Sprintf("[resource: %s]\n%s", r.URI, r.Text)
		}
		return fmt.Sprintf("[resource: %s, %s, %d bytes]", r.URI, r.MIMEType, len(r.Blob))
	default:
		return fmt.Sprintf("[%T content]", c)
	}
}
