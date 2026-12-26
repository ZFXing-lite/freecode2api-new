package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/gateway"
	"github.com/YG/fc2api/internal/store"
)

// resolveModel 把下游传来的模型名映射成上游模型 id。
//
// 支持三种写法：
//   - "free" / "freecode/free" / "models/free"
//   - 别名（store.Aliases 精确匹配）
//   - "*" 兜底别名
func (s *Server) resolveModel(requested string) (string, string) {
	name := strings.TrimSpace(requested)
	if name == "" {
		return s.defaultModel(), ""
	}
	// 去掉常见前缀
	for _, p := range []string{"models/", "freecode/", "fc/"} {
		name = strings.TrimPrefix(name, p)
	}
	aliases := s.st.Aliases()
	if v, ok := aliases[name]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), name
	}
	// 已知上游模型直接透传
	if s.isUpstreamModel(name) {
		return name, ""
	}
	if v, ok := aliases["*"]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), name
	}
	// 未知模型：透传给上游让它报准确错误，而不是静默替换
	return name, ""
}

func (s *Server) isUpstreamModel(name string) bool {
	if m := s.st.Models(); m != nil {
		for _, x := range m.Models {
			if x.ID == name {
				return true
			}
		}
	}
	// 目录还没拉到时的已知模型名
	switch name {
	case "free", "muse-ember", "gemini-neon", "gpt-astra", "ergo":
		return true
	}
	return false
}

func (s *Server) defaultModel() string {
	if m := s.st.Models(); m != nil && m.DefaultModel != "" {
		return m.DefaultModel
	}
	return "free"
}

// modelList 返回下游要展示的模型列表（上游目录 + 别名）。
func (s *Server) modelList() []freecode.CatalogModel {
	var out []freecode.CatalogModel
	seen := map[string]bool{}
	if m := s.st.Models(); m != nil {
		for _, x := range m.Models {
			if x.ID == "" || seen[x.ID] {
				continue
			}
			seen[x.ID] = true
			out = append(out, x)
		}
	}
	if len(out) == 0 {
		out = append(out, freecode.CatalogModel{ID: "free", Label: "DeepSeek 4.1 Flash"})
		seen["free"] = true
	}
	for alias, target := range s.st.Aliases() {
		if alias == "*" || seen[alias] {
			continue
		}
		seen[alias] = true
		out = append(out, freecode.CatalogModel{ID: alias, Label: alias + " → " + target})
	}
	return out
}

// upstreamCall 描述一次上游调用。
type upstreamCall struct {
	// AccountID 指定时只用该账号（不参与轮询）。
	AccountID string
	// ConversationKey 是下游会话语义键，用于复用上游会话 id 吃前缀缓存。
	ConversationKey string
	// BuildBody 生成实际发给上游的 Anthropic 请求体（可随尝试次数调整）。
	BuildBody func(model string) ([]byte, error)
	Model     string
}

// upstreamResult 是一次成功的上游响应。
//
// release 释放该账号的并发槽；响应体读完（或放弃）后必须调用。
type upstreamResult struct {
	Account *store.Account
	Resp    *http.Response
	release func()
}

// Release 释放并发槽（幂等）。
func (r *upstreamResult) Release() {
	if r != nil && r.release != nil {
		r.release()
	}
}

// callUpstream 选号并发出上游请求，失败按语义换号/冷却/封号。
//
// 返回的 Resp.Body 由调用方负责关闭。
func (s *Server) callUpstream(ctx context.Context, call upstreamCall, protocol string) (*upstreamResult, *upstreamFailure) {
	maxAttempts := s.cfg.MaxAccountRetries + 1
	tried := map[string]bool{}
	var last *upstreamFailure

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 选号与占并发槽必须原子完成：先选后占会让并发请求挤爆上游并发上限。
		acc, release := s.pickAccount(call.AccountID, tried)
		if acc == nil {
			if last != nil {
				return nil, last
			}
			return nil, &upstreamFailure{
				Kind:    freecode.KindUnknown,
				Message: "号池里没有可用账号，请先在控制台添加账号",
				Status:  http.StatusServiceUnavailable,
			}
		}
		tried[acc.ID] = true

		body, err := call.BuildBody(call.Model)
		if err != nil {
			release()
			return nil, &upstreamFailure{
				AccountID: acc.ID, Kind: freecode.KindUnknown,
				Message: err.Error(), Status: http.StatusBadRequest,
			}
		}

		conv := s.conversationFor(call.ConversationKey, acc.ID)
		resp, err := s.up.OpenMessages(ctx, acc.Credential(), body, conv)
		if err != nil {
			release()
			f := s.classifyUpstreamError(acc, err)
			last = f
			if !s.shouldRetry(f) {
				return nil, f
			}
			continue
		}

		if resp.StatusCode/100 == 2 {
			s.pl.OK(acc.ID)
			s.noteRequest(acc, true)
			// 响应体还没读，调用方读完必须释放：把 release 挂进 result，
			// 由 defer release 在 handler 层保证执行。
			return &upstreamResult{Account: acc, Resp: resp, release: release}, nil
		}

		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		release()

		herr := parseUpstreamStatus(resp.StatusCode, raw, resp.Header.Get("Retry-After"))
		f := s.classifyUpstreamError(acc, herr)
		last = f
		if f.Kind == freecode.KindDevice {
			// 设备未登记：客户端已自动重试过一次，再失败说明指纹不可用。
			s.pl.Cooldown(acc.ID, 5*time.Minute, "设备校验失败")
			continue
		}
		if f.Kind == freecode.KindUpgrade {
			// 上游要求升级：拉一次最新版本号后原地重试。
			if _, err := s.up.RefreshVersion(ctx); err == nil {
				continue
			}
		}
		if !s.shouldRetry(f) {
			return nil, f
		}
	}
	if last == nil {
		last = &upstreamFailure{Kind: freecode.KindUnknown, Message: "上游请求失败", Status: http.StatusBadGateway}
	}
	return nil, last
}

