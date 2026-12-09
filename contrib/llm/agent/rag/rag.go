// Package rag 提供检索增强:运行前按用户问题检索并以带编号的参考资料注入上下文,
// 可选再给模型一个检索工具做追问检索;同一次运行内编号连续且同一文档编号不变,
// 回答里的 [n] 可用 Cited 解析并映射回 OnRetrieve 拿到的文档。
//
// 检索源只需实现 Retriever;memory.Store(含 contrib/memoryvector 语义检索)可用 FromMemory 适配。
package rag

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/llm/agent/memory"
)

// Document 是一条检索结果。
type Document struct {
	ID      string            `json:"id,omitempty"`
	Title   string            `json:"title,omitempty"`
	Source  string            `json:"source,omitempty"` // 出处:URL、文件路径等
	Content string            `json:"content"`
	Score   float64           `json:"score,omitempty"` // 相关度,越大越相关;0 表示检索源未提供
	Meta    map[string]string `json:"meta,omitempty"`
	Ref     int               `json:"ref,omitempty"` // 本次运行中分配的引用编号,从 1 开始
}

// Retriever 按查询召回最多 topK 条文档,按相关度降序。
type Retriever interface {
	Retrieve(ctx context.Context, query string, topK int) ([]Document, error)
}

// RetrieverFunc 是 Retriever 的函数适配器。
type RetrieverFunc func(ctx context.Context, query string, topK int) ([]Document, error)

func (f RetrieverFunc) Retrieve(ctx context.Context, query string, topK int) ([]Document, error) {
	return f(ctx, query, topK)
}

// FromMemory 把 memory.Store 适配为 Retriever;userID 非空则只检索该用户的条目。
// Item.Meta 的 "title"/"source" 映射到 Document.Title/Source。
func FromMemory(store memory.Store, userID string) Retriever {
	return RetrieverFunc(func(ctx context.Context, query string, topK int) ([]Document, error) {
		items, err := store.Search(ctx, userID, query, topK)
		if err != nil {
			return nil, err
		}
		docs := make([]Document, len(items))
		for i, it := range items {
			docs[i] = Document{ID: it.ID, Title: it.Meta["title"], Source: it.Meta["source"], Content: it.Content, Score: it.Score, Meta: it.Meta}
		}
		return docs, nil
	})
}

// DefaultHeader 是注入参考资料前的说明。
const DefaultHeader = "以下是检索到的参考资料,按编号列出。回答中用到某条资料时,在对应句子后标注其编号,如 [1];资料未涵盖的内容不要编造。"

// Option 配置 Provider。
type Option func(*Provider)

// WithTopK 设置每次检索的条数(默认 4)。
func WithTopK(n int) Option {
	return func(p *Provider) {
		if n > 0 {
			p.topK = n
		}
	}
}

// WithMinScore 丢弃 Score 低于 min 的结果;Score 为 0(检索源未提供)的结果不受影响。
func WithMinScore(min float64) Option {
	return func(p *Provider) { p.minScore = min }
}

// WithMaxDocChars 截断单条文档内容到 n 个字符(默认不截断)。
func WithMaxDocChars(n int) Option {
	return func(p *Provider) { p.maxDocChars = n }
}

// WithQuery 自定义从请求提取检索词的方式(默认取最后一条用户消息),返回空串则本轮不注入。
func WithQuery(fn func(req *llm.Request) string) Option {
	return func(p *Provider) { p.query = fn }
}

// WithHeader 替换注入资料前的说明文字。
func WithHeader(h string) Option {
	return func(p *Provider) { p.header = h }
}

// WithSearchTool 额外给模型一个检索工具(name 为空用 "search_knowledge"),
// 结果与注入的资料共用编号。Runner.Continue 恢复时不会重新调用 ContextProvider,恢复后的轮次没有该工具。
func WithSearchTool(name, description string) Option {
	return func(p *Provider) {
		if name == "" {
			name = "search_knowledge"
		}
		if description == "" {
			description = "在知识库中检索资料,返回带编号的结果;回答时用 [编号] 标注引用。"
		}
		p.toolName, p.toolDesc = name, description
	}
}

// WithoutAutoInject 不在运行前自动检索注入,只提供检索工具(由模型决定何时检索)。
func WithoutAutoInject() Option {
	return func(p *Provider) { p.noInject = true }
}

// WithOnRetrieve 在每次检索(注入与工具调用)后回调本次新出现的文档(已分配 Ref),
// 用于记录引用来源、展示出处。工具可能并发调用,fn 需并发安全。
func WithOnRetrieve(fn func(ctx context.Context, query string, docs []Document)) Option {
	return func(p *Provider) { p.onRetrieve = fn }
}

// WithOnError 让运行前检索失败时不终止运行:回调 fn 后本轮不注入资料。默认检索失败即运行失败。
func WithOnError(fn func(ctx context.Context, err error)) Option {
	return func(p *Provider) { p.onError = fn }
}

// Provider 是检索增强的 agent.ContextProvider。
type Provider struct {
	r           Retriever
	topK        int
	minScore    float64
	maxDocChars int
	query       func(req *llm.Request) string
	header      string
	toolName    string
	toolDesc    string
	noInject    bool
	onRetrieve  func(ctx context.Context, query string, docs []Document)
	onError     func(ctx context.Context, err error)
}

