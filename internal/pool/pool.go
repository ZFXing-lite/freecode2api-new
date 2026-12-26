// Package pool 是号池调度层：轮询选号、冷却退避、失败换号、并发闸门。
//
// 设计要点：
//   - 选号时避开冷却中/停用/并发已满的账号，优先选最久未用的（平摊日额度）
//   - 冷却不是封号：只有当上游明确说凭据失效才停用账号
//   - 每账号一个并发闸门，避免触发 model_account_concurrency_limited
//   - 一次请求内不重复选同一个账号（除非上游错误语义允许原地重试）
package pool

import (
	"sort"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/store"
)

// accountState 是号池内的运行期状态（不持久化）。
type accountState struct {
	inflight    int
	cooldownTil time.Time
	reason      string
	lastPickAt  time.Time
}

// Pool 管理账号选择。
type Pool struct {
	st *store.Store

	mu     sync.Mutex
	states map[string]*accountState
	rr     int
}

// New 构造号池。
func New(st *store.Store) *Pool {
	return &Pool{st: st, states: map[string]*accountState{}}
}

func (p *Pool) state(id string) *accountState {
	s := p.states[id]
	if s == nil {
		s = &accountState{}
		p.states[id] = s
	}
	return s
}

// Pick 选一个可用账号（不占并发槽）。exclude 里的账号会被跳过。
func (p *Pool) Pick(exclude map[string]bool) *store.Account {
	return p.PickSkipping(exclude, nil)
}

// PickSkipping 选账号，skip 返回 true 的账号跳过（如出口已判死）。
//
// 只做选择、不占并发槽。需要「选中即占槽」的调用方用 AcquirePick，
// 否则在 Pick 与 Acquire 之间并发会挤进超过上限的请求。
func (p *Pool) PickSkipping(exclude map[string]bool, skip func(a *store.Account) bool) *store.Account {
	a, _ := p.pickLocked(exclude, skip, false)
	return a
}

// AcquirePick 原子地完成「选号 + 占并发槽」，返回账号与释放函数。
//
// 这是号池并发控制的正确入口：选号与占槽在同一把锁内完成，
// 并发请求不会挤爆上游的 model_account_concurrency_limited。
func (p *Pool) AcquirePick(exclude map[string]bool, skip func(a *store.Account) bool) (*store.Account, func()) {
	a, release := p.pickLocked(exclude, skip, true)
	if a == nil {
		return nil, func() {}
	}
	return a, release
}

// pickLocked 在写锁内完成选号（可选占槽）。
func (p *Pool) pickLocked(exclude map[string]bool, skip func(a *store.Account) bool, reserve bool) (*store.Account, func()) {
	accounts := p.st.ActiveAccounts()
	if len(accounts) == 0 {
		return nil, func() {}
	}
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()

	// 第一轮：完全健康（不在冷却、未满并发）。
	type cand struct {
		acc      *store.Account
		lastPick time.Time
	}
	var healthy []cand
	var cooling []cand
	var saturated []cand
	for i := range accounts {
		a := &accounts[i]
		if exclude != nil && exclude[a.ID] {
			continue
		}
		if skip != nil && skip(a) {
			continue
		}
		st := p.state(a.ID)
		// 并发已满与冷却必须分开：并发满时抢着再派只会撞上游并发上限，
		// 冷却中才是「等一下还有救」。混在一起会让并发闸门形同虚设。
		if st.inflight >= a.ConcurrencyLimit() {
			saturated = append(saturated, cand{a, st.lastPickAt})
			continue
		}
		if st.cooldownTil.After(now) {
			cooling = append(cooling, cand{a, st.lastPickAt})
			continue
		}
		healthy = append(healthy, cand{a, st.lastPickAt})
	}

	pick := func(list []cand) *store.Account {
		if len(list) == 0 {
			return nil
		}
		// 最久未选的优先：日额度是平的，均匀摊开才用得久。
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].lastPick.Before(list[j].lastPick)
		})
		return list[0].acc
	}

	if a := pick(healthy); a != nil {
		st := p.state(a.ID)
		st.lastPickAt = now
		if reserve {
			st.inflight++
		}
		return a, p.releaseFunc(a.ID)
	}
	// 第二轮：没有健康账号时，退到「冷却中」的账号里挑最早解冻的。
	// 这是为了让单账号池不至于完全空转，但仍受并发上限约束。
	if reserve && len(saturated) > 0 && len(cooling) == 0 {
		// 仅剩并发已满的账号：占槽语义下必须返回空，
		// 否则就是硬闯上游并发上限。
		return nil, func() {}
	}
	var fallback []cand
	for _, c := range cooling {
		if c.acc.Disabled {
			continue
		}
		fallback = append(fallback, c)
	}
	if len(fallback) == 0 {
		return nil, func() {}
	}
	sort.SliceStable(fallback, func(i, j int) bool {
		si := p.state(fallback[i].acc.ID)
		sj := p.state(fallback[j].acc.ID)
		return si.cooldownTil.Before(sj.cooldownTil)
	})
	a := fallback[0].acc
	st := p.state(a.ID)
	st.lastPickAt = now
	if reserve {
		st.inflight++
	}
	return a, p.releaseFunc(a.ID)
}

