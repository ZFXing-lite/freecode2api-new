package freecode

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// 机器指纹复刻桌面端 local/runtime.mjs 的 calculateMachineIdentity：
// 同一份 snapshot → 同一份指纹。上游按指纹登记设备，设备受限端点（推理）
// 只放行 quality=strong 且已登记的指纹，否则 403 device_verification_required。
const (
	identityVersion = 1
	maxMACAddresses = 8
	identityPrefix  = "freecode:machine-fingerprint:v1\x00"

	// nodeVersionConstant 与桌面端 Electron 内置的 node 版本保持一致。
	// 用常量而非 runtime.Version()：升级 Go 不该让本机变成一台新设备。
	nodeVersionConstant = "v22.20.0"
)

// genericHardwareUUIDs 是虚拟机/劣质主板的默认 SMBIOS UUID。
//
// 这些是公开已知的出厂占位值（不是任何真实设备的标识），
// 出现在 product_uuid 里说明拿不到真实硬件 UUID，不能算强指纹。
// 来源：QEMU/VirtualBox 默认 SMBIOS 与常见 OEM 未刷写值。
var genericHardwareUUIDs = map[string]bool{
	"03000200040005000006000700080009": true,
	"00020003000400050006000700080009": true,
	"123456781234567890abcddeefaabbcc": true,
}

// Identity 是编码前的机器指纹。
type Identity struct {
	Version     int
	Fingerprint string
	Quality     string
	Components  map[string]any
}

// Encoded 是 x-freecode-machine-identity 头的值：base64url(JSON)。
func (i *Identity) Encoded() (string, error) {
	if i == nil {
		return "", errors.New("nil identity")
	}
	b, err := json.Marshal(struct {
		V int            `json:"v"`
		F string         `json:"f"`
		Q string         `json:"q"`
		C map[string]any `json:"c"`
	}{i.Version, i.Fingerprint, i.Quality, i.Components})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// machineSnapshot 对应桌面端的 snapshot 六段。
type machineSnapshot struct {
	CPU       cpuSection     `json:"cpu"`
	MachineID string         `json:"machineId"`
	Network   networkSection `json:"network"`
	OS        osSection      `json:"os"`
	Runtime   runtimeSection `json:"runtime"`
	System    systemSection  `json:"system"`
}

type cpuSection struct {
	Model    string `json:"model"`
	Cores    int    `json:"cores"`
	Arch     string `json:"arch"`
	Platform string `json:"platform"`
}

type networkSection struct {
	MACAddresses []string `json:"macAddresses"`
}

type osSection struct {
	Hostname string `json:"hostname"`
	Platform string `json:"platform"`
	Release  string `json:"release"`
	Arch     string `json:"arch"`
}

type runtimeSection struct {
	NodeVersion string `json:"nodeVersion"`
	Shell       string `json:"shell"`
	Timezone    string `json:"timezone"`
	Locale      string `json:"locale"`
}

type systemSection struct {
	UUID         string `json:"uuid"`
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
}

var (
	snapshotOnce  sync.Once
	snapshotCache machineSnapshot
)

// hostSnapshot 采集本机快照。结果缓存，同一进程内保持稳定（指纹必须稳定）。
func hostSnapshot() machineSnapshot {
	snapshotOnce.Do(func() {
		snapshotCache = collectSnapshot()
	})
	return snapshotCache
}

func collectSnapshot() machineSnapshot {
	hostname, _ := os.Hostname()
	machineID := readMachineID()
	sysUUID, manufacturer, model := readDMI()

	s := machineSnapshot{
		CPU: cpuSection{
			Model:    readCPUModel(),
			Cores:    runtime.NumCPU(),
			Arch:     nodeArch(),
			Platform: nodePlatform(),
		},
		MachineID: machineID,
		Network:   networkSection{MACAddresses: readMACs()},
		OS: osSection{
			Hostname: hostname,
			Platform: nodePlatform(),
			Release:  readOSRelease(),
			Arch:     nodeArch(),
		},
		Runtime: runtimeSection{
			// 桌面端跑在 Electron 的 node 上；这里固定常量，避免每次升级 Go 就变成新设备。
			NodeVersion: nodeVersionConstant,
			Shell:       shellName(),
			Timezone:    detectTimezone(),
			Locale:      detectLocale(),
		},
		System: systemSection{UUID: sysUUID, Manufacturer: manufacturer, Model: model},
	}
	return s
}

func nodePlatform() string {
	switch runtime.GOOS {
	case "windows":
		return "win32"
	case "darwin":
		return "darwin"
	case "linux":
		return "linux"
	default:
		return runtime.GOOS
	}
}

func nodeArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "ia32"
	case "arm":
		return "arm"
	default:
		return runtime.GOARCH
	}
}