// pickAccount 按 call 的约束选号，并原子占用并发槽。
//
// 返回的 release 必须被调用（handler 层用 defer 保证），
// 否则该账号的并发计数会一直挂着，最终整池不可用。
func (s *Server) pickAccount(fixedID string, tried map[string]bool) (*store.Account, func()) {
	skipRetired := func(a *store.Account) bool {
		return a.Proxy != "" && s.st.IsRetired(a.Proxy)
	}
	if fixedID != "" {
		// 指定账号：仍需通过就绪与冷却检查
		a, release := s.pl.AcquirePick(map[string]bool{}, func(acc *store.Account) bool {
			return acc.ID != fixedID
		})
		if a == nil || tried[fixedID] {
			release()
			return nil, func() {}
		}
		return a, release
	}
	acc, release := s.pl.AcquirePick(tried, skipRetired)
	if acc == nil && len(tried) == 0 {
		// 全部账号都绑在死出口上：退回普通轮询，让请求至少有机会成功
		acc, release = s.pl.AcquirePick(tried, nil)
	}
	return acc, release
}

// noteRequest 记录请求台账。
func (s *Server) noteRequest(acc *store.Account, ok bool) {
	if acc == nil {
		return
	}
	s.st.UpdateAccountDebounced(acc.ID, func(a *store.Account) bool {
		a.RequestCount++
		a.LastUsedAt = time.Now().Unix()
		if !ok {
			a.FailureCount++
		}
		return true
	})
}

// classifyUpstreamError 把上游错误翻译成处置动作，并落实冷却/停用。
func (s *Server) classifyUpstreamError(acc *store.Account, err error) *upstreamFailure {
	f := &upstreamFailure{AccountID: acc.ID, Kind: freecode.KindUnknown, Message: err.Error(), Status: http.StatusBadGateway}
	var he *freecode.HTTPError
	if errors.As(err, &he) {
		f.Kind = he.Kind
		f.Message = he.Message
		f.Disable = he.Disable
		f.Cooldown = he.Cooldown
		f.Status = mapKindToStatus(he.Kind, he.StatusCode)
		if !he.ResetsAt.IsZero() {
			s.st.UpdateAccountDebounced(acc.ID, func(a *store.Account) bool {
				a.DailyResetsAt = he.ResetsAt.Unix()
				return true
			})
		}
	}

	switch f.Kind {
	case freecode.KindAuth:
		s.pl.Block(acc.ID, "凭据失效，需重新登录: "+f.Message)
		s.log.Warn("账号凭据失效，已停用", "account", acc.ID, "reason", f.Message)
	case freecode.KindBudget:
		s.pl.Cooldown(acc.ID, firstDuration(f.Cooldown, time.Hour), "日额度耗尽")
		s.pl.Note(acc.ID, f.Message, f.Kind.String())
	case freecode.KindIPBlocked:
		// 出口被判：记到出口账上，并让它不再分给新账号
		if acc.Proxy != "" {
			s.px.Retire(acc.Proxy, f.Message)
			s.log.Warn("出口被判 IP 死刑", "exit", acc.Proxy, "reason", f.Message)
		}
		s.pl.Cooldown(acc.ID, 10*time.Minute, "出口被拦")
		s.pl.Note(acc.ID, f.Message, f.Kind.String())
	case freecode.KindRateLimit, freecode.KindBusy, freecode.KindTransient:
		s.pl.Cooldown(acc.ID, firstDuration(f.Cooldown, 30*time.Second), f.Kind.String())
		s.pl.Note(acc.ID, f.Message, f.Kind.String())
	case freecode.KindProjectLimit:
		s.pl.Cooldown(acc.ID, 30*time.Minute, "项目/存储受限")
		s.pl.Note(acc.ID, f.Message, f.Kind.String())
	default:
		s.pl.Note(acc.ID, f.Message, f.Kind.String())
	}
	return f
}

