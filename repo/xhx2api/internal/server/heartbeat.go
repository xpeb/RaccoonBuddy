// heartbeat.go 上游首包前的 SSE 心跳保活。
//
// 为什么需要：上游思考型模型 prefill 慢（实测首帧 5~17s，长上下文请求可到
// 60s+），而网关要等到上游响应头/首帧才开始写客户端。中间如果隔着 new-api
// 之类的中转，它会按「空闲连接」把还没吐字节的流掐断（用户 2026-12-17 反馈
// "经 newapi 会断"）。心跳用 SSE 注释帧（": keep-alive"）让链路上持续有字节：
// OpenAI/Anthropic 客户端都按规范忽略注释帧，不会污染内容。
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/pool"
)

// prefillHeartbeatStartDelay 是「多久没出首包才开始心跳」。
// 不能用太短：小于 10s 的正常快请求会先收到注释帧，部分严格客户端会把
// "先收到注释" 当成异常流；10s 只覆盖真正慢的 prefill。
const prefillHeartbeatStartDelay = 10 * time.Second

// bridgedSSE 标记「协议桥的包装 Writer」：它按 data: 行解析、注释帧会被丢弃，
// 且错误要由它自己翻译成 Anthropic/Responses 形状。对它开心跳只会得到
// "已写出" 的假象并把错误出口弄错型，所以直接不启用。
type bridgedSSE interface{ bridgedSSE() }

// prefillHeartbeatFor 按需创建心跳（nil = 不启用，方法均空操作安全）。
func prefillHeartbeatFor(w http.ResponseWriter, streaming bool, interval time.Duration) *prefillHeartbeat {
	if !streaming || interval <= 0 {
		return nil
	}
	if _, bridged := w.(bridgedSSE); bridged {
		return nil
	}
	return newPrefillHeartbeat(w, interval)
}

// prefillHeartbeat 在等待上游首包期间周期性向客户端写 SSE 注释帧。
type prefillHeartbeat struct {
	w        http.ResponseWriter
	interval time.Duration
	start    time.Duration

	mu      sync.Mutex
	started bool
	stopped bool
	engaged bool
	stopCh  chan struct{}
	done    chan struct{}
}

func newPrefillHeartbeat(w http.ResponseWriter, interval time.Duration) *prefillHeartbeat {
	if interval <= 0 {
		return nil
	}
	start := prefillHeartbeatStartDelay
	if interval < start {
		start = interval
	}
	return &prefillHeartbeat{
		w:        w,
		interval: interval,
		start:    start,
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Start 启动计时（幂等）。由第一次真正调上游前调用：选号/排队阶段不启动，
// 那里失败仍保持正常的 HTTP 错误语义。
func (h *prefillHeartbeat) Start() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started || h.stopped {
		return
	}
	h.started = true
	go h.run()
}

func (h *prefillHeartbeat) run() {
	defer close(h.done)
	timer := time.NewTimer(h.start)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-h.stopCh:
		return
	}
	if !h.engage() {
		return
	}
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			h.mu.Lock()
			if h.stopped {
				h.mu.Unlock()
				return
			}
			h.writePingLocked()
			h.mu.Unlock()
		}
	}
}

// engage 写 SSE 头并立即发第一帧心跳（拿到锁的状态转换）。
func (h *prefillHeartbeat) engage() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return false
	}
	h.engaged = true
	hdr := h.w.Header()
	hdr.Set("Content-Type", "text/event-stream")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	h.writePingLocked()
	return true
}

func (h *prefillHeartbeat) writePingLocked() {
	if _, err := io.WriteString(h.w, ": keep-alive\n\n"); err != nil {
		return
	}
	if f, ok := h.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Stop 停止心跳并等待写协程退出，返回期间是否真正写过头（engaged）。
// 调用方拿到 true 后必须按「响应已开始」处理后续错误（流内错误帧收尾）。
func (h *prefillHeartbeat) Stop() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.running() && !h.stopped {
		h.stopped = true
		close(h.stopCh)
	} else {
		h.stopped = true
	}
	engaged := h.engaged
	wait := h.running()
	h.mu.Unlock()
	if wait {
		<-h.done
	}
	return engaged
}

func (h *prefillHeartbeat) running() bool { return h.started }

// Engaged 报告是否已经写过头（含已停止的情形）。
func (h *prefillHeartbeat) Engaged() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engaged
}

// writePrefillStreamError 在心跳已经写出 200 + SSE 头之后收尾：只能发流内
// 错误帧（与 serveStream 的形状一致），不能再回 HTTP 状态码。
func writePrefillStreamError(w http.ResponseWriter, err error, kind pool.ErrKind, counts pool.Counts) {
	status, code, msg := errorResponse(err, kind, counts)
	frame, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": msg,
		"type":    openAIErrType(status),
		"code":    code,
		"param":   nil,
	}})
	io.WriteString(w, "data: "+string(frame)+"\n\n")
	io.WriteString(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// streamWriteTap 记录 serveStream 阶段是否真正写出过字节（不含心跳）。
// Flush 必须显式转发：内嵌接口的提升断言在 http.Flusher 检查时成立，
// 但 httptest 的 http2/flush 语义下不转发会吞掉 flush（2026-12-18 实测
// 首帧写成功却到不了客户端，正是这里吞了）。
type streamWriteTap struct {
	http.ResponseWriter
	wrote bool
}

func (t *streamWriteTap) Write(p []byte) (int, error) {
	n, err := t.ResponseWriter.Write(p)
	if n > 0 {
		t.wrote = true
	}
	return n, err
}

func (t *streamWriteTap) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}