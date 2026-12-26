// Package server 是 HTTP 层：下游协议入口、鉴权、管理 API、内嵌控制台。
//
// 关键职责是把「协议翻译」与「号池调度」粘起来：
//   - 下游请求 → gateway 翻译成 Anthropic Messages
//   - 向 pool 选号 → freecode 客户端带上该账号的 DPoP 与设备指纹发出
//   - 上游错误按 ErrorKind 决定冷却/换号/封号，并对下游给出协议对应的错误体
//   - 流式响应边转发边翻译，不让整段回复憋在内存里
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/pool"
	"github.com/YG/fc2api/internal/proxy"
	"github.com/YG/fc2api/internal/store"
)

// Config 是服务运行配置。
type Config struct {
	Host string
	Port int

	// MaxAccountRetries 是一次下游请求最多换几个账号。
	MaxAccountRetries int
	// RequestTimeout 是单次上游回合的硬上限。
	RequestTimeout time.Duration
	// AllowInsecure 允许非回环监听且不设管理口令。
	AllowInsecure bool
	// TrustedProxyHeader 为 true 时信任 X-Forwarded-For 判断来源。
	TrustedProxyHeader bool
}

// DefaultConfig 返回默认配置。
func DefaultConfig() Config {
	return Config{
		Host:              "127.0.0.1",
		Port:              10088,
		MaxAccountRetries: 2,
		RequestTimeout:    10 * time.Minute,
	}
}

// Server 是网关服务。
type Server struct {
	cfg Config
	st  *store.Store
	pl  *pool.Pool
	px  *proxy.Pool
	up  *freecode.Client
	log *slog.Logger

	// convCache 记录下游会话语义的上游会话 id（吃前缀缓存）。
	convMu    sync.Mutex
	convs     map[string]freecode.Conversation
	convOrder []string

	logs *ringLog

	// maintainer 是后台保活/同步器；由 main 装配后注入（nil 时相关接口降级）。
	maintainer *Maintainer

	mux *http.ServeMux
}

// SetMaintainer 注入后台维护器。
func (s *Server) SetMaintainer(m *Maintainer) { s.maintainer = m }

// New 构造服务。
func New(cfg Config, st *store.Store, pl *pool.Pool, px *proxy.Pool, up *freecode.Client, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:   cfg,
		st:    st,
		pl:    pl,
		px:    px,
		up:    up,
		log:   logger,
		convs: map[string]freecode.Conversation{},
		logs:  newRingLog(500),
	}
	s.routes()
	return s
}

// Handler 返回 HTTP handler。
func (s *Server) Handler() http.Handler {
	return s.withRecovery(s.mux)
}

// routes 注册全部路由。
func (s *Server) routes() {
	m := http.NewServeMux()

	// 下游协议入口
	m.HandleFunc("/v1/models", s.withAPIKey("openai", s.handleModels))
	m.HandleFunc("/v1/models/", s.withAPIKey("openai", s.handleModelItem))
	m.HandleFunc("/v1/chat/completions", s.withAPIKey("openai", s.handleChatCompletions))
	m.HandleFunc("/v1/completions", s.withAPIKey("openai", s.handleChatCompletions))
	m.HandleFunc("/v1/responses", s.withAPIKey("openai", s.handleResponses))
	m.HandleFunc("/v1/messages", s.withAPIKey("anthropic", s.handleAnthropicMessages))
	m.HandleFunc("/v1/messages/count_tokens", s.withAPIKey("anthropic", s.handleCountTokens))
	m.HandleFunc("/v1beta/models", s.withAPIKey("gemini", s.handleGeminiModels))
	m.HandleFunc("/v1beta/models/", s.withAPIKey("gemini", s.handleGeminiModel))

	m.HandleFunc("/healthz", s.handleHealth)

	// 管理面
	m.HandleFunc("/api/status", s.withAdmin(s.handleStatus))
	m.HandleFunc("/api/accounts", s.withAdmin(s.handleAccounts))
	m.HandleFunc("/api/accounts/device", s.withAdmin(s.handleDeviceStart))
	m.HandleFunc("/api/accounts/device/", s.withAdmin(s.handleDevicePoll))
	m.HandleFunc("/api/accounts/import", s.withAdmin(s.handleAccountImport))
	m.HandleFunc("/api/accounts/", s.withAdmin(s.handleAccountItem))
	m.HandleFunc("/api/keys", s.withAdmin(s.handleKeys))
	m.HandleFunc("/api/keys/", s.withAdmin(s.handleKeyItem))
	m.HandleFunc("/api/models/refresh", s.withAdmin(s.handleModelsRefresh))
	m.HandleFunc("/api/aliases", s.withAdmin(s.handleAliases))
	m.HandleFunc("/api/settings", s.withAdmin(s.handleSettings))
	m.HandleFunc("/api/proxies", s.withAdmin(s.handleProxies))
	m.HandleFunc("/api/proxies/assign", s.withAdmin(s.handleProxyAssign))
	m.HandleFunc("/api/proxies/check", s.withAdmin(s.handleProxyCheck))
	m.HandleFunc("/api/keepalive", s.withAdmin(s.handleKeepalive))
	m.HandleFunc("/api/logs", s.withAdmin(s.handleLogs))
	m.HandleFunc("/api/version/refresh", s.withAdmin(s.handleVersionRefresh))
	m.HandleFunc("/api/session", s.handleSession)
	m.HandleFunc("/api/logout", s.handleLogout)

	// 控制台
	m.HandleFunc("/", s.handleConsole)
	m.HandleFunc("/admin", s.handleConsole)

	s.mux = m
}