func mapKindToStatus(kind freecode.ErrorKind, upstream int) int {
	switch kind {
	case freecode.KindAuth:
		return http.StatusUnauthorized
	case freecode.KindBudget, freecode.KindRateLimit:
		return http.StatusTooManyRequests
	case freecode.KindBusy:
		return http.StatusConflict
	case freecode.KindPromptTooLong:
		return http.StatusBadRequest
	case freecode.KindDevice, freecode.KindIPBlocked:
		return http.StatusForbidden
	case freecode.KindTransient:
		return http.StatusBadGateway
	}
	if upstream >= 400 && upstream < 600 {
		return upstream
	}
	return http.StatusBadGateway
}

// shouldRetry 判断这次失败是否值得换个账号重试。
func (s *Server) shouldRetry(f *upstreamFailure) bool {
	if f == nil {
		return false
	}
	switch f.Kind {
	case freecode.KindRateLimit, freecode.KindBusy, freecode.KindTransient,
		freecode.KindIPBlocked, freecode.KindBudget, freecode.KindDevice,
		freecode.KindUpgrade, freecode.KindProjectLimit:
		return true
	case freecode.KindAuth:
		// 凭据问题换号也没用，但如果池里还有别的号可以试一次。
		return true
	case freecode.KindUnknown:
		return f.Status >= 500
	}
	return false
}

func firstDuration(vals ...time.Duration) time.Duration {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// parseUpstreamStatus 把非 2xx 响应体转成 HTTPError。
func parseUpstreamStatus(status int, body []byte, retryAfter string) error {
	return freecode.NewHTTPErrorFromResponse(status, body, retryAfter)
}

// conversationFor 返回该下游会话的上游会话 id。
//
// 同一会话复用 id 与 created-at 才能命中上游前缀缓存；
// 换账号时必须重新生成（会话归属那个账号的工作区）。
func (s *Server) conversationFor(key, accountID string) freecode.Conversation {
	if key == "" {
		return freecode.Conversation{ID: freecode.NewUUID(), CreatedAt: time.Now().UnixMilli()}
	}
	k := key + "\x00" + accountID
	s.convMu.Lock()
	defer s.convMu.Unlock()
	if c, ok := s.convs[k]; ok {
		return c
	}
	c := freecode.Conversation{ID: freecode.NewUUID(), CreatedAt: time.Now().UnixMilli()}
	// 防止无限增长：超过 512 条就丢掉最早的一半。
	if len(s.convOrder) > 512 {
		drop := len(s.convOrder) / 2
		for _, old := range s.convOrder[:drop] {
			delete(s.convs, old)
		}
		s.convOrder = s.convOrder[drop:]
	}
	s.convs[k] = c
	s.convOrder = append(s.convOrder, k)
	return c
}

// ---- 上游响应处理 ----

// readAnthropicJSON 读取非流式响应体并解析。
func readAnthropicJSON(body io.Reader) (*gateway.AnthropicResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("读取上游响应失败: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("上游返回空响应")
	}
	// 上游可能返回错误体而非 message
	if trimmed[0] == '{' && bytes.Contains(trimmed, []byte(`"error"`)) && !bytes.Contains(trimmed, []byte(`"content"`)) {
		var env struct {
			Error json.RawMessage `json:"error"`
			Type  string          `json:"type"`
		}
		if err := json.Unmarshal(trimmed, &env); err == nil && env.Type == "error" {
			var inner struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(env.Error, &inner)
			return nil, fmt.Errorf("上游错误: %s", firstStr(inner.Message, string(env.Error)))
		}
	}
	var resp gateway.AnthropicResponse
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		// 有些错误是纯文本
		return nil, fmt.Errorf("上游响应解析失败: %w（原始前 200 字节: %s）", err, truncateStr(string(trimmed), 200))
	}
	return &resp, nil
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// streamUpstream 逐事件消费上游 SSE 并回调。
//
// 回调返回 error 时立即中止（客户端断开）。
func streamUpstream(body io.Reader, onEvent func(*gateway.StreamEvent) error) error {
	r := gateway.NewSSEReader(body)
	for {
		ev, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		parsed, perr := gateway.ParseSSEEvent(ev.Name, ev.Data)
		if perr != nil {
			// 未知/无法解析的事件跳过，不要打断整条流
			continue
		}
		if parsed.Type == "error" {
			var env struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(ev.Data, &env)
			msg := firstStr(env.Error.Message, string(ev.Data))
			return fmt.Errorf("上游流内错误: %s", msg)
		}
		if err := onEvent(parsed); err != nil {
			return err
		}
	}
}

// flushWriter 支持显式 flush 的响应写入器。
type flushWriter struct {
	w  http.ResponseWriter
	fl http.Flusher
}

func newFlushWriter(w http.ResponseWriter) *flushWriter {
	fw := &flushWriter{w: w}
	if f, ok := w.(http.Flusher); ok {
		fw.fl = f
	}
	return fw
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if f.fl != nil {
		f.fl.Flush()
	}
	return n, err
}

// writeSSEData 输出一条 OpenAI 风格的 data 行。
func (f *flushWriter) sse(data []byte) error {
	if _, err := f.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	_, err := f.Write([]byte("\n\n"))
	return err
}

// sseRaw 原样写出（已含 event:/data: 结构的负载）。
func (f *flushWriter) sseRaw(payload []byte) error {
	_, err := f.Write(payload)
	return err
}
