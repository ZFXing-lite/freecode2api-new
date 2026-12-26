package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/store"
)

// 管理接口：账号池、密钥、模型、别名、设置、出口、日志、会话。

// accountView 是账号的对外视图（不含凭据）。
type accountView struct {
	ID              string  `json:"id"`
	Name            string  `json:"name,omitempty"`
	Email           string  `json:"email,omitempty"`
	MaskedEmail     string  `json:"maskedEmail,omitempty"`
	UserID          string  `json:"userId,omitempty"`
	Disabled        bool    `json:"disabled"`
	DisabledReason  string  `json:"disabledReason,omitempty"`
	LastError       string  `json:"lastError,omitempty"`
	LastErrorCode   string  `json:"lastErrorCode,omitempty"`
	Proxy           string  `json:"proxy,omitempty"`
	DeviceSalt      bool    `json:"deviceSalt"`
	MaxConcurrent   int     `json:"maxConcurrent"`
	DailyUsedRatio  float64 `json:"dailyUsedRatio"`
	DailyResetsAt   int64   `json:"dailyResetsAt,omitempty"`
	RequestCount    int64   `json:"requestCount"`
	SuccessCount    int64   `json:"successCount"`
	FailureCount    int64   `json:"failureCount"`
	LastUsedAt      int64   `json:"lastUsedAt,omitempty"`
	LastKeepaliveAt int64   `json:"lastKeepaliveAt,omitempty"`
	CooldownSecs    int64   `json:"cooldownSeconds"`
	Inflight        int     `json:"inflight"`
	CooldownReason  string  `json:"cooldownReason,omitempty"`
	Ready           bool    `json:"ready"`
	CreatedAt       int64   `json:"createdAt"`
}

func (s *Server) toView(a store.Account) accountView {
	left, inflight, reason := s.pl.Status(a.ID)
	return accountView{
		ID: a.ID, Name: a.Name, Email: a.MaskedEmail(), MaskedEmail: a.MaskedEmail(),
		UserID: a.UserID, Disabled: a.Disabled, DisabledReason: a.DisabledReason,
		LastError: a.LastError, LastErrorCode: a.LastErrorCode, Proxy: a.Proxy,
		DeviceSalt: a.DeviceSalt != "", MaxConcurrent: a.ConcurrencyLimit(),
		DailyUsedRatio: a.DailyUsedRatio, DailyResetsAt: a.DailyResetsAt,
		RequestCount: a.RequestCount, SuccessCount: a.SuccessCount, FailureCount: a.FailureCount,
		LastUsedAt: a.LastUsedAt, LastKeepaliveAt: a.LastKeepaliveAt,
		CooldownSecs: int64(left.Seconds()), Inflight: inflight,
		CooldownReason: reason, Ready: a.Ready(), CreatedAt: a.CreatedAt,
	}
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		accounts := s.st.Accounts()
		views := make([]accountView, 0, len(accounts))
		for _, a := range accounts {
			views = append(views, s.toView(a))
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{
			"accounts": views,
			"stats":    s.pl.Stats(),
		}))
	case http.MethodPost:
		// 新增账号（手工提供 refresh token + JWK）
		var payload struct {
			RefreshToken string        `json:"refreshToken"`
			JWK          *freecode.JWK `json:"jwk"`
			Name         string        `json:"name"`
			Proxy        string        `json:"proxy"`
			DeviceSalt   string        `json:"deviceSalt"`
		}
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "请求体解析失败: " + err.Error()}))
			return
		}
		if payload.DeviceSalt == "random" || payload.DeviceSalt == "" && payload.RefreshToken != "" {
			payload.DeviceSalt = store.RandomToken(8)
		}
		acc, created, err := s.addAccount(payload.RefreshToken, payload.JWK, payload.Name, payload.Proxy, payload.DeviceSalt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{
			"account": s.toView(acc), "created": created,
		}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// addAccount 入池并绑出口 + 拉账号信息。
func (s *Server) addAccount(refreshToken string, jwk *freecode.JWK, name, proxyRaw, salt string) (store.Account, bool, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return store.Account{}, false, errStr("缺少 refresh token")
	}
	if jwk == nil {
		return store.Account{}, false, errStr("缺少 DPoP 私钥（jwk）")
	}
	if salt == "" {
		salt = store.RandomToken(8)
	}
	if proxyRaw == "" {
		proxyRaw = s.assignProxyFor(nil)
	}
	acc, created, err := s.st.AddAccount(store.Account{
		RefreshToken: refreshToken,
		JWK:          jwk,
		Name:         strings.TrimSpace(name),
		Proxy:        proxyRaw,
		DeviceSalt:   salt,
		InstallID:    installIDFor(&store.Account{DeviceSalt: salt}, s.up.InstallID),
	})
	if err != nil || !created {
		return acc, created, err
	}
	// 拉账号信息（邮箱等）与模型目录，失败不影响入池。
	s.probeAccount(acc.ID)
	if s.st.Models() == nil {
		ctx, cancel := rContext()
		_ = s.refreshModels(ctx, acc.ID)
		cancel()
	}
	return acc, true, nil
}

