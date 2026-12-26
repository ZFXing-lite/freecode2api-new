package freecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// DeviceCode 是设备授权流程的起始响应。
type DeviceCode struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// StartDeviceFlow 向 auth 服务申请一个设备码（用户在浏览器输码确认）。
func (c *Client) StartDeviceFlow(ctx context.Context, accountID string) (*DeviceCode, error) {
	url := c.AuthOrigin + pathDeviceCode
	payload, err := json.Marshal(map[string]string{
		"client_id": clientID,
		"scope":     oauthScope,
		"resource":  c.APIOrigin,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	for k, v := range c.clientHeaders(accountID) {
		req.Header.Set(k, v)
	}
	req.Header.Set("content-type", "application/json")
	resp, err := c.httpClientFor(ctx, accountID).Do(req)
	if err != nil {
		return nil, fmt.Errorf("设备码请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		return nil, newHTTPError("设备码", resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	var out DeviceCode
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("设备码响应解析失败: %w", err)
	}
	if out.DeviceCode == "" || out.UserCode == "" {
		return nil, errors.New("设备码响应不完整")
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 900
	}
	if out.VerificationURI == "" {
		out.VerificationURI = "https://freecode.sh/activate"
	}
	if out.VerificationURIComplete == "" {
		out.VerificationURIComplete = out.VerificationURI + "?user_code=" + out.UserCode
	}
	return &out, nil
}

// PollDeviceToken 兑换一次设备码。返回 (nil, nil) 表示用户尚未确认（继续轮询）。
func (c *Client) PollDeviceToken(ctx context.Context, cred *Credential, deviceCode string) (*Token, error) {
	url := c.AuthOrigin + pathToken
	proof, err := cred.JWK.Proof(http.MethodPost, url, "", time.Now())
	if err != nil {
		return nil, fmt.Errorf("生成 DPoP 自证失败: %w", err)
	}
	form := strings.Join([]string{
		"grant_type=" + urlQueryEscape(grantDeviceCode),
		"device_code=" + urlQueryEscape(deviceCode),
		"client_id=" + urlQueryEscape(clientID),
	}, "&")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	for k, v := range c.clientHeaders(cred.ID) {
		req.Header.Set(k, v)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("dpop", proof)
	resp, err := c.httpClientFor(ctx, cred.ID).Do(req)
	if err != nil {
		return nil, fmt.Errorf("设备码兑换失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		herr := newHTTPError("设备码兑换", resp.StatusCode, body, resp.Header.Get("Retry-After"))
		switch herr.Code {
		case "authorization_pending", "slow_down":
			return nil, nil
		case "expired_token", "access_denied":
			herr.Kind = KindAuth
			herr.Message = "设备码已过期或用户拒绝授权"
		}
		return nil, herr
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("token 响应解析失败: %w", err)
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return nil, errors.New("上游未返回完整凭据")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	tok := &Token{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken, ExpiresAt: time.Now().Add(ttl)}
	c.storeToken(cred.ID, tok)
	if c.OnRefresh != nil {
		c.OnRefresh(cred.ID, tok.RefreshToken, tok.AccessToken, tok.ExpiresAt)
	}
	return tok, nil
}
