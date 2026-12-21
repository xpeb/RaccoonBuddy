// task.go 网页工作台 agent 的 running-task SSE 通道（流式兜底）。
//
// 2026-12-15 实测：v2 chat/completions 被账号级 200109 锁住时，网页工作台的
// agent 会话接口仍然可用——它走的是另一套服务，SSE 是真实逐字流：
//
//	POST {origin}/api/web/office/v3/agent/sessions        {"agent_type":"data_analysis_agent"} → session_id
//	POST {origin}/api/web/office/v3/agent/sessions/{sid}/chat
//	POST {origin}/api/web/office/v3/agent/sessions/{sid}/stop
//
// 限制：同一账号同时只允许 1 个 running task（并发第二个 400 code=1000006）；
// 客户端断开不会停任务，必须显式调 stop 才能释放名额；没有 usage / reasoning，
// 固定由 agent 的默认模型回答，按任务时长扣积分（不是免费通道）。
//
// 这里把 agent 的 stage:"generated" 增量翻译成标准 OpenAI chat.completion.chunk
// 内层帧，后续复用 StreamWithError / Aggregate，和 v2 流式输出同一条管道。
//
// 注意：200109 账号级风控锁（现归 risk_lock）不再走这条兜底——锁的是账号，
// 正确处置是长冷却 + 换号；task 只接 v2 通道自身的瞬时故障（限流/5xx 等）。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

const (
	// TaskSessionsPath 是网页工作台 agent 会话接口前缀。
	TaskSessionsPath = "/api/web/office/v3/agent/sessions"
	// TaskAgentType 是普通对话用的 agent 类型。
	TaskAgentType = "data_analysis_agent"
	// taskWebUA 模仿网页版 UA（agent 接口按 Web 会话发，不带桌面端 x-client 头）。
	taskWebUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/146.0 Safari/537.36"
)

// TaskStream 通过网页工作台 agent 的 SSE 跑一次流式对话。
//
// 返回的 io.ReadCloser 产出的是 OpenAI chat.completion.chunk 内层 SSE 帧
// （data: {...}\n\n + data: [DONE]\n\n），可直接交给 StreamWithError/Aggregate。
// 建会话/发起对话失败时返回分类后的 *Error；成功返回的流在 Close 时释放
// task 槽位，并在流未正常结束（客户端断开/中途失败）时显式 stop 上游任务。
func (c *Client) TaskStream(ctx context.Context, a *auth.Auth, body []byte, turnTitle string) (io.ReadCloser, int, []byte, error) {
	if a == nil {
		return nil, 401, nil, &Error{Kind: ErrSessionDead, Status: 401, Msg: "task 通道缺少账号"}
	}
	input, perr := taskPromptFromChat(body)
	if perr != nil {
		return nil, http.StatusBadRequest, nil, &Error{Kind: ErrClient, Status: http.StatusBadRequest, Msg: perr.Error()}
	}
	if err := c.acquireTaskSlot(ctx, a.UID); err != nil {
		return nil, 499, nil, err
	}
	slotHeld := true
	defer func() {
		if slotHeld {
			c.releaseTaskSlot(a.UID)
		}
	}()

	sessionID, status, raw, err := c.taskCreateSession(ctx, a)
	if err != nil {
		return nil, status, raw, err
	}
	streamBody, cancel, status, raw, err := c.taskOpenChat(ctx, a, sessionID, input)
	if err != nil {
		return nil, status, raw, err
	}
	stream := &taskStream{
		c:         c,
		uid:       a.UID,
		token:     a.JWT(),
		sessionID: sessionID,
		body:      streamBody,
		cancel:    cancel,
		id:        newResponseID(),
		created:   time.Now().Unix(),
	}
	slotHeld = false // 归 stream.Close 释放
	return stream, status, nil, nil
}

// taskCreateSession 建一个 agent 会话并返回 session_id。
func (c *Client) taskCreateSession(ctx context.Context, a *auth.Auth) (string, int, []byte, error) {
	base := c.originBase() + TaskSessionsPath
	headers := map[string]string{
		"Accept":        "application/json",
		"User-Agent":    taskWebUA,
		"Authorization": "Bearer " + a.JWT(),
	}
	resp, err := c.doJSON(ctx, a, http.MethodPost, base, map[string]any{"agent_type": TaskAgentType}, headers)
	if err != nil {
		return "", 502, nil, err
	}
	data, err := payloadOf(resp, "创建任务会话")
	if err != nil {
		return "", resp.Status, resp.Body, err
	}
	sessionID := text(data, "session_id", "sessionId")
	if sessionID == "" {
		return "", 502, resp.Body, &Error{Kind: ErrServer, Status: 502, Msg: "任务会话响应缺少 session_id"}
	}
	return sessionID, resp.Status, nil, nil
}

