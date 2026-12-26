package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ---- Gemini 请求体 ----

// GeminiRequest 是 /v1beta/models/{model}:generateContent 请求。
type GeminiRequest struct {
	Contents          []GeminiContent   `json:"contents"`
	SystemInstruction *GeminiContent    `json:"systemInstruction,omitempty"`
	GenerationConfig  *GeminiConfig     `json:"generationConfig,omitempty"`
	Tools             []GeminiTool      `json:"tools,omitempty"`
	ToolConfig        *GeminiToolConfig `json:"toolConfig,omitempty"`
}

// GeminiContent 是一段会话内容。
type GeminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts"`
}

// GeminiPart 是内容片段。
type GeminiPart struct {
	Text             string          `json:"text,omitempty"`
	InlineData       *GeminiBlob     `json:"inlineData,omitempty"`
	FileData         *GeminiFileData `json:"fileData,omitempty"`
	FunctionCall     *GeminiFuncCall `json:"functionCall,omitempty"`
	FunctionResponse *GeminiFuncResp `json:"functionResponse,omitempty"`
	Thought          bool            `json:"thought,omitempty"`
}

// GeminiBlob 是内联二进制（图片）。
type GeminiBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// GeminiFileData 是外部文件引用。
type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

// GeminiFuncCall 是模型发起的函数调用。
type GeminiFuncCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// GeminiFuncResp 是函数返回。
type GeminiFuncResp struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// GeminiConfig 是生成参数。
type GeminiConfig struct {
	MaxOutputTokens int      `json:"maxOutputTokens,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"topP,omitempty"`
	TopK            *float64 `json:"topK,omitempty"`
	StopSequences   []string `json:"stopSequences,omitempty"`
	CandidateCount  int      `json:"candidateCount,omitempty"`
	ThinkingConfig  *struct {
		ThinkingBudget int `json:"thinkingBudget"`
	} `json:"thinkingConfig,omitempty"`
}

// GeminiTool 是工具容器。
type GeminiTool struct {
	FunctionDeclarations []GeminiFuncDecl `json:"functionDeclarations,omitempty"`
}

// GeminiFuncDecl 是函数声明。
type GeminiFuncDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// GeminiToolConfig 是工具选择策略。
type GeminiToolConfig struct {
	FunctionCallingConfig *struct {
		Mode                 string   `json:"mode"`
		AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
	} `json:"functionCallingConfig,omitempty"`
}

// ---- Gemini 响应体 ----

// GeminiResponse 是 generateContent 响应。
type GeminiResponse struct {
	Candidates    []GeminiCandidate `json:"candidates"`
	UsageMetadata *GeminiUsage      `json:"usageMetadata,omitempty"`
	ModelVersion  string            `json:"modelVersion,omitempty"`
}

// GeminiCandidate 是一条候选。
type GeminiCandidate struct {
	Content      GeminiContent `json:"content"`
	FinishReason string        `json:"finishReason,omitempty"`
	Index        int           `json:"index"`
}

// GeminiUsage 是用量元数据。
type GeminiUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
}

