// Command fc2api 是 freecode.sh 上游的 OpenAI / Anthropic / Gemini 兼容网关。
//
// 用法：
//
//	fc2api                      # 默认监听 127.0.0.1:10088
//	fc2api -port 8080           # 换端口
//	fc2api -host 0.0.0.0        # 对外监听（必须设管理口令）
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/pool"
	"github.com/YG/fc2api/internal/proxy"
	"github.com/YG/fc2api/internal/server"
	"github.com/YG/fc2api/internal/store"
)

// 版本号（构建时可 -ldflags 覆盖）。
var version = "1.0.0"

func main() {
	cfg := server.DefaultConfig()

	var (
		showVersion = flag.Bool("version", false, "打印版本并退出")
		dataPath    = flag.String("data", "", "状态文件路径")
		adminPW     = flag.String("admin-password", "", "管理口令")
		host        = flag.String("host", "", "监听地址")
		port        = flag.Int("port", 0, "监听端口")
		proxies     = flag.String("proxies", "", "出口代理池（逗号/换行分隔）")
		proxiesFile = flag.String("proxies-file", "", "出口代理池文件")
		allowIns    = flag.Bool("allow-insecure", false, "允许非回环监听且不设管理口令")
		retries     = flag.Int("max-retries", 0, "单请求最多换号次数")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("fc2api %s\n", version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	// ---- 配置：命令行 > 环境变量 > 默认值 ----
	if *host != "" {
		cfg.Host = *host
	} else if v := os.Getenv("FREECODE2API_HOST"); v != "" {
		cfg.Host = v
	}
	if *port > 0 {
		cfg.Port = *port
	} else if v := os.Getenv("FREECODE2API_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			cfg.Port = p
		}
	}
	if *retries > 0 {
		cfg.MaxAccountRetries = *retries
	} else if v := os.Getenv("FREECODE2API_MAX_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.MaxAccountRetries = n
		}
	}
	if *allowIns || os.Getenv("FREECODE2API_ALLOW_INSECURE") == "1" || os.Getenv("FREECODE2API_ALLOW_INSECURE") == "true" {
		cfg.AllowInsecure = true
	}
	if os.Getenv("FREECODE2API_TRUST_PROXY") == "1" || os.Getenv("FREECODE2API_TRUST_PROXY") == "true" {
		cfg.TrustedProxyHeader = true
	}
	if v := os.Getenv("FREECODE2API_REQUEST_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > time.Second {
			cfg.RequestTimeout = d
		}
	}

	statePath := *dataPath
	if statePath == "" {
		statePath = os.Getenv("FREECODE2API_DATA_PATH")
	}
	if statePath == "" {
		exe, err := os.Executable()
		if err == nil {
			statePath = filepath.Join(filepath.Dir(exe), "freecode2api-data.json")
		} else {
			statePath = "freecode2api-data.json"
		}
	}

	password := *adminPW
	if password == "" {
		password = os.Getenv("FREECODE2API_ADMIN_PASSWORD")
	}
	stateKey := os.Getenv("FREECODE2API_STATE_KEY")

	// 安全闸门：对外监听必须有管理口令（否则谁都能管你的号池）。
	loopbackOnly := isLoopbackHost(cfg.Host)
	if !loopbackOnly && password == "" && !cfg.AllowInsecure {
		// 允许口令已存在状态文件里的情况
		hasStored := false
		if raw, err := os.ReadFile(statePath); err == nil && strings.Contains(string(raw), `"adminHash": "`) {
			hasStored = !strings.Contains(string(raw), `"adminHash": ""`)
		}
		if !hasStored {
			slog.Error("对外监听但没有管理口令：请设置 FREECODE2API_ADMIN_PASSWORD，或显式加 -allow-insecure",
				"host", cfg.Host)
			os.Exit(2)
		}
	}

	// ---- 存储 ----
	cipher, err := store.NewCipher(stateKey)
	if err != nil {
		slog.Error("状态加密口令无效", "err", err)
		os.Exit(2)
	}
	if cipher == nil {
		slog.Warn("未设置 FREECODE2API_STATE_KEY：refresh token 以明文落盘。生产环境建议设置该口令。")
	}
	st, err := store.Open(statePath, cipher)
	if err != nil {
		slog.Error("打开状态文件失败", "path", statePath, "err", err)
		os.Exit(2)
	}
	defer st.Close()

	if password != "" && st.AdminHash() == "" {
		if err := st.SetAdminPassword(password); err != nil {
			slog.Error("写入管理口令失败", "err", err)
			os.Exit(2)
		}
		slog.Info("已设置管理口令（存哈希）")
	}

	// ---- 出口池 ----
	proxyInput := *proxies
	if proxyInput == "" {
		proxyInput = os.Getenv("FREECODE2API_PROXIES")
	}
	if proxyInput == "" {
		f := *proxiesFile
		if f == "" {
			f = os.Getenv("FREECODE2API_PROXIES_FILE")
		}
		if f != "" {
			if raw, err := os.ReadFile(f); err == nil {
				proxyInput = string(raw)
			} else {
				slog.Error("读取出口代理文件失败", "path", f, "err", err)
			}
		}
	}
	var exits []*proxy.Exit
	if strings.TrimSpace(proxyInput) != "" {
		parsed, err := proxy.ParseList(proxyInput)
		if err != nil {
			slog.Error("出口代理池解析失败", "err", err)
			os.Exit(2)
		}
		exits = parsed
		slog.Info("出口代理池已加载", "count", len(exits))
	}
	px := proxy.New(exits)
	px.Retired = st.IsRetired
	px.OnRetire = func(key string) {
		if err := st.RetireExit(key); err != nil {
			slog.Warn("记录死出口失败", "exit", key, "err", err)
		}
	}

	// ---- 上游客户端 ----
	installID := freecode.InstallID(statePath)
	up := freecode.NewClient(installID)
	if v := os.Getenv("FREECODE2API_CLIENT_VERSION"); v != "" {
		up.SetVersion(v)
	}
	up.AuthOrigin = envOr("FREECODE2API_AUTH_URL", up.AuthOrigin)
	up.APIOrigin = envOr("FREECODE2API_API_URL", up.APIOrigin)

	// 账号凭据轮换时回写状态文件
	up.OnRefresh = func(accountID, refreshToken, accessToken string, expiresAt time.Time) {
		st.UpdateAccountDebounced(accountID, func(a *store.Account) bool {
			if a.RefreshToken != refreshToken {
				a.RefreshToken = refreshToken
				return true
			}
			return false
		})
	}
	// 按账号绑出口
	up.HTTPFor = func(accountID string) *http.Client {
		acc, ok := st.Account(accountID)
		if !ok || acc.Proxy == "" {
			return nil
		}
		return px.Client(acc.Proxy)
	}
	// 按账号派生设备身份
	up.ProfileFor = func(accountID string) *freecode.Profile {
		acc, ok := st.Account(accountID)
		if !ok {
			return nil
		}
		return acc.Profile()
	}

	// 启动时跟进上游版本（失败不阻断，用内置默认版本）
	{
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if v, err := up.RefreshVersion(ctx); err != nil {
			slog.Warn("跟进上游版本失败，沿用内置版本", "version", v, "err", err)
		} else {
			slog.Info("上游客户端版本", "version", v)
		}
		cancel()
	}

	// ---- 号池与服务 ----
	pl := pool.New(st)
	srv := server.New(cfg, st, pl, px, up, logger)

	// ---- 后台维护（保活 / 用量同步 / 模型刷新）----
	kaCfg := server.DefaultKeepaliveConfig()
	if v := os.Getenv("FREECODE2API_KEEPALIVE_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Minute {
			kaCfg.Interval = d
		}
	}
	if v := os.Getenv("FREECODE2API_SYNC_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 30*time.Second {
			kaCfg.SyncInterval = d
		}
	}
	maintainer := server.NewMaintainer(st, pl, px, up, kaCfg, logger)
	srv.SetMaintainer(maintainer)
	maintainer.Start()

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		// 不设 WriteTimeout：流式响应可能跑很久
		IdleTimeout: 120 * time.Second,
		BaseContext: func(net.Listener) context.Context { return context.Background() },
	}

	slog.Info("FreeCode2API 已启动",
		"addr", addr,
		"version", version,
		"identity", up.IdentityQuality(),
		"accounts", st.Accounts(),
		"state", statePath,
		"console", fmt.Sprintf("http://%s/", displayAddr(cfg.Host, cfg.Port)),
		"keepalive", kaCfg.Interval.String(),
	)

	// ---- 优雅退出 ----
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		slog.Error("HTTP 服务异常退出", "err", err)
	case sig := <-sigCh:
		slog.Info("收到退出信号，正在收尾", "signal", sig.String())
	}

	maintainer.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if err := st.Close(); err != nil {
		slog.Warn("关闭状态文件失败", "err", err)
	}
	slog.Info("已退出")
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

func isLoopbackHost(h string) bool {
	switch h {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	}
	return false
}

func displayAddr(host string, port int) string {
	if host == "0.0.0.0" || host == "::" || host == "" {
		return fmt.Sprintf("127.0.0.1:%d", port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}
