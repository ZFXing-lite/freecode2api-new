package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ---- OpenAI 响应体 ----

// ChatCompletion 是 OpenAI 非流式响应。
type ChatCompletion struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage,omitempty"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
}

// Choice 是一条候选回复。
type Choice struct {
	Index        int      `json:"index"`
	Message      *RespMsg `json:"message,omitempty"`
	Delta        *RespMsg `json:"delta,omitempty"`
	FinishReason *string  `json:"finish_reason"`
	Logprobs     any      `json:"logprobs"`
}

// RespMsg 是回复消息（非流式用 Message，流式用 Delta）。
type RespMsg struct {
	Role             string         `json:"role,omitempty"`
	Content          *string        `json:"content,omitempty"`
	ReasoningContent *string        `json:"reasoning_content,omitempty"`
	ToolCalls        []ChatToolCall `json:"tool_calls,omitempty"`
	Refusal          *string        `json:"refusal,omitempty"`
}

// Usage 是 OpenAI 用量。
type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

// PromptTokensDetails 是 prompt 明细。
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// CompletionTokensDetails 是 completion 明细。
type CompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// MessagesToChat 把上游 Anthropic 响应翻译成 OpenAI ChatCompletion。
func MessagesToChat(resp *AnthropicResponse, model string) *ChatCompletion {
	var text strings.Builder
	var reasoning strings.Builder
	var toolCalls []ChatToolCall
	idx := 0
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking":
			reasoning.WriteString(b.Thinking)
		case "tool_use":
			args := string(b.Input)
			if args == "" {
				args = "{}"
			}
			i := idx
			toolCalls = append(toolCalls, ChatToolCall{
				Index: &i,
				ID:    b.ID,
				Type:  "function",
				Function: ChatFunctionCall{
					Name:      b.Name,
					Arguments: args,
				},
			})
			idx++
		}
	}
	content := text.String()
	msg := &RespMsg{Role: "assistant", Content: &content}
	if reasoning.Len() > 0 {
		r := reasoning.String()
		msg.ReasoningContent = &r
	}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}
	finish := FinishFromStopReason(resp.StopReason, len(toolCalls) > 0)
	u := chatUsage(resp.Usage)
	return &ChatCompletion{
		ID:      normalizeID(resp.ID, "chatcmpl"),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   orDefault(model, resp.Model),
		Choices: []Choice{{
			Index:        0,
			Message:      msg,
			FinishReason: &finish,
		}},
		Usage: &u,
	}
}

func chatUsage(u AnthropicUsage) Usage {
	prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	out := Usage{
		PromptTokens:     prompt,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      prompt + u.OutputTokens,
	}
	if u.CacheReadInputTokens > 0 {
		out.PromptTokensDetails = &PromptTokensDetails{CachedTokens: u.CacheReadInputTokens}
	}
	return out
}

// normalizeID 把上游 id 换成下游协议的 id 形状。
func normalizeID(id, prefix string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return prefix + "-" + randomHex(12)
	}
	switch {
	case strings.HasPrefix(id, prefix+"-"):
		return id
	case strings.HasPrefix(id, "msg_"):
		return prefix + "-" + strings.TrimPrefix(id, "msg_")
	}
	return prefix + "-" + id
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func shortID() string { return randomHex(8) }

// ---- SSE 流式 ----

// StreamEvent 是从上游 Anthropic SSE 解析出的事件。
type StreamEvent struct {
	Type    string
	Index   int
	BlockID string

	// message_start / message_delta
	Usage      *AnthropicUsage
	StopReason string

	// content_block_start
	Block *ContentBlock

	// content_block_delta
	TextDelta     string
	JSONDelta     string
	ThinkingDelta string
}

// ParseSSEEvent 解析一条 Anthropic SSE 事件（event + data）。
func ParseSSEEvent(eventName string, data []byte) (*StreamEvent, error) {
	var env struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message *struct {
			ID    string         `json:"id"`
			Usage AnthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock *ContentBlock `json:"content_block"`
		Delta        *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *AnthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("SSE 事件解析失败: %w", err)
	}
	typ := env.Type
	if typ == "" {
		typ = eventName
	}
	ev := &StreamEvent{Type: typ, Index: env.Index}
	if env.Message != nil {
		ev.BlockID = env.Message.ID
		u := env.Message.Usage
		ev.Usage = &u
	}
	if env.ContentBlock != nil {
		ev.Block = env.ContentBlock
	}
	if env.Delta != nil {
		ev.TextDelta = env.Delta.Text
		ev.JSONDelta = env.Delta.PartialJSON
		ev.ThinkingDelta = env.Delta.Thinking
		ev.StopReason = env.Delta.StopReason
	}
	if env.Usage != nil {
		ev.Usage = env.Usage
	}
	return ev, nil
}

