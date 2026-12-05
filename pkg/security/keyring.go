package security

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// sealedPrefix 标识 Keyring 的密文格式与版本:"kr1:<kid>:<base64url(nonce||密文||tag)>"。
const sealedPrefix = "kr1:"

// ErrUnknownKey 表示密文引用的密钥不在 Keyring 中(已被移除或配置缺失)。
var ErrUnknownKey = errors.New("security: unknown key id")

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// Key 是 Keyring 中的一把密钥。Secret 长度必须是 16 / 24 / 32 字节。
type Key struct {
	ID     string
	Secret []byte
}

// Keyring 是可轮换的多密钥 AES-GCM 加密器,适合加密落库的凭据、令牌、回调地址等。
//
// 与 Encrypt/Decrypt 的区别:
//   - 多密钥:第一把密钥加密新值,所有密钥都能解密;轮换时把新密钥放到最前面,
//     旧密钥留到存量数据 Rewrap 完成后再移除,全程无需停机;
//   - 自描述:密文带格式版本与密钥 ID,能直接看出由哪把密钥加密、是否需要 Rewrap;
//   - 绑定上下文:Seal/Open 的 aad 参与认证(如 "user:42:github_token"),
//     把密文复制到另一行或另一用途时解密失败,防止密文挪用。
//
// Keyring 构造后不可变,并发安全。
type Keyring struct {
	current string
	aeads   map[string]cipher.AEAD
}

// NewKeyring 用一组密钥构造 Keyring,keys[0] 为当前加密密钥。
func NewKeyring(keys ...Key) (*Keyring, error) {
	if len(keys) == 0 {
		return nil, errors.New("security: keyring needs at least one key")
	}
	k := &Keyring{current: keys[0].ID, aeads: make(map[string]cipher.AEAD, len(keys))}
	for _, key := range keys {
		if !keyIDPattern.MatchString(key.ID) {
			return nil, fmt.Errorf("security: invalid key id %q (want [A-Za-z0-9_-]{1,32})", key.ID)
		}
		if _, dup := k.aeads[key.ID]; dup {
			return nil, fmt.Errorf("security: duplicate key id %q", key.ID)
		}
		block, err := aes.NewCipher(key.Secret)
		if err != nil {
			return nil, fmt.Errorf("security: key %q: invalid AES key (need 16/24/32 bytes): %w", key.ID, err)
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		k.aeads[key.ID] = aead
	}
	return k, nil
}

// ParseKeyring 解析 "kid:base64(secret)[,kid:base64(secret)...]" 形式的配置
// (通常来自环境变量或密钥管理系统),第一项为当前加密密钥。
func ParseKeyring(spec string) (*Keyring, error) {
	var keys []Key
	for item := range strings.SplitSeq(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		id, encoded, ok := strings.Cut(item, ":")
		if !ok {
			// 不回显条目内容:缺少冒号时整条可能就是密钥本身。
			return nil, fmt.Errorf("security: keyring entry #%d: want kid:base64", len(keys)+1)
		}
		secret, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil {
			return nil, fmt.Errorf("security: keyring entry %q: %w", id, err)
		}
		keys = append(keys, Key{ID: strings.TrimSpace(id), Secret: secret})
	}
	return NewKeyring(keys...)
}

// CurrentKeyID 返回当前用于加密的密钥 ID。
func (k *Keyring) CurrentKeyID() string { return k.current }

// Seal 用当前密钥加密 plaintext,aad 绑定密文的归属与用途,解密时必须提供相同的 aad。
func (k *Keyring) Seal(plaintext []byte, aad string) (string, error) {
	ct := k.aeads[k.current].Seal(nil, nil, plaintext, sealAAD(k.current, aad))
	return sealedPrefix + k.current + ":" + base64.RawURLEncoding.EncodeToString(ct), nil
}

// Open 解密 Seal 的输出。密钥 ID 不在 Keyring 中返回 ErrUnknownKey;
// 格式非法、aad 不匹配或密文被篡改返回 ErrDecrypt。
func (k *Keyring) Open(sealed, aad string) ([]byte, error) {
	id, payload, ok := splitSealed(sealed)
	if !ok {
		return nil, fmt.Errorf("%w: not a keyring value", ErrDecrypt)
	}
	aead, ok := k.aeads[id]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownKey, id)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecrypt, err)
	}
	plain, err := aead.Open(nil, nil, raw, sealAAD(id, aad))
	if err != nil {
		return nil, ErrDecrypt
	}
	return plain, nil
}

// NeedsRewrap 报告 sealed 是否由非当前密钥加密(或不是 Keyring 密文),应 Rewrap 后回写。
func (k *Keyring) NeedsRewrap(sealed string) bool {
	id, _, ok := splitSealed(sealed)
	return !ok || id != k.current
}

// Rewrap 用当前密钥重新加密 sealed;已是当前密钥时原样返回且 changed 为 false。
// 配合 NeedsRewrap 做后台批量轮换,完成后即可从 Keyring 中移除旧密钥。
func (k *Keyring) Rewrap(sealed, aad string) (out string, changed bool, err error) {
	if !k.NeedsRewrap(sealed) {
		return sealed, false, nil
	}
	plain, err := k.Open(sealed, aad)
	if err != nil {
		return "", false, err
	}
	out, err = k.Seal(plain, aad)
	return out, err == nil, err
}

// IsSealed 报告 s 是否为 Keyring 密文,便于把存量明文列渐进迁移为密文。
func IsSealed(s string) bool {
	_, _, ok := splitSealed(s)
	return ok
}

// SealedKeyID 返回密文引用的密钥 ID。
func SealedKeyID(sealed string) (string, bool) {
	id, _, ok := splitSealed(sealed)
	return id, ok
}

func splitSealed(s string) (id, payload string, ok bool) {
	rest, ok := strings.CutPrefix(s, sealedPrefix)
	if !ok {
		return "", "", false
	}
	id, payload, ok = strings.Cut(rest, ":")
	if !ok || !keyIDPattern.MatchString(id) || payload == "" {
		return "", "", false
	}
	return id, payload, true
}

// sealAAD 把格式版本与密钥 ID 一并纳入认证,改写密文头部同样会解密失败。
func sealAAD(id, aad string) []byte {
	return []byte(sealedPrefix + id + ":" + aad)
}