type errStr string

func (e errStr) Error() string { return string(e) }

// probeAccount 调 get-session + usage 补全账号信息。
func (s *Server) probeAccount(id string) {
	acc, ok := s.st.Account(id)
	if !ok {
		return
	}
	ctx, cancel := timeoutCtx(20 * time.Second)
	defer cancel()
	user, err := s.up.Session(ctx, acc.Credential())
	if err != nil {
		s.recordAccountError(id, err)
		return
	}
	_ = s.st.UpdateAccount(id, func(a *store.Account) bool {
		a.UserID = user.UserID
		a.Email = user.Email
		if a.Name == "" {
			a.Name = user.Name
		}
		a.LastError = ""
		a.LastErrorCode = ""
		return true
	})
	if usage, err := s.up.Usage(ctx, acc.Credential()); err == nil {
		_ = s.st.UpdateAccount(id, func(a *store.Account) bool {
			applyUsage(a, usage)
			return true
		})
	}
}

func applyUsage(a *store.Account, usage map[string]any) {
	today, _ := usage["today"].(map[string]any)
	if today != nil {
		if v, ok := today["usedRatio"].(float64); ok {
			a.DailyUsedRatio = v
		}
		if v, ok := today["resetsAt"].(string); ok {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				a.DailyResetsAt = t.Unix()
			}
		}
	}
	totals, _ := usage["totals"].(map[string]any)
	if totals != nil {
		if v, ok := totals["messages"].(float64); ok {
			a.TotalMessages = int64(v)
		}
		if v, ok := totals["tokens"].(float64); ok {
			a.TotalTokens = int64(v)
		}
	}
}

func (s *Server) recordAccountError(id string, err error) {
	s.st.UpdateAccountDebounced(id, func(a *store.Account) bool {
		a.LastError = err.Error()
		var he *freecode.HTTPError
		if asHTTPError(err, &he) {
			a.LastErrorCode = he.Code
		}
		return true
	})
}

// assignProxyFor 给账号分配出口（按池轮询，优先未占用的）。
func (s *Server) assignProxyFor(exclude *store.Account) string {
	if s.px == nil || s.px.Len() == 0 {
		return ""
	}
	assigned := map[string]int{}
	for _, a := range s.st.Accounts() {
		if a.Proxy != "" {
			assigned[a.Proxy]++
		}
	}
	if e := s.px.Next(assigned); e != nil {
		return e.Raw
	}
	return ""
}

