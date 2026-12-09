package mcpagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
	"github.com/rushteam/beauty/contrib/mcp"
)

const (
	SearchToolName   = "mcp_search"
	DescribeToolName = "mcp_describe"
	CallToolName     = "mcp_call"

	defaultSearchLimit = 10
	maxSearchLimit     = 50
	maxDescRunes       = 200
)

// Catalog 按需发现 MCP 工具:模型只看到 mcp_search / mcp_describe / mcp_call 三个固定工具,
// 先搜索、再查看入参 schema、最后调用,而不是把每个 MCP 工具都放进请求的工具列表。
//
// 适合接了多个 MCP server、工具较多的场景:请求里的工具定义不随 MCP 工具数量膨胀,
// server 增减工具也不改变发给模型的工具定义,provider 的前缀缓存保持稳定。
// 工具少时直接用 Tools 更省一轮调用。
//
// mcp_call 能调用目录里的任意工具,需要审批时设置返回工具的 Permission,
// 或用 agent.ToolPolicy 按参数(server/tool)匹配规则。
type Catalog struct {
	mu      sync.Mutex
	names   []string
	servers map[string]*mcp.ClientSession
	cache   map[string][]*mcp.Tool
	bridge  *bridge
}

// NewCatalog 创建空目录,用 Add 注册 MCP 会话;opts 决定 mcp_call 结果如何转成文本。
func NewCatalog(opts ...Option) *Catalog {
	return &Catalog{servers: map[string]*mcp.ClientSession{}, cache: map[string][]*mcp.Tool{}, bridge: newBridge(opts)}
}

// Add 以 name 注册一个 MCP 会话。同名重复注册会替换旧会话并清空其工具缓存。
func (c *Catalog) Add(name string, sess *mcp.ClientSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.servers[name]; !ok {
		c.names = append(c.names, name)
	}
	c.servers[name] = sess
	delete(c.cache, name)
}

// Invalidate 清除 server 的工具列表缓存,下次使用时重新拉取;server 为空时清除全部。
// 在收到 MCP 的 tools/list_changed 通知时调用。
func (c *Catalog) Invalidate(server string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if server == "" {
		clear(c.cache)
		return
	}
	delete(c.cache, server)
}

// Tools 返回 mcp_search、mcp_describe、mcp_call 三个元工具。
func (c *Catalog) Tools() []agent.Tool {
	return []agent.Tool{c.searchTool(), c.describeTool(), c.callTool()}
}

func (c *Catalog) session(server string) (*mcp.ClientSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sess, ok := c.servers[server]
	if !ok {
		return nil, fmt.Errorf("unknown MCP server %q (known: %s)", server, strings.Join(c.names, ", "))
	}
	return sess, nil
}

func (c *Catalog) serverNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.names)
}

// list 返回 server 的工具列表,首次使用时拉取并缓存。拉取期间不持锁,并发首次调用可能重复拉取。
func (c *Catalog) list(ctx context.Context, server string) ([]*mcp.Tool, error) {
	c.mu.Lock()
	tools, ok := c.cache[server]
	sess := c.servers[server]
	c.mu.Unlock()
	if ok {
		return tools, nil
	}
	if sess == nil {
		return nil, fmt.Errorf("unknown MCP server %q", server)
	}
	tools = []*mcp.Tool{}
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list tools of %q: %w", server, err)
		}
		tools = append(tools, t)
	}
	c.mu.Lock()
	if c.servers[server] == sess {
		c.cache[server] = tools
	}
	c.mu.Unlock()
	return tools, nil
}

