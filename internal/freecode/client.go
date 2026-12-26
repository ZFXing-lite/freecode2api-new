package freecode

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 上游常量（取自桌面端 resources/app/local/runtime.mjs 与实测）。
const (
	DefaultAuthOrigin = "https://auth.freecode.sh"
	DefaultAPIOrigin  = "https://api.freecode.sh"

	clientID   = "freecode-cli"
	oauthScope = "openid profile email offline_access freecode:inference"

	pathDeviceCode = "/api/auth/device/code"
	pathToken      = "/api/auth/oauth2/token"
	pathSession    = "/api/auth/get-session"
	pathCatalog    = "/api/workspace/funded-models"
	pathMessages   = "/api/workspace/inference/v1/messages"
	pathUsage      = "/api/workspace/usage"
	pathVoucher    = "/api/workspace/model-vouchers/claim"

	grantDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"
	grantRefresh    = "refresh_token"

	headerMachineIdentity = "x-freecode-machine-identity"
	headerInstallation    = "x-freecode-installation"
	headerVersion         = "x-freecode-version"
	headerSurface         = "x-freecode-surface"
	headerConversation    = "x-freecode-conversation"
	headerConvCreatedAt   = "x-freecode-conversation-created-at"
	headerFundedCatalog   = "x-freecode-desktop-funded-catalog"

	// DefaultClientVersion 仅在拉不到版本清单时使用；正常路径由 Upgrade 动态跟进。
	DefaultClientVersion = "0.1.0-rc.2038"
)

// Credential 是一个上游账号的凭据：轮换 refresh token + 绑定 DPoP 私钥。
type Credential struct {
	ID           string
	RefreshToken string
	JWK          *JWK
	DeviceSalt   string
}

// Token 是 access token 与到期时间。
type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// Profile 是账号的设备身份档案：配了盐的账号在上游看来是一台独立设备。
type Profile struct {
	DeviceSalt  string
	InstallID   string
	Platform    string
	Arch        string
	DeviceLabel string
	Timezone    string
}

// Client 是上游客户端。一个实例服务所有账号，按账号缓存 access token 与设备登记状态。
type Client struct {
	AuthOrigin string
	APIOrigin  string
	HTTP       *http.Client

	Version     string
	Platform    string
	Arch        string
	Timezone    string
	DeviceLabel string

	Identity  *Identity
	InstallID string

	// OnRefresh 在 refresh token 轮换后被调用，用于回写状态文件。
	OnRefresh func(accountID, refreshToken, accessToken string, expiresAt time.Time)
	// HTTPFor 返回账号专属出口的 http.Client（nil 表示默认出口）。
	HTTPFor func(accountID string) *http.Client
	// ProfileFor 返回账号的设备身份档案（nil 表示用主机身份）。
	ProfileFor func(accountID string) *Profile
	// OnVersion 在版本号被上游要求升级后回写。
	OnVersion func(version string)

	mu          sync.Mutex
	tokens      map[string]*Token
	refreshLock map[string]*sync.Mutex
	identities  map[string]*Identity
	registered  map[string]bool // 已完成设备登记的账号
	deviceLock  map[string]*sync.Mutex
}

// NewClient 构造上游客户端并探测本机指纹。
func NewClient(installID string) *Client {
	id, _ := DetectIdentity()
	return &Client{
		AuthOrigin:  DefaultAuthOrigin,
		APIOrigin:   DefaultAPIOrigin,
		HTTP:        newDefaultHTTPClient(),
		Version:     DefaultClientVersion,
		Platform:    nodePlatform(),
		Arch:        nodeArch(),
		Timezone:    detectTimezone(),
		DeviceLabel: deviceLabel(nodePlatform()),
		Identity:    id,
		InstallID:   installID,
		tokens:      map[string]*Token{},
		refreshLock: map[string]*sync.Mutex{},
		identities:  map[string]*Identity{},
		registered:  map[string]bool{},
		deviceLock:  map[string]*sync.Mutex{},
	}
}

// newDefaultHTTPClient 是未绑代理账号用的客户端。
// 不设总超时（流式响应可能跑很久），只限响应头等待，避免上游卡死挂住请求。
func newDefaultHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		ForceAttemptHTTP2:     true,
	}}
}

