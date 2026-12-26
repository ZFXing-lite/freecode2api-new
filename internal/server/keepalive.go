package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/pool"
	"github.com/YG/fc2api/internal/proxy"
	"github.com/YG/fc2api/internal/store"
)

// keepalive.go 是账号保活与后台维护。
//
// 为什么要保活：
//   - refresh token 会随每次刷新轮换，长期不用的账号其 token 可能被上游判定失效
//   - 上游的会话有滑动过期（session.expiresAt 会因 get-session 而延后）
//   - 账号的日额度重置时间、云时长、存储占用都需要定期同步，否则调度用的是过期数据
//
// 设计要点：
//   - 按账号独立调度，不用「跑一轮遍历全部」：账号多时遍历会互相拖慢
//   - 单个账号失败不影响其他账号，且失败要记录（不能像之前那样静默 continue）
//   - 保活本身不占用号池的并发槽：它是维护流量，不该挤占业务请求
//   - 保活失败按错误语义处置：凭据失效直接停用，其余只记录不惩罚

// KeepaliveConfig 控制后台维护节奏。
type KeepaliveConfig struct {
	// Interval 是单个账号的保活周期。
	Interval time.Duration
	// SyncInterval 是用量/额度同步周期。
	SyncInterval time.Duration
	// ModelRefreshInterval 是模型目录刷新周期。
	ModelRefreshInterval time.Duration
	// Timeout 是单次保活请求超时。
	Timeout time.Duration
	// Concurrency 是同时进行的保活请求数上限（避免整池同一秒打满上游）。
	Concurrency int
}

// DefaultKeepaliveConfig 返回默认节奏。
//
// 6 小时保活一次是刻意的保守值：太密会被上游风控当成异常轮询，
// 太疏则滑动会话可能先过期。单账号每日 4 次，接近真人使用频率。
func DefaultKeepaliveConfig() KeepaliveConfig {
	return KeepaliveConfig{
		Interval:             6 * time.Hour,
		SyncInterval:         30 * time.Minute,
		ModelRefreshInterval: 15 * time.Minute,
		Timeout:              25 * time.Second,
		Concurrency:          3,
	}
}

// Maintainer 是后台维护器。
type Maintainer struct {
	st  *store.Store
	pl  *pool.Pool
	px  *proxy.Pool
	up  *freecode.Client
	cfg KeepaliveConfig
	log *slog.Logger

	mu      sync.Mutex
	lastRun map[string]time.Time // 账号 → 上次保活时间
	sem     chan struct{}

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// NewMaintainer 构造维护器。
func NewMaintainer(st *store.Store, pl *pool.Pool, px *proxy.Pool, up *freecode.Client, cfg KeepaliveConfig, logger *slog.Logger) *Maintainer {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 6 * time.Hour
	}
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = 30 * time.Minute
	}
	if cfg.ModelRefreshInterval <= 0 {
		cfg.ModelRefreshInterval = 15 * time.Minute
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 25 * time.Second
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 3
	}
	return &Maintainer{
		st:      st,
		pl:      pl,
		px:      px,
		up:      up,
		cfg:     cfg,
		log:     logger,
		lastRun: map[string]time.Time{},
		sem:     make(chan struct{}, cfg.Concurrency),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

// Start 启动后台维护。
func (m *Maintainer) Start() {
	go m.loop()
}

// Stop 停止并等待退出。
func (m *Maintainer) Stop() {
	m.stopOnce.Do(func() { close(m.stopCh) })
	select {
	case <-m.doneCh:
	case <-time.After(10 * time.Second):
	}
}

func (m *Maintainer) loop() {
	defer close(m.doneCh)
	// 保活按分钟级 tick 检查，实际间隔由每账号的 lastRun 控制，
	// 这样新增账号能尽快被保活，而不必等满一个完整周期。
	tick := time.NewTicker(time.Minute)
	syncTick := time.NewTicker(m.cfg.SyncInterval)
	modelTick := time.NewTicker(m.cfg.ModelRefreshInterval)
	defer tick.Stop()
	defer syncTick.Stop()
	defer modelTick.Stop()

	// 启动后先做一轮：丢弃已失效的账号，别让它们挂在池里装作可用。
	m.sweepKeepalive()
	m.syncAllUsage()
	m.refreshModels()

	for {
		select {
		case <-m.stopCh:
			return
		case <-tick.C:
			m.sweepKeepalive()
		case <-syncTick.C:
			m.syncAllUsage()
		case <-modelTick.C:
			m.refreshModels()
		}
	}
}

// sweepKeepalive 挑出到期的账号并发保活。
func (m *Maintainer) sweepKeepalive() {
	accounts := m.st.ActiveAccounts()
	now := time.Now()
	var due []store.Account
	m.mu.Lock()
	for _, a := range accounts {
		if last, ok := m.lastRun[a.ID]; ok && now.Sub(last) < m.cfg.Interval {
			continue
		}
		due = append(due, a)
	}
	m.mu.Unlock()

	for i := range due {
		select {
		case <-m.stopCh:
			return
		default:
		}
		acc := due[i]
		m.sem <- struct{}{}
		go func() {
			defer func() { <-m.sem }()
			m.keepaliveOne(acc)
		}()
	}
}

// keepaliveOne 对单个账号做一次保活。
//
// get-session 同时完成两件事：验证凭据仍然有效，以及向服务端登记设备
// （上游的滑动会话依赖这次调用）。成功后再顺带刷新用量。
func (m *Maintainer) keepaliveOne(acc store.Account) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout)
	defer cancel()

	user, err := m.up.Session(ctx, acc.Credential())
	if err != nil {
		m.handleKeepaliveError(acc, err)
		return
	}

	m.st.UpdateAccountDebounced(acc.ID, func(a *store.Account) bool {
		if user.UserID != "" {
			a.UserID = user.UserID
		}
		if user.Email != "" {
			a.Email = user.Email
		}
		// 保活成功说明凭据仍然有效：清掉错误台账，并解除因错误造成的停用。
		a.LastError = ""
		a.LastErrorCode = ""
		if a.Disabled && a.DisabledReason != "" {
			a.Disabled = false
			a.DisabledReason = ""
		}
		a.LastKeepaliveAt = time.Now().Unix()
		return true
	})

	// 顺带同步用量（失败不影响保活结论）。
	m.syncUsage(ctx, acc)
	m.markRan(acc.ID)
}

