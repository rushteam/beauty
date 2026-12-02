// Package artifact 把超大的工具输出转存起来,只给模型头尾预览和一个引用 ID;
// 模型需要细节时再用 read_artifact 分段读取、search_artifact 检索原文。
//
// 与 compaction.ToolResults 的截断不同,原文不会丢:上下文里只放预览,完整内容随时可取。
//
//	off := &artifact.Offloader{}                    // 默认进程内 MemoryStore
//	r := &agent.Runner{
//	    Tools: append(off.Wrap(myTools...), off.Tools()...),
//	}
package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/rushteam/beauty/contrib/llm"
	"github.com/rushteam/beauty/contrib/llm/agent"
)

const (
	DefaultThreshold    = 16 << 10
	DefaultPreviewBytes = 2 << 10
	DefaultMaxReadBytes = 8 << 10

	defaultMaxMatches = 20
	maxMatchesCap     = 50
	defaultContext    = 80
	maxContext        = 512

	ReadToolName   = "read_artifact"
	SearchToolName = "search_artifact"
)

// Offloader 把超过 Threshold 的工具输出转存到 Store。零值可用。
// 同一个 Offloader 的所有 artifact 共享一个 Store;需要按租户隔离时每个租户用独立实例。
type Offloader struct {
	Store        Store // nil 时用 NewMemoryStore(0)
	Threshold    int   // 输出超过该字节数才转存,<=0 用 DefaultThreshold
	PreviewBytes int   // 预览字节数(头尾各一半),<=0 用 DefaultPreviewBytes
	MaxReadBytes int   // read_artifact 单次最多返回字节数,<=0 用 DefaultMaxReadBytes

	once sync.Once
}

func (o *Offloader) store() Store {
	o.once.Do(func() {
		if o.Store == nil {
			o.Store = NewMemoryStore(0)
		}
	})
	return o.Store
}