// GeminiToAnthropic 把 Gemini 请求翻译成上游 Anthropic Messages 请求。
func GeminiToAnthropic(req *GeminiRequest, model string, defaultMaxTokens int) (*AnthropicRequest, error) {
	if len(req.Contents) == 0 {
		return nil, fmt.Errorf("contents 不能为空")
	}
	out := &AnthropicRequest{Model: model}
	if req.GenerationConfig != nil {
		g := req.GenerationConfig
		out.MaxTokens = firstNonZero(g.MaxOutputTokens, defaultMaxTokens)
		out.Temperature = g.Temperature
		out.TopP = g.TopP
		if g.TopK != nil {
			k := int(*g.TopK)
			out.TopK = &k
		}
		if len(g.StopSequences) > 0 {
			out.StopSequences = g.StopSequences
		}
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = 8192
	}
	if req.SystemInstruction != nil {
		var sb strings.Builder
		for _, p := range req.SystemInstruction.Parts {
			if p.Text != "" {
				sb.WriteString(p.Text)
			}
		}
		if sb.Len() > 0 {
			out.System = MarshalContent(sb.String())
		}
	}

	// Gemini 用 functionResponse 回填 tool_use_id：按函数名反查最近一次调用。
	pendingCall := map[string]string{}
	var msgs []AnthropicMsg

	for _, c := range req.Contents {
		role := "user"
		if c.Role == "model" {
			role = "assistant"
		}
		var blocks []ContentBlock
		for _, p := range c.Parts {
			switch {
			case p.Text != "":
				blocks = append(blocks, ContentBlock{Type: "text", Text: p.Text})
			case p.InlineData != nil:
				blocks = append(blocks, ContentBlock{
					Type: "image",
					Source: &ImageSource{
						Type:      "base64",
						MediaType: normalizeMediaType(p.InlineData.MimeType),
						Data:      p.InlineData.Data,
					},
				})
			case p.FileData != nil:
				blocks = append(blocks, ContentBlock{
					Type:   "image",
					Source: &ImageSource{Type: "url", URL: p.FileData.FileURI},
				})
			case p.FunctionCall != nil:
				id := "toolu_" + shortID()
				pendingCall[p.FunctionCall.Name] = id
				input := p.FunctionCall.Args
				if len(input) == 0 {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, ContentBlock{
					Type: "tool_use", ID: id, Name: p.FunctionCall.Name, Input: input,
				})
			case p.FunctionResponse != nil:
				respRaw := p.FunctionResponse.Response
				if len(respRaw) == 0 {
					respRaw = json.RawMessage(`{}`)
				}
				id := pendingCall[p.FunctionResponse.Name]
				if id == "" {
					id = "toolu_" + shortID()
				}
				blocks = append(blocks, ContentBlock{
					Type:      "tool_result",
					ToolUseID: id,
					Content:   MarshalContent(string(respRaw)),
				})
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			var prev []ContentBlock
			if err := json.Unmarshal(msgs[n-1].Content, &prev); err == nil {
				msgs[n-1].Content = MarshalContent(append(prev, blocks...))
				continue
			}
		}
		msgs = append(msgs, AnthropicMsg{Role: role, Content: MarshalContent(blocks)})
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("contents 翻译后为空")
	}
	if msgs[0].Role != "user" {
		msgs = append([]AnthropicMsg{{Role: "user", Content: MarshalContent("继续")}}, msgs...)
	}
	out.Messages = msgs

	for _, t := range req.Tools {
		for _, d := range t.FunctionDeclarations {
			schema := d.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, AnthropicTool{
				Name: d.Name, Description: d.Description, InputSchema: schema,
			})
		}
	}
	if req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig != nil && len(out.Tools) > 0 {
		fc := req.ToolConfig.FunctionCallingConfig
		switch strings.ToUpper(fc.Mode) {
		case "NONE":
			out.ToolChoice = json.RawMessage(`{"type":"none"}`)
		case "ANY":
			if len(fc.AllowedFunctionNames) == 1 {
				b, _ := json.Marshal(map[string]any{"type": "tool", "name": fc.AllowedFunctionNames[0]})
				out.ToolChoice = b
			} else {
				out.ToolChoice = json.RawMessage(`{"type":"any"}`)
			}
		case "AUTO":
			out.ToolChoice = json.RawMessage(`{"type":"auto"}`)
		}
	}
	return out, nil
}

// MessagesToGemini 把上游响应翻译成 Gemini 响应。
func MessagesToGemini(resp *AnthropicResponse, model string) *GeminiResponse {
	var parts []GeminiPart
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, GeminiPart{Text: b.Text})
			}
		case "thinking":
			if b.Thinking != "" {
				parts = append(parts, GeminiPart{Text: b.Thinking, Thought: true})
			}
		case "tool_use":
			args := b.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			parts = append(parts, GeminiPart{
				FunctionCall: &GeminiFuncCall{Name: b.Name, Args: args},
			})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, GeminiPart{Text: ""})
	}
	u := resp.Usage
	gu := &GeminiUsage{
		PromptTokenCount:        u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		CandidatesTokenCount:    u.OutputTokens,
		TotalTokenCount:         u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens,
		CachedContentTokenCount: u.CacheReadInputTokens,
	}
	return &GeminiResponse{
		Candidates: []GeminiCandidate{{
			Content:      GeminiContent{Role: "model", Parts: parts},
			FinishReason: geminiFinish(resp.StopReason),
			Index:        0,
		}},
		UsageMetadata: gu,
		ModelVersion:  model,
	}
}

func geminiFinish(stop string) string {
	switch stop {
	case "max_tokens":
		return "MAX_TOKENS"
	case "tool_use":
		return "STOP"
	case "refusal":
		return "SAFETY"
	case "end_turn", "stop_sequence", "":
		return "STOP"
	}
	return "STOP"
}

