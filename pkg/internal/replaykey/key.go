// Package replaykey 为 HTTP 写入和离线回放生成相同规则的进程内缓存键。
package replaykey

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"net/http"
	"strconv"

	"github.com/rushteam/beauty/pkg/api/authz"
	"github.com/rushteam/beauty/pkg/middleware/auth"
)

type parentKey struct{}

// WithParent 让内层幂等中间件继承批量请求的隔离范围，无需透传原始凭据。
func WithParent(ctx context.Context, digest string) context.Context {
	return context.WithValue(ctx, parentKey{}, digest)
}

// Key 使用认证层提供的主体。缺少主体时按请求凭据隔离，缓存不保留原始凭据。
// scope 可补充租户等可信上下文。每个字段使用长度前缀，避免拼接歧义。
func Key(r *http.Request, method, target, id string, scope func(*http.Request) string) string {
	h := sha256.New()
	add := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	parent, _ := r.Context().Value(parentKey{}).(string)
	add(parent)
	add(r.Host)
	add(method)
	add(target)
	add(id)
	if scope != nil {
		add(scope(r))
	} else {
		add("")
	}
	if sub, ok := authz.SubjectFromContext(r.Context()); ok && sub.ID != "" {
		add("subject")
		add(sub.ID)
	} else if user, ok := auth.GetUserFromContext(r.Context()); ok && user != nil && user.ID() != "" {
		add("user")
		add(user.ID())
	} else {
		add("credentials")
		for _, key := range []string{"Authorization", "Cookie"} {
			vals := r.Header.Values(key)
			add(strconv.Itoa(len(vals)))
			for _, v := range vals {
				add(v)
			}
		}
	}
	return string(h.Sum(nil))
}
