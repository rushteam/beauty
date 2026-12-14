# BotGuard 网关指纹示例

从仓库根目录运行 `go run ./examples/botguard`，打开 <http://127.0.0.1:8291>。页面用浏览器 SDK 获取令牌并调用受保护接口。多实例部署使用共享的 `kvstore.Store` 和同一主密钥。

## 通过入口采集 JA4 和 HTTP/2 指纹

使用 [Huginn Proxy](https://github.com/biandratti/huginn-proxy#fingerprinting) 终止客户端 TLS。以下流程已用 Huginn 0.2.0 验证。它会替换客户端提供的同名头，并注入 `X-TLS-JA4` 和 `X-HTTP2-Akamai`。以下配置用于本机联调，先将证书路径替换成浏览器信任的本地 PEM 证书和私钥。

```toml
[listen]
address_v4 = ["127.0.0.1"]
port_tls = 8443

[fingerprint]
tls_enabled = true
http_enabled = true

[[backends]]
address = "127.0.0.1:8291"
http_version = "http11"

[[domains]]
cert_path = "/path/to/localhost.crt"
key_path = "/path/to/localhost.key"

[[domains.routes]]
prefix = "/"
backend = "127.0.0.1:8291"
```

在两个终端分别启动 Beauty 和网关，然后打开 <https://127.0.0.1:8443>。证书的 SAN 需要包含该 IP。Huginn 的配置字段见 [上游配置参考](https://github.com/biandratti/huginn-proxy/blob/master/SETTINGS.md)。

```sh
BOTGUARD_TRUSTED_PROXIES=127.0.0.1 go run ./examples/botguard
huginn-proxy gateway.toml
```

页面成功调用 API 后，Beauty 日志中的 `has_ja4` 和 `has_http2` 显示信号是否到达。使用 HTTP/1.1 的客户端不会有 HTTP/2 指纹。代理应保留客户端签名所覆盖的 method、path、query 和 body。配置代理时，示例关闭可切换风控模式的本地演示路由。

## 在业务规则中使用指纹

将 `botguard.WithTrustedGatewayFingerprints("代理 IP 或 CIDR")` 返回的选项传入 `botguard.New`。指纹可从 `Signals.Gateway` 读取，并用于 `WithIssueGate`、`WithRules` 或 `WithOnVerdict`。例如用已观测的指纹名单生成一条挑战规则：

```go
rule := botguard.Rule{
    Name:  "observed_automation",
    Score: 30,
    Match: func(s *botguard.Signals) bool {
        _, matched := challengedHTTP2[s.Gateway.HTTP2]
        return matched && s.Gateway.HTTP2 != ""
    },
}
opts := []botguard.Option{gatewayOption, botguard.WithRules(append(botguard.DefaultRules(), rule)...)}
```

`challengedHTTP2` 的键是网关原始 HTTP/2 指纹的 SHA-256 小写十六进制摘要。默认规则会继续评分，新增的指纹信号由业务规则决定如何使用。HTTP/2 与 JA4 缺失时均以空字符串表示，可先用 `ModeMonitor` 观察命中再启用处置。

部署时仅信任直连代理的实际 IP 或专用网段，并限制谁可以直连 Beauty。公网入口必须覆盖或删除客户端提供的同名头。若指纹经过多跳转发，最后一跳也必须保证只有经授权的采集入口能传入这些头。
