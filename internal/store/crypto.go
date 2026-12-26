package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// crypto.go 负责状态文件里敏感字段的静态加密。
//
// 威胁模型：状态文件里有 refresh token（能直接换 access token）与 DPoP 私钥，
// 备份/同步盘/误提交都会泄露。用 AES-256-GCM 加密，密钥由口令派生。
//
// 未配置口令时退化为明文（本地单机使用），但会在状态里标记，控制台会提示。

const (
	encPrefix = "enc:v1:"
	// 固定盐不是弱点：这里防的是文件泄露后的离线读取，而非常规密钥管理。
	// 真正的保护来自口令熵，所以设置口令时要求足够长度。
	encSalt = "freecode2api/state/v1"
)

// Cipher 是状态加密器。nil 表示不加密。
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher 用口令派生密钥。口令为空返回 nil（明文模式）。
func NewCipher(password string) (*Cipher, error) {
	password = strings.TrimSpace(password)
	if password == "" {
		return nil, nil
	}
	if len(password) < 12 {
		return nil, errors.New("状态加密口令至少需要 12 个字符")
	}
	// 迭代式派生，避免短口令被快速穷举。
	key := deriveKey(password, encSalt, 200000)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

func deriveKey(password, salt string, rounds int) []byte {
	sum := sha256.Sum256([]byte(salt + "\x00" + password))
	key := sum[:]
	for i := 0; i < rounds; i++ {
		h := sha256.New()
		h.Write(key)
		h.Write([]byte(salt))
		h.Write([]byte(password))
		key = h.Sum(nil)
	}
	return key
}

// Encrypt 加密一个字符串，返回带前缀的密文。空串原样返回。
func (c *Cipher) Encrypt(plain string) (string, error) {
	if c == nil || plain == "" {
		return plain, nil
	}
	if strings.HasPrefix(plain, encPrefix) {
		return plain, nil // 已加密
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密。非加密格式原样返回（兼容升级前写入的明文）。
func (c *Cipher) Decrypt(value string) (string, error) {
	if !strings.HasPrefix(value, encPrefix) {
		return value, nil
	}
	if c == nil {
		return "", errors.New("状态文件已加密，但未提供 FREECODE2API_STATE_KEY 口令")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, encPrefix))
	if err != nil {
		return "", fmt.Errorf("密文解码失败: %w", err)
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("密文长度异常")
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", errors.New("解密失败：状态加密口令不正确")
	}
	return string(plain), nil
}

// HashKey 把下游 API key 做不可逆哈希（只存哈希，不存明文）。
func HashKey(plain string) string {
	sum := sha256.Sum256([]byte("fc2api/key/v1\x00" + plain))
	return hex.EncodeToString(sum[:])
}

// RandomToken 生成随机十六进制串。
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", nowUnixNano())))[:n*2]
	}
	return hex.EncodeToString(b)
}

// JSONRoundTrip 是测试辅助：确保结构可序列化。
func JSONRoundTrip(v any) ([]byte, error) {
	return json.Marshal(v)
}
