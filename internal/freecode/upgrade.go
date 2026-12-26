package freecode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// 渠道清单：上游把版本信息 base64 塞在 {"manifest": "<base64 JSON>"} 里。
// 硬编码版本号迟早会被上游 409 client_update_required 打断，所以启动时拉一次，
// 运行中被要求升级时再拉一次。
const (
	ChannelRC     = "https://releases.freecode.sh/native/desktop/channels/rc.json"
	ChannelStable = "https://releases.freecode.sh/native/desktop/channels/stable.json"
)

// ChannelManifest 是解析后的渠道清单。
type ChannelManifest struct {
	Product       string `json:"product"`
	Version       string `json:"version"`
	BuildNumber   int    `json:"buildNumber"`
	EngineVersion string `json:"engineVersion"`
}

// FetchChannelManifest 拉并解析渠道清单。
func FetchChannelManifest(ctx context.Context, hc *http.Client, channel string) (*ChannelManifest, error) {
	if channel == "" {
		channel = ChannelRC
	}
	if hc == nil {
		hc = newDefaultHTTPClient()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, channel, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取渠道清单失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("拉取渠道清单失败: HTTP %d", resp.StatusCode)
	}
	body, err := readAllLimited(resp.Body, 4<<20)
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Manifest string `json:"manifest"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return nil, fmt.Errorf("渠道清单解析失败: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(wrap.Manifest))
	if err != nil {
		return nil, fmt.Errorf("渠道清单解码失败: %w", err)
	}
	var m ChannelManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("渠道清单结构解析失败: %w", err)
	}
	if !strings.HasPrefix(m.Version, "0.") {
		return nil, fmt.Errorf("渠道清单版本异常: %q", m.Version)
	}
	return &m, nil
}

// RefreshVersion 主动跟进上游最新版本（失败时保持现有版本）。
func (c *Client) RefreshVersion(ctx context.Context) (string, error) {
	m, err := FetchChannelManifest(ctx, c.HTTP, ChannelRC)
	if err != nil {
		return c.VersionNow(), err
	}
	c.SetVersion(m.Version)
	return m.Version, nil
}
