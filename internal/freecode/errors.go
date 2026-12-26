package freecode

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ErrorKind 把上游错误码归到号池可执行的处置类别。
type ErrorKind int

const (
	KindUnknown          ErrorKind = iota
	KindAuth                       // 凭据失效 → 封号
	KindDevice                     // 设备未登记 / 指纹弱 → 重新 get-session
	KindUpgrade                    // 客户端版本过旧 → 拉清单升级版本号
	KindBudget                     // 日额度耗尽 → 冷却到重置时间
	KindRateLimit                  // 限流 → 短冷却换号
	KindBusy                       // 会话繁忙 → 极短冷却重试
	KindProjectLimit               // 项目/存储受限 → 清理后重试
	KindPromptTooLong              // 单次 prompt 超长 → 分片
	KindIPBlocked                  // 出口 IP 被拦 → 换出口
	KindTransient                  // 上游临时异常 → 冷却重试
	KindModelUnavailable           // 模型不可用 → 换模型或换号
)

func (k ErrorKind) String() string {
	switch k {
	case KindAuth:
		return "auth"
	case KindDevice:
		return "device"
	case KindUpgrade:
		return "upgrade"
	case KindBudget:
		return "budget"
	case KindRateLimit:
		return "rate_limit"
	case KindBusy:
		return "busy"
	case KindProjectLimit:
		return "project_limit"
	case KindPromptTooLong:
		return "prompt_too_long"
	case KindIPBlocked:
		return "ip_blocked"
	case KindTransient:
		return "transient"
	case KindModelUnavailable:
		return "model_unavailable"
	}
	return "unknown"
}

// HTTPError 是上游返回的错误，带号池所需的处置语义。
type HTTPError struct {
	Op         string
	StatusCode int
	Code       string
	Message    string
	Kind       ErrorKind
	Retryable  bool
	Cooldown   time.Duration
	Disable    bool // 需要封禁该账号
	RetryAfter time.Duration
	ResetsAt   time.Time
	Raw        json.RawMessage
}

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Code != e.Message {
		return fmt.Sprintf("%s: %d %s (%s)", e.Op, e.StatusCode, e.Message, e.Code)
	}
	return fmt.Sprintf("%s: %d %s", e.Op, e.StatusCode, e.Message)
}

// 上游错误码分组（取自桌面端 api 客户端与实测）。
var (
	authFatalCodes = map[string]bool{
		"sign_in_required": true, "SIGN_IN_REQUIRED": true,
		"authentication_required": true, "registered_account_required": true,
		"invalid_session": true, "unauthenticated": true, "device_revoked": true,
		"account_blocked": true, "session_not_fresh": true,
		"invalid_grant": true, "invalid_token": true, "token_expired": true,
	}
	dailyBudgetCodes = map[string]bool{
		"model_user_daily_budget_exhausted": true, "model_promo_credit_exhausted": true,
		"provider_usage_limit_reached": true, "provider_third_party_quota": true,
		"model_budget_exhausted": true, "model_token_budget_exhausted": true,
		"model_spend_budget_exhausted": true, "monetization_turn_limit": true,
	}
	rateLimitCodes = map[string]bool{
		"model_rate_limited": true, "model_device_rate_limited": true,
		"rate_limited": true, "too_many_requests": true, "model_risk_throttled": true,
	}
	busyCodes = map[string]bool{
		"model_account_concurrency_limited": true, "workspace_turn_busy": true,
		"local_chat_busy": true, "turn_running_in_other_chat": true,
	}
	projectLimitCodes = map[string]bool{
		"OWNER_PROJECT_LIMIT": true, "DAILY_PROJECT_LIMIT": true,
		"IP_PROJECT_LIMIT": true, "UNSAVED_ACCOUNT_STORAGE": true,
	}
	ipBlockedCodes = map[string]bool{
		"vpn_blocked": true, "proxy_blocked": true, "ip_blocked": true,
		"region_blocked": true, "unsupported_region": true,
	}
	transientCodes = map[string]bool{
		"model_gateway_unavailable": true, "model_gateway_timeout": true,
		"model_capacity_unavailable": true, "model_admission_unavailable": true,
		"TURN_TIMEOUT": true, "TURN_FAILED": true, "TURN_NO_REPLY": true,
		"network_unavailable": true, "auth_network_unavailable": true,
		"connection_timeout": true, "internal_error": true,
	}
)

// errorEnvelope 是上游错误体的几种形状。
type errorEnvelope struct {
	Error            any    `json:"error"`
	Code             string `json:"code"`
	Message          string `json:"message"`
	ErrorDescription string `json:"error_description"`
	ResetsAt         string `json:"resetsAt"`
	RetryAfter       any    `json:"retryAfter"`
}

