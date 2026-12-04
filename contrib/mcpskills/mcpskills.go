// Package mcpskills 把一个目录树(通常是 go:embed 的 Skill 目录)发布成 MCP Skills
// 扩展(SEP-2640)的静态目录,同时把每个文件注册为普通 MCP Resource:
//
//	//go:embed skills
//	var catalog embed.FS
//
//	srv := mcp.NewServer("svc", version, mcpskills.Enable())
//	sub, _ := fs.Sub(catalog, "skills")
//	if err := mcpskills.Register(srv, sub); err != nil { ... }
//
// 支持 Skills 扩展的客户端用 skills/list、skills/get 发现,再用 resources/read 读取文件;
// 只支持基础 Resources 的客户端也能在资源列表里看到同样的文件。两种访问都经过端点已有的鉴权。
//
// 独立模块:Skills 扩展目前只在 go-sdk 的预发布版本中提供,单独成模块可让 contrib/mcp
// 继续停留在正式版 SDK 上。本包不依赖 beauty 的其它模块。
package mcpskills

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"path"
	"strings"
	"unicode/utf8"

	ext "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

// Enable 返回创建 server 时用的选项,在 capabilities 中声明 Skills 扩展。
// 返回值可直接传给 contrib/mcp.NewServer。
func Enable() func(*sdk.ServerOptions) {
	return func(o *sdk.ServerOptions) {
		if o.Capabilities == nil {
			o.Capabilities = &sdk.ServerCapabilities{}
		}
		o.Capabilities.AddExtension(ext.ExtensionID, nil)
	}
}

type options struct {
	limits ext.Limits
	filter func(name string) bool
}

// Option 配置 Register。
type Option func(*options)

// WithLimits 替换单个 Skill 的清单上限;默认使用规范的互通基线 ext.BaselineLimits()。
func WithLimits(l ext.Limits) Option { return func(o *options) { o.limits = l } }

// WithFileFilter 只发布 filter 返回 true 的文件(参数为相对 Skill 目录的路径),
// 遇到被拒绝的文件时 Register 返回错误,避免意外发布。SKILL.md 总是发布。
func WithFileFilter(filter func(name string) bool) Option {
	return func(o *options) { o.filter = filter }
}

// Register 把 fsys 根目录下的每个子目录作为一个 Skill 发布:目录名即 Skill 名,
// 须含以 YAML frontmatter 开头的 SKILL.md,frontmatter 的 name 与目录名一致且 description 非空。
// 文件 URI 为 skill://<目录名>/<相对路径>,清单带每个文件的 SHA-256 摘要和字节数。
// 须在 server 开始服务前调用,并在创建 server 时传入 Enable()。
func Register(server *sdk.Server, fsys fs.FS, opts ...Option) error {
	o := options{limits: ext.BaselineLimits()}
	for _, opt := range opts {
		opt(&o)
	}
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return fmt.Errorf("mcpskills: read catalog: %w", err)
	}
	var entries []*ext.Skill
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		entry, err := register(server, fsys, dir.Name(), o)
		if err != nil {
			return fmt.Errorf("mcpskills: skill %s: %w", dir.Name(), err)
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return fmt.Errorf("mcpskills: catalog contains no skill directories")
	}
	return ext.Add(server, entries, &ext.ServerOptions{Limits: o.limits})
}

func register(server *sdk.Server, fsys fs.FS, name string, o options) (*ext.Skill, error) {
	root := "skill://" + name + "/"
	main, err := fs.ReadFile(fsys, path.Join(name, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	meta, err := parseFrontmatter(main)
	if err != nil {
		return nil, err
	}
	if meta.Name() != name || strings.TrimSpace(meta.Description()) == "" {
		return nil, fmt.Errorf("SKILL.md frontmatter needs name %q and a non-empty description", name)
	}

	var files []*ext.Resource
	err = fs.WalkDir(fsys, name, func(filename string, file fs.DirEntry, err error) error {
		if err != nil || file.IsDir() {
			return err
		}
		relative := strings.TrimPrefix(filename, name+"/")
		if relative != "SKILL.md" && o.filter != nil && !o.filter(relative) {
			return fmt.Errorf("file %q is not allowed in the catalog", relative)
		}
		content, err := fs.ReadFile(fsys, filename)
		if err != nil {
			return err
		}
		uri := root + relative
		files = append(files, &ext.Resource{
			URI: uri, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(content)), Size: int64(len(content)),
		})
		resource := &sdk.Resource{URI: uri, Name: relative, MIMEType: mimeType(relative)}
		if relative == "SKILL.md" {
			resource.Name, resource.Description = name, meta.Description()
		}
		contents := &sdk.ResourceContents{URI: uri, MIMEType: resource.MIMEType}
		if utf8.Valid(content) {
			contents.Text = string(content)
		} else {
			contents.Blob = content
		}
		server.AddResource(resource, func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{contents}}, nil
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	entry := &ext.Skill{URI: root + "SKILL.md", Frontmatter: meta, Resources: ext.StaticResources(files...)}
	if err := ext.VerifySkillMD(entry, main); err != nil {
		return nil, err
	}
	return entry, nil
}

// parseFrontmatter 与 SDK 校验 SKILL.md 时的解析保持一致:兼容 CRLF,时间戳保留原字符串,
// 结果经 JSON 往返规范化(嵌套映射为 map[string]any,数字为 json.Number)。
func parseFrontmatter(content []byte) (ext.Frontmatter, error) {
	normalized := bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
	header, ok := bytes.CutPrefix(normalized, []byte("---\n"))
	if !ok {
		return nil, fmt.Errorf("SKILL.md must start with YAML frontmatter")
	}
	if end := bytes.Index(header, []byte("\n---\n")); end >= 0 {
		header = header[:end]
	} else if trimmed, found := bytes.CutSuffix(header, []byte("\n---")); found {
		header = trimmed
	} else {
		return nil, fmt.Errorf("SKILL.md frontmatter must end with a --- line")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(header, &doc); err != nil {
		return nil, fmt.Errorf("parse SKILL.md frontmatter: %w", err)
	}
	keepTimestampStrings(&doc)
	var fields map[string]any
	if err := doc.Decode(&fields); err != nil {
		return nil, fmt.Errorf("parse SKILL.md frontmatter: %w", err)
	}
	value, err := stringKeys(fields)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter is not JSON-compatible: %w", err)
	}
	var meta ext.Frontmatter
	if err := meta.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return meta, nil
}

func keepTimestampStrings(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!timestamp" {
		n.Tag = "!!str"
	}
	for _, child := range n.Content {
		keepTimestampStrings(child)
	}
}

func stringKeys(v any) (any, error) {
	switch v := v.(type) {
	case map[string]any:
		for key, item := range v {
			converted, err := stringKeys(item)
			if err != nil {
				return nil, err
			}
			v[key] = converted
		}
		return v, nil
	case map[any]any:
		m := make(map[string]any, len(v))
		for key, item := range v {
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("SKILL.md frontmatter key %v is not a string", key)
			}
			converted, err := stringKeys(item)
			if err != nil {
				return nil, err
			}
			m[name] = converted
		}
		return m, nil
	case []any:
		for i, item := range v {
			converted, err := stringKeys(item)
			if err != nil {
				return nil, err
			}
			v[i] = converted
		}
		return v, nil
	}
	return v, nil
}

func mimeType(name string) string {
	switch ext := path.Ext(name); ext {
	case ".md":
		return "text/markdown"
	default:
		if t, _, err := mime.ParseMediaType(mime.TypeByExtension(ext)); err == nil {
			return t
		}
		return "application/octet-stream"
	}
}