func (c *Catalog) find(ctx context.Context, server, name string) (*mcp.Tool, error) {
	if _, err := c.session(server); err != nil {
		return nil, err
	}
	tools, err := c.list(ctx, server)
	if err != nil {
		return nil, err
	}
	for _, t := range tools {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, fmt.Errorf("MCP tool %q not found on server %q; use %s to find tools", name, server, SearchToolName)
}

type searchArgs struct {
	Query  string `json:"query"`
	Server string `json:"server"`
	Limit  int    `json:"limit"`
}

type searchHit struct {
	Server      string `json:"server"`
	Tool        string `json:"tool"`
	Description string `json:"description,omitempty"`
	score       int
}

type searchResult struct {
	Results []searchHit       `json:"results"`
	Total   int               `json:"total"`
	Errors  map[string]string `json:"errors,omitempty"`
}

func (c *Catalog) searchTool() agent.Tool {
	params := json.RawMessage(fmt.Sprintf(`{
	"type": "object",
	"properties": {
		"query": {"type": "string", "description": "关键词,空格分隔,匹配工具名与描述(不区分大小写);为空时列出全部"},
		"server": {"type": "string", "description": "只在该 MCP server 内搜索;为空时搜索全部"},
		"limit": {"type": "integer", "minimum": 1, "maximum": %d, "description": "最多返回条数,默认 %d"}
	},
	"additionalProperties": false
}`, maxSearchLimit, defaultSearchLimit))
	return agent.Tool{
		Def: llm.ToolDef{
			Name:        SearchToolName,
			Description: "搜索已连接 MCP server 提供的工具,返回 server、工具名和简介。调用前用 " + DescribeToolName + " 查看入参 schema。",
			Parameters:  params,
		},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in searchArgs
			if len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &in); err != nil {
					return "", fmt.Errorf("mcpagent: invalid arguments: %w", err)
				}
			}
			servers := c.serverNames()
			if in.Server != "" {
				if _, err := c.session(in.Server); err != nil {
					return "", err
				}
				servers = []string{in.Server}
			}
			terms := strings.Fields(strings.ToLower(in.Query))
			res := searchResult{Results: []searchHit{}}
			for _, s := range servers {
				tools, err := c.list(ctx, s)
				if err != nil {
					if res.Errors == nil {
						res.Errors = map[string]string{}
					}
					res.Errors[s] = err.Error()
					continue
				}
				for _, t := range tools {
					score := matchScore(terms, t)
					if len(terms) > 0 && score == 0 {
						continue
					}
					res.Results = append(res.Results, searchHit{Server: s, Tool: t.Name, Description: truncateRunes(t.Description, maxDescRunes), score: score})
				}
			}
			res.Total = len(res.Results)
			slices.SortStableFunc(res.Results, func(a, b searchHit) int { return b.score - a.score })
			limit := in.Limit
			if limit <= 0 {
				limit = defaultSearchLimit
			}
			if limit = min(limit, maxSearchLimit); len(res.Results) > limit {
				res.Results = res.Results[:limit]
			}
			b, err := json.Marshal(res)
			return string(b), err
		},
	}
}

// matchScore:每个命中工具名的词计 3 分,命中描述计 1 分。
func matchScore(terms []string, t *mcp.Tool) int {
	name := strings.ToLower(t.Name)
	desc := strings.ToLower(t.Description)
	score := 0
	for _, term := range terms {
		if strings.Contains(name, term) {
			score += 3
		} else if strings.Contains(desc, term) {
			score++
		}
	}
	return score
}

type toolRef struct {
	Server string `json:"server"`
	Tool   string `json:"tool"`
}

const toolRefProps = `"server": {"type": "string", "description": "MCP server 名(来自 ` + SearchToolName + ` 结果)"},
		"tool": {"type": "string", "description": "工具名(来自 ` + SearchToolName + ` 结果)"}`

func (c *Catalog) describeTool() agent.Tool {
	return agent.Tool{
		Def: llm.ToolDef{
			Name:        DescribeToolName,
			Description: "查看某个 MCP 工具的完整描述与入参 JSON Schema,再用 " + CallToolName + " 调用。",
			Parameters: json.RawMessage(`{
	"type": "object",
	"properties": {
		` + toolRefProps + `
	},
	"required": ["server", "tool"],
	"additionalProperties": false
}`),
		},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in toolRef
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("mcpagent: invalid arguments: %w", err)
			}
			t, err := c.find(ctx, in.Server, in.Tool)
			if err != nil {
				return "", err
			}
			b, err := json.Marshal(struct {
				Server      string `json:"server"`
				Tool        string `json:"tool"`
				Description string `json:"description,omitempty"`
				InputSchema any    `json:"input_schema,omitempty"`
			}{in.Server, t.Name, t.Description, t.InputSchema})
			return string(b), err
		},
	}
}

type callArgs struct {
	toolRef
	Arguments json.RawMessage `json:"arguments"`
}

func (c *Catalog) callTool() agent.Tool {
	return agent.Tool{
		Def: llm.ToolDef{
			Name:        CallToolName,
			Description: "调用 MCP 工具。arguments 须符合 " + DescribeToolName + " 返回的 input_schema。",
			Parameters: json.RawMessage(`{
	"type": "object",
	"properties": {
		` + toolRefProps + `,
		"arguments": {"type": "object", "description": "工具入参"}
	},
	"required": ["server", "tool"],
	"additionalProperties": false
}`),
		},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in callArgs
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("mcpagent: invalid arguments: %w", err)
			}
			if in.Tool == "" {
				return "", errors.New("mcpagent: tool is required")
			}
			sess, err := c.session(in.Server)
			if err != nil {
				return "", err
			}
			return c.bridge.call(ctx, sess, in.Tool, in.Arguments)
		},
	}
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
