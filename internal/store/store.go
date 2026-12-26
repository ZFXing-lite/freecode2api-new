// Package store 是持久化层：账号池、下游密钥、模型缓存、设置。
//
// 所有写操作走原子替换（临时文件 + rename + fsync），避免断电写出半截状态；
// token 刷新这类高频写走防抖，聚合成一次落盘。
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
)

func nowUnixNano() int64 { return time.Now().UnixNano() }

// Account 是账号池里的一个上游账号。
type Account struct {
	ID string `json:"id"`

	// 凭据：refresh token 会随每次刷新轮换，必须回写。
	RefreshToken string        `json:"refreshToken,omitempty"`
	JWK          *freecode.JWK `json:"jwk,omitempty"`

	// 账号信息（来自 get-session）
	UserID string `json:"userId,omitempty"`
	Name   string `json:"name,omitempty"`
	Email  string `json:"email,omitempty"`

	// 设备身份：DeviceSalt 非空时该账号用派生指纹，上游视为独立设备。
	DeviceSalt string `json:"deviceSalt,omitempty"`
	InstallID  string `json:"installId,omitempty"`

	// 出口绑定（http:// / socks5://）
	Proxy string `json:"proxy,omitempty"`

	// MaxConcurrent 是该账号允许的上游并发请求数（上游是 2，默认取 2）。
	MaxConcurrent int `json:"maxConcurrent,omitempty"`

	// 状态
	Disabled       bool   `json:"disabled,omitempty"`
	DisabledReason string `json:"disabledReason,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	LastErrorCode  string `json:"lastErrorCode,omitempty"`

	// 用量
	DailyUsedRatio float64 `json:"dailyUsedRatio,omitempty"`
	DailyResetsAt  int64   `json:"dailyResetsAt,omitempty"` // unix 秒
	TotalMessages  int64   `json:"totalMessages,omitempty"`
	TotalTokens    int64   `json:"totalTokens,omitempty"`

	// 运行台账
	RequestCount    int64 `json:"requestCount,omitempty"`
	SuccessCount    int64 `json:"successCount,omitempty"`
	FailureCount    int64 `json:"failureCount,omitempty"`
	LastUsedAt      int64 `json:"lastUsedAt,omitempty"`
	LastSuccessAt   int64 `json:"lastSuccessAt,omitempty"`
	LastKeepaliveAt int64 `json:"lastKeepaliveAt,omitempty"`

	CreatedAt int64 `json:"createdAt,omitempty"`
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

// Credential 组装成上游客户端需要的凭据。
func (a *Account) Credential() *freecode.Credential {
	if a == nil {
		return nil
	}
	return &freecode.Credential{
		ID:           a.ID,
		RefreshToken: a.RefreshToken,
		JWK:          a.JWK,
		DeviceSalt:   a.DeviceSalt,
	}
}

// Profile 组装成上游客户端需要的设备档案。
func (a *Account) Profile() *freecode.Profile {
	if a == nil || a.DeviceSalt == "" {
		return nil
	}
	return &freecode.Profile{
		DeviceSalt: a.DeviceSalt,
		InstallID:  a.InstallID,
	}
}

// Ready 判断账号当前能否承担请求。
func (a *Account) Ready() bool {
	return a != nil && !a.Disabled && a.RefreshToken != "" && a.JWK != nil && a.JWK.Valid()
}

// ConcurrencyLimit 返回该账号的并发上限。
//
// 上游实测 model_account_concurrency_limited 在同时 2 个以上回合时触发，
// 默认取 2；账号可单独下调。
func (a *Account) ConcurrencyLimit() int {
	if a == nil {
		return 2
	}
	if a.MaxConcurrent <= 0 {
		return 2
	}
	return a.MaxConcurrent
}

// MaskedEmail 返回脱敏邮箱（日志/控制台展示用）。
func (a *Account) MaskedEmail() string {
	if a == nil || a.Email == "" {
		return ""
	}
	at := strings.Index(a.Email, "@")
	if at <= 0 {
		return "***"
	}
	name := a.Email[:at]
	if len(name) > 2 {
		name = name[:2] + "***"
	} else {
		name = "***"
	}
	return name + a.Email[at:]
}

// APIKey 是下游密钥。
type APIKey struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Hash          string `json:"hash"`
	Prefix        string `json:"prefix"` // 展示用前 8 位
	Disabled      bool   `json:"disabled,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	LastUsedAt    int64  `json:"lastUsedAt,omitempty"`
	RequestCount  int64  `json:"requestCount,omitempty"`
	TotalTokens   int64  `json:"totalTokens,omitempty"`
	MaxConcurrent int    `json:"maxConcurrent,omitempty"`
}

