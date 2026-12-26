package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/gateway"
)

// 下游 HTTP 处理器：把各协议请求翻成上游 Anthropic Messages 并回翻。

// errorBodyFor 生成协议对应的错误体。
func errorBodyFor(protocol string, status int, code, msg string) []byte {
	return gateway.ErrorBody(protocol, status, code, msg)
}

// readBody 读取并限制请求体大小。
func readBody(r *http.Request, limit int64) ([]byte, error) {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, errors.New("请求体为空")
	}
	return body, nil
}

// fail 输协议对应的错误响应。
func (s *Server) fail(w http.ResponseWriter, protocol string, f *upstreamFailure) {
	if f == nil {
		f = &upstreamFailure{Message: "上游请求失败", Status: 502}
	}
	status := f.Status
	if status == 0 {
		status = http.StatusBadGateway
	}
	code := "upstream_error"
	if f.Kind != freecode.KindUnknown {
		code = f.Kind.String()
	}
	msg := f.Message
	if msg == "" {
		msg = "上游请求失败"
	}
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: protocol, Status: status,
		Model: "-", Message: msg, AccountID: f.AccountID, Error: true, Kind: f.Kind.String(),
	})
	writeJSON(w, status, errorBodyFor(protocol, status, code, msg))
}

// ---- 模型列表 ----

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, errorBodyFor("openai", 405, "method_not_allowed", "仅支持 GET"))
		return
	}
	models := s.modelList()
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  time.Now().Unix(),
			"owned_by": "freecode",
			"label":    m.Label,
		})
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"object": "list", "data": data}))
}

func (s *Server) handleModelItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("openai", 400, "invalid_request", "缺少模型 id"))
		return
	}
	resolved, _ := s.resolveModel(id)
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{
		"id": id, "object": "model", "created": time.Now().Unix(),
		"owned_by": "freecode", "upstream": resolved,
	}))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// ---- OpenAI chat/completions ----

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, errorBodyFor("openai", 405, "method_not_allowed", "仅支持 POST"))
		return
	}
	body, err := readBody(r, 64<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("openai", 400, "invalid_request", err.Error()))
		return
	}
	var req gateway.ChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("openai", 400, "invalid_json", "请求体不是合法 JSON: "+err.Error()))
		return
	}
	settings := s.st.Settings()
	upstreamModel, aliasHit := s.resolveModel(req.Model)

	convKey := conversationKeyFromRequest(&req)
	start := time.Now()

	result, fail := s.callUpstream(r.Context(), upstreamCall{
		ConversationKey: convKey,
		Model:           upstreamModel,
		BuildBody: func(model string) ([]byte, error) {
			ar, err := gateway.ChatToAnthropic(&req, settings.DefaultMaxTokens)
			if err != nil {
				return nil, err
			}
			ar.Model = model
			ar.Stream = req.Stream
			return json.Marshal(ar)
		},
	}, "openai")
	if fail != nil {
		s.fail(w, "openai", fail)
		return
	}
	defer result.Resp.Body.Close()
	defer result.Release() // 并发槽必须随响应体一起释放

	if req.Stream {
		s.streamChat(w, r, result, &req, upstreamModel, aliasHit, start)
		return
	}

	resp, err := readAnthropicJSON(result.Resp.Body)
	if err != nil {
		s.fail(w, "openai", &upstreamFailure{AccountID: result.Account.ID, Message: err.Error(), Status: 502})
		return
	}
	out := gateway.MessagesToChat(resp, orStr(aliasHit, upstreamModel))
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "openai/chat", Status: 200,
		Model: upstreamModel, AccountID: result.Account.ID,
		PromptTokens: int64(resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens),
		OutputTokens: int64(resp.Usage.OutputTokens),
		DurationMs:   time.Since(start).Milliseconds(),
		Tools:        len(req.Tools),
	})
	s.noteTokensByID(result.Account.ID,
		int64(resp.Usage.InputTokens+resp.Usage.CacheReadInputTokens+resp.Usage.CacheCreationInputTokens),
		int64(resp.Usage.OutputTokens))
	writeJSON(w, http.StatusOK, mustJSON(out))
}

