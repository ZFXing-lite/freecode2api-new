package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ---- OpenAI 请求体 ----

// ChatRequest 是 OpenAI /v1/chat/completions 请求。
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []ChatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	Tools               []ChatTool      `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Functions           []ChatFunction  `json:"functions,omitempty"`
	FunctionCall        json.RawMessage `json:"function_call,omitempty"`
	ResponseFormat      json.RawMessage `json:"response_format,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	N                   int             `json:"n,omitempty"`
	User                string          `json:"user,omitempty"`
}

// StreamOptions 控制流式是否返回用量。
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatMessage 是一条 OpenAI 消息。
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []ChatToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Refusal    string          `json:"refusal,omitempty"`
}

// ChatToolCall 是模型发起的工具调用。
type ChatToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function ChatFunctionCall `json:"function"`
}

// ChatFunctionCall 是工具调用的函数体。
type ChatFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

// ChatTool 是 OpenAI 工具定义。
type ChatTool struct {
	Type     string       `json:"type"`
	Function ChatFunction `json:"function"`
}

// ChatFunction 是工具函数定义。
type ChatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ChatContentPart 是多模态内容块。
type ChatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *ChatImageURL `json:"image_url,omitempty"`
}

// ChatImageURL 是图片块。
type ChatImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ---- 翻译：OpenAI → Anthropic ----

// ChatToAnthropic 把 OpenAI chat 请求翻译成上游 Anthropic Messages 请求。
//
// 语义要点：
//   - system/developer 消息合并成 Anthropic 顶层 system
//   - assistant 的 tool_calls → tool_use 块；tool 消息 → user 里的 tool_result 块
//   - 相邻同角色消息合并：Anthropic 要求 user/assistant 交替
//   - 工具参数既可能是对象也可能是字符串，统一成对象
func ChatToAnthropic(req *ChatRequest, defaultMaxTokens int) (*AnthropicRequest, error) {
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("messages 不能为空")
	}
	out := &AnthropicRequest{
		Model:       req.Model,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      req.Stream,
	}
	out.MaxTokens = firstNonZero(req.MaxCompletionTokens, req.MaxTokens, defaultMaxTokens)
	if out.MaxTokens <= 0 {
		out.MaxTokens = 8192
	}
	if stop := parseStop(req.Stop); len(stop) > 0 {
		out.StopSequences = stop
	}

	var systemParts []string
	var msgs []AnthropicMsg

	appendMsg := func(role string, blocks []ContentBlock) {
		if len(blocks) == 0 {
			return
		}
		// 相邻同角色合并（Anthropic 不接受连续两条 user 或 assistant）。
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			var prev []ContentBlock
			if err := json.Unmarshal(msgs[n-1].Content, &prev); err == nil {
				merged := append(prev, blocks...)
				msgs[n-1].Content = MarshalContent(merged)
				return
			}
		}
		msgs = append(msgs, AnthropicMsg{Role: role, Content: MarshalContent(blocks)})
	}

	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system", "developer":
			if txt := contentToText(m.Content); txt != "" {
				systemParts = append(systemParts, txt)
			}
		case "user":
			blocks := toUserBlocks(m.Content)
			appendMsg("user", blocks)
		case "assistant":
			var blocks []ContentBlock
			if txt := contentToText(m.Content); txt != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: txt})
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, ContentBlock{
					Type:  "tool_use",
					ID:    orDefault(tc.ID, "toolu_"+shortID()),
					Name:  tc.Function.Name,
					Input: normalizeToolInput(tc.Function.Arguments),
				})
			}
			appendMsg("assistant", blocks)
		case "tool", "function":
			text := contentToText(m.Content)
			block := ContentBlock{
				Type:      "tool_result",
				ToolUseID: orDefault(m.ToolCallID, m.Name),
				Content:   MarshalContent(text),
			}
			appendMsg("user", []ContentBlock{block})
		default:
			return nil, fmt.Errorf("不支持的消息角色: %q", m.Role)
		}
	}

	if len(systemParts) > 0 {
		out.System = MarshalContent(strings.Join(systemParts, "\n\n"))
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("messages 翻译后为空")
	}
	// Anthropic 要求首条是 user。
	if msgs[0].Role != "user" {
		msgs = append([]AnthropicMsg{{Role: "user", Content: MarshalContent("继续")}}, msgs...)
	}

	tools, toolChoice, err := convertTools(req)
	if err != nil {
		return nil, err
	}
	out.Tools = tools
	out.ToolChoice = toolChoice
	out.Messages = msgs
	return out, nil
}

