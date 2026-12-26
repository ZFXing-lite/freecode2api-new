// Package gateway 是协议翻译层：下游客户端协议 ⇄ 上游 Anthropic Messages。
//
// 上游只有一种协议（Anthropic Messages，SSE 也是 Anthropic 事件形状），
// 所以这里是「多入口、单出口」：
//
//	OpenAI chat/completions  ─┐
//	OpenAI responses         ─┤
//	Gemini generateContent   ─┼─▶ Anthropic Messages ─▶ api.freecode.sh
//	Anthropic messages       ─┘   （透传）
package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

// AnthropicRequest 是上游推理请求体。
type AnthropicRequest struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	System        json.RawMessage `json:"system,omitempty"`
	Messages      []AnthropicMsg  `json:"messages"`
	Tools         []AnthropicTool `json:"tools,omitempty"`
	ToolChoice    json.RawMessage `json:"tool_choice,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Metadata      map[string]any  `json:"metadata,omitempty"`
	Thinking      json.RawMessage `json:"thinking,omitempty"`
}

// AnthropicMsg 是一条消息。Content 可以是字符串或内容块数组。
type AnthropicMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// AnthropicTool 是工具定义。
type AnthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ContentBlock 是 Anthropic 内容块（请求/响应通用）。
type ContentBlock struct {
	Type string `json:"type"`

	// text
	Text string `json:"text,omitempty"`

	// image / document
	Source *ImageSource `json:"source,omitempty"`

	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// tool_result
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`

	// thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// ImageSource 是图片块来源。
type ImageSource struct {
	Type      string `json:"type"` // base64 | url
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// AnthropicResponse 是上游非流式响应。
type AnthropicResponse struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []ContentBlock `json:"content"`
	StopReason   string         `json:"stop_reason"`
	StopSequence string         `json:"stop_sequence"`
	Usage        AnthropicUsage `json:"usage"`
}

// AnthropicUsage 是上游用量。
type AnthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// StringContent 把 Content 统一成字符串（纯文本场景）。
func StringContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	var blocks []ContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		return sb.String()
	}
	return ""
}

// ValidRole 校验 Anthropic 只接受 user / assistant。
func ValidRole(role string) (string, bool) {
	switch role {
	case "user", "assistant":
		return role, true
	}
	return "", false
}

// MarshalContent 把字符串或块数组编成 Content 原始值。
func MarshalContent(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}

// normalizeMediaType 修正 MIME 拼写（下游经常传 image/jpg）。
func normalizeMediaType(mt string) string {
	mt = strings.ToLower(strings.TrimSpace(mt))
	switch mt {
	case "", "image/jpg":
		return "image/jpeg"
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mt
	}
	return mt
}

// ErrorBody 构造各协议的错误体。格式由 protocol 决定。
func ErrorBody(protocol string, status int, code, message string) []byte {
	switch protocol {
	case "gemini":
		statusText := "INVALID_ARGUMENT"
		switch status {
		case 401:
			statusText = "UNAUTHENTICATED"
		case 403:
			statusText = "PERMISSION_DENIED"
		case 404:
			statusText = "NOT_FOUND"
		case 429:
			statusText = "RESOURCE_EXHAUSTED"
		case 500, 502, 503, 504:
			statusText = "UNAVAILABLE"
		}
		b, _ := json.Marshal(map[string]any{
			"error": map[string]any{"code": status, "message": message, "status": statusText},
		})
		return b
	case "anthropic":
		b, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": anthropicErrorType(status, code), "message": message},
		})
		return b
	default:
		b, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": message,
				"type":    openAIErrorType(status),
				"code":    code,
				"param":   nil,
			},
		})
		return b
	}
}

func anthropicErrorType(status int, code string) string {
	switch {
	case status == 400:
		return "invalid_request_error"
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 413:
		return "request_too_large"
	case status == 429:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	}
	if code == "overloaded_error" {
		return "overloaded_error"
	}
	return "api_error"
}

func openAIErrorType(status int) string {
	switch {
	case status == 400:
		return "invalid_request_error"
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 429:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	}
	return "invalid_request_error"
}

// StopReasonFromFinish 把 OpenAI finish_reason 映射成 Anthropic stop_reason。
func StopReasonFromFinish(finish string) string {
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "end_turn"
	case "":
		return "end_turn"
	}
	return "end_turn"
}

// FinishFromStopReason 把 Anthropic stop_reason 映射成 OpenAI finish_reason。
func FinishFromStopReason(stop string, hasToolUse bool) string {
	if hasToolUse {
		return "tool_calls"
	}
	switch stop {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "stop_sequence", "end_turn", "":
		return "stop"
	}
	return "stop"
}

// DescribeUsage 生成人类可读的用量摘要（日志用）。
func DescribeUsage(u AnthropicUsage) string {
	return fmt.Sprintf("in=%d out=%d cache_read=%d cache_write=%d",
		u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens)
}