// shellName 固定为 bash：$SHELL 随启动方式变，会让每次重启都变成一台新设备。
func shellName() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	return "bash"
}

func readMachineID() string {
	for _, p := range []string{
		"/etc/machine-id",
		"/var/lib/dbus/machine-id",
	} {
		if b, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(string(b)); v != "" {
				return v
			}
		}
	}
	if runtime.GOOS == "windows" {
		return readWindowsMachineGUID()
	}
	if runtime.GOOS == "darwin" {
		return readDarwinHardwareUUID()
	}
	return ""
}

func readDMI() (uuid, manufacturer, model string) {
	if runtime.GOOS != "linux" {
		if runtime.GOOS == "windows" {
			return readWindowsMachineGUID(), "", ""
		}
		return "", "", ""
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("/sys/class/dmi/id", name))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	uuid = strings.ToLower(strings.ReplaceAll(read("product_uuid"), "-", ""))
	if genericHardwareUUIDs[uuid] {
		uuid = ""
	}
	return uuid, read("sys_vendor"), read("product_name")
}

func readMACs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 || len(ifc.HardwareAddr) == 0 {
			continue
		}
		out = append(out, strings.ToLower(ifc.HardwareAddr.String()))
	}
	sort.Strings(out)
	// 截断保持稳定：接口顺序在不同内核版本间可能不同，先排序再截断。
	if len(out) > maxMACAddresses {
		out = out[:maxMACAddresses]
	}
	return out
}

func readCPUModel() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		if runtime.GOOS == "windows" {
			return os.Getenv("PROCESSOR_IDENTIFIER")
		}
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "model name") || strings.HasPrefix(line, "Model") {
			if i := strings.Index(line, ":"); i > 0 {
				return strings.TrimSpace(line[i+1:])
			}
		}
	}
	return ""
}

func readOSRelease() string {
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/etc/os-release"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "VERSION_ID=") {
					return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "VERSION_ID=")), `"`)
				}
			}
		}
	}
	return strings.TrimSpace(strings.Split(readUnameRelease(), "\n")[0])
}

// computeIdentity 把快照哈希成指纹。
func computeIdentity(s machineSnapshot) *Identity {
	type component struct {
		hash string
	}
	hashed := func(v any) string {
		b, _ := json.Marshal(v)
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	components := map[string]any{
		"cpu":     hashed(s.CPU),
		"machine": hashed(s.MachineID),
		"network": hashed(s.Network),
		"os":      hashed(s.OS),
		"runtime": hashed(s.Runtime),
		"system":  hashed(s.System),
	}
	// 稳定序列化后再哈希：map 遍历顺序在 Go 里随机，必须先排序。
	keys := make([]string, 0, len(components))
	for k := range components {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(identityPrefix)
	sb.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, "%q:%q", k, components[k])
	}
	sb.WriteString("}")
	sum := sha256.Sum256([]byte(sb.String()))
	fp := base64.RawURLEncoding.EncodeToString(sum[:])

	quality := "weak"
	if s.MachineID != "" || s.System.UUID != "" {
		quality = "strong"
	}
	return &Identity{
		Version:     identityVersion,
		Fingerprint: fp,
		Quality:     quality,
		Components:  components,
	}
}