// ModelsCache 是上游模型目录的缓存。
type ModelsCache struct {
	Models       []freecode.CatalogModel `json:"models"`
	DefaultModel string                  `json:"defaultModel"`
	FetchedAt    int64                   `json:"fetchedAt"`
	AccountID    string                  `json:"accountId,omitempty"`
}

// Aliases 是下游模型别名 → 上游模型 id 的映射，支持 "*" 兜底。
type Aliases map[string]string

// Settings 是可热改的运行设置。
type Settings struct {
	DefaultMaxTokens int    `json:"defaultMaxTokens"`
	LongPromptMode   string `json:"longPromptMode"` // chunk | truncate | reject
	MaxPromptChars   int    `json:"maxPromptChars"`
	MaxPromptChunks  int    `json:"maxPromptChunks"`
	InflightCap      int    `json:"inflightCap"`
}

// DefaultSettings 返回默认运行设置。
func DefaultSettings() Settings {
	return Settings{
		DefaultMaxTokens: 8192,
		LongPromptMode:   "truncate",
		MaxPromptChars:   120000,
		MaxPromptChunks:  8,
		InflightCap:      64,
	}
}

type stateFile struct {
	Version      int          `json:"version"`
	Accounts     []*Account   `json:"accounts"`
	Keys         []*APIKey    `json:"keys"`
	Models       *ModelsCache `json:"models,omitempty"`
	Aliases      Aliases      `json:"aliases,omitempty"`
	Settings     Settings     `json:"settings"`
	AdminHash    string       `json:"adminHash,omitempty"`
	RetiredExits []string     `json:"retiredExits,omitempty"`
	SavedAt      int64        `json:"savedAt,omitempty"`
}

const stateVersion = 2

// Store 是状态文件的内存视图 + 落盘句柄。
type Store struct {
	path string
	enc  *Cipher

	mu        sync.RWMutex
	accounts  map[string]*Account
	order     []string // 保持稳定的轮询顺序
	keys      map[string]*APIKey
	models    *ModelsCache
	aliases   Aliases
	settings  Settings
	adminHash string
	retired   map[string]bool

	dirty   bool
	flushMu sync.Mutex
	stopCh  chan struct{}
	closed  bool
}

// Open 打开（或创建）状态文件。
func Open(path string, enc *Cipher) (*Store, error) {
	s := &Store{
		path:     path,
		enc:      enc,
		accounts: map[string]*Account{},
		keys:     map[string]*APIKey{},
		aliases:  Aliases{},
		settings: DefaultSettings(),
		retired:  map[string]bool{},
		stopCh:   make(chan struct{}),
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("创建状态目录失败: %w", err)
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := s.load(raw); err != nil {
			return nil, err
		}
	case errors.Is(err, os.ErrNotExist):
		// 首次启动
	default:
		return nil, fmt.Errorf("读取状态文件失败: %w", err)
	}
	go s.flushLoop()
	return s, nil
}

