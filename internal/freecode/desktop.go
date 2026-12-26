package freecode

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// desktop.go 处理桌面端凭据导入。
//
// 桌面端把登录态写在 %LOCALAPPDATA%\freecode\session.json：
//   - Windows 上是 DPAPI / electron-safe-storage 加密（version 2/3），本地解不开
//   - 非 Windows 或开发档位是明文 fcv3:<base64 JSON>
//
// 这里只处理明文形态：{refreshToken, dpopPrivateJwk}。

// DesktopRecord 是从桌面端凭据里解出的可复用部分。
type DesktopRecord struct {
	RefreshToken string
	JWK          *JWK
}

const desktopPlainPrefix = "fcv3:"

// ParseDesktopSession 解析桌面端 session.json 文本。
//
// 接受三种输入：
//  1. 完整 session.json 内容（含 fcv3: 值）
//  2. 裸 fcv3: 串
//  3. 已是 {"refreshToken":..., "dpopPrivateJwk":...} 的明文 JSON
func ParseDesktopSession(raw string) (*DesktopRecord, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("输入为空")
	}
	// 去掉可能包裹的引号
	raw = strings.Trim(raw, "\"'")

	// 情况 2：裸 fcv3:
	if strings.HasPrefix(raw, desktopPlainPrefix) {
		return decodeFCV3(strings.TrimPrefix(raw, desktopPlainPrefix))
	}

	// 情况 1/3：JSON
	var probe map[string]any
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return nil, fmt.Errorf("不是合法 JSON: %w", err)
	}

	// 找 fcv3: 值（可能在某个字段里）
	if rec, ok := findFCV3(probe); ok {
		return rec, nil
	}

	// 明文结构
	rec := &DesktopRecord{}
	if v, ok := probe["refreshToken"].(string); ok {
		rec.RefreshToken = v
	} else if v, ok := probe["refresh_token"].(string); ok {
		rec.RefreshToken = v
	}
	for _, k := range []string{"dpopPrivateJwk", "dpopJwk", "jwk"} {
		if v, ok := probe[k].(map[string]any); ok {
			rec.JWK = jwkFromMap(v)
			break
		}
	}
	if rec.RefreshToken == "" || rec.JWK == nil {
		return nil, errors.New("未找到 refreshToken 与 DPoP 私钥：请确认是明文（fcv3:）凭据，Windows 加密档位需在桌面端重新登录获取")
	}
	if !rec.JWK.Valid() {
		return nil, errors.New("DPoP 私钥格式不合法")
	}
	return rec, nil
}

// findFCV3 递归找 fcv3: 开头的字符串。
func findFCV3(v any) (*DesktopRecord, bool) {
	switch x := v.(type) {
	case string:
		if strings.HasPrefix(strings.TrimSpace(x), desktopPlainPrefix) {
			rec, err := decodeFCV3(strings.TrimPrefix(strings.TrimSpace(x), desktopPlainPrefix))
			if err == nil {
				return rec, true
			}
		}
	case map[string]any:
		for _, vv := range x {
			if rec, ok := findFCV3(vv); ok {
				return rec, true
			}
		}
	case []any:
		for _, vv := range x {
			if rec, ok := findFCV3(vv); ok {
				return rec, true
			}
		}
	}
	return nil, false
}

// decodeFCV3 解码 fcv3: 后面的 base64 JSON。
func decodeFCV3(b64 string) (*DesktopRecord, error) {
	b64 = strings.TrimSpace(b64)
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		// 尝试 URL 安全变体
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(b64, "="))
		if err != nil {
			return nil, fmt.Errorf("fcv3 载荷解码失败: %w", err)
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("fcv3 载荷不是 JSON: %w", err)
	}
	rec := &DesktopRecord{}
	if v, ok := payload["refreshToken"].(string); ok {
		rec.RefreshToken = v
	}
	for _, k := range []string{"dpopPrivateJwk", "dpopJwk", "jwk"} {
		if v, ok := payload[k].(map[string]any); ok {
			rec.JWK = jwkFromMap(v)
			break
		}
	}
	if rec.RefreshToken == "" || rec.JWK == nil {
		return nil, errors.New("fcv3 载荷缺少 refreshToken 或 dpopPrivateJwk")
	}
	if !rec.JWK.Valid() {
		return nil, errors.New("fcv3 载荷里的 DPoP 私钥不合法")
	}
	return rec, nil
}

func jwkFromMap(m map[string]any) *JWK {
	get := func(k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	return &JWK{
		Kty: get("kty"), Crv: get("crv"),
		X: get("x"), Y: get("y"), D: get("d"),
	}
}

// EncodeDesktopSession 生成一份可被 ParseDesktopSession 读回的明文凭据（迁移/备份用）。
func EncodeDesktopSession(refreshToken string, jwk *JWK) (string, error) {
	if refreshToken == "" || jwk == nil {
		return "", errors.New("凭据不完整")
	}
	payload, err := json.Marshal(map[string]any{
		"refreshToken":   refreshToken,
		"dpopPrivateJwk": jwk,
	})
	if err != nil {
		return "", err
	}
	return desktopPlainPrefix + base64.StdEncoding.EncodeToString(payload), nil
}
