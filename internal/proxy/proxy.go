// Package proxy 是出口代理池。
//
// 上游按【出口 IP】做风控（vpn_blocked / region_blocked）与限流，
// 所以代理是【按账号】绑定的，不是全局限一条：
//   - 新账号入池时按代理池轮询分配一条
//   - 同一条出口共用一个 http.Client（连接池按出口聚合，不互相污染）
//   - 传输层失败记到出口账上，指数退避冷却；一次成功立刻清零
//   - 被判 IP 死刑的出口落盘，重启后也不再分给新账号
package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Exit 是一条出口代理。
type Exit struct {
	Raw  string // 原始串（用于展示与去重键）
	URL  *url.URL
	Kind string // http | https | socks5 | socks5h
}

// Key 返回出口的去重键。
func (e *Exit) Key() string {
	if e == nil {
		return ""
	}
	return e.Raw
}

// Host 返回出口主机（不含凭据，日志安全）。
func (e *Exit) Host() string {
	if e == nil || e.URL == nil {
		return ""
	}
	return e.URL.Host
}

// Validate 校验出口的可拨号性（主机能切成 host:port）。
//
// url.Parse 很宽容：`bad::::` 这类串会被当作合法 Host 接受，
// 但真正拨号时才炸。这里在解析阶段就拦掉。
func (e *Exit) Validate() error {
	if e == nil || e.URL == nil {
		return errors.New("空代理")
	}
	host := e.URL.Host
	if host == "" {
		return errors.New("代理缺少主机")
	}
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		return fmt.Errorf("代理主机格式无效 %q: %w", host, err)
	}
	if h == "" {
		return fmt.Errorf("代理主机为空 %q", host)
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("代理端口无效 %q", p)
	}
	return nil
}

// IsSOCKS 判断是否 SOCKS 代理。
func (e *Exit) IsSOCKS() bool {
	return e != nil && (e.Kind == "socks5" || e.Kind == "socks5h")
}

// ParseExit 解析一条出口配置。支持 http:// https:// socks5:// socks5h:// 与裸 host:port。
func ParseExit(raw string) (*Exit, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("空代理")
	}
	candidate := raw
	if !strings.Contains(candidate, "://") {
		// 裸 host:port 默认按 http 代理处理（CONNECT）。
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, fmt.Errorf("代理地址解析失败 %q: %w", raw, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("代理地址缺少主机 %q", raw)
	}
	kind := strings.ToLower(u.Scheme)
	switch kind {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q", u.Scheme)
	}
	// 端口缺失时补默认值；但主机里出现裸端口冒号（`bad::::`）说明原串已坏，
	// 必须在补默认之前拦下，否则会拼出一个永远拨不通的主机。
	if u.Port() == "" {
		hostname := u.Hostname()
		if hostname == "" {
			return nil, fmt.Errorf("代理地址缺少主机 %q", raw)
		}
		if strings.Contains(hostname, ":") && !strings.Contains(hostname, "[") {
			return nil, fmt.Errorf("代理地址格式无效 %q", raw)
		}
		defPort := "1080"
		switch kind {
		case "http":
			defPort = "8080"
		case "https":
			defPort = "443"
		}
		u.Host = net.JoinHostPort(hostname, defPort)
	}
	e := &Exit{Raw: raw, URL: u, Kind: kind}
	if err := e.Validate(); err != nil {
		return nil, err
	}
	return e, nil
}

// ParseList 解析多行/逗号分隔的出口列表。
func ParseList(raw string) ([]*Exit, error) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == ',' || r == ';'
	})
	var out []*Exit
	seen := map[string]bool{}
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || strings.HasPrefix(f, "#") {
			continue
		}
		e, err := ParseExit(f)
		if err != nil {
			return nil, err
		}
		if seen[e.Raw] {
			continue
		}
		seen[e.Raw] = true
		out = append(out, e)
	}
	return out, nil
}

// health 是出口健康台账。
type health struct {
	failures    int
	cooldownTil time.Time
	lastErr     string
	lastOK      time.Time
	checkedAt   time.Time
	checkOK     bool
	checkMs     int64
}

// Pool 是出口代理池。
type Pool struct {
	exits []*Exit

	mu      sync.Mutex
	clients map[string]*http.Client
	healths map[string]*health
	rr      int

	// Retired 回调：出口被判 IP 死刑时上报（由 store 持久化）。
	Retired func(key string) bool
	// OnRetire 在出口被判死时调用。
	OnRetire func(key string)
}