func (s *Store) load(raw []byte) error {
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("状态文件解析失败（可能已损坏）: %w", err)
	}
	if st.Version > stateVersion {
		return fmt.Errorf("状态文件版本 %d 高于本程序支持的 %d", st.Version, stateVersion)
	}
	for _, a := range st.Accounts {
		if a == nil || a.ID == "" {
			continue
		}
		if err := s.decryptAccount(a); err != nil {
			return err
		}
		s.accounts[a.ID] = a
		s.order = append(s.order, a.ID)
	}
	for _, k := range st.Keys {
		if k == nil || k.ID == "" {
			continue
		}
		s.keys[k.ID] = k
	}
	s.models = st.Models
	if st.Aliases != nil {
		s.aliases = st.Aliases
	}
	if st.Settings.DefaultMaxTokens > 0 || st.Settings.LongPromptMode != "" {
		s.settings = st.Settings
		if s.settings.DefaultMaxTokens <= 0 {
			s.settings.DefaultMaxTokens = 8192
		}
		if s.settings.LongPromptMode == "" {
			s.settings.LongPromptMode = "truncate"
		}
		if s.settings.MaxPromptChars <= 0 {
			s.settings.MaxPromptChars = 120000
		}
		if s.settings.MaxPromptChunks <= 0 {
			s.settings.MaxPromptChunks = 8
		}
	}
	s.adminHash = st.AdminHash
	for _, e := range st.RetiredExits {
		s.retired[e] = true
	}
	return nil
}

// decryptAccount 解密敏感字段（refresh token / 私钥）。
func (s *Store) decryptAccount(a *Account) error {
	tok, err := s.enc.Decrypt(a.RefreshToken)
	if err != nil {
		return fmt.Errorf("账号 %s 凭据解密失败: %w", a.ID, err)
	}
	a.RefreshToken = tok
	if a.JWK != nil {
		// JWK 的 d 字段是最敏感的部分，一起加密。
		d, err := s.enc.Decrypt(a.JWK.D)
		if err != nil {
			return fmt.Errorf("账号 %s 私钥解密失败: %w", a.ID, err)
		}
		a.JWK.D = d
	}
	return nil
}

// Path 返回状态文件路径。
func (s *Store) Path() string { return s.path }

// --- 账号 ---

// Accounts 返回账号快照（按创建顺序）。
func (s *Store) Accounts() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.order))
	for _, id := range s.order {
		if a := s.accounts[id]; a != nil {
			out = append(out, *a)
		}
	}
	return out
}

// ActiveAccounts 返回当前可承担请求的账号（未停用、凭据完整）。
func (s *Store) ActiveAccounts() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.order))
	for _, id := range s.order {
		if a := s.accounts[id]; a != nil && a.Ready() {
			out = append(out, *a)
		}
	}
	return out
}

// Account 按 id 取账号。
func (s *Store) Account(id string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.accounts[id]
	if !ok {
		return Account{}, false
	}
	return *a, true
}

