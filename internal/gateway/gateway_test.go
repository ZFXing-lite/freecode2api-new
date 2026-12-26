package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatToAnthropicBasic(t *testing.T) {
	req := &ChatRequest{
		Model:     "free",
		MaxTokens: 128,
		Messages: []ChatMessage{
			{Role: "system", Content: json.RawMessage(`"你是助手"`)},
			{Role: "user", Content: json.RawMessage(`"你好"`)},
			{Role: "assistant", Content: json.RawMessage(`"你好，有什么事"`)},
			{Role: "user", Content: json.RawMessage(`"讲个笑话"`)},
		},
	}
	out, err := ChatToAnthropic(req, 8192)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out.Model != "free" || out.MaxTokens != 128 {
		t.Fatalf("基础字段不符: %+v", out)
	}
	if StringContent(out.System) != "你是助手" {
		t.Fatalf("system 未正确提取: %s", string(out.System))
	}
	if len(out.Messages) != 3 {
		t.Fatalf("消息数应为 3，实际 %d", len(out.Messages))
	}
	if out.Messages[0].Role != "user" || StringContent(out.Messages[0].Content) != "你好" {
		t.Fatalf("首条消息不符: %+v", out.Messages[0])
	}
}

func TestChatToAnthropicMergesSameRole(t *testing.T) {
	req := &ChatRequest{
		Model: "free",
		Messages: []ChatMessage{
			{Role: "user", Content: json.RawMessage(`"第一条"`)},
			{Role: "user", Content: json.RawMessage(`"第二条"`)},
		},
	}
	out, err := ChatToAnthropic(req, 8192)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if len(out.Messages) != 1 {
		t.Fatalf("相邻同角色应合并为 1 条，实际 %d", len(out.Messages))
	}
	var blocks []ContentBlock
	if err := json.Unmarshal(out.Messages[0].Content, &blocks); err != nil {
		t.Fatalf("内容块解析失败: %v", err)
	}
	if len(blocks) != 2 {
		t.Fatalf("合并后应有 2 个块，实际 %d", len(blocks))
	}
}