// New 构造出口池。
func New(exits []*Exit) *Pool {
	return &Pool{
		exits:   exits,
		clients: map[string]*http.Client{},
		healths: map[string]*health{},
	}
}

// Exits 返回全部出口。
func (p *Pool) Exits() []*Exit { return p.exits }

// Len 返回出口数量。
func (p *Pool) Len() int {
	if p == nil {
		return 0
	}
	return len(p.exits)
}

// Has 判断池内是否包含该出口。
func (p *Pool) Has(raw string) bool {
	for _, e := range p.exits {
		if e.Raw == raw {
			return true
		}
	}
	return false
}

// Next 按轮询分配一条可用出口（跳过已判死与冷却中的）。
func (p *Pool) Next(assigned map[string]int) *Exit {
	if p.Len() == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()

	// 优先选未被其他账号占用的出口（一条 IP 对一个账号最干净）。
	type cand struct {
		e    *Exit
		used int
	}
	var cands []cand
	for _, e := range p.exits {
		if p.Retired != nil && p.Retired(e.Key()) {
			continue
		}
		h := p.healths[e.Key()]
		if h != nil && h.cooldownTil.After(now) {
			continue
		}
		used := 0
		if assigned != nil {
			used = assigned[e.Raw]
		}
		cands = append(cands, cand{e, used})
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].used < cands[j].used })
	// 在最少占用的那一档里轮询，避免总压同一条。
	minUsed := cands[0].used
	var tier []*Exit
	for _, c := range cands {
		if c.used != minUsed {
			break
		}
		tier = append(tier, c.e)
	}
	if len(tier) == 0 {
		return nil
	}
	e := tier[p.rr%len(tier)]
	p.rr++
	return e
}

// Client 返回该出口专属的 http.Client（按出口分桶复用）。
func (p *Pool) Client(raw string) *http.Client {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.clients[raw]; c != nil {
		return c
	}
	e, err := ParseExit(raw)
	if err != nil {
		return nil
	}
	c := newClientForExit(e)
	p.clients[raw] = c
	return c
}

// newClientForExit 为一条出口构造客户端。
func newClientForExit(e *Exit) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
		ForceAttemptHTTP2:     true,
	}
	if e.IsSOCKS() {
		dialer := newSOCKS5Dialer(e)
		tr.DialContext = dialer.DialContext
		// SOCKS 下让代理端解析域名（socks5h 语义），避免本地 DNS 泄露。
		tr.Proxy = nil
	} else {
		proxyURL := *e.URL
		tr.Proxy = http.ProxyURL(&proxyURL)
		tr.DialContext = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return &http.Client{Transport: tr}
}

// NoteFailure 记录一次传输层失败（多数是出口问题）。
func (p *Pool) NoteFailure(raw, reason string) {
	if raw == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.healths[raw]
	if h == nil {
		h = &health{}
		p.healths[raw] = h
	}
	h.failures++
	h.lastErr = reason
	// 30s → 1m → 2m … 上限 10m
	d := 30 * time.Second
	for i := 1; i < h.failures && d < 10*time.Minute; i++ {
		d *= 2
	}
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	h.cooldownTil = time.Now().Add(d)
}

// NoteSuccess 记录一次成功，清空失败台账。
func (p *Pool) NoteSuccess(raw string) {
	if raw == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.healths[raw]; h != nil {
		h.failures = 0
		h.cooldownTil = time.Time{}
		h.lastErr = ""
		h.lastOK = time.Now()
	}
}

// Retire 把出口判死并持久化。
func (p *Pool) Retire(raw, reason string) {
	if raw == "" {
		return
	}
	p.mu.Lock()
	h := p.healths[raw]
	if h == nil {
		h = &health{}
		p.healths[raw] = h
	}
	h.lastErr = reason
	h.failures = 999
	h.cooldownTil = time.Now().Add(365 * 24 * time.Hour)
	cb := p.OnRetire
	p.mu.Unlock()
	if cb != nil {
		cb(raw)
	}
}

// HealthView 是出口健康快照（控制台用）。
type HealthView struct {
	Raw       string `json:"raw"`
	Host      string `json:"host"`
	Kind      string `json:"kind"`
	Retired   bool   `json:"retired"`
	Failures  int    `json:"failures"`
	CooldownS int64  `json:"cooldownSeconds"`
	LastError string `json:"lastError,omitempty"`
	LastOK    int64  `json:"lastOk,omitempty"`
	CheckOK   bool   `json:"checkOk,omitempty"`
	CheckMs   int64  `json:"checkMs,omitempty"`
	Assigned  int    `json:"assigned"`
}

