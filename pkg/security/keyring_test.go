package security_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/rushteam/beauty/pkg/security"
)

func secret(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestKeyringSealOpen(t *testing.T) {
	k, err := security.NewKeyring(security.Key{ID: "k1", Secret: secret(1)})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := k.Seal([]byte("ghp_token"), "user:42:github")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "kr1:k1:") || !security.IsSealed(sealed) {
		t.Fatalf("sealed = %q", sealed)
	}
	if id, ok := security.SealedKeyID(sealed); !ok || id != "k1" {
		t.Fatalf("SealedKeyID = %q %v", id, ok)
	}
	plain, err := k.Open(sealed, "user:42:github")
	if err != nil || string(plain) != "ghp_token" {
		t.Fatalf("Open = %q %v", plain, err)
	}
	if again, _ := k.Seal([]byte("ghp_token"), "user:42:github"); again == sealed {
		t.Fatal("同一明文两次加密结果应不同")
	}
}

func TestKeyringAADBindsOwner(t *testing.T) {
	k, _ := security.NewKeyring(security.Key{ID: "k1", Secret: secret(1)})
	sealed, _ := k.Seal([]byte("x"), "user:42")
	if _, err := k.Open(sealed, "user:43"); !errors.Is(err, security.ErrDecrypt) {
		t.Fatalf("挪用到别的归属应解密失败, got %v", err)
	}
}

func TestKeyringRejectsTampering(t *testing.T) {
	k, _ := security.NewKeyring(security.Key{ID: "k1", Secret: secret(1)}, security.Key{ID: "k2", Secret: secret(1)})
	sealed, _ := k.Seal([]byte("x"), "a")
	// 两把密钥相同,只改头部的 kid 也必须失败:kid 参与认证。
	swapped := strings.Replace(sealed, "kr1:k1:", "kr1:k2:", 1)
	if _, err := k.Open(swapped, "a"); !errors.Is(err, security.ErrDecrypt) {
		t.Fatalf("改写 kid 应失败, got %v", err)
	}
	for _, bad := range []string{"", "plain", "kr1:", "kr1:k1:", "kr1:k1:!!!", sealed[:len(sealed)-2]} {
		if _, err := k.Open(bad, "a"); !errors.Is(err, security.ErrDecrypt) {
			t.Fatalf("Open(%q) = %v, want ErrDecrypt", bad, err)
		}
	}
}

func TestKeyringRotation(t *testing.T) {
	old, _ := security.NewKeyring(security.Key{ID: "2025", Secret: secret(1)})
	sealed, _ := old.Seal([]byte("v"), "row:1")

	rotated, err := security.NewKeyring(security.Key{ID: "2026", Secret: secret(2)}, security.Key{ID: "2025", Secret: secret(1)})
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.NeedsRewrap(sealed) {
		t.Fatal("旧密钥密文应需要 Rewrap")
	}
	if p, err := rotated.Open(sealed, "row:1"); err != nil || string(p) != "v" {
		t.Fatalf("轮换期间旧密文应可解密: %q %v", p, err)
	}
	rewrapped, changed, err := rotated.Rewrap(sealed, "row:1")
	if err != nil || !changed || rotated.NeedsRewrap(rewrapped) {
		t.Fatalf("Rewrap = %q %v %v", rewrapped, changed, err)
	}
	if same, changed, _ := rotated.Rewrap(rewrapped, "row:1"); changed || same != rewrapped {
		t.Fatal("已是当前密钥时应原样返回")
	}

	newOnly, _ := security.NewKeyring(security.Key{ID: "2026", Secret: secret(2)})
	if _, err := newOnly.Open(sealed, "row:1"); !errors.Is(err, security.ErrUnknownKey) {
		t.Fatalf("移除旧密钥后应报 ErrUnknownKey, got %v", err)
	}
	if p, err := newOnly.Open(rewrapped, "row:1"); err != nil || string(p) != "v" {
		t.Fatalf("Rewrap 后的密文应可用新密钥解密: %v", err)
	}
}

func TestParseKeyring(t *testing.T) {
	spec := "new:" + base64.StdEncoding.EncodeToString(secret(2)) + ", old:" + base64.StdEncoding.EncodeToString(secret(1))
	k, err := security.ParseKeyring(spec)
	if err != nil {
		t.Fatal(err)
	}
	if k.CurrentKeyID() != "new" {
		t.Fatalf("CurrentKeyID = %q", k.CurrentKeyID())
	}

	raw := base64.StdEncoding.EncodeToString(secret(9))
	for _, bad := range []string{"", raw, "a:" + base64.StdEncoding.EncodeToString([]byte("short")), "a:xx", "bad id:" + raw, "a:" + raw + ",a:" + raw} {
		_, err := security.ParseKeyring(bad)
		if err == nil {
			t.Fatalf("ParseKeyring(%q) 应失败", bad)
		}
		if strings.Contains(err.Error(), raw) {
			t.Fatalf("错误信息泄露了密钥: %v", err)
		}
	}
}