func TestChatToAnthropicToolCallRoundTrip(t *testing.T) {
	req := &ChatRequest{
		Model: "free",
		Tools: []ChatTool{{
			Type: "function",
			Function: ChatFunction{
				Name:        "read_file",
				Description: "读文件",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		}},
		Messages: []ChatMessage{
			{Role: "user", Content: json.RawMessage(`"读一下 a.txt"`)},
			{Role: "assistant", ToolCalls: []ChatToolCall{{
				ID: "call_1", Type: "function",
				Function: ChatFunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`},
			}}},
			{Role: "tool", ToolCallID: "call_1", Content: json.RawMessage(`"文件内容"`)},
		},
	}
	out, err := ChatToAnthropic(req, 8192)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "read_file" {
		t.Fatalf("工具未正确翻译: %+v", out.Tools)
	}
	// assistant(tool_use) + user(tool_result)
	if len(out.Messages) != 3 {
		t.Fatalf("消息数应为 3，实际 %d", len(out.Messages))
	}
	var asst []ContentBlock
	_ = json.Unmarshal(out.Messages[1].Content, &asst)
	if len(asst) != 1 || asst[0].Type != "tool_use" || asst[0].ID != "call_1" {
		t.Fatalf("tool_use 块不符: %+v", asst)
	}
	if string(asst[0].Input) != `{"path":"a.txt"}` {
		t.Fatalf("工具参数丢失: %s", string(asst[0].Input))
	}
	var res []ContentBlock
	_ = json.Unmarshal(out.Messages[2].Content, &res)
	if len(res) != 1 || res[0].Type != "tool_result" || res[0].ToolUseID != "call_1" {
		t.Fatalf("tool_result 块不符: %+v", res)
	}
}

func TestChatImagePart(t *testing.T) {
	req := &ChatRequest{
		Model: "free",
		Messages: []ChatMessage{{
			Role: "user",
			Content: json.RawMessage(`[
				{"type":"text","text":"看图"},
				{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}
			]`),
		}},
	}
	out, _ := ChatToAnthropic(req, 8192)
	var blocks []ContentBlock
	_ = json.Unmarshal(out.Messages[0].Content, &blocks)
	if len(blocks) != 2 {
		t.Fatalf("应有两个块，实际 %d", len(blocks))
	}
	if blocks[1].Type != "image" || blocks[1].Source == nil || blocks[1].Source.Data != "iVBORw0KGgo=" {
		t.Fatalf("图片块不符: %+v", blocks[1])
	}
	if blocks[1].Source.MediaType != "image/png" {
		t.Fatalf("MIME 不符: %s", blocks[1].Source.MediaType)
	}
}

func TestMessagesToChat(t *testing.T) {
	resp := &AnthropicResponse{
		ID:         "msg_abc123",
		StopReason: "end_turn",
		Content: []ContentBlock{
			{Type: "text", Text: "你好"},
			{Type: "text", Text: "世界"},
		},
		Usage: AnthropicUsage{InputTokens: 10, OutputTokens: 5},
	}
	c := MessagesToChat(resp, "free")
	if c.Object != "chat.completion" {
		t.Fatalf("object 不符: %s", c.Object)
	}
	if !strings.Contains(c.ID, "chatcmpl") {
		t.Fatalf("id 形状不符: %s", c.ID)
	}
	if *c.Choices[0].Message.Content != "你好世界" {
		t.Fatalf("文本拼接失败: %s", *c.Choices[0].Message.Content)
	}
	if *c.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason 不符: %s", *c.Choices[0].FinishReason)
	}
	if c.Usage.PromptTokens != 10 || c.Usage.CompletionTokens != 5 || c.Usage.TotalTokens != 15 {
		t.Fatalf("用量不符: %+v", c.Usage)
	}
}

func TestMessagesToChatWithToolUse(t *testing.T) {
	resp := &AnthropicResponse{
		StopReason: "tool_use",
		Content: []ContentBlock{{
			Type: "tool_use", ID: "toolu_1", Name: "read_file",
			Input: json.RawMessage(`{"path":"a.txt"}`),
		}},
	}
	c := MessagesToChat(resp, "free")
	if *c.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("应为 tool_calls，实际 %s", *c.Choices[0].FinishReason)
	}
	tc := c.Choices[0].Message.ToolCalls
	if len(tc) != 1 || tc[0].ID != "toolu_1" || tc[0].Function.Name != "read_file" {
		t.Fatalf("工具调用不符: %+v", tc)
	}
	if tc[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("参数不符: %s", tc[0].Function.Arguments)
	}
}

func TestChatStreamWriterFlow(t *testing.T) {
	w := NewChatStreamWriter("msg_x", "free", true)
	if b := w.Begin(); b == nil {
		t.Fatal("首块不应为空")
	}
	events := []*StreamEvent{
		{Type: "message_start", Usage: &AnthropicUsage{InputTokens: 12}},
		{Type: "content_block_start", Index: 0, Block: &ContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: 0, TextDelta: "你"},
		{Type: "content_block_delta", Index: 0, TextDelta: "好"},
		{Type: "message_delta", StopReason: "end_turn", Usage: &AnthropicUsage{OutputTokens: 3}},
	}
	var all []string
	for _, e := range events {
		for _, b := range w.OnEvent(e) {
			all = append(all, string(b))
		}
	}
	joined := strings.Join(all, "\n")
	if !strings.Contains(joined, `"content":"你"`) || !strings.Contains(joined, `"content":"好"`) {
		t.Fatalf("文本增量未下发: %s", joined)
	}
	if !strings.Contains(joined, `"finish_reason":"stop"`) {
		t.Fatalf("finish_reason 未下发: %s", joined)
	}
	end := w.End()
	if len(end) != 1 || !strings.Contains(string(end[0]), `"usage"`) {
		t.Fatalf("include_usage 时应输出用量块: %v", end)
	}
	if w.Usage() == nil || w.Usage().CompletionTokens != 3 {
		t.Fatalf("累计用量不符: %+v", w.Usage())
	}
}

func TestGeminiToAnthropic(t *testing.T) {
	topP := 0.9
	req := &GeminiRequest{
		SystemInstruction: &GeminiContent{Parts: []GeminiPart{{Text: "系统提示"}}},
		Contents: []GeminiContent{
			{Role: "user", Parts: []GeminiPart{{Text: "你好"}}},
			{Role: "model", Parts: []GeminiPart{{FunctionCall: &GeminiFuncCall{
				Name: "read_file", Args: json.RawMessage(`{"path":"a.txt"}`),
			}}}},
			{Role: "user", Parts: []GeminiPart{{FunctionResponse: &GeminiFuncResp{
				Name: "read_file", Response: json.RawMessage(`{"content":"hi"}`),
			}}}},
		},
		GenerationConfig: &GeminiConfig{MaxOutputTokens: 256, TopP: &topP},
		Tools: []GeminiTool{{FunctionDeclarations: []GeminiFuncDecl{{
			Name: "read_file", Description: "读文件",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}}}},
	}
	out, err := GeminiToAnthropic(req, "free", 8192)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out.MaxTokens != 256 {
		t.Fatalf("maxTokens 不符: %d", out.MaxTokens)
	}
	if StringContent(out.System) != "系统提示" {
		t.Fatalf("system 不符: %s", string(out.System))
	}
	if len(out.Tools) != 1 {
		t.Fatalf("工具未翻译: %+v", out.Tools)
	}
	// tool_use_id 必须按函数名回填到 tool_result
	var resBlocks []ContentBlock
	_ = json.Unmarshal(out.Messages[len(out.Messages)-1].Content, &resBlocks)
	if len(resBlocks) != 1 || resBlocks[0].Type != "tool_result" {
		t.Fatalf("tool_result 不符: %+v", resBlocks)
	}
	var useBlocks []ContentBlock
	for _, m := range out.Messages {
		var bs []ContentBlock
		_ = json.Unmarshal(m.Content, &bs)
		for _, b := range bs {
			if b.Type == "tool_use" {
				useBlocks = append(useBlocks, b)
			}
		}
	}
	if len(useBlocks) == 0 {
		t.Fatal("缺少 tool_use 块")
	}
	if resBlocks[0].ToolUseID != useBlocks[0].ID {
		t.Fatalf("tool_result 的 tool_use_id 未回填: %s vs %s", resBlocks[0].ToolUseID, useBlocks[0].ID)
	}
}

func TestMessagesToGemini(t *testing.T) {
	resp := &AnthropicResponse{
		StopReason: "end_turn",
		Content:    []ContentBlock{{Type: "text", Text: "回答"}},
		Usage:      AnthropicUsage{InputTokens: 7, OutputTokens: 2},
	}
	g := MessagesToGemini(resp, "free")
	if len(g.Candidates) != 1 {
		t.Fatalf("候选数不符: %d", len(g.Candidates))
	}
	if g.Candidates[0].Content.Parts[0].Text != "回答" {
		t.Fatalf("文本不符: %+v", g.Candidates[0].Content.Parts)
	}
	if g.Candidates[0].FinishReason != "STOP" {
		t.Fatalf("finishReason 不符: %s", g.Candidates[0].FinishReason)
	}
	if g.UsageMetadata.TotalTokenCount != 9 {
		t.Fatalf("用量不符: %+v", g.UsageMetadata)
	}
}

func TestResponsesToAnthropic(t *testing.T) {
	strict := true
	req := &ResponsesRequest{
		Model:        "free",
		Instructions: "系统提示",
		Input: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"读文件"}]},
			{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"a.txt\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"文件内容"},
			{"type":"custom_tool_call","call_id":"call_2","name":"apply_patch","input":"*** Begin Patch"}
		]`),
		Tools: []ResponsesTool{
			{Type: "function", Name: "read_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`), Strict: &strict},
			{Type: "custom", Name: "apply_patch", Description: "打补丁"},
		},
	}
	out, err := ResponsesToAnthropic(req, "free", 8192)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if StringContent(out.System) != "系统提示" {
		t.Fatalf("instructions 未转 system: %s", string(out.System))
	}
	if len(out.Tools) != 2 {
		t.Fatalf("工具数不符: %d", len(out.Tools))
	}
	// custom 工具应被改写成单字段对象 schema
	var custom AnthropicTool
	for _, tl := range out.Tools {
		if tl.Name == "apply_patch" {
			custom = tl
		}
	}
	if !strings.Contains(string(custom.InputSchema), `"input"`) {
		t.Fatalf("custom 工具 schema 未改写: %s", string(custom.InputSchema))
	}

	// 校验 function_call → tool_use、function_call_output → tool_result
	var sawUse, sawRes bool
	for _, m := range out.Messages {
		var bs []ContentBlock
		_ = json.Unmarshal(m.Content, &bs)
		for _, b := range bs {
			if b.Type == "tool_use" && b.ID == "call_1" && b.Name == "read_file" {
				sawUse = true
			}
			if b.Type == "tool_result" && b.ToolUseID == "call_1" {
				sawRes = true
			}
		}
	}
	if !sawUse || !sawRes {
		t.Fatalf("工具回合闭环失败 use=%v res=%v", sawUse, sawRes)
	}
}

func TestResponsesInputString(t *testing.T) {
	req := &ResponsesRequest{Model: "free", Input: json.RawMessage(`"你好"`)}
	out, err := ResponsesToAnthropic(req, "free", 8192)
	if err != nil {
		t.Fatalf("字符串 input 翻译失败: %v", err)
	}
	if StringContent(out.Messages[0].Content) != "你好" {
		t.Fatalf("内容不符: %s", string(out.Messages[0].Content))
	}
}

func TestMessagesToResponses(t *testing.T) {
	resp := &AnthropicResponse{
		StopReason: "tool_use",
		Content: []ContentBlock{
			{Type: "text", Text: "我先看看"},
			{Type: "tool_use", ID: "toolu_1", Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
			{Type: "tool_use", ID: "toolu_2", Name: "apply_patch",
				Input: json.RawMessage(`{"input":"*** Begin Patch"}`)},
		},
		Usage: AnthropicUsage{InputTokens: 100, OutputTokens: 20},
	}
	obj := MessagesToResponses(resp, "free", map[string]bool{"apply_patch": true})
	if obj.Object != "response" || obj.Status != "completed" {
		t.Fatalf("响应对象不符: %+v", obj)
	}
	if len(obj.Output) != 3 {
		t.Fatalf("输出项数应为 3，实际 %d", len(obj.Output))
	}
	if obj.Output[0].Type != "message" {
		t.Fatalf("首个输出应为 message: %s", obj.Output[0].Type)
	}
	if obj.Output[1].Type != "function_call" || obj.Output[1].CallID != "toolu_1" {
		t.Fatalf("function_call 不符: %+v", obj.Output[1])
	}
	if obj.Output[2].Type != "custom_tool_call" {
		t.Fatalf("custom 工具应标 custom_tool_call: %+v", obj.Output[2])
	}
	if obj.Output[2].Input != "*** Begin Patch" {
		t.Fatalf("custom input 提取失败: %q", obj.Output[2].Input)
	}
	if obj.Usage.TotalTokens != 120 {
		t.Fatalf("用量不符: %+v", obj.Usage)
	}
}

func TestResponsesStreamWriter(t *testing.T) {
	w := NewResponsesStreamWriter("free", map[string]bool{"apply_patch": true})
	var got []string
	add := func(bs [][]byte) {
		for _, b := range bs {
			got = append(got, string(b))
		}
	}
	add(w.Begin())
	add(w.OnEvent(&StreamEvent{Type: "message_start", Usage: &AnthropicUsage{InputTokens: 5}}))
	add(w.OnEvent(&StreamEvent{Type: "content_block_start", Index: 0, Block: &ContentBlock{Type: "text"}}))
	add(w.OnEvent(&StreamEvent{Type: "content_block_delta", Index: 0, TextDelta: "好"}))
	add(w.OnEvent(&StreamEvent{Type: "content_block_start", Index: 1, Block: &ContentBlock{
		Type: "tool_use", ID: "toolu_9", Name: "read_file", Input: json.RawMessage(`{"path":"b"}`),
	}}))
	add(w.OnEvent(&StreamEvent{Type: "message_delta", StopReason: "tool_use"}))
	add(w.End())

	joined := strings.Join(got, "")
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		"event: response.output_text.done",
		"event: response.output_item.added",
		"event: response.function_call_arguments.done",
		"event: response.completed",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺少事件 %s", want)
		}
	}
	// 序列号必须严格递增
	seqs := []int{}
	for _, chunk := range got {
		for _, line := range strings.Split(chunk, "\n") {
			if strings.HasPrefix(line, "data: ") {
				var m map[string]any
				if err := json.Unmarshal([]byte(line[6:]), &m); err != nil {
					continue
				}
				if v, ok := m["sequence_number"].(float64); ok {
					seqs = append(seqs, int(v))
				}
			}
		}
	}
	if len(seqs) < 5 {
		t.Fatalf("序列号数量不足: %v", seqs)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("序列号不连续: %v", seqs)
		}
	}
}

func TestSSEReader(t *testing.T) {
	raw := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
		": ping\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n"
	r := NewSSEReader(strings.NewReader(raw))
	e1, err := r.Next()
	if err != nil || e1.Name != "message_start" {
		t.Fatalf("第一条事件不符: %+v %v", e1, err)
	}
	e2, err := r.Next()
	if err != nil || e2.Name != "" || !strings.Contains(string(e2.Data), "content_block_delta") {
		t.Fatalf("第二条事件不符: %+v %v", e2, err)
	}
	if _, err := r.Next(); err == nil {
		t.Fatal("应返回 EOF")
	}
}

func TestCountTokensEstimate(t *testing.T) {
	if n := CountTokensEstimate("hello world"); n < 1 {
		t.Fatalf("估算值过低: %d", n)
	}
	if n := CountTokensEstimate("你好世界这是一个测试"); n < 3 {
		t.Fatalf("中文估算值过低: %d", n)
	}
	if n := CountTokensEstimate(""); n != 0 {
		t.Fatalf("空串应为 0，实际 %d", n)
	}
}
