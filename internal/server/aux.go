package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/proxy"
	"github.com/YG/fc2api/internal/store"
)

// 本文件补齐 server 内部的辅助能力：会话、模型刷新、上下文与错误工具。

// proxyPool 是出口池的类型别名，便于 admin.go 里的判空。
type proxyPool = proxy.Pool

func timeoutCtx(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// rContext 返回一个带默认超时的后台上下文（管理面用，不跟请求生命周期绑定）。
//
// 调用方必须 defer cancel：丢弃 cancel 会让计时器一直挂着，长期运行必然泄漏。
func rContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

// asHTTPError 是 errors.As 的薄封装，避免每个调用点重复导入。
func asHTTPError(err error, target **freecode.HTTPError) bool {
	if err == nil {
		return false
	}
	he, ok := err.(*freecode.HTTPError)
	if ok && target != nil {
		*target = he
	}
	return ok
}

// ---- 会话（管理控制台登录） ----

const sessionCookieName = "fc2a_session"
const sessionTTL = 12 * time.Hour

type sessionRec struct {
	CreatedAt time.Time
	Token     string
}

var (
	sessionsMu sync.Mutex
	sessions   = map[string]sessionRec{}
)

func (s *Server) validSession(token string) bool {
	if token == "" {
		return false
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	rec, ok := sessions[token]
	if !ok {
		return false
	}
	if time.Since(rec.CreatedAt) > sessionTTL {
		delete(sessions, token)
		return false
	}
	return subtle.ConstantTimeCompare([]byte(rec.Token), []byte(token)) == 1
}

// handleSession 处理 POST（登录）与 GET（查询登录态）。
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		authed := false
		if c, err := r.Cookie(sessionCookieName); err == nil {
			authed = s.validSession(c.Value)
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{
			"authenticated":    authed,
			"passwordRequired": s.st.AdminHash() != "" || !s.isLoopback(r),
			"loopback":         s.isLoopback(r),
		}))
	case http.MethodPost:
		body, err := readBody(r, 1<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": err.Error()}))
			return
		}
		var payload struct {
			Password string `json:"password"`
			// 首次设置口令
			NewPassword string `json:"newPassword"`
		}
		_ = json.Unmarshal(body, &payload)

		// 首次设置：还没有口令且来自回环
		if s.st.AdminHash() == "" {
			if !s.isLoopback(r) {
				writeJSON(w, http.StatusForbidden, mustJSON(map[string]any{"error": "请从本机设置管理口令"}))
				return
			}
			if strings.TrimSpace(payload.NewPassword) != "" {
				if len(payload.NewPassword) < 8 {
					writeJSON(w, http.StatusBadRequest, mustJSON(map[string]any{"error": "口令至少 8 位"}))
					return
				}
				if err := s.st.SetAdminPassword(payload.NewPassword); err != nil {
					writeJSON(w, http.StatusInternalServerError, mustJSON(map[string]any{"error": err.Error()}))
					return
				}
			}
		}
		if !s.checkAdminPassword(payload.Password) {
			writeJSON(w, http.StatusUnauthorized, mustJSON(map[string]any{"error": "口令错误"}))
			return
		}
		token := store.RandomToken(32)
		sessionsMu.Lock()
		sessions[token] = sessionRec{CreatedAt: time.Now(), Token: token}
		sessionsMu.Unlock()
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(sessionTTL.Seconds()),
		})
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"ok": true}))
	default:
		writeJSON(w, http.StatusMethodNotAllowed, mustJSON(map[string]any{"error": "不支持的方法"}))
	}
}

// handleLogout 清会话。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		sessionsMu.Lock()
		delete(sessions, c.Value)
		sessionsMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
	})
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"ok": true}))
}

// ---- 模型目录刷新 ----

// refreshModels 拉上游模型目录并缓存。accountID 为空时自动选一个可用账号。
func (s *Server) refreshModels(ctx context.Context, accountID string) error {
	var acc *store.Account
	if accountID != "" {
		a, ok := s.st.Account(accountID)
		if !ok {
			return errStr("账号不存在")
		}
		acc = &a
	} else {
		acc = s.pl.Pick(nil)
		if acc == nil {
			return errNoAccount
		}
	}
	catalog, err := s.up.FetchCatalog(ctx, acc.Credential())
	if err != nil {
		s.recordAccountError(acc.ID, err)
		return err
	}
	return s.st.SaveModels(store.ModelsCache{
		Models:       catalog.Models,
		DefaultModel: catalog.DefaultModel,
		AccountID:    acc.ID,
	})
}

// ---- 用量累计 ----

// noteTokensByID 累计账号 token 用量。
func (s *Server) noteTokensByID(accountID string, prompt, output int64) {
	if accountID == "" {
		return
	}
	s.st.UpdateAccountDebounced(accountID, func(a *store.Account) bool {
		a.TotalTokens += prompt + output
		a.TotalMessages++
		return true
	})
}