// streamChat 把上游 SSE 转成 OpenAI SSE。
//
// 关键：绝不整段缓冲。上游每来一个 delta 就翻译并 flush，
// 这样 TTFB 等于上游首字节时间，而不是整段生成时间。
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, result *upstreamResult, req *gateway.ChatRequest, model, aliasHit string, start time.Time) {
	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	wtr := gateway.NewChatStreamWriter("", orStr(aliasHit, model), includeUsage)
	fw := newFlushWriter(w)
	writeSSEHeader(w)

	clientGone := false
	err := streamUpstream(result.Resp.Body, func(ev *gateway.StreamEvent) error {
		for _, chunk := range wtr.OnEvent(ev) {
			if err := fw.sse(chunk); err != nil {
				clientGone = true
				return err
			}
		}
		// 客户端断开时立刻停止读上游，别让上游继续烧额度
		if r.Context().Err() != nil {
			clientGone = true
			return r.Context().Err()
		}
		return nil
	})
	if err != nil && !clientGone {
		s.log.Warn("OpenAI 流式转发中断", "err", err)
		// 已经发了 200 和部分分块，只能用错误块收尾
		_ = fw.sse(errorBodyFor("openai", 502, "upstream_stream_error", err.Error()))
	}
	for _, chunk := range wtr.End() {
		if err := fw.sse(chunk); err != nil {
			break
		}
	}
	_ = fw.sse([]byte("[DONE]"))

	var pt, ot int64
	if u := wtr.Usage(); u != nil {
		pt, ot = int64(u.PromptTokens), int64(u.CompletionTokens)
		s.noteTokensByID(result.Account.ID, pt, ot)
	}
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "openai/chat(stream)", Status: 200,
		Model: model, AccountID: result.Account.ID,
		PromptTokens: pt, OutputTokens: ot,
		DurationMs: time.Since(start).Milliseconds(),
		Tools:      len(req.Tools), ClientGone: clientGone,
	})

}

// ---- Anthropic messages（透传） ----

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, errorBodyFor("anthropic", 405, "method_not_allowed", "仅支持 POST"))
		return
	}
	body, err := readBody(r, 64<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("anthropic", 400, "invalid_request", err.Error()))
		return
	}
	var req gateway.AnthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("anthropic", 400, "invalid_request", "请求体不是合法 JSON: "+err.Error()))
		return
	}
	upstreamModel, _ := s.resolveModel(req.Model)
	start := time.Now()

	result, fail := s.callUpstream(r.Context(), upstreamCall{
		ConversationKey: anthropicConvKey(&req),
		Model:           upstreamModel,
		BuildBody: func(model string) ([]byte, error) {
			req.Model = model
			return json.Marshal(&req)
		},
	}, "anthropic")
	if fail != nil {
		s.fail(w, "anthropic", fail)
		return
	}
	defer result.Resp.Body.Close()
	defer result.Release() // 并发槽必须随响应体一起释放

	if !req.Stream {
		raw, err := io.ReadAll(io.LimitReader(result.Resp.Body, 32<<20))
		if err != nil {
			s.fail(w, "anthropic", &upstreamFailure{AccountID: result.Account.ID, Message: err.Error(), Status: 502})
			return
		}
		var resp gateway.AnthropicResponse
		_ = json.Unmarshal(raw, &resp)
		s.logs.add(logEntry{
			Time: time.Now().Unix(), Protocol: "anthropic", Status: 200,
			Model: upstreamModel, AccountID: result.Account.ID,
			PromptTokens: int64(resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens),
			OutputTokens: int64(resp.Usage.OutputTokens),
			DurationMs:   time.Since(start).Milliseconds(),
			Tools:        len(req.Tools),
		})
		s.noteTokensByID(result.Account.ID,
			int64(resp.Usage.InputTokens+resp.Usage.CacheReadInputTokens+resp.Usage.CacheCreationInputTokens),
			int64(resp.Usage.OutputTokens))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}

	// 流式：Anthropic 客户端要的就是上游原始事件形状，原样透传即可。
	fw := newFlushWriter(w)
	writeSSEHeader(w)
	var inTok, outTok int64
	clientGone := false
	err = streamUpstream(result.Resp.Body, func(ev *gateway.StreamEvent) error {
		// 重新组装成 Anthropic SSE 行
		payload := gateway.FormatAnthropicSSE(ev)
		if len(payload) == 0 {
			return nil
		}
		if err := fw.sseRaw(payload); err != nil {
			clientGone = true
			return err
		}
		if ev.Usage != nil {
			if ev.Usage.InputTokens > 0 {
				inTok = int64(ev.Usage.InputTokens + ev.Usage.CacheReadInputTokens + ev.Usage.CacheCreationInputTokens)
			}
			if ev.Usage.OutputTokens > 0 {
				outTok = int64(ev.Usage.OutputTokens)
			}
		}
		if r.Context().Err() != nil {
			clientGone = true
			return r.Context().Err()
		}
		return nil
	})
	if err != nil && !clientGone {
		s.log.Warn("Anthropic 流式转发中断", "err", err)
		_ = fw.sseRaw(errorEventAnthropic(err.Error()))
	}
	s.noteTokensByID(result.Account.ID, inTok, outTok)
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "anthropic(stream)", Status: 200,
		Model: upstreamModel, AccountID: result.Account.ID,
		PromptTokens: inTok, OutputTokens: outTok,
		DurationMs: time.Since(start).Milliseconds(),
		Tools:      len(req.Tools), ClientGone: clientGone,
	})
}

