package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ---- OpenAI Responses 请求体 ----

// ResponsesRequest 是 /v1/responses 请求。
type ResponsesRequest struct {
	Model              string              `json:"model"`
	Input              json.RawMessage     `json:"input"`
	Instructions       string              `json:"instructions,omitempty"`
	MaxOutputTokens    int                 `json:"max_output_tokens,omitempty"`
	Temperature        *float64            `json:"temperature,omitempty"`
	TopP               *float64            `json:"top_p,omitempty"`
	Stream             bool                `json:"stream,omitempty"`
	Tools              []ResponsesTool     `json:"tools,omitempty"`
	ToolChoice         json.RawMessage     `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool               `json:"parallel_tool_calls,omitempty"`
	PreviousResponseID string              `json:"previous_response_id,omitempty"`
	Reasoning          *ResponsesReasoning `json:"reasoning,omitempty"`
	Store              *bool               `json:"store,omitempty"`
	Metadata           map[string]any      `json:"metadata,omitempty"`
	Truncation         string              `json:"truncation,omitempty"`
}

// ResponsesTool 是 Responses 协议的工具定义。
//
// 支持 type=function（标准）、custom（自由文本输入，如 apply_patch）、
// local_shell / shell（本地命令执行）。
type ResponsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
	Format      json.RawMessage `json:"format,omitempty"`
}

// ResponsesReasoning 是推理参数。
type ResponsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// ---- Responses 输入项 ----

// ResponsesInputItem 是 input 数组里的一项（消息或工具输出）。
type ResponsesInputItem struct {
	Type      string          `json:"type,omitempty"`
	Role      string          `json:"role,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	Name      string          `json:"name,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Input     string          `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
}

// ResponsesContentPart 是 Responses 内容块。
type ResponsesContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Refusal  string `json:"refusal,omitempty"`
}

// 自由文本型工具（custom）在上游没有原生的「无参数字符串输入」概念，
// 统一包成单字段对象，并在 description 里说明该传哪个字段。
const customInputField = "input"

// ResponsesToAnthropic 把 Responses 请求翻译成上游 Anthropic Messages 请求。
func ResponsesToAnthropic(req *ResponsesRequest, model string, defaultMaxTokens int) (*AnthropicRequest, error) {
	out := &AnthropicRequest{Model: model}
	out.MaxTokens = firstNonZero(req.MaxOutputTokens, defaultMaxTokens)
	if out.MaxTokens <= 0 {
		out.MaxTokens = 8192
	}
	out.Temperature = req.Temperature
	out.TopP = req.TopP
	out.Stream = req.Stream
	if req.Instructions != "" {
		out.System = MarshalContent(req.Instructions)
	}

	items, err := parseResponsesInput(req.Input)
	if err != nil {
		return nil, err
	}
	var msgs []AnthropicMsg
	appendBlocks := func(role string, blocks []ContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			var prev []ContentBlock
			if err := json.Unmarshal(msgs[n-1].Content, &prev); err == nil {
				msgs[n-1].Content = MarshalContent(append(prev, blocks...))
				return
			}
		}
		msgs = append(msgs, AnthropicMsg{Role: role, Content: MarshalContent(blocks)})
	}

	for _, it := range items {
		switch it.Type {
		case "message", "":
			role := it.Role
			if role == "system" || role == "developer" {
				if txt := responseContentText(it.Content); txt != "" {
					var prev string
					if len(out.System) > 0 {
						_ = json.Unmarshal(out.System, &prev)
					}
					if prev != "" {
						prev += "\n\n"
					}
					out.System = MarshalContent(prev + txt)
				}
				continue
			}
			if role == "assistant" {
				appendBlocks("assistant", responseUserBlocks(it.Content))
				continue
			}
			appendBlocks("user", responseUserBlocks(it.Content))
		case "function_call":
			input := normalizeToolInput(it.Arguments)
			appendBlocks("assistant", []ContentBlock{{
				Type: "tool_use", ID: orDefault(it.CallID, "toolu_"+shortID()),
				Name: it.Name, Input: input,
			}})
		case "custom_tool_call":
			input, _ := json.Marshal(map[string]string{customInputField: it.Input})
			appendBlocks("assistant", []ContentBlock{{
				Type: "tool_use", ID: orDefault(it.CallID, "toolu_"+shortID()),
				Name: it.Name, Input: input,
			}})
		case "local_shell_call", "shell_call":
			args := it.Arguments
			if len(strings.TrimSpace(args)) == 0 {
				args = it.Input
			}
			appendBlocks("assistant", []ContentBlock{{
				Type: "tool_use", ID: orDefault(it.CallID, "toolu_"+shortID()),
				Name: orDefault(it.Name, shellToolName(it.Type)), Input: normalizeToolInput(args),
			}})
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output":
			text := responseContentText(it.Output)
			appendBlocks("user", []ContentBlock{{
				Type: "tool_result", ToolUseID: it.CallID, Content: MarshalContent(text),
			}})
		case "reasoning":
			// 上游不接收历史上的 reasoning 块，跳过（发送会导致 400）。
			continue
		default:
			// 未知项忽略而不是整体失败：客户端版本差异常见。
			continue
		}
	}

	if len(msgs) == 0 {
		return nil, fmt.Errorf("input 翻译后为空")
	}
	if msgs[0].Role != "user" {
		msgs = append([]AnthropicMsg{{Role: "user", Content: MarshalContent("继续")}}, msgs...)
	}
	out.Messages = msgs

	tools, choice := responsesTools(req)
	out.Tools = tools
	out.ToolChoice = choice
	return out, nil
}

func shellToolName(kind string) string {
	if kind == "local_shell_call" {
		return "local_shell"
	}
	return "shell"
}

// parseResponsesInput 把 input 统一成项数组。
// input 可以是纯字符串、单条消息对象，或项数组。
func parseResponsesInput(raw json.RawMessage) ([]ResponsesInputItem, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("input 不能为空")
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, fmt.Errorf("input 不能为空")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("input 字符串解析失败: %w", err)
		}
		return []ResponsesInputItem{{
			Type: "message", Role: "user", Content: MarshalContent(s),
		}}, nil
	}
	if trimmed[0] == '{' {
		var one ResponsesInputItem
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, fmt.Errorf("input 对象解析失败: %w", err)
		}
		return []ResponsesInputItem{one}, nil
	}
	var items []ResponsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("input 数组解析失败: %w", err)
	}
	return items, nil
}

// responseUserBlocks 把 Responses content 翻成 Anthropic 块。
func responseUserBlocks(raw json.RawMessage) []ContentBlock {
	if len(raw) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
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
	var parts []ResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return []ContentBlock{{Type: "text", Text: trimmed}}
	}
	var blocks []ContentBlock
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "summary_text":
			if p.Text != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: p.Text})
			}
		case "input_image", "image_url":
			if p.ImageURL == "" {
				continue
			}
			if b, ok := imageBlockFromURL(p.ImageURL); ok {
				blocks = append(blocks, b)
			}
		case "refusal":
			if p.Refusal != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: p.Refusal})
			}
		}
	}
	return blocks
}

func responseContentText(raw json.RawMessage) string {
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
	if trimmed[0] == '{' {
		var p ResponsesContentPart
		if err := json.Unmarshal(raw, &p); err == nil && p.Text != "" {
			return p.Text
		}
	}
	var parts []ResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				sb.WriteString(p.Text)
			}
			if p.Refusal != "" {
				sb.WriteString(p.Refusal)
			}
		}
		return sb.String()
	}
	return trimmed
}

// responsesTools 把 Responses 工具翻成 Anthropic 工具。
func responsesTools(req *ResponsesRequest) ([]AnthropicTool, json.RawMessage) {
	var tools []AnthropicTool
	for _, t := range req.Tools {
		switch t.Type {
		case "function":
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, AnthropicTool{Name: t.Name, Description: t.Description, InputSchema: schema})
		case "custom":
			// 自由文本输入工具（apply_patch 等）：上游需要对象 schema，
			// 于是包成单字段，并在描述里固定字段名。
			schema := json.RawMessage(`{"type":"object","properties":{"` + customInputField +
				`":{"type":"string","description":"完整的原始输入文本"}},"required":["` + customInputField + `"]}`)
			desc := t.Description
			if desc == "" {
				desc = "自由文本输入工具"
			}
			desc += "（把完整原始内容作为 " + customInputField + " 字段传入）"
			tools = append(tools, AnthropicTool{Name: t.Name, Description: desc, InputSchema: schema})
		case "local_shell", "shell":
			name := orDefault(t.Name, t.Type)
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}}},"required":["command"]}`)
			}
			desc := t.Description
			if desc == "" {
				desc = "在本地执行 shell 命令"
			}
			tools = append(tools, AnthropicTool{Name: name, Description: desc, InputSchema: schema})
		default:
			// web_search / file_search / computer_use 等上游无对应能力，跳过。
			continue
		}
	}
	var choice json.RawMessage
	if len(req.ToolChoice) > 0 && len(tools) > 0 {
		var asString string
		if err := json.Unmarshal(req.ToolChoice, &asString); err == nil {
			switch asString {
			case "auto":
				choice = json.RawMessage(`{"type":"auto"}`)
			case "none":
				choice = json.RawMessage(`{"type":"none"}`)
			case "required":
				choice = json.RawMessage(`{"type":"any"}`)
			}
		} else {
			var asObj struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(req.ToolChoice, &asObj); err == nil && asObj.Name != "" {
				b, _ := json.Marshal(map[string]any{"type": "tool", "name": asObj.Name})
				choice = b
			}
		}
	}
	return tools, choice
}

// ---- Responses 响应体 ----

// ResponsesObject 是 /v1/responses 的响应对象。
type ResponsesObject struct {
	ID                 string             `json:"id"`
	Object             string             `json:"object"`
	CreatedAt          int64              `json:"created_at"`
	Status             string             `json:"status"`
	Model              string             `json:"model"`
	Output             []ResponsesOutput  `json:"output"`
	Usage              *ResponsesUsage    `json:"usage,omitempty"`
	IncompleteDetails  *IncompleteDetails `json:"incomplete_details,omitempty"`
	Error              any                `json:"error"`
	ParallelToolCalls  bool               `json:"parallel_tool_calls"`
	PreviousResponseID any                `json:"previous_response_id"`
	Instructions       any                `json:"instructions"`
}

// IncompleteDetails 说明为何未完成。
type IncompleteDetails struct {
	Reason string `json:"reason"`
}

// ResponsesUsage 是 Responses 协议的用量。
type ResponsesUsage struct {
	InputTokens         int                  `json:"input_tokens"`
	InputTokensDetails  *InputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokens        int                  `json:"output_tokens"`
	OutputTokensDetails *OutputTokensDetails `json:"output_tokens_details,omitempty"`
	TotalTokens         int                  `json:"total_tokens"`
}

// InputTokensDetails 是输入明细。
type InputTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// OutputTokensDetails 是输出明细。
type OutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// ResponsesOutput 是输出项（message / function_call / custom_tool_call）。
type ResponsesOutput struct {
	Type    string                 `json:"type"`
	ID      string                 `json:"id"`
	Status  string                 `json:"status,omitempty"`
	Role    string                 `json:"role,omitempty"`
	Content []ResponsesContentPart `json:"content,omitempty"`

	// function_call
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`

	// custom_tool_call
	Input string `json:"input,omitempty"`
}

