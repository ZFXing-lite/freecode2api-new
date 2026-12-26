//go:build windows

package freecode

import (
	"crypto/rand"
	"os/exec"
	"strings"
	"time"
)

func randRead(b []byte) (int, error) { return rand.Read(b) }

func timeNowString() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// readWindowsMachineGUID 读注册表 MachineGuid（上游 strong 指纹的 Windows 来源）。
func readWindowsMachineGUID() string {
	out, err := exec.Command("reg", "query",
		`HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "MachineGuid") {
			fields := strings.Fields(line)
			if len(fields) >= 3 {
				return strings.ToLower(fields[len(fields)-1])
			}
		}
	}
	return ""
}

func readDarwinHardwareUUID() string { return "" }

func readUnameRelease() string {
	out, err := exec.Command("cmd", "/c", "ver").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func detectTimezone() string { return "UTC" }

func detectLocale() string { return "en-US" }