// Health 返回出口健康视图。
func (p *Pool) Health(assigned map[string]int) []HealthView {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make([]HealthView, 0, len(p.exits))
	for _, e := range p.exits {
		h := p.healths[e.Key()]
		v := HealthView{Raw: e.Raw, Host: e.Host(), Kind: e.Kind}
		if assigned != nil {
			v.Assigned = assigned[e.Raw]
		}
		if p.Retired != nil {
			v.Retired = p.Retired(e.Key())
		}
		if h != nil {
			v.Failures = h.failures
			v.LastError = h.lastErr
			if h.cooldownTil.After(now) {
				v.CooldownS = int64(h.cooldownTil.Sub(now).Seconds())
			}
			if !h.lastOK.IsZero() {
				v.LastOK = h.lastOK.Unix()
			}
			v.CheckOK = h.checkOK
			v.CheckMs = h.checkMs
		}
		out = append(out, v)
	}
	return out
}

// CheckResult 是一次出口预检结果。
type CheckResult struct {
	Raw   string `json:"raw"`
	OK    bool   `json:"ok"`
	Ms    int64  `json:"ms"`
	Error string `json:"error,omitempty"`
}

// Check 预检全部出口（CONNECT 或 SOCKS5 握手）。
// target 默认打上游的 auth 主机，这样检查的是「能不能到上游」而不是「能不能上网」。
func (p *Pool) Check(ctx context.Context, target string, force bool) []CheckResult {
	if target == "" {
		target = "auth.freecode.sh:443"
	}
	const cacheTTL = 10 * time.Minute

	results := make([]CheckResult, 0, len(p.exits))
	var wg sync.WaitGroup
	var mu sync.Mutex

	for _, e := range p.exits {
		p.mu.Lock()
		h := p.healths[e.Key()]
		if h == nil {
			h = &health{}
			p.healths[e.Key()] = h
		}
		// 10 分钟缓存：重复点预检不该反复打出口。
		if !force && !h.checkedAt.IsZero() && time.Since(h.checkedAt) < cacheTTL {
			cached := CheckResult{Raw: e.Raw, OK: h.checkOK, Ms: h.checkMs, Error: h.lastErr}
			p.mu.Unlock()
			results = append(results, cached)
			continue
		}
		p.mu.Unlock()

		wg.Add(1)
		go func(exit *Exit) {
			defer wg.Done()
			start := time.Now()
			err := dialCheck(ctx, exit, target)
			ms := time.Since(start).Milliseconds()
			res := CheckResult{Raw: exit.Raw, OK: err == nil, Ms: ms}
			if err != nil {
				res.Error = err.Error()
			}
			p.mu.Lock()
			he := p.healths[exit.Key()]
			he.checkedAt = time.Now()
			he.checkOK = res.OK
			he.checkMs = ms
			if err != nil {
				he.lastErr = err.Error()
			}
			p.mu.Unlock()
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}(e)
	}
	wg.Wait()
	sort.Slice(results, func(i, j int) bool { return results[i].Raw < results[j].Raw })
	return results
}

// dialCheck 对一条出口做真实连通性检查。
func dialCheck(ctx context.Context, e *Exit, target string) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if e.IsSOCKS() {
		d := newSOCKS5Dialer(e)
		conn, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	// HTTP 代理：发 CONNECT 看是否 200。
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", e.URL.Host)
	if err != nil {
		return fmt.Errorf("连代理失败: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if e.URL.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: e.URL.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("代理 TLS 握手失败: %w", err)
		}
		conn = tlsConn
	}
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if e.URL.User != nil {
		if pw, ok := e.URL.User.Password(); ok {
			cred := basicAuth(e.URL.User.Username(), pw)
			req += "Proxy-Authorization: Basic " + cred + "\r\n"
		}
	}
	req += "User-Agent: fc2api-probe/1\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		return fmt.Errorf("代理写入失败: %w", err)
	}
	buf := make([]byte, 128)
	n, err := conn.Read(buf)
	if err != nil {
		return fmt.Errorf("代理无响应: %w", err)
	}
	line := string(buf[:n])
	if !strings.Contains(line, " 200") {
		return fmt.Errorf("代理拒绝 CONNECT: %s", strings.TrimSpace(strings.SplitN(line, "\r\n", 2)[0]))
	}
	return nil
}

func basicAuth(user, pass string) string {
	return base64Std(user + ":" + pass)
}
