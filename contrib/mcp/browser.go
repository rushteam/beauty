package mcp

import (
	"mime"
	"net/http"
	"strings"
)

// BrowserLanding 返回中间件:用户在浏览器地址栏直接打开端点时交给 page(如安装说明页),
// 其余请求照常交给下游。套在鉴权外层时,MCP 客户端仍收到 401 和 OAuth 发现信息:
//
//	res.Mount(mux, mcp.HTTPHandler(srv), mcp.BrowserLanding(guide))
func BrowserLanding(page http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if IsBrowserNavigation(r) {
				page.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// IsBrowserNavigation 报告 r 是否是浏览器的顶层文档导航:GET、Sec-Fetch-Mode=navigate、
// Sec-Fetch-Dest=document、接受 text/html,且不带 Authorization、Mcp-Session-Id 和
// MCP-Protocol-Version 头。MCP 客户端和页面内的 fetch 都不满足这些条件。
func IsBrowserNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
		r.Header.Get("Sec-Fetch-Dest") != "document" || r.Header.Get("Authorization") != "" ||
		r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("MCP-Protocol-Version") != "" {
		return false
	}
	for _, value := range r.Header.Values("Accept") {
		for _, entry := range strings.Split(value, ",") {
			mediaType, params, err := mime.ParseMediaType(entry)
			if err == nil && mediaType == "text/html" && params["q"] != "0" {
				return true
			}
		}
	}
	return false
}