// handleAccountItem 处理 /api/accounts/{id}
func (s *Server) handleAccountItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	rest = strings.Trim(rest, "/")
	if rest == "" {
		writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "缺少账号 id"}))
		return
	}
	// 子动作：{id}/test、{id}/reset、{id}/usage
	if i := strings.Index(rest, "/"); i > 0 {
		id, action := rest[:i], rest[i+1:]
		if _, ok := s.st.Account(id); !ok {
			writeJSON(w, http.StatusNotFound, mustJSON(map[string]any{"error": "账号不存在"}))
			return
		}
		switch action {
		case "test":
			s.probeAccount(id)
			acc, _ := s.st.Account(id)
			writeJSON(w, http.StatusOK, mustJSON(map[string]any{"account": s.toView(acc)}))
		case "reset":
			s.pl.Reset(id)
			acc, _ := s.st.Account(id)
			writeJSON(w, http.StatusOK, mustJSON(map[string]any{"account": s.toView(acc)}))
		case "refresh":
			ctx, cancel := rContext()
			s.refreshModels(ctx, id)
			cancel()
			writeJSON(w, http.StatusOK, mustJSON(map[string]any{"models": s.modelList()}))
		default:
			writeJSON(w, http.StatusNotFound, mustJSON(map[string]any{"error": "未知操作"}))
		}
		return
	}

	id := rest
	acc, ok := s.st.Account(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, mustJSON(map[string]any{"error": "账号不存在"}))
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"account": s.toView(acc)}))
	case http.MethodDelete:
		if _, err := s.st.DeleteAccount(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		s.pl.Invalidate(id)
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"deleted": true}))
	case http.MethodPatch:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		var patch struct {
			Disabled      *bool   `json:"disabled"`
			Proxy         *string `json:"proxy"`
			DeviceSalt    *string `json:"deviceSalt"`
			MaxConcurrent *int    `json:"maxConcurrent"`
			Name          *string `json:"name"`
		}
		if err := json.Unmarshal(body, &patch); err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "请求体解析失败"}))
			return
		}
		newSalt := ""
		clearSalt := false
		_ = s.st.UpdateAccount(id, func(a *store.Account) bool {
			if patch.Disabled != nil {
				a.Disabled = *patch.Disabled
				if !*patch.Disabled {
					a.DisabledReason = ""
				}
			}
			if patch.Proxy != nil {
				a.Proxy = strings.TrimSpace(*patch.Proxy)
			}
			if patch.MaxConcurrent != nil && *patch.MaxConcurrent > 0 {
				a.MaxConcurrent = *patch.MaxConcurrent
			}
			if patch.Name != nil {
				a.Name = strings.TrimSpace(*patch.Name)
			}
			if patch.DeviceSalt != nil {
				switch strings.TrimSpace(*patch.DeviceSalt) {
				case "":
					a.DeviceSalt = ""
					clearSalt = true
				case "random":
					a.DeviceSalt = store.RandomToken(8)
					newSalt = a.DeviceSalt
				default:
					a.DeviceSalt = strings.TrimSpace(*patch.DeviceSalt)
					newSalt = a.DeviceSalt
				}
			}
			return true
		})
		if newSalt != "" || clearSalt {
			// 设备变了，上游的登记信息也变了：清 token 缓存让它重新登记。
			s.up.InvalidateToken(id)
			_ = s.st.UpdateAccount(id, func(a *store.Account) bool {
				a.InstallID = installIDFor(a, s.up.InstallID)
				return true
			})
		}
		updated, _ := s.st.Account(id)
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"account": s.toView(updated)}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// installIDFor 返回该账号应使用的安装号。
//
// 每个账号必须有独立安装号：上游把 installation 与 device 关联起来，
// 多个"设备"共用一个安装号比不伪装更显眼。已有合法值则保持不变
// （安装号变了上游会当成新装机）。
func installIDFor(a *store.Account, base string) string {
	if a != nil && strings.HasPrefix(a.InstallID, "h1_") && len(a.InstallID) == 67 {
		return a.InstallID
	}
	return "h1_" + store.RandomToken(32)
}

// ---- 设备流登录 ----