func orDefault(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Wrap 返回包装后的工具:成功输出超过阈值时转存并替换为预览。错误输出不处理。
func (o *Offloader) Wrap(tools ...agent.Tool) []agent.Tool {
	out := make([]agent.Tool, len(tools))
	for i, t := range tools {
		call := t.Call
		name := t.Def.Name
		t.Call = func(ctx context.Context, args json.RawMessage) (string, error) {
			res, err := call(ctx, args)
			if err != nil {
				return res, err
			}
			return o.Offload(ctx, name, res)
		}
		out[i] = t
	}
	return out
}

// Offload 在 result 超过阈值时转存并返回预览文本,否则原样返回。
// 也可在 Runner.Hooks.AfterTool 里调用,覆盖 Wrap 包不到的工具(如 ContextProvider 注入的)。
func (o *Offloader) Offload(ctx context.Context, toolName, result string) (string, error) {
	if len(result) <= orDefault(o.Threshold, DefaultThreshold) {
		return result, nil
	}
	sum := sha256.Sum256([]byte(result))
	id := "art_" + hex.EncodeToString(sum[:12])
	if err := o.store().Put(ctx, id, []byte(result)); err != nil {
		return "", fmt.Errorf("artifact: store output of %q: %w", toolName, err)
	}
	half := min(orDefault(o.PreviewBytes, DefaultPreviewBytes)/2, len(result)/4)
	head := result[:runeFloor(result, half)]
	tail := result[runeFloor(result, len(result)-half):]
	omitted := len(result) - len(head) - len(tail)
	return fmt.Sprintf("[工具 %s 输出过大(%d 字节),原文已存为 artifact %s。以下仅为头尾预览;需要细节时用 %s 分段读取或 %s 检索。]\n%s\n[... 省略 %d 字节 ...]\n%s",
		toolName, len(result), id, ReadToolName, SearchToolName, head, omitted, tail), nil
}

// Tools 返回 read_artifact 与 search_artifact 两个工具,与 Wrap 后的工具一起交给 Runner。
func (o *Offloader) Tools() []agent.Tool {
	return []agent.Tool{o.readTool(), o.searchTool()}
}

type readArgs struct {
	ID     string `json:"id"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

type readResult struct {
	ID         string `json:"id"`
	Offset     int    `json:"offset"`
	Length     int    `json:"length"`
	Total      int    `json:"total"`
	Content    string `json:"content"`
	NextOffset *int   `json:"next_offset,omitempty"`
}

func (o *Offloader) readTool() agent.Tool {
	maxRead := orDefault(o.MaxReadBytes, DefaultMaxReadBytes)
	params := json.RawMessage(fmt.Sprintf(`{
	"type": "object",
	"properties": {
		"id": {"type": "string", "description": "artifact ID,如 art_xxx"},
		"offset": {"type": "integer", "minimum": 0, "description": "起始字节偏移,默认 0;续读时传上次返回的 next_offset"},
		"length": {"type": "integer", "minimum": 1, "maximum": %d, "description": "读取字节数,默认且最多 %d"}
	},
	"required": ["id"],
	"additionalProperties": false
}`, maxRead, maxRead))
	return agent.Tool{
		Def: llm.ToolDef{
			Name:        ReadToolName,
			Description: "按字节区间读取 artifact 原文(工具输出过大时被转存的完整内容)。返回 content 与 next_offset,未读完时用 next_offset 续读。",
			Parameters:  params,
		},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in readArgs
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("artifact: invalid arguments: %w", err)
			}
			data, err := o.get(ctx, in.ID)
			if err != nil {
				return "", err
			}
			if in.Offset < 0 || in.Offset > len(data) {
				return "", fmt.Errorf("artifact: offset %d out of range [0, %d]", in.Offset, len(data))
			}
			length := in.Length
			if length <= 0 || length > maxRead {
				length = maxRead
			}
			start := runeCeil(data, in.Offset)
			end := min(start+length, len(data))
			end = runeFloorBytes(data, end)
			if end <= start && start < len(data) { // 区间小于一个字符时至少返回一个完整字符
				_, size := utf8.DecodeRune(data[start:])
				end = start + size
			}
			res := readResult{ID: in.ID, Offset: start, Length: end - start, Total: len(data), Content: string(data[start:end])}
			if end < len(data) {
				res.NextOffset = &end
			}
			b, err := json.Marshal(res)
			return string(b), err
		},
	}
}

type searchArgs struct {
	ID         string `json:"id"`
	Query      string `json:"query"`
	MaxMatches int    `json:"max_matches"`
	Context    int    `json:"context"`
}

type match struct {
	Offset  int    `json:"offset"`
	Line    int    `json:"line"`
	Excerpt string `json:"excerpt"`
}

type searchResult struct {
	ID        string  `json:"id"`
	Total     int     `json:"total"`
	Matches   []match `json:"matches"`
	Truncated bool    `json:"truncated,omitempty"`
}

func (o *Offloader) searchTool() agent.Tool {
	params := json.RawMessage(fmt.Sprintf(`{
	"type": "object",
	"properties": {
		"id": {"type": "string", "description": "artifact ID,如 art_xxx"},
		"query": {"type": "string", "minLength": 1, "description": "要查找的字面文本(区分大小写,非正则)"},
		"max_matches": {"type": "integer", "minimum": 1, "maximum": %d, "description": "最多返回的匹配数,默认 %d"},
		"context": {"type": "integer", "minimum": 0, "maximum": %d, "description": "每个匹配前后附带的字节数,默认 %d"}
	},
	"required": ["id", "query"],
	"additionalProperties": false
}`, maxMatchesCap, defaultMaxMatches, maxContext, defaultContext))
	return agent.Tool{
		Def: llm.ToolDef{
			Name:        SearchToolName,
			Description: "在 artifact 原文中查找字面文本,返回每处匹配的字节偏移、行号和上下文片段;配合 read_artifact 读取匹配附近的完整内容。",
			Parameters:  params,
		},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			in := searchArgs{Context: -1}
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("artifact: invalid arguments: %w", err)
			}
			if in.Query == "" {
				return "", errors.New("artifact: query must not be empty")
			}
			data, err := o.get(ctx, in.ID)
			if err != nil {
				return "", err
			}
			limit := in.MaxMatches
			if limit <= 0 {
				limit = defaultMaxMatches
			}
			limit = min(limit, maxMatchesCap)
			span := in.Context
			if span < 0 {
				span = defaultContext
			}
			span = min(span, maxContext)

			q := []byte(in.Query)
			res := searchResult{ID: in.ID, Total: len(data), Matches: []match{}}
			line, lineAt := 1, 0
			for pos := 0; pos <= len(data)-len(q); {
				i := bytes.Index(data[pos:], q)
				if i < 0 {
					break
				}
				at := pos + i
				if len(res.Matches) == limit {
					res.Truncated = true
					break
				}
				line += bytes.Count(data[lineAt:at], []byte{'\n'})
				lineAt = at
				lo := runeCeil(data, max(at-span, 0))
				hi := runeFloorBytes(data, min(at+len(q)+span, len(data)))
				res.Matches = append(res.Matches, match{Offset: at, Line: line, Excerpt: string(data[lo:hi])})
				pos = at + len(q)
			}
			b, err := json.Marshal(res)
			return string(b), err
		},
	}
}

func (o *Offloader) get(ctx context.Context, id string) ([]byte, error) {
	if id == "" {
		return nil, errors.New("artifact: id is required")
	}
	data, err := o.store().Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("artifact %q not found (never stored or evicted)", id)
	}
	return data, err
}

// runeFloor 返回不超过 i 的最近一个字符起点。
func runeFloor(s string, i int) int {
	i = max(0, min(i, len(s)))
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func runeFloorBytes(b []byte, i int) int {
	for i > 0 && i < len(b) && !utf8.RuneStart(b[i]) {
		i--
	}
	return i
}

// runeCeil 返回不小于 i 的最近一个字符起点。
func runeCeil(b []byte, i int) int {
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return i
}