// ChatStreamWriter 把上游 Anthropic SSE 事件翻译成 OpenAI SSE 分块。
//
// 生命周期：
//
//	Begin()  → role 分块
//		每个 content_block_start / delta → 增量分块
//		End()    → 带 finish_reason 的分块 + [DONE]
type ChatStreamWriter struct {
	ID           string
	Model        string
	Created      int64
	hasSentRole  bool
	toolIndex    map[int]int // Anthropic block index → OpenAI tool_calls index
	nextTool     int
	hasTool      bool
	finalUsage   *Usage
	includeUsage bool
}

// NewChatStreamWriter 构造流式写入器。
func NewChatStreamWriter(id, model string, includeUsage bool) *ChatStreamWriter {
	return &ChatStreamWriter{
		ID:           normalizeID(id, "chatcmpl"),
		Model:        model,
		Created:      time.Now().Unix(),
		toolIndex:    map[int]int{},
		includeUsage: includeUsage,
	}
}

// Chunk 构造一个 OpenAI SSE data 载荷。
func (w *ChatStreamWriter) chunk(delta *RespMsg, finish *string) []byte {
	c := ChatCompletion{
		ID:      w.ID,
		Object:  "chat.completion.chunk",
		Created: w.Created,
		Model:   w.Model,
		Choices: []Choice{{Index: 0, Delta: delta, FinishReason: finish}},
	}
	b, _ := json.Marshal(c)
	return b
}

// Begin 输出首块（role=assistant）。
func (w *ChatStreamWriter) Begin() []byte {
	if w.hasSentRole {
		return nil
	}
	w.hasSentRole = true
	return w.chunk(&RespMsg{Role: "assistant", Content: strPtr("")}, nil)
}

// OnEvent 处理一个上游事件，返回需要下发的 OpenAI SSE 载荷列表。
func (w *ChatStreamWriter) OnEvent(ev *StreamEvent) [][]byte {
	var out [][]byte
	switch ev.Type {
	case "message_start":
		if ev.Usage != nil {
			u := chatUsage(*ev.Usage)
			w.finalUsage = &u
		}
		if b := w.Begin(); b != nil {
			out = append(out, b)
		}
	case "content_block_start":
		if ev.Block == nil {
			break
		}
		switch ev.Block.Type {
		case "tool_use":
			idx := w.nextTool
			w.toolIndex[ev.Index] = idx
			w.nextTool++
			w.hasTool = true
			call := ChatToolCall{
				Index:    &idx,
				ID:       ev.Block.ID,
				Type:     "function",
				Function: ChatFunctionCall{Name: ev.Block.Name, Arguments: ""},
			}
			out = append(out, w.chunk(&RespMsg{ToolCalls: []ChatToolCall{call}}, nil))
		case "text":
			if ev.Block.Text != "" {
				out = append(out, w.chunk(&RespMsg{Content: strPtr(ev.Block.Text)}, nil))
			}
		}
	case "content_block_delta":
		if ev.TextDelta != "" {
			out = append(out, w.chunk(&RespMsg{Content: strPtr(ev.TextDelta)}, nil))
		}
		if ev.ThinkingDelta != "" {
			out = append(out, w.chunk(&RespMsg{ReasoningContent: strPtr(ev.ThinkingDelta)}, nil))
		}
		if ev.JSONDelta != "" {
			idx, ok := w.toolIndex[ev.Index]
			if !ok {
				idx = w.nextTool
				w.toolIndex[ev.Index] = idx
				w.nextTool++
			}
			w.hasTool = true
			call := ChatToolCall{Index: &idx, Function: ChatFunctionCall{Arguments: ev.JSONDelta}}
			out = append(out, w.chunk(&RespMsg{ToolCalls: []ChatToolCall{call}}, nil))
		}
	case "message_delta":
		if ev.Usage != nil {
			u := chatUsage(*ev.Usage)
			if w.finalUsage != nil {
				// message_delta 只带 output_tokens，input 用 message_start 的。
				if u.PromptTokens == 0 {
					u.PromptTokens = w.finalUsage.PromptTokens
				}
				u.TotalTokens = u.PromptTokens + u.CompletionTokens
				if u.PromptTokensDetails == nil {
					u.PromptTokensDetails = w.finalUsage.PromptTokensDetails
				}
			}
			w.finalUsage = &u
		}
		finish := FinishFromStopReason(ev.StopReason, w.hasTool)
		out = append(out, w.chunk(&RespMsg{}, &finish))
	}
	return out
}

// End 输出收尾分块（用量 + [DONE] 由调用方拼接）。
func (w *ChatStreamWriter) End() [][]byte {
	var out [][]byte
	if w.finalUsage != nil && w.includeUsage {
		c := ChatCompletion{
			ID:      w.ID,
			Object:  "chat.completion.chunk",
			Created: w.Created,
			Model:   w.Model,
			Choices: []Choice{},
			Usage:   w.finalUsage,
		}
		b, _ := json.Marshal(c)
		out = append(out, b)
	}
	return out
}

// Usage 返回累计用量。
func (w *ChatStreamWriter) Usage() *Usage { return w.finalUsage }

func strPtr(s string) *string { return &s }
