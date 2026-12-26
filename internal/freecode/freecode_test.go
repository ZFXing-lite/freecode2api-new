package freecode

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestGenerateJWKAndProof(t *testing.T) {
	jwk, err := GenerateJWK()
	if err != nil {
		t.Fatalf("GenerateJWK: %v", err)
	}
	if !jwk.Valid() {
		t.Fatal("生成的 JWK 不合法")
	}
	const url = "https://api.freecode.sh/api/workspace/inference/v1/messages"
	proof, err := jwk.Proof("post", url, "access-token-abc", time.Now())
	if err != nil {
		t.Fatalf("Proof: %v", err)
	}
	pay, err := VerifyProof(proof, "POST")
	if err != nil {
		t.Fatalf("VerifyProof: %v", err)
	}
	if pay.Htu != url {
		t.Fatalf("htu 不符: %s", pay.Htu)
	}
	want := sha256.Sum256([]byte("access-token-abc"))
	if pay.Ath != base64.RawURLEncoding.EncodeToString(want[:]) {
		t.Fatal("ath 计算不符")
	}
	if pay.Jti == "" || pay.Iat == 0 {
		t.Fatal("jti/iat 缺失")
	}
}

func TestProofWithoutAccessTokenHasNoAth(t *testing.T) {
	jwk, _ := GenerateJWK()
	proof, err := jwk.Proof("POST", "https://auth.freecode.sh/api/auth/oauth2/token", "", time.Now())
	if err != nil {
		t.Fatalf("Proof: %v", err)
	}
	pay, err := VerifyProof(proof, "POST")
	if err != nil {
		t.Fatalf("VerifyProof: %v", err)
	}
	if pay.Ath != "" {
		t.Fatal("换票请求不应带 ath")
	}
}

func TestProofRejectsWrongMethod(t *testing.T) {
	jwk, _ := GenerateJWK()
	proof, _ := jwk.Proof("POST", "https://x/y", "", time.Now())
	if _, err := VerifyProof(proof, "GET"); err == nil {
		t.Fatal("方法不符的自证应被拒绝")
	}
}

func TestInvalidJWKRejected(t *testing.T) {
	for _, k := range []*JWK{
		nil,
		{Kty: "RSA", Crv: "P-256", X: strings.Repeat("a", 43), Y: strings.Repeat("b", 43), D: strings.Repeat("c", 43)},
		{Kty: "EC", Crv: "P-384", X: strings.Repeat("a", 43), Y: strings.Repeat("b", 43), D: strings.Repeat("c", 43)},
		{Kty: "EC", Crv: "P-256", X: "short", Y: "short", D: "short"},
	} {
		if k.Valid() {
			t.Fatalf("非法 JWK 被接受: %+v", k)
		}
	}
}