// New 创建 Provider,挂到 Runner.ContextProvs 即可。
func New(r Retriever, opts ...Option) *Provider {
	p := &Provider{r: r, topK: 4, header: DefaultHeader, query: lastUserQuery}
	for _, o := range opts {
		o(p)
	}
	if p.noInject && p.toolName == "" {
		WithSearchTool("", "")(p)
	}
	return p
}

// Invoking 实现 agent.ContextProvider。
func (p *Provider) Invoking(ctx context.Context, req *llm.Request) ([]llm.Message, []agent.Tool, error) {
	run := &refs{byKey: map[string]int{}}
	var msgs []llm.Message
	if !p.noInject {
		if q := p.query(req); q != "" {
			docs, err := p.search(ctx, run, q, p.topK)
			switch {
			case err != nil && p.onError != nil:
				p.onError(ctx, err)
			case err != nil:
				return nil, nil, fmt.Errorf("rag: retrieve: %w", err)
			case len(docs) > 0:
				msgs = []llm.Message{{Role: llm.User, Content: p.header + "\n\n" + p.render(docs), Source: llm.SourceContext}}
			}
		}
	}
	var tools []agent.Tool
	if p.toolName != "" {
		tools = []agent.Tool{p.searchTool(run)}
	}
	return msgs, tools, nil
}

// Invoked 实现 agent.ContextProvider。
func (p *Provider) Invoked(context.Context, *agent.RunOutcome) error { return nil }

var _ agent.ContextProvider = (*Provider)(nil)

// search 检索、过滤并在 run 内编号;返回值含之前已出现过的文档(沿用原编号)。
func (p *Provider) search(ctx context.Context, run *refs, query string, topK int) ([]Document, error) {
	docs, err := p.r.Retrieve(ctx, query, topK)
	if err != nil {
		return nil, err
	}
	docs = slices.DeleteFunc(docs, func(d Document) bool {
		return strings.TrimSpace(d.Content) == "" || (p.minScore > 0 && d.Score != 0 && d.Score < p.minScore)
	})
	if len(docs) > topK {
		docs = docs[:topK]
	}
	fresh := run.assign(docs)
	if p.onRetrieve != nil && len(fresh) > 0 {
		p.onRetrieve(ctx, query, fresh)
	}
	return docs, nil
}

func (p *Provider) searchTool(run *refs) agent.Tool {
	return agent.Func(p.toolName, p.toolDesc, json.RawMessage(`{
		"type":"object",
		"properties":{
			"query":{"type":"string","description":"检索词"},
			"top_k":{"type":"integer","description":"返回条数,可选"}
		},
		"required":["query"]
	}`), func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Query string `json:"query"`
			TopK  int    `json:"top_k"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", err
		}
		if strings.TrimSpace(in.Query) == "" {
			return "", fmt.Errorf("query is required")
		}
		topK := p.topK
		if in.TopK > 0 {
			topK = min(in.TopK, p.topK*3) // 防止模型一次要过多结果撑爆上下文
		}
		docs, err := p.search(ctx, run, in.Query, topK)
		if err != nil {
			return "", err
		}
		if len(docs) == 0 {
			return "未找到相关资料", nil
		}
		return p.render(docs), nil
	})
}

func (p *Provider) render(docs []Document) string {
	var b strings.Builder
	for i, d := range docs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[%d]", d.Ref)
		switch {
		case d.Title != "" && d.Source != "":
			fmt.Fprintf(&b, " %s (%s)", d.Title, d.Source)
		case d.Title != "":
			b.WriteString(" " + d.Title)
		case d.Source != "":
			b.WriteString(" " + d.Source)
		}
		b.WriteString("\n")
		b.WriteString(truncate(d.Content, p.maxDocChars))
	}
	return b.String()
}

// refs 为一次运行分配引用编号;工具可能并发调用。
type refs struct {
	mu    sync.Mutex
	next  int
	byKey map[string]int
}

// assign 就地给 docs 填 Ref,返回首次出现的文档。
func (r *refs) assign(docs []Document) []Document {
	r.mu.Lock()
	defer r.mu.Unlock()
	var fresh []Document
	for i := range docs {
		key := docs[i].ID
		if key == "" {
			key = docs[i].Source + "\x00" + docs[i].Content
		}
		if ref, ok := r.byKey[key]; ok {
			docs[i].Ref = ref
			continue
		}
		r.next++
		r.byKey[key] = r.next
		docs[i].Ref = r.next
		fresh = append(fresh, docs[i])
	}
	return fresh
}

var citeRe = regexp.MustCompile(`\[(\d+(?:\s*[,\x{FF0C}]\s*\d+)*)\]`)

// Cited 按首次出现顺序返回回答中引用的编号(支持 [1]、[1][2]、[1, 2] 与全角逗号)。
func Cited(text string) []int {
	var out []int
	for _, m := range citeRe.FindAllStringSubmatch(text, -1) {
		for f := range strings.FieldsFuncSeq(m[1], func(r rune) bool { return r == ',' || r == '\uFF0C' || r == ' ' }) {
			if n, err := strconv.Atoi(f); err == nil && n > 0 && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

func lastUserQuery(req *llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role == llm.User && m.Source != llm.SourceContext && strings.TrimSpace(m.Content) != "" {
			return m.Content
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