// convertTools 处理 tools / functions / tool_choice / function_call。
func convertTools(req *ChatRequest) ([]AnthropicTool, json.RawMessage, error) {
	var tools []AnthropicTool
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != "function" {
			// 非 function 类型（如 web_search）上游不支持，跳过而不是让整个请求失败。
			continue
		}
		schema := t.Function.Parameters
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		// Anthropic 的 input_schema 必须是对象类型。
		var probe map[string]any
		if err := json.Unmarshal(schema, &probe); err != nil {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		} else if _, ok := probe["type"]; !ok {
			probe["type"] = "object"
			if b, err := json.Marshal(probe); err == nil {
				schema = b
			}
		}
		tools = append(tools, AnthropicTool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: schema,
		})
	}
	// 兼容旧版 functions / function_call。
	if len(tools) == 0 && len(req.Functions) > 0 {
		for _, f := range req.Functions {
			schema := f.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, AnthropicTool{Name: f.Name, Description: f.Description, InputSchema: schema})
		}
	}

	var choice json.RawMessage
	raw := req.ToolChoice
	if len(raw) == 0 {
		raw = req.FunctionCall
	}
	if len(raw) > 0 && len(tools) > 0 {
		var asString string
		if err := json.Unmarshal(raw, &asString); err == nil {
			switch asString {
			case "auto":
				choice = json.RawMessage(`{"type":"auto"}`)
			case "none":
				choice = json.RawMessage(`{"type":"none"}`)
			case "required", "any":
				choice = json.RawMessage(`{"type":"any"}`)
			}
		} else {
			var asObj struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &asObj); err == nil {
				name := asObj.Function.Name
				if name == "" {
					name = asObj.Name
				}
				if name != "" {
					b, _ := json.Marshal(map[string]any{"type": "tool", "name": name})
					choice = b
				}
			}
		}
	}
	return tools, choice, nil
}

// toUserBlocks 把 OpenAI user content 翻译成 Anthropic 内容块。
func toUserBlocks(raw json.RawMessage) []ContentBlock {
	if len(raw) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 || trimmed == "null" {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if s == "" {
				return nil
			}
			return []ContentBlock{{Type: "text", Text: s}}
		}
	}
	var parts []ChatContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return []ContentBlock{{Type: "text", Text: trimmed}}
	}
	var blocks []ContentBlock
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text":
			if p.Text != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: p.Text})
			}
		case "image_url":
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				continue
			}
			if b, ok := imageBlockFromURL(p.ImageURL.URL); ok {
				blocks = append(blocks, b)
			}
		}
	}
	return blocks
}

// imageBlockFromURL 支持 data: URL 与远程 URL 两种图片形态。
func imageBlockFromURL(u string) (ContentBlock, bool) {
	if strings.HasPrefix(u, "data:") {
		// data:image/png;base64,xxxx
		rest := strings.TrimPrefix(u, "data:")
		semi := strings.Index(rest, ";")
		if semi < 0 {
			return ContentBlock{}, false
		}
		mediaType := normalizeMediaType(rest[:semi])
		tail := rest[semi+1:]
		const marker = "base64,"
		idx := strings.Index(tail, marker)
		if idx < 0 {
			return ContentBlock{}, false
		}
		data := tail[idx+len(marker):]
		if data == "" {
			return ContentBlock{}, false
		}
		return ContentBlock{
			Type:   "image",
			Source: &ImageSource{Type: "base64", MediaType: mediaType, Data: data},
		}, true
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return ContentBlock{
			Type:   "image",
			Source: &ImageSource{Type: "url", URL: u},
		}, true
	}
	return ContentBlock{}, false
}

// contentToText 把 content 压平成纯文本。
func contentToText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	var parts []ChatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "text" || p.Type == "input_text" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	// 可能直接是对象（有些客户端会把 content 传成 {"text": "..."}）。
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Text != "" {
		return obj.Text
	}
	return ""
}

// normalizeToolInput 把工具参数统一成 JSON 对象。
func normalizeToolInput(args string) json.RawMessage {
	args = strings.TrimSpace(args)
	if args == "" {
		return json.RawMessage(`{}`)
	}
	var probe any
	if err := json.Unmarshal([]byte(args), &probe); err != nil {
		// 不是合法 JSON：包成单个字段，至少不丢内容。
		b, _ := json.Marshal(map[string]string{"raw": args})
		return b
	}
	if _, ok := probe.(map[string]any); ok {
		return json.RawMessage(args)
	}
	b, _ := json.Marshal(map[string]any{"value": probe})
	return b
}

// parseStop 解析 stop：字符串或字符串数组。
func parseStop(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		var out []string
		for _, v := range arr {
			if v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	return nil
}

func firstNonZero(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
