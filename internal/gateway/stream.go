package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// SSEEvent 是一条完整的 SSE 事件。
type SSEEvent struct {
	Name string
	Data []byte
}

// SSEReader 按 SSE 规范从上游响应体切事件。
//
// 上游发的是 Anthropic 事件流：`event: xxx\ndata: {...}\n\n`。
// 也兼容只有 data 行的实现，此时用 data 里的 type 字段作为事件名。
type SSEReader struct {
	sc  *bufio.Scanner
	buf []byte
	err error
}

// NewSSEReader 构造读取器。
func NewSSEReader(r io.Reader) *SSEReader {
	sc := bufio.NewScanner(r)
	// 单条事件可能很大（工具参数、长文本块），放大到 4MB。
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	return &SSEReader{sc: sc}
}

// Next 返回下一条事件。读取结束返回 io.EOF。
func (r *SSEReader) Next() (*SSEEvent, error) {
	if r.err != nil {
		return nil, r.err
	}
	var name string
	var data bytes.Buffer
	hasData := false

	for r.sc.Scan() {
		line := r.sc.Text()
		// 行尾 \r 兼容 CRLF。
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			if !hasData {
				// 空行但还没收到 data：跳过（心跳/分隔）。
				name = ""
				continue
			}
			return &SSEEvent{Name: name, Data: data.Bytes()}, nil
		}
		if strings.HasPrefix(line, ":") {
			continue // 注释/心跳
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			name = value
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		}
	}
	if err := r.sc.Err(); err != nil {
		r.err = err
		return nil, err
	}
	r.err = io.EOF
	if hasData {
		return &SSEEvent{Name: name, Data: data.Bytes()}, nil
	}
	return nil, io.EOF
}

// FormatAnthropicSSE 把一个解析好的事件重新序列化成 Anthropic SSE 行。
//
// 下游 Anthropic 客户端要的就是上游原生事件形状，所以透传路径用它还原；
// 而不是把原始字节缓存起来（原始字节可能混有多余字段）。
func FormatAnthropicSSE(ev *StreamEvent) []byte {
	if ev == nil || ev.Type == "" {
		return nil
	}
	payload := map[string]any{"type": ev.Type}
	switch ev.Type {
	case "message_start":
		payload["message"] = map[string]any{
			"id": ev.BlockID, "type": "message", "role": "assistant",
			"content": []any{}, "usage": ev.Usage,
		}
	case "content_block_start":
		payload["index"] = ev.Index
		payload["content_block"] = ev.Block
	case "content_block_delta":
		payload["index"] = ev.Index
		d := map[string]any{"type": "text_delta", "text": ev.TextDelta}
		if ev.JSONDelta != "" {
			d = map[string]any{"type": "input_json_delta", "partial_json": ev.JSONDelta}
		}
		if ev.ThinkingDelta != "" {
			d = map[string]any{"type": "thinking_delta", "thinking": ev.ThinkingDelta}
		}
		if ev.TextDelta == "" && ev.JSONDelta == "" && ev.ThinkingDelta == "" {
			return nil
		}
		payload["delta"] = d
	case "content_block_stop":
		payload["index"] = ev.Index
	case "message_delta":
		payload["delta"] = map[string]any{
			"stop_reason":   ev.StopReason,
			"stop_sequence": nil,
		}
		if ev.Usage != nil {
			payload["usage"] = ev.Usage
		}
	case "message_stop", "ping":
	default:
		return nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return []byte("event: " + ev.Type + "\ndata: " + string(b) + "\n\n")
}
