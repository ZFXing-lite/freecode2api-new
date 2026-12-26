package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YG/fc2api/internal/freecode"
)

func newTestStore(t *testing.T, withCipher bool) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	var enc *Cipher
	var err error
	if withCipher {
		enc, err = NewCipher("a-very-strong-password-123")
		if err != nil {
			t.Fatalf("NewCipher: %v", err)
		}
	}
	st, err := Open(path, enc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

func testAccount(t *testing.T) Account {
	t.Helper()
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		t.Fatalf("GenerateJWK: %v", err)
	}
	return Account{RefreshToken: "rt-secret-value", JWK: jwk, DeviceSalt: "salt1"}
}

func TestAddAndPersistAccount(t *testing.T) {
	st, path := newTestStore(t, false)
	acc, created, err := st.AddAccount(testAccount(t))
	if err != nil || !created {
		t.Fatalf("AddAccount: %v created=%v", err, created)
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取状态文件: %v", err)
	}
	if !strings.Contains(string(raw), "rt-secret-value") {
		t.Fatal("明文模式下应写入明文 token")
	}

	// 重新打开验证持久化
	enc, _ := NewCipher("")
	st2, err := Open(path, enc)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	defer st2.Close()
	got, ok := st2.Account(acc.ID)
	if !ok {
		t.Fatal("账号未持久化")
	}
	if got.RefreshToken != "rt-secret-value" {
		t.Fatalf("token 不一致: %s", got.RefreshToken)
	}
	if got.JWK == nil || !got.JWK.Valid() {
		t.Fatal("JWK 未正确持久化")
	}
}

func TestDuplicateRefreshTokenRejected(t *testing.T) {
	st, _ := newTestStore(t, false)
	a := testAccount(t)
	if _, created, err := st.AddAccount(a); err != nil || !created {
		t.Fatalf("首次入池失败: %v", err)
	}
	b := testAccount(t)
	b.RefreshToken = a.RefreshToken
	_, created, err := st.AddAccount(b)
	if err != nil {
		t.Fatalf("重复入池不应报错: %v", err)
	}
	if created {
		t.Fatal("相同 refresh token 不应重复入池")
	}
	if len(st.Accounts()) != 1 {
		t.Fatalf("账号数应为 1，实际 %d", len(st.Accounts()))
	}
}

func TestEncryptedStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	enc, err := NewCipher("another-strong-password-456")
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	st, err := Open(path, enc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, _, err := st.AddAccount(testAccount(t)); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_ = st.Close()

	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "rt-secret-value") {
		t.Fatal("加密模式下 token 不应以明文出现")
	}
	if !strings.Contains(string(raw), "enc:v1:") {
		t.Fatal("未看到密文标记")
	}

	// 用正确口令能读回
	st2, err := Open(path, enc)
	if err != nil {
		t.Fatalf("正确口令应能打开: %v", err)
	}
	accs := st2.Accounts()
	if len(accs) != 1 || accs[0].RefreshToken != "rt-secret-value" {
		t.Fatalf("解密结果不符: %+v", accs)
	}
	_ = st2.Close()

	// 错误口令必须失败，且不能静默当成明文
	wrong, _ := NewCipher("wrong-password-xxxxxx")
	if _, err := Open(path, wrong); err == nil {
		t.Fatal("错误口令不应打开成功")
	}
	// 无口令打开加密文件也要失败
	if _, err := Open(path, nil); err == nil {
		t.Fatal("无口令打开加密文件不应成功")
	}
}

func TestShortCipherPasswordRejected(t *testing.T) {
	if _, err := NewCipher("short"); err == nil {
		t.Fatal("过短口令应被拒绝")
	}
}

func TestKeysLifecycle(t *testing.T) {
	st, _ := newTestStore(t, false)
	if st.HasKeys() {
		t.Fatal("初始不应有密钥")
	}
	plain, key, err := st.CreateKey("test", 0)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !strings.HasPrefix(plain, "fc-") {
		t.Fatalf("密钥前缀不符: %s", plain)
	}
	if !st.HasKeys() {
		t.Fatal("HasKeys 应为 true")
	}
	// 明文能匹配，错误值不能
	mk, ok := st.MatchKey(plain)
	if !ok || mk.ID != key.ID {
		t.Fatal("匹配失败")
	}
	if _, ok := st.MatchKey(plain + "x"); ok {
		t.Fatal("错误密钥不应匹配")
	}
	if _, ok := st.MatchKey(""); ok {
		t.Fatal("空密钥不应匹配")
	}
	// 状态文件里不应出现明文 key
	raw, _ := os.ReadFile(st.Path())
	if strings.Contains(string(raw), plain[3:]) {
		t.Fatal("状态文件不应存明文密钥")
	}
	if ok, _ := st.DeleteKey(key.ID); !ok {
		t.Fatal("删除失败")
	}
	if _, ok := st.MatchKey(plain); ok {
		t.Fatal("删除后不应匹配")
	}
}

