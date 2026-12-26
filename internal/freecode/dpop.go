// Package freecode 是 freecode.sh 上游的 wire protocol 客户端。
//
// 它只管凭据与 HTTP 形状，不知道号池、存储、控制台的存在：
//   - dpop.go       ES256 DPoP 私钥（JWK）与自证头（RFC 9449）
//   - identity.go   机器指纹 x-freecode-machine-identity 与安装号
//   - client.go     Client 构造、公共头、access token 缓存与刷新
//   - deviceflow.go OAuth 设备流
//   - endpoints.go  业务端点：get-session / funded-models / inference / usage
//   - errors.go     上游错误码与 HTTPError
//   - upgrade.go    客户端版本清单自动跟进
package freecode

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// JWK 是 P-256 的 DPoP 私钥，字段名与桌面端 dpopPrivateJwk 一致。
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// Valid 校验 JWK 形态（与桌面端 normalizePrivateJwk 同规则）。
func (k *JWK) Valid() bool {
	if k == nil || k.Kty != "EC" || k.Crv != "P-256" {
		return false
	}
	for _, f := range []string{k.X, k.Y, k.D} {
		if len(f) < 40 || len(f) > 90 || strings.ContainsAny(f, "+/=\n ") {
			return false
		}
	}
	return true
}

// GenerateJWK 生成新的 P-256 DPoP 私钥。
func GenerateJWK() (*JWK, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	enc := func(v *big.Int) string {
		b := make([]byte, 32)
		v.FillBytes(b)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return &JWK{Kty: "EC", Crv: "P-256", X: enc(key.X), Y: enc(key.Y), D: enc(key.D)}, nil
}

func (k *JWK) privateKey() (*ecdsa.PrivateKey, error) {
	if !k.Valid() {
		return nil, errors.New("invalid dpop private key")
	}
	read := func(s string) (*big.Int, error) {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, err
		}
		return new(big.Int).SetBytes(b), nil
	}
	x, err := read(k.X)
	if err != nil {
		return nil, err
	}
	y, err := read(k.Y)
	if err != nil {
		return nil, err
	}
	d, err := read(k.D)
	if err != nil {
		return nil, err
	}
	pub := ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	if !pub.Curve.IsOnCurve(x, y) {
		return nil, errors.New("invalid dpop public point")
	}
	return &ecdsa.PrivateKey{PublicKey: pub, D: d}, nil
}

// Proof 生成 DPoP 自证。accessToken 非空时按 RFC 9449 附 ath（sha256）。
func (k *JWK) Proof(method, url, accessToken string, now time.Time) (string, error) {
	key, err := k.privateKey()
	if err != nil {
		return "", err
	}
	hdrJSON, err := json.Marshal(map[string]any{
		"typ": "dpop+jwt",
		"alg": "ES256",
		"jwk": map[string]string{"kty": k.Kty, "crv": k.Crv, "x": k.X, "y": k.Y},
	})
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"htm": strings.ToUpper(method),
		"htu": url,
		"iat": now.Unix(),
		"jti": NewUUID(),
	}
	if accessToken != "" {
		sum := sha256.Sum256([]byte(accessToken))
		payload["ath"] = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	payJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return fmt.Sprintf("%s.%s", input, base64.RawURLEncoding.EncodeToString(sig)), nil
}

// ProofPayload 是解析出的自证载荷（测试与离线排查用）。
type ProofPayload struct {
	Htm string
	Htu string
	Iat int64
	Jti string
	Ath string
}

// VerifyProof 校验自证签名与绑定字段。
func VerifyProof(proof, method string) (*ProofPayload, error) {
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed proof")
	}
	var header struct {
		Typ string `json:"typ"`
		Alg string `json:"alg"`
		Jwk *JWK   `json:"jwk"`
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(hdrJSON, &header); err != nil {
		return nil, err
	}
	if header.Typ != "dpop+jwt" || header.Alg != "ES256" || header.Jwk == nil {
		return nil, errors.New("unexpected proof header")
	}
	var pay struct {
		Htm string `json:"htm"`
		Htu string `json:"htu"`
		Iat int64  `json:"iat"`
		Jti string `json:"jti"`
		Ath string `json:"ath"`
	}
	payJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payJSON, &pay); err != nil {
		return nil, err
	}
	if pay.Htm != strings.ToUpper(method) {
		return nil, errors.New("proof bound to another method")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("bad signature encoding")
	}
	x, err := base64.RawURLEncoding.DecodeString(header.Jwk.X)
	if err != nil {
		return nil, err
	}
	y, err := base64.RawURLEncoding.DecodeString(header.Jwk.Y)
	if err != nil {
		return nil, err
	}
	pub := ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, errors.New("signature mismatch")
	}
	return &ProofPayload{Htm: pay.Htm, Htu: pay.Htu, Iat: pay.Iat, Jti: pay.Jti, Ath: pay.Ath}, nil
}

// NewUUID 生成随机 UUID v4 字符串。
func NewUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 在受支持平台上不会失败；退化为时间戳保证形状合法。
		now := time.Now().UnixNano()
		for i := 0; i < 8; i++ {
			b[i] = byte(now >> (8 * i))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