// DetectIdentity 采集本机指纹。
func DetectIdentity() (*Identity, error) {
	id := computeIdentity(hostSnapshot())
	if len(id.Fingerprint) != 43 {
		return nil, errors.New("machine fingerprint 生成失败")
	}
	return id, nil
}

// DetectIdentityFor 用账号盐派生独立设备指纹。
//
// 上游按【设备】限流（429 model_device_rate_limited）：一池账号共用一份指纹时，
// 一个桶满就整池挂。派生后每个账号是上游眼中的一台独立机器。
func DetectIdentityFor(salt string) (*Identity, error) {
	if salt == "" {
		return DetectIdentity()
	}
	id := computeIdentity(deriveSnapshot(hostSnapshot(), salt))
	if len(id.Fingerprint) != 43 {
		return nil, errors.New("machine fingerprint 生成失败")
	}
	return id, nil
}

// deriveSnapshot 用盐把本机快照派生成该账号的设备快照。
//
// 只换 machineId/uuid 是不够的：cpu 型号、MAC、OS 版本、locale 全是本机真实值时，
// 上游只要对 snapshot 做相似度聚类（而不是只比指纹），整池账号的关联性一眼可见。
// 所以这里把六段全部纳入派生，让每个账号在上游眼里是一台完整的独立机器：
//   - machineId / system.uuid → 形状合法的 UUID（保住 quality=strong）
//   - cpu.model / system.model / manufacturer → 从真实机型池里按盐挑一个
//   - network.macAddresses → 由盐派出前缀合规的 MAC
//   - os.hostname / release / runtime.locale / timezone → 盐派生
//   - cpu.cores / arch / platform / os.platform → 保持真实（换掉反而不合理）
func deriveSnapshot(s machineSnapshot, salt string) machineSnapshot {
	if salt == "" {
		return s
	}
	if s.MachineID != "" {
		s.MachineID = deriveUUID(salt, "machine", s.MachineID)
	}
	if s.System.UUID != "" {
		s.System.UUID = deriveUUID(salt, "uuid", s.System.UUID)
	} else if s.MachineID == "" {
		// 本机完全没有强指纹时，用盐造一个，让该账号仍有 strong 设备可用。
		s.System.UUID = deriveUUID(salt, "synthetic", "fallback")
	}

	// CPU 型号码与整机型号：真实且常见，但从本机值里解耦。
	if s.CPU.Model != "" {
		s.CPU.Model = pickFromSalt(commonCPUModels, salt, "cpu")
	}
	if s.System.Model != "" {
		s.System.Model = pickFromSalt(commonMachineModels, salt, "model")
	}
	if s.System.Manufacturer != "" {
		s.System.Manufacturer = pickFromSalt(commonVendors, salt, "vendor")
	}

	// MAC：保留本机网卡数量，但地址由盐派生（本地管理位 + 合规形状）。
	if n := len(s.Network.MACAddresses); n > 0 {
		macs := make([]string, 0, n)
		for i := 0; i < n; i++ {
			macs = append(macs, deriveMAC(salt, i))
		}
		s.Network.MACAddresses = macs
	}

	if s.OS.Hostname != "" {
		s.OS.Hostname = s.OS.Hostname + "-" + saltSuffix(salt)
	}
	if s.OS.Release != "" {
		// 版本号只微调末位，保持与平台真实版本区间一致。
		s.OS.Release = shiftRelease(s.OS.Release, salt)
	}
	// locale / timezone 从真实常用组合里挑，避免一池账号全在同一个时区。
	if s.Runtime.Locale != "" {
		s.Runtime.Locale = pickFromSalt(commonLocales, salt, "locale")
	}
	if s.Runtime.Timezone != "" {
		s.Runtime.Timezone = pickFromSalt(commonTimezones, salt, "tz")
	}
	return s
}