// GeminiStreamWriter 把上游 Anthropic SSE 翻译成 Gemini SSE 分块。
//
// 注意：流式 functionCall 的 args 只有攒齐才是完整对象，
// 因此函数调用在流结束时一次性下发（与上游 shortcut 说明一致）。
type GeminiStreamWriter struct {
	Model    string
	Text     strings.Builder
	Thoughts strings.Builder
	Calls    []GeminiFuncCall
	Usage    *AnthropicUsage
	Stop     string
}

// NewGeminiStreamWriter 构造流式写入器。
func NewGeminiStreamWriter(model string) *GeminiStreamWriter {
	return &GeminiStreamWriter{Model: model}
}

// OnEvent 收集事件；返回为空表示暂不下发（收尾时统一 flush）。
func (w *GeminiStreamWriter) OnEvent(ev *StreamEvent) [][]byte {
	var out [][]byte
	switch ev.Type {
	case "message_start":
		if ev.Usage != nil {
			u := *ev.Usage
			w.Usage = &u
		}
	case "content_block_delta":
		if ev.TextDelta != "" {
			w.Text.WriteString(ev.TextDelta)
			out = append(out, w.chunk([]GeminiPart{{Text: ev.TextDelta}}, ""))
		}
		if ev.ThinkingDelta != "" {
			w.Thoughts.WriteString(ev.ThinkingDelta)
			out = append(out, w.chunk([]GeminiPart{{Text: ev.ThinkingDelta, Thought: true}}, ""))
		}
	case "content_block_start":
		if ev.Block != nil && ev.Block.Type == "tool_use" {
			args := ev.Block.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			w.Calls = append(w.Calls, GeminiFuncCall{Name: ev.Block.Name, Args: args})
		}
	case "message_delta":
		if ev.StopReason != "" {
			w.Stop = ev.StopReason
		}
		if ev.Usage != nil {
			u := *ev.Usage
			if w.Usage != nil && u.InputTokens == 0 {
				u.InputTokens = w.Usage.InputTokens
				u.CacheReadInputTokens = w.Usage.CacheReadInputTokens
				u.CacheCreationInputTokens = w.Usage.CacheCreationInputTokens
			}
			w.Usage = &u
		}
	}
	return out
}

func (w *GeminiStreamWriter) chunk(parts []GeminiPart, finish string) []byte {
	c := GeminiCandidate{
		Content: GeminiContent{Role: "model", Parts: parts},
		Index:   0,
	}
	if finish != "" {
		c.FinishReason = finish
	}
	resp := GeminiResponse{Candidates: []GeminiCandidate{c}, ModelVersion: w.Model}
	b, _ := json.Marshal(resp)
	return b
}

// End 收尾：函数调用一次性下发 + finishReason + usage。
func (w *GeminiStreamWriter) End() [][]byte {
	var out [][]byte
	if len(w.Calls) > 0 {
		parts := make([]GeminiPart, 0, len(w.Calls))
		for _, c := range w.Calls {
			cc := c
			parts = append(parts, GeminiPart{FunctionCall: &cc})
		}
		out = append(out, w.chunk(parts, ""))
	}
	finish := geminiFinish(w.Stop)
	out = append(out, w.chunk([]GeminiPart{}, finish))
	if w.Usage != nil {
		u := w.Usage
		total := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		resp := GeminiResponse{
			Candidates: []GeminiCandidate{{
				Content:      GeminiContent{Role: "model", Parts: []GeminiPart{}},
				FinishReason: finish,
				Index:        0,
			}},
			UsageMetadata: &GeminiUsage{
				PromptTokenCount:        total,
				CandidatesTokenCount:    u.OutputTokens,
				TotalTokenCount:         total + u.OutputTokens,
				CachedContentTokenCount: u.CacheReadInputTokens,
			},
			ModelVersion: w.Model,
		}
		b, _ := json.Marshal(resp)
		out = append(out, b)
	}
	return out
}

// CountTokensEstimate 估算 token 数（上游没有 count_tokens 端点）。
func CountTokensEstimate(text string) int {
	// 粗略估算：ASCII 约 4 字符/token，CJK 约 1.5 字符/token。
	ascii, wide := 0, 0
	for _, r := range text {
		if r < 128 {
			ascii++
		} else {
			wide++
		}
	}
	n := ascii/4 + wide*2/3
	if n < 1 && len(text) > 0 {
		n = 1
	}
	return n
}

// NowUnix 返回当前秒级时间戳（供响应体复用）。
func NowUnix() int64 { return time.Now().Unix() }
