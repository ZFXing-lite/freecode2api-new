package pool

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/store"
)

func newPool(t *testing.T, n int) (*Pool, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"), nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for i := 0; i < n; i++ {
		jwk, _ := freecode.GenerateJWK()
		if _, _, err := st.AddAccount(store.Account{
			RefreshToken: "rt-" + string(rune('a'+i)),
			JWK:          jwk,
			DeviceSalt:   "salt",
		}); err != nil {
			t.Fatalf("AddAccount: %v", err)
		}
	}
	return New(st), st
}

func TestPickReturnsAccount(t *testing.T) {
	pl, _ := newPool(t, 1)
	acc := pl.Pick(nil)
	if acc == nil {
		t.Fatal("应选出账号")
	}
	if !acc.Ready() {
		t.Fatal("选出的账号应可用")
	}
}

func TestPickEmptyPool(t *testing.T) {
	pl, _ := newPool(t, 0)
	if acc := pl.Pick(nil); acc != nil {
		t.Fatal("空池应返回 nil")
	}
}

func TestPickExcludesTried(t *testing.T) {
	pl, _ := newPool(t, 2)
	first := pl.Pick(nil)
	if first == nil {
		t.Fatal("首次应选出账号")
	}
	second := pl.Pick(map[string]bool{first.ID: true})
	if second == nil {
		t.Fatal("第二个账号应可选")
	}
	if second.ID == first.ID {
		t.Fatal("已试过的账号不应被重复选出")
	}
	if third := pl.Pick(map[string]bool{first.ID: true, second.ID: true}); third != nil {
		t.Fatal("全部试过后应返回 nil")
	}
}

func TestCooldownHidesAccount(t *testing.T) {
	pl, _ := newPool(t, 1)
	acc := pl.Pick(nil)
	pl.Cooldown(acc.ID, time.Minute, "rate_limited")

	left, _, reason := pl.Status(acc.ID)
	if left <= 0 {
		t.Fatal("应处于冷却中")
	}
	if reason != "rate_limited" {
		t.Fatalf("冷却原因不符: %s", reason)
	}
	// 只有一个号且冷却中：退回冷却队列，仍能选出（不空转）
	if got := pl.Pick(nil); got == nil {
		t.Fatal("全部冷却时应退回冷却队列而不是返回 nil")
	}
	st := pl.Stats()
	if st.Cooling != 1 || st.Available != 0 {
		t.Fatalf("统计不符: %+v", st)
	}
}

func TestResetClearsCooldown(t *testing.T) {
	pl, _ := newPool(t, 1)
	acc := pl.Pick(nil)
	pl.Cooldown(acc.ID, time.Minute, "x")
	pl.Reset(acc.ID)
	left, inflight, _ := pl.Status(acc.ID)
	if left != 0 || inflight != 0 {
		t.Fatalf("重置后应清空: left=%v inflight=%d", left, inflight)
	}
	if st := pl.Stats(); st.Available != 1 {
		t.Fatalf("重置后应可用: %+v", st)
	}
}

func TestBlockDisablesAccount(t *testing.T) {
	pl, st := newPool(t, 2)
	acc := pl.Pick(nil)
	pl.Block(acc.ID, "凭据失效")

	got, _ := st.Account(acc.ID)
	if !got.Disabled {
		t.Fatal("应被停用")
	}
	if got.DisabledReason == "" {
		t.Fatal("应记录停用原因")
	}
	// 停用后不再被选中
	for i := 0; i < 5; i++ {
		picked := pl.Pick(nil)
		if picked == nil {
			t.Fatal("另一个账号仍应可选")
		}
		if picked.ID == acc.ID {
			t.Fatal("停用账号不应被选中")
		}
	}
	stats := pl.Stats()
	if stats.Disabled != 1 || stats.Available != 1 {
		t.Fatalf("统计不符: %+v", stats)
	}
}

func TestAcquireRespectsConcurrencyLimit(t *testing.T) {
	pl, st := newPool(t, 1)
	acc := pl.Pick(nil)
	// 默认上限 2
	r1 := pl.Acquire(acc.ID)
	r2 := pl.Acquire(acc.ID)
	_, inflight, _ := pl.Status(acc.ID)
	if inflight != 2 {
		t.Fatalf("并发应为 2，实际 %d", inflight)
	}
	// 满并发后不应再选出该账号（池里只有它 → 退回冷却队列，但 inflight 已满）
	_ = st.UpdateAccount(acc.ID, func(a *store.Account) bool { a.MaxConcurrent = 1; return true })
	r1()
	r2()
	_, inflight, _ = pl.Status(acc.ID)
	if inflight != 0 {
		t.Fatalf("释放后并发应归零，实际 %d", inflight)
	}
}

func TestAcquireReleaseIdempotent(t *testing.T) {
	pl, _ := newPool(t, 1)
	acc := pl.Pick(nil)
	release := pl.Acquire(acc.ID)
	release()
	release() // 重复释放不应负数
	_, inflight, _ := pl.Status(acc.ID)
	if inflight != 0 {
		t.Fatalf("重复释放后并发应为 0，实际 %d", inflight)
	}
}