// taskOpenChat 发起 /sessions/{sid}/chat 并校验响应是 SSE，返回带空闲看门狗的 body。
//
// 返回的 cancel 必须由调用方在结束时调用；body.Close 时也会取消上游请求。
func (c *Client) taskOpenChat(ctx context.Context, a *auth.Auth, sessionID, input string) (io.ReadCloser, context.CancelFunc, int, []byte, error) {
	token := a.JWT()
	base := c.originBase() + TaskSessionsPath
	chatBody, _ := json.Marshal(map[string]any{
		"input_type":           "query",
		"payload":              map[string]any{"input": input},
		"enable_deep_thinking": false,
		"enable_web_search":    false,
		"enable_deep_research": false,
		"mcp_servers":          []any{},
	})
	chatURL := base + "/" + url.PathEscape(sessionID) + "/chat"
	reqCtx, cancel := context.WithCancel(withAccount(ctx, a.UID))
	req, rerr := http.NewRequestWithContext(reqCtx, http.MethodPost, chatURL, bytes.NewReader(chatBody))
	if rerr != nil {
		cancel()
		return nil, nil, 500, nil, &Error{Kind: ErrServer, Status: 500, Msg: "构造任务对话请求失败"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", taskWebUA)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	streamResp, derr := c.clientFor(reqCtx, kindStream, chatURL).Do(req)
	if derr != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, nil, 499, nil, &Error{Kind: ErrClient, Status: 499, Msg: "客户端已断开"}
		}
		if isTimeoutErr(derr) {
			return nil, nil, 504, nil, &Error{Kind: ErrGateway, Status: 504, Msg: c.timeoutMessage()}
		}
		return nil, nil, 502, nil, &Error{Kind: ErrServer, Status: 502, Msg: "无法连接任务通道，请检查网络或代理设置"}
	}
	if streamResp.StatusCode < 200 || streamResp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(streamResp.Body, 1<<20))
		_ = streamResp.Body.Close()
		cancel()
		return nil, nil, streamResp.StatusCode, raw, taskHTTPError(streamResp.StatusCode, raw)
	}
	if ct := streamResp.Header.Get("Content-Type"); !strings.Contains(ct, "event-stream") {
		// HTTP 200 但非 SSE：多半是信封错误（余额不足/参数错），不能当流往下走。
		raw, _ := io.ReadAll(io.LimitReader(streamResp.Body, 1<<20))
		_ = streamResp.Body.Close()
		cancel()
		if len(raw) > 0 {
			if ev := parseSSELine(string(raw)); ev.Kind == sseError {
				return nil, nil, ev.Status, raw, &Error{Kind: ev.Class, Status: ev.Status, Msg: orDefault(ev.Message, ev.Raw)}
			}
			var env struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &env) == nil && env.Code != 0 {
				kind := Classify(502, string(raw))
				if env.Code == 1000006 {
					kind = ErrBusy
				}
				return nil, nil, 502, raw, &Error{Kind: kind, Status: 502, Msg: orDefault(env.Message, "任务通道返回错误")}
			}
		}
		return nil, nil, 502, raw, &Error{Kind: ErrServer, Status: 502, Msg: "任务通道未返回 SSE 流"}
	}
	body := newIdleBody(streamResp.Body, c.IdleTimeout(), cancel)
	return body, cancel, streamResp.StatusCode, nil, nil
}

// taskHTTPError 把任务通道的 HTTP 错误转成分类后的 *Error。
// 1000006（已有 running task）单独归 busy：不是账号故障，也不该罚号。
func taskHTTPError(status int, raw []byte) *Error {
	body := string(raw)
	if strings.Contains(body, "1000006") || strings.Contains(body, "AGENT_TOO_MANY_RUNNING_TASK") ||
		strings.Contains(body, "too_many_running_task") {
		return &Error{Kind: ErrBusy, Status: status, Msg: "任务通道已有运行中的任务"}
	}
	kind := Classify(status, body)
	msg := rawErrorText(raw)
	if msg == "" {
		msg = fmt.Sprintf("任务通道返回 HTTP %d", status)
	}
	return &Error{Kind: kind, Status: status, Msg: msg}
}

// acquireTaskSlot 拿该账号唯一的 task 运行槽（没有就等，ctx 取消则放弃）。
func (c *Client) acquireTaskSlot(ctx context.Context, uid string) error {
	c.taskMu.Lock()
	if c.taskSlots == nil {
		c.taskSlots = map[string]chan struct{}{}
	}
	ch := c.taskSlots[uid]
	if ch == nil {
		ch = make(chan struct{}, 1)
		c.taskSlots[uid] = ch
	}
	c.taskMu.Unlock()
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return &Error{Kind: ErrClient, Status: 499, Msg: "客户端已断开"}
	}
}