func TestIdentityStableAndStrong(t *testing.T) {
	a, err := DetectIdentity()
	if err != nil {
		t.Fatalf("DetectIdentity: %v", err)
	}
	b, _ := DetectIdentity()
	if a.Fingerprint != b.Fingerprint {
		t.Fatal("同一进程内指纹必须稳定")
	}
	if len(a.Fingerprint) != 43 {
		t.Fatalf("指纹长度应为 43，实际 %d", len(a.Fingerprint))
	}
	for _, k := range []string{"cpu", "machine", "network", "os", "runtime", "system"} {
		if _, ok := a.Components[k]; !ok {
			t.Fatalf("缺少 components 段: %s", k)
		}
	}
	enc, err := a.Encoded()
	if err != nil {
		t.Fatalf("Encoded: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("编码不是 base64url: %v", err)
	}
	var payload struct {
		V int            `json:"v"`
		F string         `json:"f"`
		Q string         `json:"q"`
		C map[string]any `json:"c"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if payload.V != 1 || payload.F != a.Fingerprint || payload.Q != a.Quality {
		t.Fatalf("头结构不符: %+v", payload)
	}
	if payload.Q != "strong" && payload.Q != "weak" {
		t.Fatalf("quality 取值异常: %s", payload.Q)
	}
}

func TestDetectIdentityForSaltIsolatesDevices(t *testing.T) {
	base, _ := DetectIdentity()
	a, err := DetectIdentityFor("salt-alpha")
	if err != nil {
		t.Fatalf("DetectIdentityFor: %v", err)
	}
	b, _ := DetectIdentityFor("salt-beta")
	a2, _ := DetectIdentityFor("salt-alpha")
	if a.Fingerprint == b.Fingerprint {
		t.Fatal("不同盐必须派生出不同设备")
	}
	if a.Fingerprint != a2.Fingerprint {
		t.Fatal("同一盐必须稳定派生")
	}
	if a.Fingerprint == base.Fingerprint {
		t.Fatal("派生设备不应等于主机指纹")
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		code   string
		status int
		want   ErrorKind
	}{
		{"authentication_required", 401, KindAuth},
		{"device_verification_required", 403, KindDevice},
		{"client_update_required", 409, KindUpgrade},
		{"vpn_blocked", 403, KindIPBlocked},
		{"model_user_daily_budget_exhausted", 429, KindBudget},
		{"model_device_rate_limited", 429, KindRateLimit},
		{"workspace_turn_busy", 409, KindBusy},
		{"OWNER_PROJECT_LIMIT", 429, KindProjectLimit},
		{"prompt_too_long", 400, KindPromptTooLong},
		{"model_gateway_unavailable", 502, KindTransient},
		{"whatever", 503, KindTransient},
		{"whatever", 400, KindUnknown},
	}
	for _, c := range cases {
		got, _, _, _ := classifyError(c.code, "", c.status)
		if got != c.want {
			t.Fatalf("%s/%d 应为 %v，实际 %v", c.code, c.status, c.want, got)
		}
	}
}

func TestNewHTTPErrorExtractsEnvelope(t *testing.T) {
	body := []byte(`{"error":"authentication_required","message":"Sign in to continue."}`)
	e := newHTTPError("test", 401, body, "")
	if e.Kind != KindAuth || !e.Disable {
		t.Fatalf("401 应判为凭据失效并封号: %+v", e)
	}
	if e.Code != "authentication_required" || e.Message != "Sign in to continue." {
		t.Fatalf("错误体解析不符: %+v", e)
	}

	nested := []byte(`{"error":{"code":"model_user_daily_budget_exhausted","message":"quota","resetsAt":"2099-01-01T00:00:00Z"}}`)
	e2 := newHTTPError("test", 429, nested, "")
	if e2.Kind != KindBudget {
		t.Fatalf("嵌套错误体应判为额度耗尽: %+v", e2)
	}
	if e2.ResetsAt.IsZero() {
		t.Fatal("resetsAt 未解析")
	}
	if e2.Cooldown < time.Minute {
		t.Fatalf("额度耗尽应冷却到重置时间，实际 %v", e2.Cooldown)
	}
}

func TestInstallIDStable(t *testing.T) {
	dir := t.TempDir()
	a := InstallID(dir + "/state.json")
	b := InstallID(dir + "/state.json")
	if a != b {
		t.Fatal("安装号必须持久化稳定")
	}
	if !strings.HasPrefix(a, "h1_") || len(a) != 67 {
		t.Fatalf("安装号形状不符: %q", a)
	}
}

func TestNewUUIDShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		u := NewUUID()
		if len(u) != 36 || u[14] != '4' {
			t.Fatalf("UUID 形状不符: %s", u)
		}
		if seen[u] {
			t.Fatalf("UUID 重复: %s", u)
		}
		seen[u] = true
	}
}

func TestDerivedSnapshotIsolatesAllComponents(t *testing.T) {
	base := hostSnapshot()
	a := deriveSnapshot(base, "salt-alpha")
	b := deriveSnapshot(base, "salt-beta")

	// CPU 型号必须解耦（否则一池账号共用同一 CPU 值，聚类一眼可见）
	if a.CPU.Model != "" && a.CPU.Model == base.CPU.Model && len(commonCPUModels) > 1 {
		t.Fatal("CPU 型号未派生")
	}
	// MAC 必须换掉
	if len(base.Network.MACAddresses) > 0 {
		if len(a.Network.MACAddresses) != len(base.Network.MACAddresses) {
			t.Fatal("MAC 数量应保持不变")
		}
		for i := range a.Network.MACAddresses {
			if a.Network.MACAddresses[i] == base.Network.MACAddresses[i] {
				t.Fatal("MAC 未派生")
			}
		}
		if a.Network.MACAddresses[0] == b.Network.MACAddresses[0] {
			t.Fatal("不同盐应派生出不同 MAC")
		}
	}
	// locale / timezone 必须来自常识池且不恒等于本机值
	if a.Runtime.Locale != "" && !containsStr(commonLocales, a.Runtime.Locale) {
		t.Fatalf("locale 不在常识池内: %s", a.Runtime.Locale)
	}
	if a.Runtime.Timezone != "" && !containsStr(commonTimezones, a.Runtime.Timezone) {
		t.Fatalf("timezone 不在常识池内: %s", a.Runtime.Timezone)
	}
	// 同盐必须稳定派生
	a2 := deriveSnapshot(base, "salt-alpha")
	if a.CPU.Model != a2.CPU.Model || a.Runtime.Locale != a2.Runtime.Locale {
		t.Fatal("同盐派生必须稳定")
	}
	// 架构/平台/核数保持真实（换掉反而不合理）
	if a.CPU.Cores != base.CPU.Cores || a.CPU.Arch != base.CPU.Arch {
		t.Fatal("核数与架构应保持真实值")
	}
}

func TestDerivedMACShape(t *testing.T) {
	m := deriveMAC("salt-x", 0)
	parts := strings.Split(m, ":")
	if len(parts) != 6 {
		t.Fatalf("MAC 形状不符: %s", m)
	}
	for _, p := range parts {
		if len(p) != 2 {
			t.Fatalf("MAC 分段应为两位: %s", m)
		}
		for _, c := range p {
			if !strings.ContainsRune("0123456789abcdef", c) {
				t.Fatalf("MAC 含非法字符: %s", m)
			}
		}
	}
	// 首字节必须是本地管理位（bit1=1）且非多播（bit0=0）
	var first int
	fmt.Sscanf(parts[0], "%x", &first)
	if first&0x02 == 0 {
		t.Fatalf("应从本地管理地址空间取 MAC: %s", m)
	}
	if first&0x01 != 0 {
		t.Fatalf("不应是多播地址: %s", m)
	}
}

func TestEmptySaltKeepsHostSnapshot(t *testing.T) {
	base := hostSnapshot()
	got := deriveSnapshot(base, "")
	if got.MachineID != base.MachineID {
		t.Fatal("空盐不应改变快照")
	}
}

func TestShiftReleaseStable(t *testing.T) {
	a := shiftRelease("22.04.3", "s1")
	b := shiftRelease("22.04.3", "s1")
	if a != b {
		t.Fatal("同盐版本号应稳定")
	}
	if !strings.HasPrefix(a, "22.04.") {
		t.Fatalf("版本号前缀应保持: %s", a)
	}
	if shiftRelease("no-dots", "s1") != "no-dots" {
		t.Fatal("无法解析的版本号应原样返回")
	}
}

func containsStr(pool []string, v string) bool {
	for _, p := range pool {
		if p == v {
			return true
		}
	}
	return false
}
