package grpcserver

import (
	"context"
	"crypto/x509"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"github.com/rushteam/beauty/pkg/service/logger"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// WithMTLS 启用双向 TLS：要求客户端出示由 src 信任根签发的证书，并交给 authz 判定身份
// （nil 表示接受任何受信证书）。证书每次握手从 src 取，配合 mtls.FileSource 可热轮换。
//
// 同时把 mtls.MetaMode 写入注册 metadata；若证书带 SPIFFE ID，再写入 mtls.MetaIdentity，
// 客户端（grpcclient.WithMTLS）据此校验连到的实例确实是它在注册中心声明的身份。
//
//	src, _ := mtls.NewFileSource("tls.crt", "tls.key", "ca.crt")
//	grpcserver.New(":9000", handler, grpcserver.WithMTLS(src, mtls.AuthorizeMemberOf("prod.example.com")))
func WithMTLS(src mtls.Source, authz mtls.Authorizer) Option {
	return func(s *Server) {
		s.grpcOpts = append(s.grpcOpts, grpc.Creds(credentials.NewTLS(mtls.ServerConfig(src, authz))))
		s.metadata[mtls.MetaMode] = mtls.ModeMTLS
		id, err := mtls.SourceID(src)
		if err != nil {
			logger.Warn("grpcserver: mTLS certificate has no usable SPIFFE ID, identity not advertised", "error", err)
			return
		}
		s.metadata[mtls.MetaIdentity] = id.String()
	}
}

// markTLS 在注册 metadata 中声明单向 TLS，注册中心据此向网关登记 GRPCS；
// 不降级 WithMTLS 已写入的 mtls。直接用 WithGrpcServerOptions(grpc.Creds(...)) 时无法感知，
// 需自行通过 WithMetadata 设置 mtls.MetaMode 或 "protocol"。
func (s *Server) markTLS() {
	if s.metadata[mtls.MetaMode] != mtls.ModeMTLS {
		s.metadata[mtls.MetaMode] = mtls.ModeTLS
	}
}

// PeerCertificate 返回当前请求对端（客户端）的叶子证书；非 TLS 连接或对端未出示证书时返回 false。
func PeerCertificate(ctx context.Context) (*x509.Certificate, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, false
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return nil, false
	}
	return info.State.PeerCertificates[0], true
}

// PeerID 返回当前请求对端证书中的 SPIFFE ID。
func PeerID(ctx context.Context) (mtls.ID, bool) {
	cert, ok := PeerCertificate(ctx)
	if !ok {
		return mtls.ID{}, false
	}
	id, err := mtls.IDFromCert(cert)
	if err != nil {
		return mtls.ID{}, false
	}
	return id, true
}

// PeerAuthorizer 按方法判定对端证书是否有权调用；返回非 nil 即拒绝。
// 返回 gRPC status 错误时原样透传，其他错误统一转为不含细节的 PermissionDenied。
// fullMethod 形如 "/pkg.Service/Method"。
type PeerAuthorizer func(ctx context.Context, fullMethod string, peer *x509.Certificate) error

// WithPeerAuthorizer 在握手级身份校验之上增加方法级鉴权。对端无证书时返回 Unauthenticated。
// 注意 fn 也会收到 "/grpc.health.v1.Health/Check" 等内部方法，拒绝它们会让健康检查失败。
func WithPeerAuthorizer(fn PeerAuthorizer) Option {
	return func(s *Server) {
		s.unaryInterceptors = append(s.unaryInterceptors,
			func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if err := authorizePeer(ctx, info.FullMethod, fn); err != nil {
					return nil, err
				}
				return handler(ctx, req)
			})
		s.streamInterceptors = append(s.streamInterceptors,
			func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				if err := authorizePeer(ss.Context(), info.FullMethod, fn); err != nil {
					return err
				}
				return handler(srv, ss)
			})
	}
}

func authorizePeer(ctx context.Context, fullMethod string, fn PeerAuthorizer) error {
	cert, ok := PeerCertificate(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "client certificate required")
	}
	if err := fn(ctx, fullMethod, cert); err != nil {
		if _, ok := status.FromError(err); ok {
			return err
		}
		logger.Debug("grpc peer authorization denied", "method", fullMethod, "error", err)
		return status.Error(codes.PermissionDenied, "permission denied")
	}
	return nil
}
