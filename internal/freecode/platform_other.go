//go:build !windows

package freecode

import (
	"crypto/rand"
	"os"
	"os/exec"
	"strings"
	"time"
)

func randRead(b []byte) (int, error) { return rand.Read(b) }

func timeNowString() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// readWindowsMachineGUID 非 Windows 平台上为空实现。
func readWindowsMachineGUID() string { return "" }

// readDarwinHardwareUUID 读 macOS 的 IOPlatformUUID。
func readDarwinHardwareUUID() string {
	out, err := exec.Command("ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "IOPlatformUUID") {
			parts := strings.Split(line, `"`)
			if len(parts) >= 4 {
				return strings.ToLower(strings.TrimSpace(parts[3]))
			}
		}
	}
	return ""
}

func readUnameRelease() string {
	out, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detectTimezone 读本机时区名。
func detectTimezone() string {
	if v := strings.TrimSpace(os.Getenv("TZ")); v != "" {
		return v
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			return v
		}
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(target, "zoneinfo/"); i >= 0 {
			return target[i+len("zoneinfo/"):]
		}
	}
	return "UTC"
}

// detectLocale 读本机语言标签。
func detectLocale() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			v = strings.Split(v, ".")[0]
			return strings.ReplaceAll(v, "_", "-")
		}
	}
	return "en-US"
}
