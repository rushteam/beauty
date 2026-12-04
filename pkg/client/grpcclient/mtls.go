package grpcclient

import (
	"context"
	"fmt"
	"net"

	"github.com/rushteam/beauty/pkg/security/mtls"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// identityAttrKey 是 resolver.Address.Attributes 中存放实例声明身份（mtls.MetaIdentity）的 key。
// 必须放 Attributes 而不是 BalancerAttributes：只有前者会在握手时经
// credentials.ClientHandshakeInfo 传给传输凭证。
type identityAttrKey struct{}

// WithMTLS 以双向 TLS 连接服务端：出示 src 的证书，按 src 的信任根校验服务端证书链，
// 再交给 authz 判定服务端身份（nil 表示接受任何受信证书）。不校验主机名。
//
// 服务发现模式下，若实例在注册中心声明了 mtls.MetaIdentity（grpcserver.WithMTLS 会自动写入），
// 还会额外要求服务端证书的 SPIFFE ID 与之一致。声明只用于收紧校验：authz 始终生效，
// 注册中心无法让客户端接受 authz 之外的身份，也无法让客户端降级为明文。
//
//	src, _ := mtls.NewFileSource("tls.crt", "tls.key", "ca.crt")
//	conn, _ := grpcclient.Dial("etcd://127.0.0.1:2379/helloworld.Greeter",
//		grpcclient.WithMTLS(src, mtls.AuthorizeMemberOf("prod.example.com")))
func WithMTLS(src mtls.Source, authz mtls.Authorizer) DialOption {
	return WithGRPCDialOptions(grpc.WithTransportCredentials(NewMTLSCredentials(src, authz)))
}

// NewMTLSCredentials 返回 WithMTLS 使用的传输凭证，供直接使用 grpc.NewClient 的场景。
func NewMTLSCredentials(src mtls.Source, authz mtls.Authorizer) credentials.TransportCredentials {
	return &mtlsCredentials{TransportCredentials: credentials.NewTLS(mtls.ClientConfig(src, authz))}
}

type mtlsCredentials struct {
	credentials.TransportCredentials
}

func (c *mtlsCredentials) ClientHandshake(ctx context.Context, authority string, rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := c.TransportCredentials.ClientHandshake(ctx, authority, rawConn)
	if err != nil {
		return nil, nil, err
	}
	if err := verifyAdvertisedIdentity(ctx, info); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, info, nil
}

func (c *mtlsCredentials) Clone() credentials.TransportCredentials {
	return &mtlsCredentials{TransportCredentials: c.TransportCredentials.Clone()}
}

// verifyAdvertisedIdentity 校验服务端证书身份与该地址在注册中心声明的身份一致。
// 地址未声明身份时直接通过；声明了但无法解析时拒绝（fail-closed）。
func verifyAdvertisedIdentity(ctx context.Context, info credentials.AuthInfo) error {
	advertised, _ := credentials.ClientHandshakeInfoFromContext(ctx).Attributes.Value(identityAttrKey{}).(string)
	if advertised == "" {
		return nil
	}
	want, err := mtls.ParseID(advertised)
	if err != nil {
		return fmt.Errorf("grpcclient: invalid advertised identity: %w", err)
	}
	tlsInfo, ok := info.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return mtls.ErrNoPeerCertificate
	}
	got, err := mtls.IDFromCert(tlsInfo.State.PeerCertificates[0])
	if err != nil {
		return fmt.Errorf("grpcclient: server identity: %w", err)
	}
	if got != want {
		return fmt.Errorf("%w: server identity %q does not match advertised %q", mtls.ErrUnauthorized, got, want)
	}
	return nil
}
