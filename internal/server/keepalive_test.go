package server

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/pool"
	"github.com/YG/fc2api/internal/proxy"
	"github.com/YG/fc2api/internal/store"
)

func newMaintainer(t *testing.T) (*Maintainer, *store.Store, *pool.Pool) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"), nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	pl := pool.New(st)
	px := proxy.New(nil)
	up := freecode.NewClient("h1_test")
	cfg := DefaultKeepaliveConfig()
	m := NewMaintainer(st, pl, px, up, cfg, nil)
	return m, st, pl
}

func addTestAccount(t *testing.T, st *store.Store) store.Account {
	t.Helper()
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		t.Fatalf("GenerateJWK: %v", err)
	}
	acc, _, err := st.AddAccount(store.Account{
		RefreshToken: "rt-test",
		JWK:          jwk,
		DeviceSalt:   "salt",
		InstallID:    "h1_" + store.RandomToken(32),
	})
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	return acc
}

func TestMaintainerSchedulesDueAccounts(t *testing.T) {
	m, st, _ := newMaintainer(t)
	addTestAccount(t, st)

	// 未跑过 → 应视为到期
	m.mu.Lock()
	_, ran := m.lastRun["x"]
	m.mu.Unlock()
	if ran {
		t.Fatal("初始不应有保活记录")
	}

	// markRan 之后在周期内不应再次到期
	m.markRan("acc_x")
	m.mu.Lock()
	last := m.lastRun["acc_x"]
	m.mu.Unlock()
	if time.Since(last) > time.Minute {
		t.Fatal("记录时间不符")
	}
	if d, ok := m.KeptAliveRecently("acc_x"); !ok || d > time.Minute {
		t.Fatal("KeptAliveRecently 应报告刚执行过")
	}
}

func TestForgetRemovesSchedulingState(t *testing.T) {
	m, _, _ := newMaintainer(t)
	m.markRan("acc_gone")
	m.forget("acc_gone")
	if _, ok := m.KeptAliveRecently("acc_gone"); ok {
		t.Fatal("forget 后不应再有记录")
	}
}

func TestDefaultKeepaliveConfigSane(t *testing.T) {
	cfg := DefaultKeepaliveConfig()
	if cfg.Interval < time.Hour {
		t.Fatalf("保活间隔过密会被风控: %v", cfg.Interval)
	}
	if cfg.Interval > 24*time.Hour {
		t.Fatalf("保活间隔过疏会导致会话先过期: %v", cfg.Interval)
	}
	if cfg.Concurrency <= 0 {
		t.Fatal("并发上限必须为正")
	}
	if cfg.Timeout <= 0 {
		t.Fatal("超时必须为正")
	}
}

func TestNewMaintainerFillsDefaults(t *testing.T) {
	st, _ := store.Open(filepath.Join(t.TempDir(), "s.json"), nil)
	defer st.Close()
	m := NewMaintainer(st, pool.New(st), proxy.New(nil), freecode.NewClient("h1_t"), KeepaliveConfig{}, nil)
	if m.cfg.Interval != DefaultKeepaliveConfig().Interval {
		t.Fatal("零值配置应补默认间隔")
	}
	if m.cfg.Concurrency <= 0 {
		t.Fatal("零值配置应补默认并发")
	}
}

func TestKeepaliveErrorDoesNotDisableOnTransient(t *testing.T) {
	m, st, pl := newMaintainer(t)
	acc := addTestAccount(t, st)

	// 传输层错误（连不上）：不应停用账号
	transient := freecode.NewUpstreamError("network_unavailable", "dial failed", freecode.KindTransient, 502)
	m.handleKeepaliveError(acc, transient)

	got, _ := st.Account(acc.ID)
	if got.Disabled {
		t.Fatal("传输层失败不应停用账号")
	}
	if got.LastError == "" {
		t.Fatal("应记录保活失败原因")
	}
	// 不应进入冷却（保活失败不惩罚业务调度）
	if left, _, _ := pl.Status(acc.ID); left > 0 {
		t.Fatalf("保活失败不应让账号进入业务冷却: %v", left)
	}
}

func TestKeepaliveErrorDisablesOnAuthFailure(t *testing.T) {
	m, st, _ := newMaintainer(t)
	acc := addTestAccount(t, st)

	authErr := freecode.NewUpstreamError("authentication_required", "sign in", freecode.KindAuth, 401)
	m.handleKeepaliveError(acc, authErr)

	got, _ := st.Account(acc.ID)
	if !got.Disabled {
		t.Fatal("凭据失效应停用账号")
	}
	if got.DisabledReason == "" {
		t.Fatal("应记录停用原因")
	}
}

func TestKeepaliveErrorMarksRanToAvoidHotLoop(t *testing.T) {
	m, st, _ := newMaintainer(t)
	acc := addTestAccount(t, st)
	authErr := freecode.NewUpstreamError("authentication_required", "x", freecode.KindAuth, 401)
	m.handleKeepaliveError(acc, authErr)
	if _, ok := m.KeptAliveRecently(acc.ID); !ok {
		t.Fatal("失败也应记录执行时间，否则会热循环重试")
	}
}

func TestMaintainerStartStop(t *testing.T) {
	m, _, _ := newMaintainer(t)
	m.Start()
	done := make(chan struct{})
	go func() {
		m.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop 应在超时内返回")
	}
	// 重复 Stop 不应 panic
	m.Stop()
}
