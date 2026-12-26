package server

import (
	"sync"
	"time"

	"github.com/YG/fc2api/internal/freecode"
	"github.com/YG/fc2api/internal/store"
)

// logEntry 是一条请求日志。
type logEntry struct {
	Time         int64  `json:"time"`
	Protocol     string `json:"protocol"`
	Status       int    `json:"status"`
	Model        string `json:"model"`
	AccountID    string `json:"accountId,omitempty"`
	AccountEmail string `json:"accountEmail,omitempty"`
	PromptTokens int64  `json:"promptTokens,omitempty"`
	OutputTokens int64  `json:"outputTokens,omitempty"`
	DurationMs   int64  `json:"durationMs,omitempty"`
	Tools        int    `json:"tools,omitempty"`
	Message      string `json:"message,omitempty"`
	Error        bool   `json:"error,omitempty"`
	Kind         string `json:"kind,omitempty"`
	ClientGone   bool   `json:"clientGone,omitempty"`
}

// ringLog 是固定容量的请求日志环形缓冲。
type ringLog struct {
	mu   sync.Mutex
	buf  []logEntry
	size int
	next int
	full bool
}

func newRingLog(size int) *ringLog {
	if size <= 0 {
		size = 256
	}
	return &ringLog{buf: make([]logEntry, size), size: size}
}

func (r *ringLog) add(e logEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf[r.next] = e
	r.next = (r.next + 1) % r.size
	if r.next == 0 {
		r.full = true
	}
}

// list 返回最近的日志（新→旧）。
func (r *ringLog) list(limit int) []logEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	if r.full {
		n = r.size
	} else {
		n = r.next
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]logEntry, 0, limit)
	for i := 0; i < limit; i++ {
		idx := (r.next - 1 - i + r.size) % r.size
		out = append(out, r.buf[idx])
	}
	return out
}

// clear 清空日志。
func (r *ringLog) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = make([]logEntry, r.size)
	r.next = 0
	r.full = false
}

// stats 汇总成功/失败/耗时，用于概览卡。
type logStats struct {
	Total        int   `json:"total"`
	Errors       int   `json:"errors"`
	AvgMs        int64 `json:"avgMs"`
	PromptTokens int64 `json:"promptTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

func (r *ringLog) stats() logStats {
	entries := r.list(0)
	var s logStats
	var sum int64
	for _, e := range entries {
		s.Total++
		if e.Error {
			s.Errors++
		}
		sum += e.DurationMs
		s.PromptTokens += e.PromptTokens
		s.OutputTokens += e.OutputTokens
	}
	if s.Total > 0 {
		s.AvgMs = sum / int64(s.Total)
	}
	return s
}

// 供 handlers 使用：把账号邮箱补进日志（脱敏）。
func accountLabel(a *store.Account) string {
	if a == nil {
		return ""
	}
	return a.MaskedEmail()
}

var _ = freecode.KindUnknown
var _ = time.Now