func (c *Client) releaseTaskSlot(uid string) {
	c.taskMu.Lock()
	ch := c.taskSlots[uid]
	c.taskMu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
		}
	}
}

// stopTaskSession 显式停止一个任务会话。
//
// 客户端断开不会停掉上游任务（实测 status 仍 running，账号唯一名额被占着），
// 所以非正常结束时必须自己调 stop；失败只记日志，不阻塞主流程。
func (c *Client) stopTaskSession(sessionID, token, uid string) {
	ctx, cancel := context.WithTimeout(withAccount(context.Background(), uid), 5*time.Second)
	defer cancel()
	stopURL := c.originBase() + TaskSessionsPath + "/" + url.PathEscape(sessionID) + "/stop"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stopURL, strings.NewReader("{}"))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", taskWebUA)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.clientFor(ctx, kindShort, stopURL).Do(req)
	if err != nil {
		log.Printf("WARN: [task] stop 会话 %s 失败: %v", sessionID, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// taskPromptFromChat 把 OpenAI chat 请求体压成一段给 agent 的输入文本。
//
// agent 会话只有单条 input 字符串（没有 messages/tools 参数），所以多轮历史
// 用角色标签拼起来；单条 user 消息原样透传，避免改变用户意图。
//
// 工具历史要完整带上：assistant.tool_calls（name/arguments/id）和 tool 消息的
// name/tool_call_id。之前只抽 content，content 为 null 的 assistant 消息会被
// 整条跳过，于是「上一步调了什么工具、传了什么参数」在后续轮次全部丢失
// （2026-12-15 实测：tool 结果文本还在、总结能用，但追问参数只能答不知道）。
// 注意 tools 定义本身无法透传：agent 没有客户端工具的执行能力，这里不伪造。
func taskPromptFromChat(body []byte) (string, error) {
	type taskToolCall struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	var payload struct {
		Messages []struct {
			Role       string         `json:"role"`
			Content    any            `json:"content"`
			Name       string         `json:"name"`
			ToolCallID string         `json:"tool_call_id"`
			ToolCalls  []taskToolCall `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("解析对话请求失败: %w", err)
	}
	if len(payload.Messages) == 0 {
		return "", errors.New("对话请求缺少 messages")
	}
	if len(payload.Messages) == 1 {
		m := payload.Messages[0]
		if role := strings.ToLower(strings.TrimSpace(m.Role)); role == "" || role == "user" {
			if s := strings.TrimSpace(contentText(m.Content)); s != "" {
				return s, nil
			}
		}
	}
	var b strings.Builder
	for _, m := range payload.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		text := strings.TrimSpace(contentText(m.Content))
		var calls strings.Builder
		for _, tc := range m.ToolCalls {
			args := strings.TrimSpace(tc.Function.Arguments)
			if args == "" {
				args = "{}"
			}
			fmt.Fprintf(&calls, "\n[工具调用] %s(%s)", tc.Function.Name, args)
			if tc.ID != "" {
				fmt.Fprintf(&calls, " id=%s", tc.ID)
			}
		}
		if text == "" && calls.Len() == 0 {
			continue
		}
		label := "用户"
		switch role {
		case "system", "developer":
			label = "系统"
		case "assistant":
			label = "助手"
		case "tool", "function":
			label = "工具"
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		if role == "tool" || role == "function" {
			meta := make([]string, 0, 2)
			if name := strings.TrimSpace(m.Name); name != "" {
				meta = append(meta, "name="+name)
			}
			if id := strings.TrimSpace(m.ToolCallID); id != "" {
				meta = append(meta, "tool_call_id="+id)
			}
			if len(meta) > 0 {
				b.WriteString("【工具】(" + strings.Join(meta, ", ") + ")\n")
			} else {
				b.WriteString("【工具】\n")
			}
		} else {
			b.WriteString("【" + label + "】\n")
		}
		if text != "" {
			b.WriteString(text)
		}
		if calls.Len() > 0 {
			b.WriteString(calls.String())
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		return "", errors.New("对话请求没有文本内容")
	}
	return b.String(), nil
}

// contentText 抽取 message.content 的纯文本（字符串或 text 块数组）。
func contentText(v any) string {
	switch typed := v.(type) {
	case string:
		return typed
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			switch it := item.(type) {
			case string:
				if it != "" {
					parts = append(parts, it)
				}
			case map[string]any:
				if text, _ := it["text"].(string); text != "" {
					parts = append(parts, text)
				} else if content, _ := it["content"].(string); content != "" {
					parts = append(parts, content)
				}
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if text, _ := typed["text"].(string); text != "" {
			return text
		}
	}
	return ""
}

// taskEvent 是 agent SSE 一行 data: 的 JSON 形状。
type taskEvent struct {
	Stage   string          `json:"stage"`
	Payload json.RawMessage `json:"payload"`
	Status  struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"status"`
}

// taskStream 把 agent SSE 转成 OpenAI chat.completion.chunk 内层 SSE 帧。
type taskStream struct {
	c         *Client
	uid       string
	token     string
	sessionID string
	body      io.ReadCloser
	cancel    context.CancelFunc
	id        string
	created   int64

	lb       lineBuffer
	mu       sync.Mutex
	out      []byte
	finished bool // 已输出 finish_reason + [DONE]
	done     bool
	closed   bool
}

func (s *taskStream) Read(p []byte) (int, error) {
	buf := make([]byte, 4096)
	for {
		s.mu.Lock()
		if len(s.out) > 0 {
			n := copy(p, s.out)
			s.out = s.out[n:]
			s.mu.Unlock()
			return n, nil
		}
		done := s.done
		s.mu.Unlock()
		if done {
			return 0, io.EOF
		}
		n, err := s.body.Read(buf)
		var lines []string
		if n > 0 {
			lines = s.lb.push(buf[:n])
		}
		for _, data := range lines {
			s.handleData(data)
		}
		if err == nil {
			continue
		}
		if err == io.EOF {
			for _, data := range s.lb.finish() {
				s.handleData(data)
			}
			s.mu.Lock()
			if !s.finished && len(s.out) == 0 {
				s.queueErrorLocked("task 上游流提前结束")
			}
			s.done = true
			s.mu.Unlock()
			continue
		}
		// 读错误（含空闲看门狗）：翻成流内错误帧，让上层按统一路径注入公开错误。
		msg := "task 上游读取失败"
		var ue *Error
		if errors.As(err, &ue) && ue.Msg != "" {
			msg = ue.Msg
		}
		s.mu.Lock()
		if !s.finished {
			s.queueErrorLocked(msg)
		}
		s.done = true
		s.mu.Unlock()
		continue
	}
}

func (s *taskStream) handleData(data string) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return
	}
	if trimmed == "[DONE]" {
		s.mu.Lock()
		if !s.finished {
			s.finished = true
			s.appendChunkLocked(map[string]any{}, "stop")
			s.out = append(s.out, "data: [DONE]\n\n"...)
		}
		s.done = true
		s.mu.Unlock()
		return
	}
	var ev taskEvent
	if json.Unmarshal([]byte(trimmed), &ev) != nil {
		return
	}
	if ev.Status.Code != 0 {
		msg := ev.Status.Message
		if msg == "" {
			msg = fmt.Sprintf("task 上游返回错误 %d", ev.Status.Code)
		}
		s.mu.Lock()
		s.queueErrorLocked(msg)
		s.done = true
		s.mu.Unlock()
		return
	}
	// 只转发正文增量；user_input_uuid / heartbeat / follow_up_questions 等事件
	// 与 OpenAI chunk 无对应关系，直接忽略。tool_calls / tool_result 是 agent
	// 在服务端自己跑的 bash 等内部工具循环（不是客户端 tools 协议），它执行完
	// 后把结论写进后续的 generated 正文，所以这里只需忽略——客户端 tools 参数
	// 本身无法透传，完整工具调用能力得等 v2 恢复。
	if ev.Stage != "generated" || len(ev.Payload) == 0 {
		return
	}
	var text string
	if json.Unmarshal(ev.Payload, &text) != nil || text == "" {
		return
	}
	s.mu.Lock()
	s.appendChunkLocked(map[string]any{"content": text}, nil)
	s.mu.Unlock()
}

func (s *taskStream) appendChunkLocked(delta map[string]any, finish any) {
	choice := map[string]any{"index": 0, "delta": delta, "finish_reason": finish}
	frame := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   "task",
		"choices": []any{choice},
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	s.out = append(s.out, "data: "...)
	s.out = append(s.out, raw...)
	s.out = append(s.out, "\n\n"...)
}

func (s *taskStream) queueErrorLocked(msg string) {
	frame := map[string]any{"error": map[string]any{
		"message": msg, "type": "api_error", "status": 502,
	}}
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	s.out = append(s.out, "data: "...)
	s.out = append(s.out, raw...)
	s.out = append(s.out, "\n\n"...)
}

func (s *taskStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	finished := s.finished
	s.mu.Unlock()
	_ = s.body.Close()
	if s.cancel != nil {
		s.cancel()
	}
	if !finished && s.sessionID != "" {
		// 断开连接不会停掉上游任务：不显式 stop 的话账号唯一 running 名额会被占住。
		s.c.stopTaskSession(s.sessionID, s.token, s.uid)
	}
	s.c.releaseTaskSlot(s.uid)
	return nil
}