func errorEventAnthropic(msg string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": msg},
	})
	return []byte("event: error\ndata: " + string(b) + "\n\n")
}

// handleCountTokens 估算 token 数（上游没有 count_tokens 端点）。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r, 32<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("anthropic", 400, "invalid_request", err.Error()))
		return
	}
	var req gateway.AnthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("anthropic", 400, "invalid_request", "请求体不是合法 JSON"))
		return
	}
	total := 0
	if len(req.System) > 0 {
		total += gateway.CountTokensEstimate(gateway.StringContent(req.System))
	}
	for _, m := range req.Messages {
		total += gateway.CountTokensEstimate(gateway.StringContent(m.Content)) + 4
	}
	for _, t := range req.Tools {
		total += gateway.CountTokensEstimate(t.Name+" "+t.Description) + 8
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"input_tokens": total}))
}

// ---- OpenAI responses ----

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, errorBodyFor("openai", 405, "method_not_allowed", "仅支持 POST"))
		return
	}
	body, err := readBody(r, 64<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("openai", 400, "invalid_request", err.Error()))
		return
	}
	var req gateway.ResponsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("openai", 400, "invalid_json", "请求体不是合法 JSON: "+err.Error()))
		return
	}
	settings := s.st.Settings()
	upstreamModel, aliasHit := s.resolveModel(req.Model)
	customTools := map[string]bool{}
	for _, t := range req.Tools {
		if t.Type == "custom" && t.Name != "" {
			customTools[t.Name] = true
		}
	}
	start := time.Now()

	result, fail := s.callUpstream(r.Context(), upstreamCall{
		ConversationKey: responsesConvKey(&req),
		Model:           upstreamModel,
		BuildBody: func(model string) ([]byte, error) {
			ar, err := gateway.ResponsesToAnthropic(&req, model, settings.DefaultMaxTokens)
			if err != nil {
				return nil, err
			}
			ar.Stream = req.Stream
			return json.Marshal(ar)
		},
	}, "openai")
	if fail != nil {
		s.fail(w, "openai", fail)
		return
	}
	defer result.Resp.Body.Close()
	defer result.Release() // 并发槽必须随响应体一起释放

	if req.Stream {
		s.streamResponses(w, r, result, upstreamModel, customTools, len(req.Tools), start)
		return
	}

	resp, err := readAnthropicJSON(result.Resp.Body)
	if err != nil {
		s.fail(w, "openai", &upstreamFailure{AccountID: result.Account.ID, Message: err.Error(), Status: 502})
		return
	}
	obj := gateway.MessagesToResponses(resp, orStr(aliasHit, upstreamModel), customTools)
	s.noteTokensByID(result.Account.ID,
		int64(resp.Usage.InputTokens+resp.Usage.CacheReadInputTokens+resp.Usage.CacheCreationInputTokens),
		int64(resp.Usage.OutputTokens))
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "openai/responses", Status: 200,
		Model: upstreamModel, AccountID: result.Account.ID,
		PromptTokens: int64(resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens),
		OutputTokens: int64(resp.Usage.OutputTokens),
		DurationMs:   time.Since(start).Milliseconds(),
		Tools:        len(req.Tools),
	})
	writeJSON(w, http.StatusOK, mustJSON(obj))
}