func deviceLabel(platform string) string {
	switch platform {
	case "win32":
		return "Free Code on Windows"
	case "darwin":
		return "Free Code on macOS"
	case "linux":
		return "Free Code on Linux"
	}
	return "Free Code"
}

// profileFor 返回账号的设备档案（未配盐则 nil）。
func (c *Client) profileFor(accountID string) *Profile {
	if c.ProfileFor == nil || accountID == "" {
		return nil
	}
	p := c.ProfileFor(accountID)
	if p == nil || p.DeviceSalt == "" {
		return nil
	}
	return p
}

// clientHeaders 组装桌面端同款客户端标识头。
func (c *Client) clientHeaders(accountID string) map[string]string {
	p := c.profileFor(accountID)
	platform, arch, label, tz, install := c.Platform, c.Arch, c.DeviceLabel, c.Timezone, c.InstallID
	if p != nil {
		if p.Platform != "" {
			platform = p.Platform
		}
		if p.Arch != "" {
			arch = p.Arch
		}
		if p.DeviceLabel != "" {
			label = p.DeviceLabel
		}
		if p.Timezone != "" {
			tz = p.Timezone
		}
		if p.InstallID != "" {
			install = p.InstallID
		}
	}
	h := map[string]string{
		"user-agent":              "FreeCode/" + c.Version,
		headerVersion:             c.Version,
		"accept":                  "application/json",
		"x-freecode-platform":     platform,
		"x-freecode-architecture": arch,
		"x-freecode-device-label": label,
		"x-freecode-timezone":     tz,
	}
	if install != "" {
		h[headerInstallation] = install
	}
	if id := c.identityFor(accountID); id != nil {
		if enc, err := id.Encoded(); err == nil {
			h[headerMachineIdentity] = enc
		}
	}
	return h
}

// identityFor 返回账号应使用的设备指纹（带缓存）。
func (c *Client) identityFor(accountID string) *Identity {
	p := c.profileFor(accountID)
	if p == nil {
		return c.Identity
	}
	key := accountID + "\x00" + p.DeviceSalt
	c.mu.Lock()
	if id := c.identities[key]; id != nil {
		c.mu.Unlock()
		return id
	}
	c.mu.Unlock()
	id, err := DetectIdentityFor(p.DeviceSalt)
	if err != nil || id == nil {
		return c.Identity
	}
	c.mu.Lock()
	c.identities[key] = id
	c.mu.Unlock()
	return id
}

// IdentityQuality 报告本机指纹强度（strong 才能过设备校验）。
func (c *Client) IdentityQuality() string {
	if c.Identity == nil {
		return "weak"
	}
	return c.Identity.Quality
}

// --- token 缓存与刷新 ---

func (c *Client) cachedToken(accountID string) *Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[accountID]
}

func (c *Client) storeToken(accountID string, t *Token) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[accountID] = t
}

func (c *Client) lockFor(accountID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.refreshLock[accountID]
	if l == nil {
		l = &sync.Mutex{}
		c.refreshLock[accountID] = l
	}
	return l
}

func (c *Client) deviceMutexFor(accountID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.deviceLock[accountID]
	if l == nil {
		l = &sync.Mutex{}
		c.deviceLock[accountID] = l
	}
	return l
}

// InvalidateToken 让缓存失效（收到 401 时调用）。
func (c *Client) InvalidateToken(accountID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tokens[accountID]; t != nil {
		t.AccessToken = ""
		t.ExpiresAt = time.Time{}
	}
	c.registered[accountID] = false
}

// Token 返回可用 access token，过期则刷新。
//
// 同一账号的刷新必须串行：refresh token 每次刷新都会轮换，并发刷新会让
// 输掉的请求拿到 invalid_grant，还会被误记为传输层失败。
func (c *Client) Token(ctx context.Context, cred *Credential) (*Token, error) {
	if cred == nil || cred.RefreshToken == "" || !cred.JWK.Valid() {
		return nil, errors.New("账号凭据不完整")
	}
	if t := c.freshToken(cred.ID); t != nil {
		return t, nil
	}
	lock := c.lockFor(cred.ID)
	lock.Lock()
	defer lock.Unlock()
	if t := c.freshToken(cred.ID); t != nil {
		return t, nil
	}
	return c.refreshToken(ctx, cred)
}