func TestConcurrentPickNoDuplicateInflight(t *testing.T) {
	pl, _ := newPool(t, 8)
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acc := pl.Pick(nil)
			if acc == nil {
				return
			}
			mu.Lock()
			seen[acc.ID]++
			mu.Unlock()
			release := pl.Acquire(acc.ID)
			release()
		}()
	}
	wg.Wait()
	if len(seen) == 0 {
		t.Fatal("并发选号应至少选中一个账号")
	}
	for _, a := range pl.st.Accounts() {
		_, inflight, _ := pl.Status(a.ID)
		if inflight != 0 {
			t.Fatalf("账号 %s 残留并发 %d", a.ID, inflight)
		}
	}
}

func TestNoteAndOKBookkeeping(t *testing.T) {
	pl, st := newPool(t, 1)
	acc := pl.Pick(nil)
	pl.Note(acc.ID, "上游限流", "rate_limit")
	got, _ := st.Account(acc.ID)
	if got.LastError != "上游限流" || got.LastErrorCode != "rate_limit" {
		t.Fatalf("错误台账不符: %+v", got)
	}
	if got.FailureCount != 1 {
		t.Fatalf("失败计数不符: %d", got.FailureCount)
	}
	pl.OK(acc.ID)
	got, _ = st.Account(acc.ID)
	if got.LastError != "" || got.LastErrorCode != "" {
		t.Fatal("成功后应清空错误")
	}
	if got.SuccessCount != 1 {
		t.Fatalf("成功计数不符: %d", got.SuccessCount)
	}
}

func TestPickSkippingHonorsSkip(t *testing.T) {
	pl, _ := newPool(t, 2)
	acc := pl.Pick(nil)
	skipped := map[string]bool{acc.ID: true}
	for i := 0; i < 5; i++ {
		got := pl.PickSkipping(nil, func(a *store.Account) bool { return skipped[a.ID] })
		if got == nil {
			t.Fatal("应选出未被 skip 的账号")
		}
		if skipped[got.ID] {
			t.Fatalf("skip 的账号被选中: %s", got.ID)
		}
	}
}

func TestInvalidateRemovesState(t *testing.T) {
	pl, _ := newPool(t, 1)
	acc := pl.Pick(nil)
	pl.Cooldown(acc.ID, time.Minute, "x")
	pl.Invalidate(acc.ID)
	left, inflight, _ := pl.Status(acc.ID)
	if left != 0 || inflight != 0 {
		t.Fatal("Invalidate 应清空运行期状态")
	}
}

func TestAcquirePickEnforcesConcurrencyAtomically(t *testing.T) {
	pl, st := newPool(t, 1)
	acc := pl.Pick(nil)
	_ = st.UpdateAccount(acc.ID, func(a *store.Account) bool { a.MaxConcurrent = 1; return true })

	// 上限 1：第一个占槽成功，第二个在释放前不应再拿到该账号
	a1, r1 := pl.AcquirePick(nil, nil)
	if a1 == nil {
		t.Fatal("首个请求应拿到账号")
	}
	// 池里只有一个号且已满并发：应返回 nil（不挤爆上游）
	a2, r2 := pl.AcquirePick(nil, nil)
	if a2 != nil {
		t.Fatalf("并发已满不应再分配账号，实际 %s", a2.ID)
	}
	r2()

	r1()
	a3, r3 := pl.AcquirePick(nil, nil)
	if a3 == nil {
		t.Fatal("释放后应可再次分配")
	}
	r3()

	_, inflight, _ := pl.Status(acc.ID)
	if inflight != 0 {
		t.Fatalf("全部释放后并发应为 0，实际 %d", inflight)
	}
}

func TestAcquirePickConcurrentNeverExceedsLimit(t *testing.T) {
	pl, _ := newPool(t, 3)
	const limit = 2
	const workers = 200

	var mu sync.Mutex
	active := 0
	maxSeen := 0
	var wg sync.WaitGroup
	var acquired int

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acc, release := pl.AcquirePick(nil, nil)
			if acc == nil {
				return
			}
			defer release()
			mu.Lock()
			acquired++
			active++
			if active > maxSeen {
				maxSeen = active
			}
			mu.Unlock()

			time.Sleep(2 * time.Millisecond)

			mu.Lock()
			active--
			mu.Unlock()
		}()
	}
	wg.Wait()

	if acquired == 0 {
		t.Fatal("应有请求成功占槽")
	}
	// 每账号上限 2、3 个账号 → 全局最多 6 路并发
	if maxSeen > limit*3 {
		t.Fatalf("并发峰值 %d 超过上限 %d", maxSeen, limit*3)
	}
	for _, a := range pl.st.Accounts() {
		_, inflight, _ := pl.Status(a.ID)
		if inflight != 0 {
			t.Fatalf("账号 %s 残留并发 %d", a.ID, inflight)
		}
	}
}

func TestReleaseIdempotent(t *testing.T) {
	pl, _ := newPool(t, 1)
	_, release := pl.AcquirePick(nil, nil)
	release()
	release()
	release()
	for _, a := range pl.st.Accounts() {
		_, inflight, _ := pl.Status(a.ID)
		if inflight < 0 {
			t.Fatalf("重复释放导致并发为负: %d", inflight)
		}
	}
}