// MessagesToResponses 把上游响应翻成 Responses 对象。
func MessagesToResponses(resp *AnthropicResponse, model string, customTools map[string]bool) *ResponsesObject {
	var output []ResponsesOutput
	var text strings.Builder
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			out := ResponsesOutput{
				Type:   "function_call",
				ID:     "fc_" + randomHex(12),
				CallID: orDefault(b.ID, "call_"+randomHex(8)),
				Name:   b.Name,
			}
			if customTools[b.Name] {
				out.Type = "custom_tool_call"
				out.Input = extractCustomInput(b.Input)
				out.Arguments = ""
			} else {
				out.Arguments = orDefault(string(b.Input), "{}")
			}
			output = append(output, out)
		}
	}
	if text.Len() > 0 || len(output) == 0 {
		output = append([]ResponsesOutput{{
			Type:   "message",
			ID:     "msg_" + randomHex(12),
			Status: "completed",
			Role:   "assistant",
			Content: []ResponsesContentPart{{
				Type: "output_text", Text: text.String(),
			}},
		}}, output...)
	}
	u := resp.Usage
	ru := &ResponsesUsage{
		InputTokens:        u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:       u.OutputTokens,
		TotalTokens:        u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens,
		InputTokensDetails: &InputTokensDetails{CachedTokens: u.CacheReadInputTokens},
	}
	obj := &ResponsesObject{
		ID:        "resp_" + randomHex(16),
		Object:    "response",
		CreatedAt: NowUnix(),
		Status:    "completed",
		Model:     model,
		Output:    output,
		Usage:     ru,
	}
	if resp.StopReason == "max_tokens" {
		obj.Status = "incomplete"
		obj.IncompleteDetails = &IncompleteDetails{Reason: "max_output_tokens"}
	}
	return obj
}

func extractCustomInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return string(raw)
	}
	if v, ok := obj[customInputField].(string); ok {
		return v
	}
	// 模型可能直接用了别的字段名，退回第一个字符串值。
	for _, v := range obj {
		if s, ok := v.(string); ok {
			return s
		}
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

// ResponsesStreamWriter 生成 Responses 协议的 SSE 事件。
type ResponsesStreamWriter struct {
	ID             string
	Model          string
	Seq            int
	Created        int64
	includeCreated bool

	msgID       string
	msgIndex    int
	sentCreated bool
	sentMsgAdd  bool
	textOpen    bool
	textBuf     strings.Builder

	customTools map[string]bool
	calls       []ResponsesOutput
	finalUsage  *AnthropicUsage
	stopReason  string
}

// NewResponsesStreamWriter 构造流式写入器。
func NewResponsesStreamWriter(model string, customTools map[string]bool) *ResponsesStreamWriter {
	return &ResponsesStreamWriter{
		ID:          "resp_" + randomHex(16),
		Model:       model,
		Created:     NowUnix(),
		msgID:       "msg_" + randomHex(12),
		customTools: customTools,
	}
}

func (w *ResponsesStreamWriter) ev(name string, payload map[string]any) []byte {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["type"] = name
	payload["sequence_number"] = w.Seq
	w.Seq++
	b, _ := json.Marshal(payload)
	return []byte("event: " + name + "\ndata: " + string(b) + "\n\n")
}

func (w *ResponsesStreamWriter) baseResponse(status string) map[string]any {
	return map[string]any{
		"id":                   w.ID,
		"object":               "response",
		"created_at":           w.Created,
		"status":               status,
		"model":                w.Model,
		"output":               []any{},
		"error":                nil,
		"parallel_tool_calls":  true,
		"previous_response_id": nil,
		"instructions":         nil,
	}
}

// Begin 输出 response.created / response.in_progress。
func (w *ResponsesStreamWriter) Begin() [][]byte {
	if w.sentCreated {
		return nil
	}
	w.sentCreated = true
	return [][]byte{
		w.ev("response.created", map[string]any{"response": w.baseResponse("in_progress")}),
		w.ev("response.in_progress", map[string]any{"response": w.baseResponse("in_progress")}),
	}
}

// OnEvent 处理上游事件，返回 SSE 字节列表。
func (w *ResponsesStreamWriter) OnEvent(evt *StreamEvent) [][]byte {
	var out [][]byte
	switch evt.Type {
	case "message_start":
		out = append(out, w.Begin()...)
		if evt.Usage != nil {
			u := *evt.Usage
			w.finalUsage = &u
		}
	case "content_block_start":
		if evt.Block == nil {
			break
		}
		switch evt.Block.Type {
		case "text":
			out = append(out, w.openText()...)
			if evt.Block.Text != "" {
				out = append(out, w.textDelta(evt.Block.Text)...)
			}
		case "tool_use":
			out = append(out, w.closeText()...)
			out = append(out, w.callEvents(evt.Block)...)
		}
	case "content_block_delta":
		if evt.TextDelta != "" {
			out = append(out, w.openText()...)
			out = append(out, w.textDelta(evt.TextDelta)...)
		}
		if evt.JSONDelta != "" {
			// 流式工具参数：上游逐段下发，攒到收尾一次性下发完整对象，
			// 避免下游拿到半截 JSON。
			if n := len(w.calls); n > 0 {
				var obj map[string]any
				cur := w.calls[n-1]
				if err := json.Unmarshal([]byte(orDefault(cur.Arguments, "{}")), &obj); err != nil || obj == nil {
					obj = map[string]any{}
				}
				cur.Arguments = cur.Arguments + evt.JSONDelta
				w.calls[n-1] = cur
			}
		}
	case "content_block_stop":
	case "message_delta":
		if evt.StopReason != "" {
			w.stopReason = evt.StopReason
		}
		if evt.Usage != nil {
			u := *evt.Usage
			if w.finalUsage != nil && u.InputTokens == 0 {
				u.InputTokens = w.finalUsage.InputTokens
				u.CacheReadInputTokens = w.finalUsage.CacheReadInputTokens
				u.CacheCreationInputTokens = w.finalUsage.CacheCreationInputTokens
			}
			w.finalUsage = &u
		}
	}
	return out
}

func (w *ResponsesStreamWriter) openText() [][]byte {
	if w.textOpen {
		return nil
	}
	w.textOpen = true
	w.sentMsgAdd = true
	item := map[string]any{
		"id": w.msgID, "type": "message", "status": "in_progress",
		"role": "assistant", "content": []any{},
	}
	return [][]byte{
		w.ev("response.output_item.added", map[string]any{
			"output_index": 0, "item": item,
		}),
		w.ev("response.content_part.added", map[string]any{
			"item_id": w.msgID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		}),
	}
}

func (w *ResponsesStreamWriter) textDelta(text string) [][]byte {
	w.textBuf.WriteString(text)
	return [][]byte{
		w.ev("response.output_text.delta", map[string]any{
			"item_id": w.msgID, "output_index": 0, "content_index": 0,
			"delta": text,
		}),
	}
}

func (w *ResponsesStreamWriter) closeText() [][]byte {
	if !w.textOpen {
		return nil
	}
	w.textOpen = false
	full := w.textBuf.String()
	item := map[string]any{
		"id": w.msgID, "type": "message", "status": "completed",
		"role":    "assistant",
		"content": []ResponsesContentPart{{Type: "output_text", Text: full}},
	}
	return [][]byte{
		w.ev("response.output_text.done", map[string]any{
			"item_id": w.msgID, "output_index": 0, "content_index": 0, "text": full,
		}),
		w.ev("response.content_part.done", map[string]any{
			"item_id": w.msgID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": full, "annotations": []any{}},
		}),
		w.ev("response.output_item.done", map[string]any{
			"output_index": 0, "item": item,
		}),
	}
}

func (w *ResponsesStreamWriter) callEvents(block *ContentBlock) [][]byte {
	item := ResponsesOutput{
		Type:   "function_call",
		ID:     "fc_" + randomHex(12),
		Status: "in_progress",
		CallID: orDefault(block.ID, "call_"+randomHex(8)),
		Name:   block.Name,
	}
	isCustom := w.customTools[block.Name]
	if isCustom {
		item.Type = "custom_tool_call"
		item.Input = extractCustomInput(block.Input)
	} else {
		item.Arguments = orDefault(string(block.Input), "{}")
	}
	w.calls = append(w.calls, item)
	idx := w.msgIndex + 1
	w.msgIndex = idx
	return [][]byte{
		w.ev("response.output_item.added", map[string]any{
			"output_index": idx, "item": item,
		}),
	}
}

// End 收尾：完成所有未闭合项 + response.completed。
func (w *ResponsesStreamWriter) End() [][]byte {
	var out [][]byte
	out = append(out, w.closeText()...)

	// 工具调用在收尾时一次性给出完整参数。
	for i, call := range w.calls {
		idx := i + 1
		done := call
		done.Status = "completed"
		if done.Type == "custom_tool_call" {
			out = append(out,
				w.ev("response.custom_tool_call_input.delta", map[string]any{
					"item_id": done.ID, "output_index": idx, "delta": done.Input,
				}),
				w.ev("response.custom_tool_call_input.done", map[string]any{
					"item_id": done.ID, "output_index": idx, "input": done.Input,
				}),
			)
		} else {
			out = append(out,
				w.ev("response.function_call_arguments.delta", map[string]any{
					"item_id": done.ID, "output_index": idx, "delta": done.Arguments,
				}),
				w.ev("response.function_call_arguments.done", map[string]any{
					"item_id": done.ID, "output_index": idx, "arguments": done.Arguments,
				}),
			)
		}
		out = append(out, w.ev("response.output_item.done", map[string]any{
			"output_index": idx, "item": done,
		}))
	}

	final := w.baseResponse("completed")
	var output []any
	if w.textBuf.Len() > 0 || len(w.calls) == 0 {
		output = append(output, map[string]any{
			"id": w.msgID, "type": "message", "status": "completed", "role": "assistant",
			"content": []ResponsesContentPart{{Type: "output_text", Text: w.textBuf.String()}},
		})
	}
	for _, c := range w.calls {
		c.Status = "completed"
		output = append(output, c)
	}
	final["output"] = output
	if w.finalUsage != nil {
		u := w.finalUsage
		in := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		final["usage"] = &ResponsesUsage{
			InputTokens:        in,
			OutputTokens:       u.OutputTokens,
			TotalTokens:        in + u.OutputTokens,
			InputTokensDetails: &InputTokensDetails{CachedTokens: u.CacheReadInputTokens},
		}
	}
	if w.stopReason == "max_tokens" {
		final["status"] = "incomplete"
		final["incomplete_details"] = &IncompleteDetails{Reason: "max_output_tokens"}
	}
	out = append(out, w.ev("response.completed", map[string]any{"response": final}))
	return out
}

// Usage 返回累计用量。
func (w *ResponsesStreamWriter) Usage() *AnthropicUsage { return w.finalUsage }

// Fail 输出 response.failed。
func (w *ResponsesStreamWriter) Fail(message string) [][]byte {
	resp := w.baseResponse("failed")
	resp["error"] = map[string]any{"code": "upstream_error", "message": message}
	return [][]byte{w.ev("response.failed", map[string]any{"response": resp})}
}