// ---- 中间件 ----

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("请求处理 panic", "path", r.URL.Path, "panic", rec)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				w.Write(gatewayErrorBody("openai", 500, "internal_error", "服务内部错误"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// authInfo 是鉴权后的上下文信息。
type authInfo struct {
	KeyID    string
	KeyName  string
	Loopback bool
}

type ctxKey int

const (
	ctxAuth ctxKey = iota
)

func authFrom(r *http.Request) *authInfo {
	if v, ok := r.Context().Value(ctxAuth).(*authInfo); ok {
		return v
	}
	return &authInfo{}
}

// withAPIKey 校验下游密钥。
//
// 未签发任何密钥时：回环来源放行（本地开箱可用），非回环 503 setup_required。
// 签发过密钥后：所有来源都必须带有效密钥。
func (s *Server) withAPIKey(protocol string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		loopback := s.isLoopback(r)
		key := extractAPIKey(r, protocol)
		info := &authInfo{Loopback: loopback}

		if s.st.HasKeys() {
			if key == "" {
				writeJSON(w, http.StatusUnauthorized, gatewayErrorBody(protocol, 401, "invalid_api_key", "缺少 API 密钥"))
				return
			}
			mk, ok := s.st.MatchKey(key)
			if !ok {
				writeJSON(w, http.StatusUnauthorized, gatewayErrorBody(protocol, 401, "invalid_api_key", "API 密钥无效"))
				return
			}
			if mk.Disabled {
				writeJSON(w, http.StatusForbidden, gatewayErrorBody(protocol, 403, "key_disabled", "该 API 密钥已停用"))
				return
			}
			info.KeyID = mk.ID
			info.KeyName = mk.Name
		} else if !loopback {
			writeJSON(w, http.StatusServiceUnavailable, gatewayErrorBody(protocol, 503, "setup_required",
				"尚未签发任何 API 密钥：请在本机控制台创建密钥，或从回环地址访问"))
			return
		}

		next(w, r.WithContext(context.WithValue(r.Context(), ctxAuth, info)))
	}
}

func extractAPIKey(r *http.Request, protocol string) string {
	// Anthropic SDK 用 x-api-key；Gemini SDK 用 x-goog-api-key 或 ?key=
	if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("x-goog-api-key")); v != "" {
		return v
	}
	if protocol == "gemini" {
		if v := strings.TrimSpace(r.URL.Query().Get("key")); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(r.Header.Get("Authorization")); v != "" {
		if len(v) > 7 && strings.EqualFold(v[:7], "Bearer ") {
			return strings.TrimSpace(v[7:])
		}
		// 有些客户端直接放裸 token
		return v
	}
	return ""
}

// withAdmin 校验管理口令或会话 cookie。
func (s *Server) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 写操作做同源校验，阻断 CSRF。
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if origin := r.Header.Get("Origin"); origin != "" {
				if !s.sameOrigin(origin, r.Host) {
					writeJSON(w, http.StatusForbidden, mustJSON(map[string]any{"error": "跨站请求被拒绝"}))
					return
				}
			}
		}
		if !s.adminAuthorized(r) {
			writeJSON(w, http.StatusUnauthorized, mustJSON(map[string]any{"error": "需要管理口令"}))
			return
		}
		next(w, r)
	}
}

func (s *Server) adminAuthorized(r *http.Request) bool {
	if pw := strings.TrimSpace(r.Header.Get("X-Admin-Password")); pw != "" {
		return s.checkAdminPassword(pw)
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && s.validSession(c.Value) {
		return true
	}
	// 未设口令时仅回环可用。
	if s.st.AdminHash() == "" {
		return s.isLoopback(r)
	}
	return false
}

func (s *Server) checkAdminPassword(pw string) bool {
	stored := s.st.AdminHash()
	if stored == "" {
		return false
	}
	want := store.HashKey("admin\x00" + pw)
	return subtle.ConstantTimeCompare([]byte(want), []byte(stored)) == 1
}

func (s *Server) isLoopback(r *http.Request) bool {
	host := r.RemoteAddr
	if s.cfg.TrustedProxyHeader {
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			if i := strings.Index(v, ","); i > 0 {
				host = strings.TrimSpace(v[:i])
			} else {
				host = strings.TrimSpace(v)
			}
		} else if v := r.Header.Get("X-Real-IP"); v != "" {
			host = strings.TrimSpace(v)
		}
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

func (s *Server) sameOrigin(origin, host string) bool {
	if origin == "" {
		return true
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://")
	return strings.EqualFold(trimmed, host)
}

// ---- 输出辅助 ----

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeSSEHeader 设置流式响应头。
func writeSSEHeader(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

// gatewayErrorBody 生成协议对应的错误体。
func gatewayErrorBody(protocol string, status int, code, msg string) []byte {
	return errorBodyFor(protocol, status, code, msg)
}

// ---- 健康检查 ----

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st := s.pl.Stats()
	body, _ := json.Marshal(map[string]any{
		"status":   ifStr(st.Available > 0, "ok", "degraded"),
		"accounts": st,
		"version":  s.up.VersionNow(),
		"uptime":   int64(time.Since(startedAt).Seconds()),
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ifInt(st.Available > 0, 200, 503))
	_, _ = w.Write(body)
}

var startedAt = time.Now()

func ifStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func ifInt(cond bool, a, b int) int {
	if cond {
		return a
	}
	return b
}

// errNoAccount 表示号池里没有可用账号。
var errNoAccount = errors.New("号池没有可用账号")

// upstreamFailure 汇总一次上游失败的处置信息。
type upstreamFailure struct {
	AccountID string
	Kind      freecode.ErrorKind
	Message   string
	Cooldown  time.Duration
	Disable   bool
	Status    int
}

func (f *upstreamFailure) String() string {
	return fmt.Sprintf("账号 %s 失败（%s）: %s", f.AccountID, f.Kind, f.Message)
}
