package server

import (
	_ "embed"
	"net/http"
	"strings"
)

// console.go 提供内嵌控制台。
//
// 控制台是单文件 HTML + 内联 CSS/JS：无构建步骤、无外部 CDN，
// 拿到二进制就能管号池。所有数据都来自 /api/* 接口。

//go:embed web/index.html
var consoleHTML []byte

func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// 只接管控制台路径，其余 404（避免吞掉 /v1 的拼写错误）
	switch path {
	case "/", "/admin", "/admin/", "/index.html":
	default:
		if !strings.HasPrefix(path, "/js/") && !strings.HasPrefix(path, "/css/") {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	// 严格 CSP：不允许内联脚本执行以外的来源，阻断供应链注入。
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; connect-src 'self'; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(consoleHTML)
}