type deviceSession struct {
	AccountID  string
	DeviceCode string
	UserCode   string
	VerifyURL  string
	JWK        *freecode.JWK
	Salt       string
	Interval   int
	ExpiresAt  time.Time
	Status     string // pending | ok | error
	Message    string
	mu         sync.Mutex
}

var deviceSessions sync.Map // id -> *deviceSession

func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "仅支持 POST"}))
		return
	}
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": "生成密钥失败: " + err.Error()}))
		return
	}
	id := "dev_" + store.RandomToken(6)
	ctx, cancel := timeoutCtx(25 * time.Second)
	defer cancel()
	dc, err := s.up.StartDeviceFlow(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, mustJSON(map[string]any{"error": err.Error()}))
		return
	}
	sess := &deviceSession{
		AccountID:  id,
		DeviceCode: dc.DeviceCode,
		UserCode:   dc.UserCode,
		VerifyURL:  dc.VerificationURIComplete,
		JWK:        jwk,
		Salt:       store.RandomToken(8),
		Interval:   dc.Interval,
		ExpiresAt:  time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second),
		Status:     "pending",
	}
	deviceSessions.Store(id, sess)
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"id":              id,
		"userCode":        dc.UserCode,
		"verificationUri": dc.VerificationURI,
		"verificationUrl": dc.VerificationURIComplete,
		"expiresIn":       dc.ExpiresIn,
		"interval":        dc.Interval,
	}))
}

func (s *Server) handleDevicePoll(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/accounts/device/")
	id = strings.Trim(id, "/")
	v, ok := deviceSessions.Load(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, mustJSON(map[string]any{"error": "设备会话不存在或已过期"}))
		return
	}
	sess := v.(*deviceSession)
	sess.mu.Lock()
	status := sess.Status
	sess.mu.Unlock()

	if status == "ok" {
		acc, _ := s.st.Account(sess.AccountID)
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{
			"status": "ok", "account": s.toView(acc),
		}))
		return
	}
	if status == "error" {
		sess.mu.Lock()
		msg := sess.Message
		sess.mu.Unlock()
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"status": "error", "message": msg}))
		return
	}
	if time.Now().After(sess.ExpiresAt) {
		sess.mu.Lock()
		sess.Status = "error"
		sess.Message = "设备码已过期，请重新发起登录"
		sess.mu.Unlock()
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"status": "error", "message": "设备码已过期"}))
		return
	}

	cred := &freecode.Credential{ID: sess.AccountID, JWK: sess.JWK, DeviceSalt: sess.Salt}
	ctx, cancel := timeoutCtx(20 * time.Second)
	defer cancel()
	tok, err := s.up.PollDeviceToken(ctx, cred, sess.DeviceCode)
	if err != nil {
		sess.mu.Lock()
		sess.Status = "error"
		sess.Message = err.Error()
		sess.mu.Unlock()
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"status": "error", "message": err.Error()}))
		return
	}
	if tok == nil {
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"status": "pending"}))
		return
	}

	// 兑换成功：入池
	_ = s.st.UpdateAccount(sess.AccountID, func(a *store.Account) bool { return true })
	acc, created, err := s.st.AddAccount(store.Account{
		ID:           sess.AccountID,
		RefreshToken: tok.RefreshToken,
		JWK:          sess.JWK,
		DeviceSalt:   sess.Salt,
		InstallID:    installIDFor(&store.Account{DeviceSalt: sess.Salt}, s.up.InstallID),
		Proxy:        s.assignProxyFor(nil),
	})
	if err != nil {
		sess.mu.Lock()
		sess.Status = "error"
		sess.Message = err.Error()
		sess.mu.Unlock()
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"status": "error", "message": err.Error()}))
		return
	}
	sess.mu.Lock()
	sess.Status = "ok"
	sess.mu.Unlock()
	deviceSessions.Delete(id)
	s.probeAccount(acc.ID)
	if s.st.Models() == nil {
		ctx2, cancel2 := rContext()
		_ = s.refreshModels(ctx2, acc.ID)
		cancel2()
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"status": "ok", "created": created, "account": s.toView(acc),
	}))
}

