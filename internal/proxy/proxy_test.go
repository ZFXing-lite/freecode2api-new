package proxy

import (
	"net/url"
	"strings"
	"testing"
)

func TestParseExitSchemes(t *testing.T) {
	cases := []struct {
		raw   string
		kind  string
		host  string
		isSOC bool
	}{
		{"http://127.0.0.1:8080", "http", "127.0.0.1:8080", false},
		{"socks5://1.2.3.4:1080", "socks5", "1.2.3.4:1080", true},
		{"socks5h://user:pass@1.2.3.4:1080", "socks5h", "1.2.3.4:1080", true},
		{"https://proxy.example.com", "https", "proxy.example.com:443", false},
		{"1.2.3.4:3128", "http", "1.2.3.4:3128", false},
		{"socks5://5.6.7.8", "socks5", "5.6.7.8:1080", true},
	}
	for _, c := range cases {
		e, err := ParseExit(c.raw)
		if err != nil {
			t.Fatalf("%s 解析失败: %v", c.raw, err)
		}
		if e.Kind != c.kind {
			t.Fatalf("%s 类型应为 %s，实际 %s", c.raw, c.kind, e.Kind)
		}
		if e.Host() != c.host {
			t.Fatalf("%s 主机应为 %s，实际 %s", c.raw, c.host, e.Host())
		}
		if e.IsSOCKS() != c.isSOC {
			t.Fatalf("%s SOCKS 判定错误", c.raw)
		}
	}
}

func TestParseExitRejectsBad(t *testing.T) {
	for _, raw := range []string{"", "   ", "ftp://1.2.3.4:21", "http://"} {
		if _, err := ParseExit(raw); err == nil {
			t.Fatalf("%q 应被拒绝", raw)
		}
	}
}

func TestParseListDedupAndComments(t *testing.T) {
	raw := `
# 注释行
http://1.1.1.1:8080
socks5://2.2.2.2:1080, http://3.3.3.3:8080
http://1.1.1.1:8080
`
	exits, err := ParseList(raw)
	if err != nil {
		t.Fatalf("ParseList: %v", err)
	}
	if len(exits) != 3 {
		t.Fatalf("去重后应为 3 条，实际 %d: %+v", len(exits), exits)
	}
}

func TestNextPrefersUnassigned(t *testing.T) {
	exits, _ := ParseList("http://1.1.1.1:8080\nhttp://2.2.2.2:8080")
	p := New(exits)
	// 全部已占用 1 次时，仍应返回某一条而不是 nil
	e := p.Next(map[string]int{"http://1.1.1.1:8080": 1, "http://2.2.2.2:8080": 1})
	if e == nil {
		t.Fatal("应返回一条出口")
	}
	// 占满一条后应优先另一条
	e2 := p.Next(map[string]int{"http://1.1.1.1:8080": 5, "http://2.2.2.2:8080": 0})
	if e2.Raw != "http://2.2.2.2:8080" {
		t.Fatalf("应优先未占用出口，实际 %s", e2.Raw)
	}
}

func TestNextSkipsRetired(t *testing.T) {
	exits, _ := ParseList("http://1.1.1.1:8080\nhttp://2.2.2.2:8080")
	p := New(exits)
	p.Retired = func(key string) bool { return key == "http://1.1.1.1:8080" }
	for i := 0; i < 5; i++ {
		e := p.Next(nil)
		if e == nil {
			t.Fatal("应返回可用出口")
		}
		if e.Raw == "http://1.1.1.1:8080" {
			t.Fatal("已判死的出口不应被分配")
		}
	}
}

func TestClientBucketReuse(t *testing.T) {
	exits, _ := ParseList("socks5://1.1.1.1:1080")
	p := New(exits)
	c1 := p.Client("socks5://1.1.1.1:1080")
	c2 := p.Client("socks5://1.1.1.1:1080")
	if c1 == nil || c1 != c2 {
		t.Fatal("同一出口必须复用同一个 http.Client")
	}
	if p.Client("") != nil {
		t.Fatal("空出口应返回 nil")
	}
	if p.Client("bad::::") != nil {
		t.Fatal("非法出口应返回 nil")
	}
}

func TestHealthCooldownEscalation(t *testing.T) {
	exits, _ := ParseList("http://1.1.1.1:8080")
	p := New(exits)
	key := "http://1.1.1.1:8080"
	p.NoteFailure(key, "dial timeout")
	h := p.Health(nil)
	if len(h) != 1 || h[0].Failures != 1 {
		t.Fatalf("失败计数不符: %+v", h)
	}
	if h[0].CooldownS <= 0 {
		t.Fatalf("应进入冷却: %+v", h[0])
	}
	first := h[0].CooldownS
	p.NoteFailure(key, "again")
	h = p.Health(nil)
	if h[0].CooldownS <= first {
		t.Fatalf("连续失败应拉长冷却: %d → %d", first, h[0].CooldownS)
	}
	p.NoteSuccess(key)
	h = p.Health(nil)
	if h[0].Failures != 0 || h[0].CooldownS != 0 {
		t.Fatalf("成功后应清零: %+v", h[0])
	}
}

func TestRetireCallback(t *testing.T) {
	exits, _ := ParseList("http://1.1.1.1:8080")
	p := New(exits)
	var retired string
	p.OnRetire = func(key string) { retired = key }
	p.Retire("http://1.1.1.1:8080", "vpn_blocked")
	if retired != "http://1.1.1.1:8080" {
		t.Fatalf("判死回调未触发: %q", retired)
	}
}

func TestSOCKS5DialerRejectsNonTCP(t *testing.T) {
	e, _ := ParseExit("socks5://127.0.0.1:1080")
	d := newSOCKS5Dialer(e)
	if _, err := d.DialContext(t.Context(), "udp", "1.2.3.4:53"); err == nil {
		t.Fatal("非 tcp 网络应被拒绝")
	}
}

func TestSOCKS5ReplyText(t *testing.T) {
	if s := socks5ReplyText(0x05); !strings.Contains(s, "拒绝") {
		t.Fatalf("错误码文案不符: %s", s)
	}
	if s := socks5ReplyText(0x99); !strings.Contains(s, "未知") {
		t.Fatalf("未知码文案不符: %s", s)
	}
}

func TestBasicAuthEncoding(t *testing.T) {
	if got := base64Std("user:pass"); got != "dXNlcjpwYXNz" {
		t.Fatalf("Basic 编码不符: %s", got)
	}
}

func TestProxyURLParsing(t *testing.T) {
	e, _ := ParseExit("socks5h://user:p%40ss@1.2.3.4:1080")
	if e.URL.User == nil {
		t.Fatal("凭据未解析")
	}
	pw, ok := e.URL.User.Password()
	if !ok || pw != "p@ss" {
		t.Fatalf("密码解码失败: %q", pw)
	}
	var _ = url.Parse
}