// releaseFunc 生成幂等的释放函数（重复调用只减一次）。
func (p *Pool) releaseFunc(id string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if s := p.states[id]; s != nil && s.inflight > 0 {
				s.inflight--
			}
			p.mu.Unlock()
		})
	}
}

// PickByID 尝试选出指定账号（客户端指定 model 前缀时用）。
func (p *Pool) PickByID(id string, exclude map[string]bool) *store.Account {
	if exclude != nil && exclude[id] {
		return nil
	}
	acc, ok := p.st.Account(id)
	if !ok || !acc.Ready() {
		return nil
	}
	return &acc
}

// Acquire 占用一个并发槽位。返回释放函数。
func (p *Pool) Acquire(id string) func() {
	p.mu.Lock()
	st := p.state(id)
	st.inflight++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if s := p.states[id]; s != nil && s.inflight > 0 {
				s.inflight--
			}
			p.mu.Unlock()
		})
	}
}

// Cooldown 让账号冷却一段时间。
func (p *Pool) Cooldown(id string, d time.Duration, reason string) {
	if d <= 0 {
		d = 15 * time.Second
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state(id)
	until := time.Now().Add(d)
	if until.After(st.cooldownTil) {
		st.cooldownTil = until
	}
	st.reason = reason
}

// Block 停用账号（凭据失效这类需要人工介入的情况）。
func (p *Pool) Block(id, reason string) {
	_ = p.st.UpdateAccount(id, func(a *store.Account) bool {
		if a.Disabled && a.DisabledReason == reason {
			return false
		}
		a.Disabled = true
		a.DisabledReason = reason
		a.LastError = reason
		return true
	})
}

// Note 记录错误但不禁用账号。
func (p *Pool) Note(id, reason, code string) {
	_ = p.st.UpdateAccount(id, func(a *store.Account) bool {
		a.LastError = reason
		a.LastErrorCode = code
		a.FailureCount++
		return true
	})
}

// OK 记录成功并清空错误状态与冷却。
func (p *Pool) OK(id string) {
	p.mu.Lock()
	if s := p.states[id]; s != nil {
		s.cooldownTil = time.Time{}
		s.reason = ""
	}
	p.mu.Unlock()
	p.st.UpdateAccountDebounced(id, func(a *store.Account) bool {
		a.LastError = ""
		a.LastErrorCode = ""
		a.SuccessCount++
		a.LastSuccessAt = time.Now().Unix()
		return true
	})
}

// Reset 手动清除冷却与停用标记。
func (p *Pool) Reset(id string) {
	p.mu.Lock()
	if s := p.states[id]; s != nil {
		s.cooldownTil = time.Time{}
		s.reason = ""
		s.inflight = 0
	}
	p.mu.Unlock()
	_ = p.st.UpdateAccount(id, func(a *store.Account) bool {
		a.Disabled = false
		a.DisabledReason = ""
		a.LastError = ""
		a.LastErrorCode = ""
		return true
	})
}

// Status 返回账号运行期状态。
func (p *Pool) Status(id string) (cooldownLeft time.Duration, inflight int, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.states[id]
	if s == nil {
		return 0, 0, ""
	}
	left := time.Until(s.cooldownTil)
	if left < 0 {
		left = 0
	}
	return left, s.inflight, s.reason
}

// Stats 汇总号池健康度。
type Stats struct {
	Total     int
	Available int
	Cooling   int
	Disabled  int
}

// Stats 计算号池统计。
func (p *Pool) Stats() Stats {
	accounts := p.st.Accounts()
	var s Stats
	s.Total = len(accounts)
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range accounts {
		a := &accounts[i]
		if a.Disabled {
			s.Disabled++
			continue
		}
		st := p.state(a.ID)
		if st.cooldownTil.After(now) {
			s.Cooling++
			continue
		}
		s.Available++
	}
	return s
}

// Invalidate 丢掉某账号的缓存状态（删除账号时）。
func (p *Pool) Invalidate(id string) {
	p.mu.Lock()
	delete(p.states, id)
	p.mu.Unlock()
}