func parseErrorEnvelope(body []byte, status int) (code, msg, resetsAt string) {
	code = fmt.Sprintf("http_%d", status)
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		msg = fmt.Sprintf("HTTP %d", status)
		return
	}
	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		msg = truncate(trimmed, 300)
		return
	}
	switch v := env.Error.(type) {
	case string:
		if code == "" || code == fmt.Sprintf("http_%d", status) {
			code = v
		}
		if env.Message == "" && env.ErrorDescription != "" {
			msg = env.ErrorDescription
		} else if env.Message == "" {
			msg = v
		}
	case map[string]any:
		if c, ok := v["code"].(string); ok && c != "" {
			code = c
		}
		if m, ok := v["message"].(string); ok && m != "" {
			msg = m
		}
		if r, ok := v["resetsAt"].(string); ok && r != "" {
			resetsAt = r
		}
	case nil:
	}
	if env.Code != "" {
		code = env.Code
	}
	if env.Message != "" {
		msg = env.Message
	}
	if env.ErrorDescription != "" && msg == "" {
		msg = env.ErrorDescription
	}
	if env.ResetsAt != "" {
		resetsAt = env.ResetsAt
	}
	if msg == "" {
		msg = truncate(trimmed, 300)
	}
	return
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := time.ParseDuration(v + "s"); err == nil {
		return secs
	}
	if t, err := time.Parse(time.RFC1123, v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// newHTTPError 把一次失败响应翻译成带处置语义的 HTTPError。
func newHTTPError(op string, status int, body []byte, retryAfter string) *HTTPError {
	code, msg, resetsRaw := parseErrorEnvelope(body, status)
	kind, retryable, cooldown, disable := classifyError(code, msg, status)
	e := &HTTPError{
		Op:         op,
		StatusCode: status,
		Code:       code,
		Message:    msg,
		Kind:       kind,
		Retryable:  retryable,
		Cooldown:   cooldown,
		Disable:    disable,
		RetryAfter: parseRetryAfter(retryAfter),
	}
	if resetsRaw != "" {
		if t, err := time.Parse(time.RFC3339, resetsRaw); err == nil {
			e.ResetsAt = t
			if kind == KindBudget {
				if d := time.Until(t); d > 0 {
					e.Cooldown = d
				}
			}
		}
	}
	if e.RetryAfter > 0 && (kind == KindRateLimit || kind == KindBusy) && e.RetryAfter > e.Cooldown {
		e.Cooldown = e.RetryAfter
	}
	return e
}

// classifyError 决定错误码的处置：是否换号、冷却多久、是否封号。
func classifyError(code, msg string, status int) (kind ErrorKind, retryable bool, cooldown time.Duration, disable bool) {
	lower := strings.ToLower(code + " " + msg)

	switch {
	case authFatalCodes[code] || status == 401:
		return KindAuth, true, time.Hour, true
	case code == "device_verification_required":
		return KindDevice, true, 0, false
	// 先按码判定：409 既可能是版本过旧也可能只是会话忙，不能只看状态码。
	case code == "client_update_required":
		return KindUpgrade, true, 0, false
	case ipBlockedCodes[code]:
		return KindIPBlocked, true, 10 * time.Minute, false
	case dailyBudgetCodes[code]:
		return KindBudget, true, time.Hour, false
	case rateLimitCodes[code]:
		return KindRateLimit, true, 30 * time.Second, false
	case busyCodes[code]:
		return KindBusy, true, 5 * time.Second, false
	case projectLimitCodes[code]:
		return KindProjectLimit, true, 30 * time.Minute, false
	case code == "prompt_too_long" || strings.Contains(lower, "16,000 characters"):
		return KindPromptTooLong, false, 0, false
	case code == "model_not_funded" || code == "model_unavailable" || code == "unknown_model":
		return KindModelUnavailable, false, 0, false
	case transientCodes[code]:
		return KindTransient, true, 20 * time.Second, false
	// 状态码兜底放最后：429 可能是项目上限、409 可能是会话忙，
	// 先按码判定完再退回通用语义。
	case status == 429:
		return KindRateLimit, true, 30 * time.Second, false
	case status == 408 || status == 409 || (status >= 500 && status < 600):
		return KindTransient, true, 20 * time.Second, false
	}
	return KindUnknown, false, 0, false
}

// readAllLimited 读取响应体，限制大小避免被超大错误页吃掉内存。
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	lr := io.LimitReader(r, limit)
	return io.ReadAll(lr)
}

func atoiOrZero(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// NewHTTPErrorFromResponse 把一次非 2xx 上游响应转成带处置语义的 HTTPError。
// 供 server 层在已读取响应体后复用同一套分类逻辑。
func NewHTTPErrorFromResponse(status int, body []byte, retryAfter string) error {
	return newHTTPError("upstream", status, body, retryAfter)
}

// NewUpstreamError 构造一个本地的上游错误（无 HTTP 往返时使用）。
func NewUpstreamError(code, msg string, kind ErrorKind, status int) *HTTPError {
	return &HTTPError{
		Op: "local", StatusCode: status, Code: code, Message: msg,
		Kind: kind, Retryable: kind != KindUnknown,
	}
}