// 以下是派生用的真实常见取值池（取自现实装机分布，避免生成不合常理的组合）。
var (
	commonCPUModels = []string{
		"Intel(R) Core(TM) i7-12700H CPU @ 2.30GHz",
		"Intel(R) Core(TM) i5-1135G7 @ 2.40GHz",
		"Intel(R) Core(TM) i9-13900K",
		"AMD Ryzen 7 5800X 8-Core Processor",
		"AMD Ryzen 5 5600X 6-Core Processor",
		"AMD Ryzen 9 7940HS w/ Radeon 780M Graphics",
		"Apple M2",
		"Apple M3 Pro",
	}
	commonMachineModels = []string{
		"XPS 15 9520", "ThinkPad X1 Carbon Gen 10", "Latitude 5430",
		"ROG Zephyrus G14", "IdeaPad 5 Pro 16ACH6", "MacBookPro18,3", "Mac14,7",
	}
	commonVendors = []string{
		"Dell Inc.", "LENOVO", "ASUSTeK COMPUTER INC.", "Micro-Star International Co., Ltd.",
		"Apple Inc.", "Hewlett-Packard", "Acer",
	}
	commonLocales = []string{
		"en-US", "zh-CN", "en-GB", "ja-JP", "de-DE", "zh-TW",
	}
	commonTimezones = []string{
		"Asia/Shanghai", "Asia/Tokyo", "America/New_York", "America/Los_Angeles",
		"Europe/London", "Europe/Berlin", "Asia/Singapore",
	}
)

// pickFromSalt 用盐在候选池里做稳定选择：同盐同池恒为同一结果。
func pickFromSalt(pool []string, salt, kind string) string {
	if len(pool) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte("freecode:derive:" + kind + "\x00" + salt))
	idx := int(sum[0])<<8 | int(sum[1])
	return pool[idx%len(pool)]
}

// deriveMAC 由盐派生出形状合规的 MAC（本地管理位，48 位）。
func deriveMAC(salt string, index int) string {
	sum := sha256.Sum256([]byte("freecode:derive:mac\x00" + salt + "\x00" + strconv.Itoa(index)))
	b := []byte{sum[0], sum[1], sum[2], sum[3], sum[4], sum[5]}
	b[0] = (b[0] | 0x02) &^ 0x01 // 置本地管理位，清多播位
	return strings.ToLower(fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5]))
}

// shiftRelease 按盐微调版本号末位，避免一池账号共用同一 OS build。
func shiftRelease(release, salt string) string {
	parts := strings.Split(release, ".")
	if len(parts) < 2 {
		return release
	}
	last := parts[len(parts)-1]
	n, err := strconv.Atoi(last)
	if err != nil {
		return release
	}
	sum := sha256.Sum256([]byte("freecode:derive:release\x00" + salt))
	parts[len(parts)-1] = strconv.Itoa(n + int(sum[0]%3))
	return strings.Join(parts, ".")
}

func deriveUUID(salt, kind, base string) string {
	sum := sha256.Sum256([]byte("freecode:device-salt:v1\x00" + kind + "\x00" + salt + "\x00" + base))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func saltSuffix(salt string) string {
	sum := sha256.Sum256([]byte("freecode:device-salt-host:v1\x00" + salt))
	return hex.EncodeToString(sum[:3])
}

// InstallID 返回安装号（h1_<hex>）。
//
// 桌面端存在 %APPDATA%\freecode\installation.json；本网关首次运行时生成并持久化，
// 之后固定不变 —— 安装号变了上游会认为是新装机。
func InstallID(statePath string) string {
	dir := filepath.Dir(statePath)
	p := filepath.Join(dir, ".installation-id")
	if b, err := os.ReadFile(p); err == nil {
		if v := strings.TrimSpace(string(b)); strings.HasPrefix(v, "h1_") && len(v) == 67 {
			return v
		}
	}
	buf := make([]byte, 32)
	if _, err := randRead(buf); err != nil {
		sum := sha256.Sum256([]byte(timeNowString()))
		buf = sum[:]
	}
	v := "h1_" + hex.EncodeToString(buf)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(p, []byte(v+"\n"), 0o600)
	return v
}

// DeviceSaltHMAC 是派生稳定盐用的辅助函数（管理面生成可复现盐时用）。
func DeviceSaltHMAC(secret, accountID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(accountID))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

func atoiOr(s string, def int) int {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	return def
}