// handleAccountImport 从桌面端 session.json（明文 fcv3: 记录）导入。
func (s *Server) handleAccountImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "仅支持 POST"}))
		return
	}
	body, err := readBody(r, 8<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
		return
	}
	var payload struct {
		Raw   string `json:"raw"` // 完整的 session.json 文本
		Proxy string `json:"proxy"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		// 允许直接贴原始文本
		payload.Raw = string(body)
	}
	rec, err := freecode.ParseDesktopSession(payload.Raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
		return
	}
	acc, created, err := s.addAccount(rec.RefreshToken, rec.JWK, "desktop-import", payload.Proxy, "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
		return
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"created": created, "account": s.toView(acc)}))
}

// ---- 密钥 ----

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"keys": s.st.Keys()}))
	case http.MethodPost:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		var payload struct {
			Name          string `json:"name"`
			MaxConcurrent int    `json:"maxConcurrent"`
		}
		_ = json.Unmarshal(body, &payload)
		plain, key, err := s.st.CreateKey(payload.Name, payload.MaxConcurrent)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"key": key, "plaintext": plain}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

func (s *Server) handleKeyItem(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/keys/"), "/")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "缺少密钥 id"}))
		return
	}
	switch r.Method {
	case http.MethodDelete:
		ok, err := s.st.DeleteKey(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"deleted": ok}))
	case http.MethodPatch:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		var patch struct {
			Disabled      *bool   `json:"disabled"`
			Name          *string `json:"name"`
			MaxConcurrent *int    `json:"maxConcurrent"`
		}
		_ = json.Unmarshal(body, &patch)
		err = s.st.UpdateKey(id, func(k *store.APIKey) {
			if patch.Disabled != nil {
				k.Disabled = *patch.Disabled
			}
			if patch.Name != nil {
				k.Name = strings.TrimSpace(*patch.Name)
			}
			if patch.MaxConcurrent != nil {
				k.MaxConcurrent = *patch.MaxConcurrent
			}
		})
		if err != nil {
			writeJSON(w, http.StatusNotFound, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"ok": true}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// handleKeepalive 手动触发账号保活。
func (s *Server) handleKeepalive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "仅支持 POST"}))
		return
	}
	if s.maintainer == nil {
		writeJSON(w, http.StatusServiceUnavailable, mustJSON(map[string]any{"error": "后台维护未启动"}))
		return
	}
	s.maintainer.KeepaliveNow()
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"ok":       true,
		"accounts": len(s.st.ActiveAccounts()),
	}))
}

// ---- 模型 / 别名 / 设置 ----

func (s *Server) handleModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "仅支持 POST"}))
		return
	}
	ctx, cancel := rContext()
	defer cancel()
	if err := s.refreshModels(ctx, ""); err != nil {
		writeJSON(w, http.StatusBadGateway, mustJSON(map[string]any{"error": err.Error()}))
		return
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"models": s.modelList(), "cache": s.st.Models()}))
}

func (s *Server) handleAliases(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"aliases": s.st.Aliases()}))
	case http.MethodPut, http.MethodPost:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		var payload struct {
			Aliases store.Aliases `json:"aliases"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "请求体解析失败"}))
			return
		}
		if err := s.st.SetAliases(payload.Aliases); err != nil {
			writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"aliases": s.st.Aliases()}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"settings": s.st.Settings()}))
	case http.MethodPut, http.MethodPost:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		cur := s.st.Settings()
		var payload store.Settings
		if err := json.Unmarshal(body, &payload); err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "请求体解析失败"}))
			return
		}
		if payload.DefaultMaxTokens == 0 {
			payload.DefaultMaxTokens = cur.DefaultMaxTokens
		}
		if payload.LongPromptMode == "" {
			payload.LongPromptMode = cur.LongPromptMode
		}
		if payload.MaxPromptChars == 0 {
			payload.MaxPromptChars = cur.MaxPromptChars
		}
		if payload.MaxPromptChunks == 0 {
			payload.MaxPromptChunks = cur.MaxPromptChunks
		}
		if payload.InflightCap == 0 {
			payload.InflightCap = cur.InflightCap
		}
		if err := s.st.SetSettings(payload); err != nil {
			writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"settings": s.st.Settings()}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// ---- 出口 ----