func (s *Server) streamResponses(w http.ResponseWriter, r *http.Request, result *upstreamResult, model string, customTools map[string]bool, toolCount int, start time.Time) {
	wtr := gateway.NewResponsesStreamWriter(model, customTools)
	fw := newFlushWriter(w)
	writeSSEHeader(w)

	clientGone := false
	err := streamUpstream(result.Resp.Body, func(ev *gateway.StreamEvent) error {
		for _, payload := range wtr.OnEvent(ev) {
			if err := fw.sseRaw(payload); err != nil {
				clientGone = true
				return err
			}
		}
		if r.Context().Err() != nil {
			clientGone = true
			return r.Context().Err()
		}
		return nil
	})
	if err != nil && !clientGone {
		for _, payload := range wtr.Fail(err.Error()) {
			if e := fw.sseRaw(payload); e != nil {
				break
			}
		}
		s.logs.add(logEntry{
			Time: time.Now().Unix(), Protocol: "openai/responses(stream)", Status: 502,
			Model: model, AccountID: result.Account.ID, Message: err.Error(), Error: true,
			DurationMs: time.Since(start).Milliseconds(), Tools: toolCount,
		})
		return
	}
	for _, payload := range wtr.End() {
		if e := fw.sseRaw(payload); e != nil {
			break
		}
	}
	var pt, ot int64
	if u := wtr.Usage(); u != nil {
		pt = int64(u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens)
		ot = int64(u.OutputTokens)
	}
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "openai/responses(stream)", Status: 200,
		Model: model, AccountID: result.Account.ID,
		PromptTokens: pt, OutputTokens: ot,
		DurationMs: time.Since(start).Milliseconds(),
		Tools:      toolCount, ClientGone: clientGone,
	})
}

// ---- Gemini ----

func (s *Server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	models := s.modelList()
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"name":                       "models/" + m.ID,
			"displayName":                orStr(m.Label, m.ID),
			"description":                m.Label,
			"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent"},
		})
	}
	writeJSON(w, http.StatusOK, mustJSON(map[string]any{"models": out}))
}

