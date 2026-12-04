package mcp

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Resource 描述一个受 OAuth 保护的 MCP 端点(RFC 9728 受保护资源),把散落的接线收成一处:
//
//	res := mcp.Resource{
//	    URL:                  "https://api.example.com/mcp",
//	    AuthorizationServers: []string{"https://auth.example.com"},
//	    Scopes:               []string{"mcp:access"},
//	    Verifier:             verify,
//	}
//	err := res.Mount(mux, mcp.HTTPHandler(srv))
//
// Mount 会把端点挂在 /mcp,元数据挂在 /.well-known/oauth-protected-resource/mcp,
// 401/403 的 WWW-Authenticate 指向元数据完整地址。
type Resource struct {
	// URL 是客户端访问的 HTTPS 地址,也是访问令牌的受众(audience)。
	URL string
	// AuthorizationServers 是签发令牌的授权服务器 issuer,写进元数据供客户端发现。
	AuthorizationServers []string
	// Scopes 是访问端点须全部具备的 scope,同时作为元数据的 scopes_supported。
	Scopes []string
	// Verifier 校验 Bearer token,如 IntrospectionVerifier 或 contrib/mcpauth.Verifier。
	Verifier TokenVerifier
}

// Validate 检查配置:URL 与授权服务器须是不带凭据、查询和片段的 HTTPS 地址,
// scope 须符合 RFC 6749 scope-token 语法,且必须提供 Verifier。
func (r Resource) Validate() error {
	if err := validateHTTPSURL("resource URL", r.URL); err != nil {
		return err
	}
	if len(r.AuthorizationServers) == 0 {
		return errors.New("mcp: resource requires at least one authorization server")
	}
	for _, issuer := range r.AuthorizationServers {
		if err := validateHTTPSURL("authorization server", issuer); err != nil {
			return err
		}
	}
	for _, scope := range r.Scopes {
		if !ValidScope(scope) {
			return fmt.Errorf("mcp: invalid OAuth scope %q", scope)
		}
	}
	if r.Verifier == nil {
		return errors.New("mcp: resource requires a token verifier")
	}
	return nil
}

// Path 返回端点在本服务内的路径,如 /mcp。
func (r Resource) Path() string {
	u, err := url.Parse(r.URL)
	if err != nil || u.EscapedPath() == "" {
		return "/"
	}
	return u.EscapedPath()
}

// MetadataPath 返回 RFC 9728 元数据路径:well-known 前缀插在主机与端点路径之间。
func (r Resource) MetadataPath() string {
	if path := r.Path(); path != "/" {
		return ProtectedResourceMetadataPath + path
	}
	return ProtectedResourceMetadataPath
}

// MetadataURL 返回元数据完整地址,写进 401/403 的 WWW-Authenticate。
func (r Resource) MetadataURL() string {
	u, err := url.Parse(r.URL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + r.MetadataPath()
}

// Protect 用 Verifier 校验 Bearer token 并要求具备全部 Scopes。
func (r Resource) Protect(h http.Handler) http.Handler {
	return RequireBearerToken(r.Verifier, &BearerTokenOptions{
		ResourceMetadataURL: r.MetadataURL(),
		Scopes:              r.Scopes,
	})(h)
}

// MetadataHandler 返回本资源的 RFC 9728 元数据端点。
func (r Resource) MetadataHandler() http.Handler {
	return ProtectedResourceMetadataHandler(&ProtectedResourceMetadata{
		Resource:               r.URL,
		AuthorizationServers:   r.AuthorizationServers,
		ScopesSupported:        r.Scopes,
		BearerMethodsSupported: []string{"header"},
	})
}

// Mount 校验配置后把受保护的 h 挂在 Path(),元数据挂在 MetadataPath()。
// outer 按从内到外的顺序套在鉴权外层,如 BrowserLanding(page)。
func (r Resource) Mount(mux *http.ServeMux, h http.Handler, outer ...func(http.Handler) http.Handler) error {
	if err := r.Validate(); err != nil {
		return err
	}
	h = r.Protect(h)
	for _, wrap := range outer {
		h = wrap(h)
	}
	mux.Handle(r.Path(), h)
	mux.Handle(r.MetadataPath(), r.MetadataHandler())
	return nil
}

// ValidScope 报告 s 是否是一个合法的 OAuth scope-token(RFC 6749 §3.3):
// 非空,只含可打印 ASCII,且不含空格、双引号和反斜杠。
func ValidScope(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r <= ' ' || r >= 0x7f || r == '"' || r == '\\'
	})
}

func validateHTTPSURL(name, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(value, "?#") {
		return fmt.Errorf("mcp: %s must be an HTTPS URL without credentials, query, or fragment", name)
	}
	return nil
}