// AddAccount 新增账号；同 refresh token 的重复账号会被拒绝。
func (s *Store) AddAccount(a Account) (Account, bool, error) {
	if a.RefreshToken == "" || a.JWK == nil || !a.JWK.Valid() {
		return Account{}, false, errors.New("账号凭据不完整")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, exist := range s.accounts {
		if exist.RefreshToken == a.RefreshToken {
			return *exist, false, nil
		}
	}
	if a.ID == "" {
		a.ID = "acc_" + RandomToken(6)
	}
	now := time.Now().Unix()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	cp := a
	s.accounts[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
	s.dirty = true
	return cp, true, nil
}

// UpdateAccount 在写锁内修改账号（fn 返回 false 表示无改动）。
func (s *Store) UpdateAccount(id string, fn func(a *Account) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[id]
	if a == nil {
		return fmt.Errorf("账号不存在: %s", id)
	}
	if fn(a) {
		a.UpdatedAt = time.Now().Unix()
		s.dirty = true
	}
	return nil
}

// UpdateAccountDebounced 修改账号并标记待落盘（高频路径用，不立即 fsync）。
func (s *Store) UpdateAccountDebounced(id string, fn func(a *Account) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[id]
	if a == nil {
		return
	}
	if fn(a) {
		a.UpdatedAt = time.Now().Unix()
		s.dirty = true
	}
}

// DeleteAccount 删除账号。
func (s *Store) DeleteAccount(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[id]; !ok {
		return false, nil
	}
	delete(s.accounts, id)
	for i, v := range s.order {
		if v == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	s.dirty = true
	return true, s.saveLocked()
}

// --- 密钥 ---

// HasKeys 判断是否已签发任何下游密钥。
func (s *Store) HasKeys() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.keys) > 0
}

// Keys 返回密钥列表（不含明文）。
func (s *Store) Keys() []*APIKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*APIKey, 0, len(s.keys))
	for _, k := range s.keys {
		cp := *k
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// CreateKey 签发新密钥，返回明文（仅此一次可见）。
func (s *Store) CreateKey(name string, maxConcurrent int) (plain string, key APIKey, err error) {
	plain = "fc-" + RandomToken(24)
	key = APIKey{
		ID:            "key_" + RandomToken(6),
		Name:          strings.TrimSpace(name),
		Hash:          HashKey(plain),
		Prefix:        plain[:11],
		CreatedAt:     time.Now().Unix(),
		MaxConcurrent: maxConcurrent,
	}
	if key.Name == "" {
		key.Name = "key-" + key.ID[4:10]
	}
	s.mu.Lock()
	s.keys[key.ID] = &key
	s.dirty = true
	s.mu.Unlock()
	if err := s.Flush(); err != nil {
		return "", APIKey{}, err
	}
	return plain, key, nil
}

// DeleteKey 删除密钥。
func (s *Store) DeleteKey(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.keys[id]; !ok {
		return false, nil
	}
	delete(s.keys, id)
	s.dirty = true
	return true, s.saveLocked()
}

// UpdateKey 修改密钥属性。
func (s *Store) UpdateKey(id string, fn func(k *APIKey)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[id]
	if k == nil {
		return fmt.Errorf("密钥不存在: %s", id)
	}
	fn(k)
	s.dirty = true
	return s.saveLocked()
}

// MatchKey 用明文校验并返回对应密钥。
func (s *Store) MatchKey(plain string) (*APIKey, bool) {
	if plain == "" {
		return nil, false
	}
	h := HashKey(plain)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range s.keys {
		if k.Hash == h {
			cp := *k
			return &cp, true
		}
	}
	return nil, false
}

// NoteKeyUsage 累计密钥用量（防抖写入）。
func (s *Store) NoteKeyUsage(id string, tokens int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k := s.keys[id]; k != nil {
		k.RequestCount++
		k.TotalTokens += tokens
		k.LastUsedAt = time.Now().Unix()
		s.dirty = true
	}
}

// --- 模型目录 ---

// Models 返回模型缓存副本。
func (s *Store) Models() *ModelsCache {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.models == nil {
		return nil
	}
	cp := *s.models
	cp.Models = append([]freecode.CatalogModel(nil), s.models.Models...)
	return &cp
}

// SaveModels 写入模型缓存。
func (s *Store) SaveModels(m ModelsCache) error {
	m.FetchedAt = time.Now().Unix()
	s.mu.Lock()
	s.models = &m
	s.dirty = true
	s.mu.Unlock()
	return s.Flush()
}

// --- 别名与设置 ---

// Aliases 返回别名映射副本。
func (s *Store) Aliases() Aliases {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := Aliases{}
	for k, v := range s.aliases {
		out[k] = v
	}
	return out
}

// SetAliases 覆盖别名映射。
func (s *Store) SetAliases(a Aliases) error {
	s.mu.Lock()
	s.aliases = Aliases{}
	for k, v := range a {
		if k = strings.TrimSpace(k); k != "" {
			s.aliases[k] = strings.TrimSpace(v)
		}
	}
	s.dirty = true
	s.mu.Unlock()
	return s.Flush()
}

// Settings 返回运行设置副本。
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

// SetSettings 覆盖运行设置。
func (s *Store) SetSettings(v Settings) error {
	if v.DefaultMaxTokens <= 0 {
		v.DefaultMaxTokens = 8192
	}
	switch v.LongPromptMode {
	case "chunk", "truncate", "reject":
	default:
		v.LongPromptMode = "truncate"
	}
	if v.MaxPromptChars <= 0 {
		v.MaxPromptChars = 120000
	}
	if v.MaxPromptChunks <= 0 {
		v.MaxPromptChunks = 8
	}
	if v.InflightCap <= 0 {
		v.InflightCap = 64
	}
	s.mu.Lock()
	s.settings = v
	s.dirty = true
	s.mu.Unlock()
	return s.Flush()
}

// --- 管理口令 ---

// AdminHash 返回管理口令哈希。
func (s *Store) AdminHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adminHash
}

