// Package grpcsign 为 gRPC 一元调用提供 HMAC-SHA256 请求签名:客户端拦截器签名,
// 服务端拦截器验签并借助 kvstore 拒绝重放。适用于内网服务间调用需要确认调用方
// 且防止请求被篡改的场景(静态 Bearer 见 pkg/middleware/grpcauth,HTTP 签名见 signverify)。
//
// 签名覆盖方法名、时间戳、随机 nonce 和请求消息的确定性 protobuf 编码:
//
//	签名头:   <unix 秒>.<32 位十六进制 nonce>.<64 位十六进制 HMAC>
//	HMAC 输入: <domain>\n<完整方法名>\n<unix 秒>.<nonce>\n<确定性 protobuf 编码>
//
// domain 区分不同服务的签名,防止同一密钥下的签名被挪用到别的服务;两端须一致。
//
//	signer, err := grpcsign.New(key, grpcsign.WithDomain("projectinfo.ProjectInfo"))
//	conn, err := grpcclient.DialContext(ctx, target,
//	    grpcclient.WithGRPCDialOptions(grpc.WithChainUnaryInterceptor(signer.UnaryClientInterceptor())))
//	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(signer.UnaryServerInterceptor(store)))
package grpcsign

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rushteam/beauty/pkg/store/kvstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// MinKeyLen 是密钥的最小字节数。
const MinKeyLen = 32

// Signer 签名和校验 gRPC 请求,可安全地并发使用。
type Signer struct {
	key       []byte
	header    string
	domain    string
	window    time.Duration
	keyPrefix string
	now       func() time.Time
}

// Option 配置 Signer。
type Option func(*Signer)

// WithHeader 指定承载签名的 metadata 键,默认 "x-request-signature"。gRPC metadata 键须为小写。
func WithHeader(name string) Option { return func(s *Signer) { s.header = strings.ToLower(name) } }

// WithDomain 指定签名域,通常为 gRPC 服务全名;默认 "grpcsign"。
func WithDomain(domain string) Option { return func(s *Signer) { s.domain = domain } }

// WithWindow 指定时间戳允许的偏差,默认 30s。服务端记录 nonce 的有效期为 2*window+1s。
func WithWindow(d time.Duration) Option { return func(s *Signer) { s.window = d } }

// WithNonceKeyPrefix 指定服务端在 kvstore 中记录 nonce 的键前缀,默认 "grpcsign:"。
func WithNonceKeyPrefix(prefix string) Option { return func(s *Signer) { s.keyPrefix = prefix } }

// WithClock 替换时钟,用于测试。
func WithClock(now func() time.Time) Option { return func(s *Signer) { s.now = now } }

// New 创建 Signer。key 至少 MinKeyLen 字节。
func New(key []byte, opts ...Option) (*Signer, error) {
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("grpcsign: key must contain at least %d bytes", MinKeyLen)
	}
	s := &Signer{
		key:       append([]byte(nil), key...),
		header:    "x-request-signature",
		domain:    "grpcsign",
		window:    30 * time.Second,
		keyPrefix: "grpcsign:",
		now:       time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.header == "" || s.domain == "" || s.window <= 0 {
		return nil, errors.New("grpcsign: header, domain and window must be set")
	}
	return s, nil
}

// Header 返回承载签名的 metadata 键。
func (s *Signer) Header() string { return s.header }

// Sign 为一次调用生成签名头的值。
func (s *Signer) Sign(method string, req proto.Message) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	prefix := strconv.FormatInt(s.now().Unix(), 10) + "." + hex.EncodeToString(nonce[:])
	sum, err := s.mac(method, req, prefix)
	if err != nil {
		return "", err
	}
	return prefix + "." + hex.EncodeToString(sum), nil
}

// Verify 校验签名头,通过时返回其中的 nonce 供调用方防重放。
func (s *Signer) Verify(method string, req proto.Message, header string) (nonce string, ok bool) {
	timestamp, tail, ok := strings.Cut(header, ".")
	nonce, hash, found := strings.Cut(tail, ".")
	if !ok || !found || len(nonce) != 32 || len(hash) != 64 {
		return "", false
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return "", false
	}
	now, signedAt := s.now(), time.Unix(seconds, 0)
	if now.Before(signedAt.Add(-s.window)) || now.After(signedAt.Add(s.window)) {
		return "", false
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return "", false
	}
	received, err := hex.DecodeString(hash)
	if err != nil {
		return "", false
	}
	expected, err := s.mac(method, req, timestamp+"."+nonce)
	if err != nil || !hmac.Equal(expected, received) {
		return "", false
	}
	return nonce, true
}

func (s *Signer) mac(method string, req proto.Message, prefix string) ([]byte, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "%s\n%s\n%s\n", s.domain, method, prefix)
	mac.Write(data)
	return mac.Sum(nil), nil
}

// UnaryClientInterceptor 为每次一元调用签名,写入 Header() 指定的 metadata。
func (s *Signer) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		message, ok := req.(proto.Message)
		if !ok {
			return status.Errorf(codes.Internal, "grpcsign: %s request is not a protobuf message", method)
		}
		signature, err := s.Sign(method, message)
		if err != nil {
			return status.Errorf(codes.Internal, "grpcsign: sign %s: %v", method, err)
		}
		return invoker(metadata.AppendToOutgoingContext(ctx, s.header, signature), method, req, reply, cc, opts...)
	}
}

// UnaryServerInterceptor 校验签名,并用 nonces.SetNX 记录 nonce 拒绝重放。
// 签名缺失、无效或重放返回 Unauthenticated;kvstore 故障返回 Unavailable。
func (s *Signer) UnaryServerInterceptor(nonces kvstore.Store) grpc.UnaryServerInterceptor {
	ttl := 2*s.window + time.Second
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		values := metadata.ValueFromIncomingContext(ctx, s.header)
		message, ok := req.(proto.Message)
		if len(values) != 1 || !ok {
			return nil, status.Error(codes.Unauthenticated, "missing request signature")
		}
		nonce, valid := s.Verify(info.FullMethod, message, values[0])
		if !valid {
			return nil, status.Error(codes.Unauthenticated, "invalid request signature")
		}
		fresh, err := nonces.SetNX(ctx, s.keyPrefix+nonce, []byte{1}, ttl)
		if err != nil {
			return nil, status.Error(codes.Unavailable, "request signature store unavailable")
		}
		if !fresh {
			return nil, status.Error(codes.Unauthenticated, "replayed request signature")
		}
		return handler(ctx, req)
	}
}