// handleKeepaliveError 按错误语义决定保活失败后的处置。
func (m *Maintainer) handleKeepaliveError(acc store.Account, err error) {
	m.markRan(acc.ID)

	var he *freecode.HTTPError
	isAuth := errors.As(err, &he) && he.Kind == freecode.KindAuth
	if isAuth {
		m.pl.Block(acc.ID, "保活失败，凭据失效: "+err.Error())
		m.log.Warn("账号保活失败，已停用", "account", acc.ID, "reason", err.Error())
		return
	}
	// 非凭据问题不惩罚账号，只记录，下一轮再试。
	m.st.UpdateAccountDebounced(acc.ID, func(a *store.Account) bool {
		a.LastError = "保活失败: " + err.Error()
		if errors.As(err, &he) {
			a.LastErrorCode = he.Code
		}
		return true
	})
	m.log.Debug("账号保活失败", "account", acc.ID, "err", err)
}

func (m *Maintainer) markRan(id string) {
	m.mu.Lock()
	m.lastRun[id] = time.Now()
	m.mu.Unlock()
}

// Forgettable 让已删除账号不占调度表。
func (m *Maintainer) forget(id string) {
	m.mu.Lock()
	delete(m.lastRun, id)
	m.mu.Unlock()
}

// syncAllUsage 同步全部账号的用量。
func (m *Maintainer) syncAllUsage() {
	for _, acc := range m.st.ActiveAccounts() {
		select {
		case <-m.stopCh:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout)
		m.syncUsage(ctx, acc)
		cancel()
	}
}

// syncUsage 同步单个账号的额度比例与重置时间。
func (m *Maintainer) syncUsage(ctx context.Context, acc store.Account) {
	usage, err := m.up.Usage(ctx, acc.Credential())
	if err != nil {
		return
	}
	m.st.UpdateAccountDebounced(acc.ID, func(a *store.Account) bool {
		applyUsage(a, usage)
		return true
	})
}

// refreshModels 刷新模型目录（失败静默，沿用旧缓存）。
func (m *Maintainer) refreshModels() {
	acc := m.pl.Pick(nil)
	if acc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout)
	defer cancel()
	catalog, err := m.up.FetchCatalog(ctx, acc.Credential())
	if err != nil {
		m.log.Debug("模型目录刷新失败", "err", err)
		return
	}
	_ = m.st.SaveModels(store.ModelsCache{
		Models:       catalog.Models,
		DefaultModel: catalog.DefaultModel,
		AccountID:    acc.ID,
	})
}

// KeepaliveNow 立刻对全部账号做一次保活（控制台手动触发）。
func (m *Maintainer) KeepaliveNow() {
	m.mu.Lock()
	m.lastRun = map[string]time.Time{}
	m.mu.Unlock()
	m.sweepKeepalive()
}

// KeptAliveRecently 报告账号最近一次保活距今多久。
func (m *Maintainer) KeptAliveRecently(id string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.lastRun[id]
	if !ok {
		return 0, false
	}
	return time.Since(last), true
}