// SetAdminPassword 设置管理口令（存哈希）。
func (s *Store) SetAdminPassword(pw string) error {
	s.mu.Lock()
	if strings.TrimSpace(pw) == "" {
		s.adminHash = ""
	} else {
		s.adminHash = HashKey("admin\x00" + pw)
	}
	s.dirty = true
	s.mu.Unlock()
	return s.Flush()
}

// --- 死出口台账 ---

// RetiredExits 返回被判死的出口列表。
func (s *Store) RetiredExits() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.retired))
	for k := range s.retired {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RetireExit 记录一条死出口。
func (s *Store) RetireExit(key string) error {
	s.mu.Lock()
	if s.retired[key] {
		s.mu.Unlock()
		return nil
	}
	s.retired[key] = true
	s.dirty = true
	s.mu.Unlock()
	return s.Flush()
}

// IsRetired 判断出口是否已判死。
func (s *Store) IsRetired(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retired[key]
}

// --- 落盘 ---

// Flush 立即落盘。
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// saveLocked 在持有写锁时序列化并原子写盘。
func (s *Store) saveLocked() error {
	st := stateFile{
		Version:   stateVersion,
		Aliases:   Aliases{},
		Settings:  s.settings,
		AdminHash: s.adminHash,
		SavedAt:   time.Now().Unix(),
	}
	for _, id := range s.order {
		a := s.accounts[id]
		if a == nil {
			continue
		}
		cp, err := s.encryptAccount(a)
		if err != nil {
			return err
		}
		st.Accounts = append(st.Accounts, cp)
	}
	for _, k := range s.keys {
		cp := *k
		st.Keys = append(st.Keys, &cp)
	}
	sort.Slice(st.Keys, func(i, j int) bool { return st.Keys[i].CreatedAt < st.Keys[j].CreatedAt })
	if s.models != nil {
		cp := *s.models
		st.Models = &cp
	}
	for k, v := range s.aliases {
		st.Aliases[k] = v
	}
	for k := range s.retired {
		st.RetiredExits = append(st.RetiredExits, k)
	}
	sort.Strings(st.RetiredExits)

	raw, err := json.MarshalIndent(&st, "", "  ")
	if err != nil {
		return fmt.Errorf("状态序列化失败: %w", err)
	}
	if err := atomicWrite(s.path, raw); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// encryptAccount 复制一份账号并把敏感字段加密。
func (s *Store) encryptAccount(a *Account) (*Account, error) {
	cp := *a
	tok, err := s.enc.Encrypt(a.RefreshToken)
	if err != nil {
		return nil, err
	}
	cp.RefreshToken = tok
	if a.JWK != nil {
		j := *a.JWK
		d, err := s.enc.Encrypt(a.JWK.D)
		if err != nil {
			return nil, err
		}
		j.D = d
		cp.JWK = &j
	}
	return &cp, nil
}

// atomicWrite 写临时文件后 rename，保证不会留下半截文件。
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		// rename 成功后 tmpName 已不存在，忽略删除失败。
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("fsync 失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换状态文件失败: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// flushLoop 每 3 秒把脏状态聚合落盘（token 轮换是高频写）。
func (s *Store) flushLoop() {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-t.C:
			s.mu.RLock()
			need := s.dirty
			s.mu.RUnlock()
			if need {
				_ = s.Flush()
			}
		}
	}
}

// Close 停止后台落盘并做最后一次保存。
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	close(s.stopCh)
	return s.Flush()
}
