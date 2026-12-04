# contrib/mcpskills —— 发布 MCP Skill 目录(独立模块)

把一个目录树(通常是 `go:embed` 的 Skill 目录)发布成 MCP **Skills 扩展**(SEP-2640)的静态目录,
同时把每个文件注册为普通 MCP Resource。支持扩展的客户端用 `skills/list`、`skills/get` 发现 Skill,
再用 `resources/read` 读取文件;只支持基础 Resources 的客户端也能在资源列表里看到同样的文件。

```bash
go get github.com/rushteam/beauty/contrib/mcpskills@latest
```

## 用法

```
skills/
├── deploy/
│   ├── SKILL.md            # 以 YAML frontmatter 开头,name 须等于目录名
│   └── references/steps.md
└── review/
    └── SKILL.md
```

```go
//go:embed skills
var catalog embed.FS

srv := mcp.NewServer("svc", version, mcpskills.Enable()) // 创建时声明 Skills 扩展能力
sub, _ := fs.Sub(catalog, "skills")
if err := mcpskills.Register(srv, sub); err != nil {
    return err
}
```

- 根目录下每个子目录是一个 Skill,文件 URI 为 `skill://<目录名>/<相对路径>`。
- 清单带每个文件的 SHA-256 摘要和字节数,客户端可用 `skills.VerifyResource` 校验内容。
- `SKILL.md` 的 frontmatter 须含与目录名一致的 `name` 和非空 `description`;解析规则与 SDK
  校验一致(兼容 CRLF,时间戳保留原字符串),注册时用 `skills.VerifySkillMD` 自检。
- `.md` 以 `text/markdown` 发布,其它按扩展名推断;UTF-8 文本放 `text`,二进制放 `blob`。
- `WithFileFilter` 限制可发布的文件,遇到被拒绝的文件直接报错,避免误发布;`WithLimits` 替换
  默认的互通基线上限(`skills.BaselineLimits()`)。

资源读取经过端点已有的鉴权(如 `mcp.Resource.Mount`),不需要额外配置。

## 为什么单独成模块

Skills 扩展目前只在 go-sdk 的预发布版本中提供。单独成模块让 `contrib/mcp` 继续停留在正式版 SDK 上;
本包只依赖 go-sdk 和 yaml,不依赖 beauty 的其它模块。`Enable()` 的返回值可直接传给 `contrib/mcp.NewServer`。