func (s *Server) handleProxies(w http.ResponseWriter, r *http.Request) {
	if s.px == nil {
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"exits": []any{}, "configured": 0}))
		return
	}
	assigned := map[string]int{}
	for _, a := range s.st.Accounts() {
		if a.Proxy != "" {
			assigned[a.Proxy]++
		}
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"exits":      s.px.Health(assigned),
		"configured": s.px.Len(),
		"assigned":   assigned,
	}))
}

func (s *Server) handleProxyAssign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "仅支持 POST"}))
		return
	}
	if s.px == nil || s.px.Len() == 0 {
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"assigned": 0, "message": "未配置出口代理池"}))
		return
	}
	var payload struct {
		Override bool `json:"override"`
	}
	body, _ := readBody(r, 1<<20)
	if len(body) > 0 {
		_ = json.Unmarshal(body, &payload)
	}
	n := 0
	for _, a := range s.st.Accounts() {
		if a.Proxy != "" && !payload.Override {
			continue
		}
		p := s.assignProxyFor(nil)
		if p == "" {
			continue
		}
		_ = s.st.UpdateAccount(a.ID, func(acc *store.Account) bool {
			acc.Proxy = p
			return true
		})
		n++
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"assigned": n}))
}

func (s *Server) handleProxyCheck(w http.ResponseWriter, r *http.Request) {
	if s.px == nil {
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"results": []any{}}))
		return
	}
	var payload struct {
		Force bool `json:"force"`
	}
	body, _ := readBody(r, 1<<20)
	if len(body) > 0 {
		_ = json.Unmarshal(body, &payload)
	}
	ctx, cancel := timeoutCtx(45 * time.Second)
	defer cancel()
	results := s.px.Check(ctx, s.up.AuthOrigin[strings.Index(s.up.AuthOrigin, "://")+3:]+":443", payload.Force)
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"results": results}))
}

// ---- 日志 ----

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		limit := 200
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{
			"logs":  s.logs.list(limit),
			"stats": s.logs.stats(),
		}))
	case http.MethodDelete:
		s.logs.clear()
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"cleared": true}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// ---- 版本 ----

func (s *Server) handleVersionRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := timeoutCtx(25 * time.Second)
	defer cancel()
	v, err := s.up.RefreshVersion(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, mustJSON(map[string]any{"version": v, "error": err.Error()}))
		return
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"version": v}))
}

// ---- 概览 ----

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.pl.Stats()
	ls := s.logs.stats()
	models := s.modelList()
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"version":         s.up.VersionNow(),
		"identityQuality": s.up.IdentityQuality(),
		"accounts":        st,
		"keys":            len(s.st.Keys()),
		"models":          models,
		"modelsCachedAt":  modelsFetchedAt(s.st.Models()),
		"logs":            ls,
		"proxies":         proxyCount(s.px),
		"settings":        s.st.Settings(),
		"aliases":         s.st.Aliases(),
		"statePath":       s.st.Path(),
		"uptimeSeconds":   int64(time.Since(startedAt).Seconds()),
	}))
}

func modelsFetchedAt(m *store.ModelsCache) int64 {
	if m == nil {
		return 0
	}
	return m.FetchedAt
}

func proxyCount(p *proxyPool) int {
	if p == nil {
		return 0
	}
	return p.Len()
}

// sortAccounts 稳定排序（控制台展示）。
func sortAccounts(list []accountView) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Disabled != list[j].Disabled {
			return !list[i].Disabled
		}
		return list[i].CreatedAt < list[j].CreatedAt
	})
}