func TestAliasesAndSettings(t *testing.T) {
	st, _ := newTestStore(t, false)
	if err := st.SetAliases(Aliases{"gpt-4o": "free", " * ": "free", "": "bad"}); err != nil {
		t.Fatalf("SetAliases: %v", err)
	}
	a := st.Aliases()
	if a["gpt-4o"] != "free" {
		t.Fatalf("别名未保存: %+v", a)
	}
	if _, ok := a[""]; ok {
		t.Fatal("空键不应保存")
	}
	if err := st.SetSettings(Settings{DefaultMaxTokens: 2048, LongPromptMode: "bad-mode"}); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	s := st.Settings()
	if s.LongPromptMode != "truncate" {
		t.Fatalf("非法策略应归一到 truncate: %s", s.LongPromptMode)
	}
	if s.MaxPromptChars <= 0 || s.MaxPromptChunks <= 0 {
		t.Fatalf("空值应补默认: %+v", s)
	}
}

func TestAdminPasswordHash(t *testing.T) {
	st, path := newTestStore(t, false)
	if err := st.SetAdminPassword("my-admin-password"); err != nil {
		t.Fatalf("SetAdminPassword: %v", err)
	}
	if st.AdminHash() == "" {
		t.Fatal("口令哈希为空")
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "my-admin-password") {
		t.Fatal("状态文件不应存明文口令")
	}
	st2, _ := Open(path, nil)
	defer st2.Close()
	if st2.AdminHash() != st.AdminHash() {
		t.Fatal("口令哈希未持久化")
	}
}

func TestRetiredExits(t *testing.T) {
	st, path := newTestStore(t, false)
	if err := st.RetireExit("socks5://1.2.3.4:1080"); err != nil {
		t.Fatalf("RetireExit: %v", err)
	}
	if !st.IsRetired("socks5://1.2.3.4:1080") {
		t.Fatal("应记录为死出口")
	}
	st2, _ := Open(path, nil)
	defer st2.Close()
	if !st2.IsRetired("socks5://1.2.3.4:1080") {
		t.Fatal("死出口应持久化")
	}
}

func TestActiveAccountsFiltersUnready(t *testing.T) {
	st, _ := newTestStore(t, false)
	acc, _, _ := st.AddAccount(testAccount(t))
	if n := len(st.ActiveAccounts()); n != 1 {
		t.Fatalf("可用账号应为 1，实际 %d", n)
	}
	_ = st.UpdateAccount(acc.ID, func(a *Account) bool { a.Disabled = true; return true })
	if n := len(st.ActiveAccounts()); n != 0 {
		t.Fatalf("停用后可用账号应为 0，实际 %d", n)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	a := &Account{}
	if a.ConcurrencyLimit() != 2 {
		t.Fatalf("默认并发上限应为 2，实际 %d", a.ConcurrencyLimit())
	}
	a.MaxConcurrent = 1
	if a.ConcurrencyLimit() != 1 {
		t.Fatal("自定义并发上限失效")
	}
}

func TestModelCachePersist(t *testing.T) {
	st, path := newTestStore(t, false)
	err := st.SaveModels(ModelsCache{
		Models:       []freecode.CatalogModel{{ID: "free", Label: "DeepSeek"}},
		DefaultModel: "free",
	})
	if err != nil {
		t.Fatalf("SaveModels: %v", err)
	}
	st2, _ := Open(path, nil)
	defer st2.Close()
	m := st2.Models()
	if m == nil || len(m.Models) != 1 || m.DefaultModel != "free" {
		t.Fatalf("模型缓存未持久化: %+v", m)
	}
	if m.FetchedAt == 0 {
		t.Fatal("FetchedAt 未写入")
	}
}

func TestCorruptStateFileRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil); err == nil {
		t.Fatal("损坏的状态文件应报错而不是静默重置")
	}
}

func TestAtomicWritePermissions(t *testing.T) {
	st, path := newTestStore(t, false)
	if _, _, err := st.AddAccount(testAccount(t)); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("状态文件权限应为 0600，实际 %o", perm)
	}
}
