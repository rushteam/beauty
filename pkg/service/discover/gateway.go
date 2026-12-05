package discover

import "github.com/rushteam/beauty/pkg/security/mtls"

// MetaProtocol 是写给云原生网关(Higress 等)的后端协议 metadata key,
// 取值为 GatewayProtocol 的返回值;实例 metadata 中已有时注册中心不覆盖。
const MetaProtocol = "protocol"

// GatewayProtocol 推断网关识别的后端协议:HTTP / HTTPS / GRPC / GRPCS。
// 实例声明了 TLS(metadata tls_mode 为 tls / mtls,或 scheme=https)时返回加密协议。
func GatewayProtocol(kind string, meta map[string]string) string {
	secure := kind == "grpcs" || kind == "https" || meta["scheme"] == "https"
	switch meta[mtls.MetaMode] {
	case mtls.ModeTLS, mtls.ModeMTLS:
		secure = true
	}
	grpc := kind == "grpc" || kind == "grpcs"
	switch {
	case grpc && secure:
		return "GRPCS"
	case grpc:
		return "GRPC"
	case secure:
		return "HTTPS"
	default:
		return "HTTP"
	}
}