// handleGeminiModel 处理 /v1beta/models/{model}:generateContent 与 :streamGenerateContent。
func (s *Server) handleGeminiModel(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1beta/models/")
	if rest == "" {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("gemini", 400, "invalid_request", "缺少模型名"))
		return
	}
	modelName := rest
	action := ""
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		modelName = rest[:i]
		action = rest[i+1:]
	}
	upstreamModel, _ := s.resolveModel(modelName)
	settings := s.st.Settings()

	switch action {
	case "generateContent", "streamGenerateContent":
	case "":
		// GET /v1beta/models/{id} 取单个模型信息
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, mustJSON(map[string]any{
				"name": "models/" + modelName, "displayName": modelName,
				"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent"},
			}))
			return
		}
		writeJSON(w, http.StatusBadRequest, errorBodyFor("gemini", 400, "invalid_request", "缺少 :generateContent 或 :streamGenerateContent"))
		return
	case "countTokens":
		body, err := readBody(r, 32<<20)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorBodyFor("gemini", 400, "invalid_request", err.Error()))
			return
		}
		var greq gateway.GeminiRequest
		_ = json.Unmarshal(body, &greq)
		total := 0
		for _, c := range greq.Contents {
			for _, p := range c.Parts {
				total += gateway.CountTokensEstimate(p.Text)
			}
		}
		writeJSON(w, http.StatusOK, mustJSON(map[string]any{"totalTokens": total}))
		return
	default:
		writeJSON(w, http.StatusNotFound, errorBodyFor("gemini", 404, "not_found", "不支持的方法: "+action))
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, errorBodyFor("gemini", 405, "method_not_allowed", "仅支持 POST"))
		return
	}
	body, err := readBody(r, 64<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("gemini", 400, "invalid_request", err.Error()))
		return
	}
	var greq gateway.GeminiRequest
	if err := json.Unmarshal(body, &greq); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBodyFor("gemini", 400, "invalid_json", "请求体不是合法 JSON: "+err.Error()))
		return
	}
	streaming := action == "streamGenerateContent"
	start := time.Now()

	result, fail := s.callUpstream(r.Context(), upstreamCall{
		ConversationKey: geminiConvKey(&greq),
		Model:           upstreamModel,
		BuildBody: func(model string) ([]byte, error) {
			ar, err := gateway.GeminiToAnthropic(&greq, model, settings.DefaultMaxTokens)
			if err != nil {
				return nil, err
			}
			ar.Stream = streaming
			return json.Marshal(ar)
		},
	}, "gemini")
	if fail != nil {
		s.fail(w, "gemini", fail)
		return
	}
	defer result.Resp.Body.Close()
	defer result.Release() // 并发槽必须随响应体一起释放

	if !streaming {
		resp, err := readAnthropicJSON(result.Resp.Body)
		if err != nil {
			s.fail(w, "gemini", &upstreamFailure{AccountID: result.Account.ID, Message: err.Error(), Status: 502})
			return
		}
		out := gateway.MessagesToGemini(resp, upstreamModel)
		s.noteTokensByID(result.Account.ID,
			int64(resp.Usage.InputTokens+resp.Usage.CacheReadInputTokens+resp.Usage.CacheCreationInputTokens),
			int64(resp.Usage.OutputTokens))
		s.logs.add(logEntry{
			Time: time.Now().Unix(), Protocol: "gemini", Status: 200,
			Model: upstreamModel, AccountID: result.Account.ID,
			PromptTokens: int64(resp.Usage.InputTokens + resp.Usage.CacheReadInputTokens + resp.Usage.CacheCreationInputTokens),
			OutputTokens: int64(resp.Usage.OutputTokens),
			DurationMs:   time.Since(start).Milliseconds(),
			Tools:        len(greq.Tools),
		})
		writeJSON(w, http.StatusOK, mustJSON(out))
		return
	}

	wtr := gateway.NewGeminiStreamWriter(upstreamModel)
	fw := newFlushWriter(w)
	writeSSEHeader(w)
	clientGone := false
	err = streamUpstream(result.Resp.Body, func(ev *gateway.StreamEvent) error {
		for _, chunk := range wtr.OnEvent(ev) {
			if err := fw.sse(chunk); err != nil {
				clientGone = true
				return err
			}
		}
		if r.Context().Err() != nil {
			clientGone = true
			return r.Context().Err()
		}
		return nil
	})
	if err != nil && !clientGone {
		_ = fw.sse(errorBodyFor("gemini", 502, "upstream_stream_error", err.Error()))
	}
	for _, chunk := range wtr.End() {
		if cfgErr := fw.sse(chunk); cfgErr != nil {
			break
		}
	}
	s.logs.add(logEntry{
		Time: time.Now().Unix(), Protocol: "gemini(stream)", Status: 200,
		Model: upstreamModel, AccountID: result.Account.ID,
		DurationMs: time.Since(start).Milliseconds(),
		Tools:      len(greq.Tools), ClientGone: clientGone,
	})
}

func orStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// 会话键：让同一段对话复用上游会话 id 以吃前缀缓存。
func conversationKeyFromRequest(req *gateway.ChatRequest) string {
	if req.User != "" {
		return "chat:" + req.User + ":" + systemHash(req.Messages)
	}
	return ""
}

func anthropicConvKey(req *gateway.AnthropicRequest) string {
	if len(req.Metadata) > 0 {
		if v, ok := req.Metadata["user_id"].(string); ok && v != "" {
			return "anc:" + v
		}
	}
	return ""
}

func responsesConvKey(req *gateway.ResponsesRequest) string {
	if req.PreviousResponseID != "" {
		return "resp:" + req.PreviousResponseID
	}
	if v, ok := req.Metadata["user_id"].(string); ok && v != "" {
		return "resp:" + v
	}
	return ""
}

func geminiConvKey(req *gateway.GeminiRequest) string { return "" }

func systemHash(msgs []gateway.ChatMessage) string {
	h := 0
	for _, m := range msgs {
		if m.Role == "system" {
			for _, c := range string(m.Content) {
				h = h*31 + int(c)
			}
		}
	}
	if h == 0 {
		return ""
	}
	return fmt.Sprintf("%x", h)
}

var _ = context.Background