func (c *Client) freshToken(accountID string) *Token {
	t := c.cachedToken(accountID)
	if t != nil && t.AccessToken != "" && time.Until(t.ExpiresAt) > 30*time.Second {
		return t
	}
	return nil
}

func (c *Client) refreshToken(ctx context.Context, cred *Credential) (*Token, error) {
	tok, err := c.exchange(ctx, cred, map[string]string{
		"grant_type":    grantRefresh,
		"refresh_token": cred.RefreshToken,
		"client_id":     clientID,
	}, cred.JWK)
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = cred.RefreshToken
	}
	c.storeToken(cred.ID, tok)
	if c.OnRefresh != nil {
		c.OnRefresh(cred.ID, tok.RefreshToken, tok.AccessToken, tok.ExpiresAt)
	}
	return tok, nil
}

// exchange 兑换 token（设备码与 refresh 共用）。
func (c *Client) exchange(ctx context.Context, cred *Credential, form map[string]string, jwk *JWK) (*Token, error) {
	url := c.AuthOrigin + pathToken
	proof, err := jwk.Proof(http.MethodPost, url, "", time.Now())
	if err != nil {
		return nil, fmt.Errorf("生成 DPoP 自证失败: %w", err)
	}
	values := make([]string, 0, len(form))
	for k, v := range form {
		values = append(values, k+"="+urlQueryEscape(v))
	}
	accountID := ""
	if cred != nil {
		accountID = cred.ID
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(strings.Join(values, "&")))
	if err != nil {
		return nil, err
	}
	for k, v := range c.clientHeaders(accountID) {
		req.Header.Set(k, v)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("dpop", proof)
	resp, err := c.httpClientFor(ctx, accountID).Do(req)
	if err != nil {
		return nil, &HTTPError{
			Op: "token 兑换", Code: "network_unavailable",
			Message: err.Error(), Kind: KindTransient, Retryable: true,
			Cooldown: 20 * time.Second,
		}
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		return nil, newHTTPError("token 兑换", resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("token 响应解析失败: %w", err)
	}
	if out.AccessToken == "" {
		return nil, errors.New("上游未返回 access token")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Token{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken, ExpiresAt: time.Now().Add(ttl)}, nil
}

type httpClientCtxKey struct{}

// WithHTTPClient 在 ctx 内指定本次请求的出口客户端（预检探活）。
func WithHTTPClient(ctx context.Context, hc *http.Client) context.Context {
	return context.WithValue(ctx, httpClientCtxKey{}, hc)
}

func httpClientFromContext(ctx context.Context) *http.Client {
	if ctx == nil {
		return nil
	}
	if hc, ok := ctx.Value(httpClientCtxKey{}).(*http.Client); ok {
		return hc
	}
	return nil
}

func (c *Client) httpClientFor(ctx context.Context, accountID string) *http.Client {
	if hc := httpClientFromContext(ctx); hc != nil {
		return hc
	}
	if c.HTTPFor != nil && accountID != "" {
		if hc := c.HTTPFor(accountID); hc != nil {
			return hc
		}
	}
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// send 发一次带 DPoP 的请求。
//
// 设备受限端点遇到 403 device_verification_required 时，桌面端的做法是先用
// get-session 完成设备登记再重试，这里自动照做一次。
func (c *Client) send(ctx context.Context, cred *Credential, method, origin, path string, body []byte, extra map[string]string) (*http.Response, error) {
	_, regErr := c.ensureDeviceRegistered(ctx, cred)
	if regErr != nil {
		// 登记失败不阻断：凭据问题会在下面真实请求里暴露成更准确的错误。
		if he, ok := regErr.(*HTTPError); ok && he.Kind == KindAuth {
			return nil, regErr
		}
	}
	resp, err := c.doOnce(ctx, cred, method, origin, path, body, extra)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusForbidden || origin != c.APIOrigin {
		return resp, nil
	}
	// 只有设备校验失败才值得重登记一次。
	peek, _ := readAllLimited(resp.Body, 64<<10)
	resp.Body.Close()
	if !bytes.Contains(peek, []byte("device_verification_required")) {
		return rebuildResponse(resp, peek), nil
	}
	c.markUnregistered(cred.ID)
	if _, err := c.ensureDeviceRegistered(ctx, cred); err != nil {
		return nil, err
	}
	return c.doOnce(ctx, cred, method, origin, path, body, extra)
}

func rebuildResponse(orig *http.Response, body []byte) *http.Response {
	out := *orig
	out.Body = &sliceReadCloser{data: body}
	out.ContentLength = int64(len(body))
	return &out
}

type sliceReadCloser struct {
	data []byte
	off  int
}

func (s *sliceReadCloser) Read(p []byte) (int, error) {
	if s.off >= len(s.data) {
		return 0, errEOF
	}
	n := copy(p, s.data[s.off:])
	s.off += n
	return n, nil
}
func (s *sliceReadCloser) Close() error { return nil }

var errEOF = errors.New("EOF")

// doOnce 执行单次 HTTP 请求（含 token 刷新与 DPoP 构造）。
func (c *Client) doOnce(ctx context.Context, cred *Credential, method, origin, path string, body []byte, extra map[string]string) (*http.Response, error) {
	tok, err := c.Token(ctx, cred)
	if err != nil {
		return nil, err
	}
	url := origin + path
	proof, err := cred.JWK.Proof(method, url, tok.AccessToken, time.Now())
	if err != nil {
		return nil, fmt.Errorf("生成 DPoP 自证失败: %w", err)
	}
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range c.clientHeaders(cred.ID) {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	req.Header.Set("authorization", "DPoP "+tok.AccessToken)
	req.Header.Set("dpop", proof)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := c.httpClientFor(ctx, cred.ID).Do(req)
	if err != nil {
		return nil, &HTTPError{
			Op: path, Code: "network_unavailable", Message: err.Error(),
			Kind: KindTransient, Retryable: true, Cooldown: 20 * time.Second,
		}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// access token 可能已被上游吊销，清缓存让下一次重新刷新一次再判断。
		c.InvalidateToken(cred.ID)
	}
	return resp, nil
}

func (c *Client) markUnregistered(accountID string) {
	c.mu.Lock()
	c.registered[accountID] = false
	c.mu.Unlock()
}

// ensureDeviceRegistered 保证该账号的设备指纹已被上游登记。
//
// 上游要求推理等设备受限端点的指纹先经 get-session 登记过，否则一律
// 403 device_verification_required。每个账号一次即可，失败按需重试。
func (c *Client) ensureDeviceRegistered(ctx context.Context, cred *Credential) (bool, error) {
	if cred == nil || cred.ID == "" {
		return false, nil
	}
	c.mu.Lock()
	done := c.registered[cred.ID]
	c.mu.Unlock()
	if done {
		return true, nil
	}
	lock := c.deviceMutexFor(cred.ID)
	lock.Lock()
	defer lock.Unlock()
	c.mu.Lock()
	done = c.registered[cred.ID]
	c.mu.Unlock()
	if done {
		return true, nil
	}
	// 直接走 doOnce，避免 send ↔ ensureDeviceRegistered 互相递归。
	resp, err := c.doOnce(ctx, cred, http.MethodGet, c.APIOrigin, pathSession, nil, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		return false, newHTTPError("get-session", resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	c.mu.Lock()
	c.registered[cred.ID] = true
	c.mu.Unlock()
	return true, nil
}

// MarkRegistered 标记账号设备已登记（导入已有凭据时复用）。
func (c *Client) MarkRegistered(accountID string) {
	c.mu.Lock()
	c.registered[accountID] = true
	c.mu.Unlock()
}

// SetVersion 更新客户端版本号（拉清单或上游要求升级后）。
func (c *Client) SetVersion(v string) {
	v = strings.TrimSpace(v)
	if v == "" || v == c.Version {
		return
	}
	c.mu.Lock()
	c.Version = v
	c.mu.Unlock()
	if c.OnVersion != nil {
		c.OnVersion(v)
	}
}

// VersionNow 返回当前使用的客户端版本。
func (c *Client) VersionNow() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Version
}

func urlQueryEscape(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9',
			ch == '-', ch == '_', ch == '.', ch == '~':
			sb.WriteByte(ch)
		default:
			fmt.Fprintf(&sb, "%%%02X", ch)
		}
	}
	return sb.String()
}
