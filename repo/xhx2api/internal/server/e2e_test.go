package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/livecfg"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/reqlog"
	"github.com/rsfree/xhx2api/internal/session"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// testEnv 是一套「网关 + 假上游」的测试装置。
type testEnv struct {
	handler  *Handler
	upstream *upstream.Client
	pool     *pool.Pool
	fake     *httptest.Server
	gateway  *httptest.Server
	// chatHits 记录命中 chat 的次数（换号测试用）。
	chatHits atomic.Int64
	// chatV1Hits / chatV2Hits 区分非流式（v1）与流式（v2）各自打了哪个网关。
	chatV1Hits atomic.Int64
	chatV2Hits atomic.Int64
	// imageHits / imageBody / imageHitsByModel 记录生图请求（防「把 model 转发给上游」）。
	imageHits        atomic.Int64
	imageMu          sync.Mutex
	imageBody        []byte
	imageHitsByModel []string
	imageFail        int
	// imageRateLimit 让上游先回 N 次 429（limiter_request_error），用于验证
	// 「瞬时过载原地重试」。
	imageRateLimit int
	// 图生图（/images/edits）的观测点：上游收到的是不是 multipart、有没有 image 文件。
	editHits   atomic.Int64
	editCType  string
	editPrompt string
	// editFailMessage 非空时让假上游的 /images/edits 回 500 + 这段文案，
	// 用来验证「上游原文不进公开错误体」。
	editFailMessage string
	editHasFile     bool
	editHasModel    bool
	editFileCount   int
	// reqLog 是请求账本：断言「用量缺失」这类只体现在记账里的行为。
	reqLog *reqlog.Recorder
	// catalogOverride 让单个测试替换假上游的模型目录响应（返回 true 表示已写响应）。
	catalogOverride func(http.ResponseWriter, *http.Request) bool
}

// setupEnv 建测试装置。fakeHandler 同时处理 chat 的 v2 与 v1 路径
// （非流式走 v1、流式走 v2，见 upstream.chatURL）。
func setupEnv(t *testing.T, fakeHandler http.HandlerFunc, uids ...string) *testEnv {
	return setupEnvWith(t, fakeHandler, nil, uids...)
}

// setupEnvWith 与 setupEnv 相同，额外允许测试注册自己的假上游路由
// （例如流式兜底的 task 通道接口）。
func setupEnvWith(t *testing.T, fakeHandler http.HandlerFunc, extra func(*http.ServeMux), uids ...string) *testEnv {
	t.Helper()
	env := &testEnv{}
	mux := http.NewServeMux()
	handleChat := func(w http.ResponseWriter, r *http.Request) {
		env.chatHits.Add(1)
		if r.URL.Path == "/api/web/llm/v1/chat/completions" {
			env.chatV1Hits.Add(1)
		} else {
			env.chatV2Hits.Add(1)
		}
		fakeHandler(w, r)
	}
	mux.HandleFunc("/api/web/llm/v2/chat/completions", handleChat)
	mux.HandleFunc("/api/web/llm/v1/chat/completions", handleChat)
	mux.HandleFunc("/api/web/llm/v2/model_catalog", func(w http.ResponseWriter, r *http.Request) {
		if env.catalogOverride != nil && env.catalogOverride(w, r) {
			return
		}
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"categories": []any{
			map[string]any{"type": "对话", "models": []any{
				map[string]any{"name": "raccoon-8c4485", "description": "Raccoon Chat", "visible": true,
					"context_window": 180000, "max_tokens": 80000, "billing_multiplier": 1.0,
					"tags": []any{"thinking"}},
				map[string]any{"name": "raccoon-chat-ml-5-5", "description": "Raccoon ML", "visible": true,
					"context_window": 128000, "max_tokens": 64000, "billing_multiplier": 0.5,
					"tags": []any{"vision"}},
				// 上游把主力模型标成 visible=false（真实目录就这样），
				// 但它可调用、而且可能是默认模型。
				map[string]any{"name": "raccoon-hidden", "description": "上游未列出", "visible": false,
					"context_window": 256000, "max_tokens": 32000, "billing_multiplier": 1.0},
			}},
		}}})
	})
	mux.HandleFunc("/api/web/llm/v2/images/gen", func(w http.ResponseWriter, r *http.Request) {
		env.imageHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		env.imageMu.Lock()
		env.imageBody = raw
		env.imageHitsByModel = append(env.imageHitsByModel, r.Header.Get("Authorization"))
		env.imageMu.Unlock()
		if env.imageRateLimit > 0 {
			env.imageMu.Lock()
			env.imageRateLimit--
			env.imageMu.Unlock()
			// 上游 429 的真实正文（实测）：code 200103 + limiter_request_error。
			writeJSON(w, 429, map[string]any{
				"code": 200103, "message": "limiter_request_error",
				"details": "request exceed max time, retry after:0s",
			})
			return
		}
		if env.imageFail > 0 {
			env.imageMu.Lock()
			env.imageFail--
			env.imageMu.Unlock()
			writeJSON(w, 500, map[string]any{"error": map[string]any{"code": "500", "message": "boom"}})
			return
		}
		writeJSON(w, 200, map[string]any{
			"created": 1792995386, "size": "1024x1024", "quality": "low", "output_format": "png",
			"data":  []any{map[string]any{"b64_json": "iVBORw0KGgo=", "url": nil, "revised_prompt": nil}},
			"usage": map[string]any{"total_tokens": 229, "input_tokens": 26, "output_tokens": 203},
		})
	})
	// 图生图：上游只吃 multipart，这里连「收到的是不是 multipart」一起记下来。
	mux.HandleFunc("/api/web/llm/v2/images/edits", func(w http.ResponseWriter, r *http.Request) {
		env.editHits.Add(1)
		env.imageMu.Lock()
		env.editCType = r.Header.Get("Content-Type")
		failMsg := env.editFailMessage
		env.imageMu.Unlock()
		if failMsg != "" {
			writeJSON(w, 500, map[string]any{"error": map[string]any{
				"code": "500", "message": failMsg}})
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			writeJSON(w, 415, map[string]any{"error": map[string]any{
				"code": "unsupported_media_type_error", "message": "only multipart/form-data is supported"}})
			return
		}
		_, _, ferr := r.FormFile("image")
		env.imageMu.Lock()
		env.editHasFile = ferr == nil
		env.editFileCount = len(r.MultipartForm.File["image"])
		env.editPrompt = r.FormValue("prompt")
		_, env.editHasModel = r.MultipartForm.Value["model"]
		env.imageMu.Unlock()
		if ferr != nil {
			writeJSON(w, 400, map[string]any{"error": map[string]any{"code": "400", "message": "missing image"}})
			return
		}
		writeJSON(w, 200, map[string]any{
			"created": 1792998416, "size": "1024x1024", "quality": "low", "output_format": "png",
			"data":  []any{map[string]any{"b64_json": "iVBORw0KGgo=", "url": nil, "revised_prompt": nil}},
			"usage": map[string]any{"total_tokens": 1234, "input_tokens": 1038, "output_tokens": 196},
		})
	})
	mux.HandleFunc("/api/web/auth/v1/refresh", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"access_token": "new-access", "refresh_token": "new-refresh",
			"expires_at": time.Now().Add(24 * time.Hour).UnixMilli(),
		}})
	})
	mux.HandleFunc("/api/web/auth/v1/user_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"id": "1001", "name": "测试号"}})
	})
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"available_points": 1234, "daily_points": 300, "monthly_points": 0,
			"reward_points": 934, "topup_points": 0,
		}})
	})
	if extra != nil {
		extra(mux)
	}
	env.fake = httptest.NewServer(mux)
	t.Cleanup(env.fake.Close)

	up := upstream.New()
	base := env.fake.URL
	up.SetAgentHosts(base+"/api/web/llm/v2", base+"/api/web/auth/v1")
	up.SetAPIHosts(base+"/api/web/points/v1", base)
	up.SetPersistHook(func(a *auth.Auth) error { return nil })
	env.upstream = up

	p := pool.New(pool.Config{StateFile: ""})
	dir := t.TempDir()
	var auths []*auth.Auth
	if len(uids) == 0 {
		uids = []string{"1001"}
	}
	for _, uid := range uids {
		a := &auth.Auth{Data: auth.Data{UID: uid, Nickname: "号-" + uid, AccessToken: "tok-" + uid,
			RefreshToken: "ref-" + uid, ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli()}}
		a.FilePath = dir + "/" + auth.FileNameFor(uid)
		auths = append(auths, a)
	}
	p.SyncToDir(auths)
	env.pool = p

	router := session.New(session.Config{TTL: time.Minute, GCInterval: time.Minute})
	t.Cleanup(router.Close)
	// 请求账本常开：抓「记账」类行为的测试不用各自再搭一套。
	env.reqLog = reqlog.New(reqlog.Config{RingSize: 64})
	env.handler = NewHandler(Config{
		Pool: p, Upstream: up, MaxRotate: 3, DefaultModel: "raccoon-8c4485",
		Aliases:        map[string]string{"gpt-4o": "raccoon-chat-ml-5-5"},
		Live:           livecfg.New(livecfg.Snapshot{}),
		Session:        router,
		StickyByPrefix: false, // 默认：前缀不粘性，靠显式 session id 或纯轮转
		Version:        "test",
		MaxBodyBytes:   4 << 20,
		RequestLog:     env.reqLog,
	})
	env.gateway = httptest.NewServer(env.handler)
	t.Cleanup(env.gateway.Close)
	return env
}

// sseChat 返回一段标准 OpenAI SSE。
func sseChat(model string, chunks ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		for _, text := range chunks {
			frame := map[string]any{
				"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": 1,
				"model": model,
				"choices": []any{map[string]any{
					"index": 0, "delta": map[string]any{"content": text}, "finish_reason": nil,
				}},
			}
			raw, _ := json.Marshal(frame)
			fmt.Fprintf(w, "data: %s\n\n", raw)
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprintf(w, "data: %s\n\n", `{"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"`+model+`","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`)
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
}

// post 发一个 JSON POST 到网关。
func (e *testEnv) post(t *testing.T, path string, body any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(e.gateway.URL+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("响应不是 JSON（HTTP %d）: %s", resp.StatusCode, raw)
	}
	return out
}

// readSSE 把 SSE 响应解析成 [event, data] 列表。
func readSSE(t *testing.T, resp *http.Response) [][2]string {
	t.Helper()
	var out [][2]string
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	event := ""
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			out = append(out, [2]string{event, strings.TrimSpace(strings.TrimPrefix(line, "data:"))})
			event = ""
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// ---------------------------------------------------------------------------
// OpenAI chat

func TestChatNonStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "你好", "，世界"))
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	obj := readJSON(t, resp)
	if obj["object"] != "chat.completion" {
		t.Fatalf("object = %v", obj["object"])
	}
	choices := obj["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好，世界" {
		t.Fatalf("content = %q", msg["content"])
	}
	// 出站模型名必须是客户端请求的名字（不能是上游内部名）。
	if obj["model"] != "raccoon-8c4485" {
		t.Fatalf("model = %v", obj["model"])
	}
	usage := obj["usage"].(map[string]any)
	if usage["total_tokens"].(float64) != 19 {
		t.Fatalf("usage = %v", usage)
	}
}

// TestChatRoutesNonStreamToV1StreamToV2 守卫上游选路：非流式走 v1（不受 200109
// 账号锁影响且不扣积分），流式走 v2（v1 的 SSE 只有一帧错误）。
func TestChatRoutesNonStreamToV1StreamToV2(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"))

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("非流式 HTTP %d", resp.StatusCode)
	}
	_ = readJSON(t, resp)
	if env.chatV1Hits.Load() != 1 || env.chatV2Hits.Load() != 0 {
		t.Fatalf("非流式应走 v1：v1=%d v2=%d", env.chatV1Hits.Load(), env.chatV2Hits.Load())
	}

	resp2 := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("流式 HTTP %d", resp2.StatusCode)
	}
	_ = readSSE(t, resp2)
	if env.chatV1Hits.Load() != 1 || env.chatV2Hits.Load() != 1 {
		t.Fatalf("流式应走 v2：v1=%d v2=%d", env.chatV1Hits.Load(), env.chatV2Hits.Load())
	}
}

// TestStreamFallsBackToTaskWhenV2Locked 守卫流式兜底：v2 返回瞬时限流 200103
// （classified as soft_rate）时，不直接失败也不冷却账号，而是把这次流切到
// 网页工作台 agent 的 SSE（task 通道），并翻译成标准 OpenAI SSE 帧。
func TestStreamFallsBackToTaskWhenV2Locked(t *testing.T) {
	var sessions, chats, stops atomic.Int64
	var taskInput atomic.Value
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 429, map[string]any{"error": map[string]any{
			"code":    200103,
			"message": "limiter_request_error",
			"details": "request exceed max time, retry after:0s",
			"type":    "rate_limit_error",
		}})
	}, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
			sessions.Add(1)
			writeJSON(w, 200, map[string]any{"biz_code": "OK", "code": 0, "message": "success",
				"data": map[string]any{"session_id": "sess-1"}})
		})
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
			chats.Add(1)
			raw, _ := io.ReadAll(r.Body)
			taskInput.Store(string(raw))
			w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
			w.WriteHeader(200)
			fmt.Fprint(w, `data:{"stage":"user_input_uuid","payload":"u","status":{"code":0,"message":""}}`+"\n\n")
			fmt.Fprint(w, `data:{"stage":"generated","payload":"task","status":{"code":0,"message":""}}`+"\n\n")
			fmt.Fprint(w, `data:{"stage":"heartbeat"}`+"\n\n")
			fmt.Fprint(w, `data:{"stage":"generated","payload":"兜底","status":{"code":0,"message":""}}`+"\n\n")
			fmt.Fprint(w, `data:[DONE]`+"\n\n")
		})
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/stop", func(w http.ResponseWriter, r *http.Request) {
			stops.Add(1)
			writeJSON(w, 202, map[string]any{"code": 0, "data": map[string]any{"outcome": "stopping"}})
		})
	})

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "你好"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("流式兜底 HTTP %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	var content strings.Builder
	sawDone := false
	for _, f := range readSSE(t, resp) {
		if f[1] == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("帧不是 JSON: %v", err)
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if text, _ := delta["content"].(string); text != "" {
			content.WriteString(text)
		}
	}
	if content.String() != "task兜底" {
		t.Fatalf("兜底内容 = %q，期望 task兜底", content.String())
	}
	if !sawDone {
		t.Fatal("缺少 [DONE]")
	}
	if sessions.Load() != 1 || chats.Load() != 1 {
		t.Fatalf("task 通道调用次数不对：sessions=%d chats=%d", sessions.Load(), chats.Load())
	}
	if stops.Load() != 0 {
		t.Fatalf("正常结束不该调 stop，实际 %d 次", stops.Load())
	}
	if env.chatV1Hits.Load() != 0 || env.chatV2Hits.Load() != 1 {
		t.Fatalf("流式应先打 v2：v1=%d v2=%d", env.chatV1Hits.Load(), env.chatV2Hits.Load())
	}
	if in, _ := taskInput.Load().(string); !strings.Contains(in, "你好") {
		t.Fatalf("task 输入没带上用户消息：%q", in)
	}
}

// TestStreamWithToolsSkipsTaskFallback 守卫「带 tools 的流式请求不走 task 兜底」。
//
// task 通道没有工具协议：tools 定义传不过去、上游也不会产出客户端可执行的
// tool_calls。实测带 get_weather 定义时模型只回「环境未提供该工具」——如果
// 网关把它当 200 文本流吐给客户端，客户端会误以为模型拒绝调用工具。带工具
// 的请求应暴露真实错误，让客户端换渠道/稍后重试。
func TestStreamWithToolsSkipsTaskFallback(t *testing.T) {
	var sessions, chats atomic.Int64
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 429, map[string]any{"error": map[string]any{
			"code":    200103,
			"message": "limiter_request_error",
			"details": "request exceed max time, retry after:0s",
			"type":    "rate_limit_error",
		}})
	}, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
			sessions.Add(1)
			writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"session_id": "sess-1"}})
		})
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
			chats.Add(1)
			w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
			fmt.Fprint(w, `data:{"stage":"generated","payload":"不该走到这里","status":{"code":0}}`+"\n\n")
			fmt.Fprint(w, `data:[DONE]`+"\n\n")
		})
	})

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "查北京天气"}},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "get_weather", "description": "查天气",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			},
		}},
	})
	if resp.StatusCode == 200 {
		t.Fatalf("带 tools 不应兜底成 200：HTTP %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		t.Fatalf("带 tools 不应返回 SSE，Content-Type=%q", ct)
	}
	if sessions.Load() != 0 || chats.Load() != 0 {
		t.Fatalf("带 tools 不应调 task 通道：sessions=%d chats=%d", sessions.Load(), chats.Load())
	}
	if body := readJSON(t, resp); body["error"] == nil {
		t.Fatalf("应返回 JSON 错误体，实际 %v", body)
	}
}

// TestToolsSkipTaskFallbackAcrossEntrypoints 守卫三个入口（chat / messages /
// responses）的工具识别一致性：入口转换后的 chat body 带 tools 时必须跳过
// task 兜底；不带工具（或只声明了被丢弃的内置工具）时仍应正常兜底。
//
// 之前只有 /v1/chat/completions 的用例；messages / responses 是先把工具声明
// 转成 chat 的 tools 再把转好的 body 交给 chatCompletions，这条「转换 → 探测」
// 链路任何一处漏转换都会退化成「带工具的请求被兜底成 200 纯文本」。
func TestToolsSkipTaskFallbackAcrossEntrypoints(t *testing.T) {
	toolsChat := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "get_weather", "description": "查天气",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		},
	}}
	toolsAnthropic := []any{map[string]any{
		"name": "get_weather", "description": "查天气",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
	}}
	toolsResponses := []any{map[string]any{
		"type": "function", "name": "get_weather", "description": "查天气",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
	}}
	cases := []struct {
		name       string
		path       string
		withTools  map[string]any
		without    map[string]any
		wantInBody bool
	}{
		{
			name: "chat", path: "/v1/chat/completions", wantInBody: true,
			withTools: map[string]any{"model": "raccoon-8c4485", "stream": true,
				"messages": []any{map[string]any{"role": "user", "content": "查北京天气"}}, "tools": toolsChat},
			without: map[string]any{"model": "raccoon-8c4485", "stream": true,
				"messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name: "messages", path: "/v1/messages", wantInBody: true,
			withTools: map[string]any{"model": "raccoon-8c4485", "stream": true, "max_tokens": 64,
				"messages": []any{map[string]any{"role": "user", "content": "查北京天气"}}, "tools": toolsAnthropic},
			without: map[string]any{"model": "raccoon-8c4485", "stream": true, "max_tokens": 64,
				"messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name: "responses", path: "/v1/responses", wantInBody: true,
			withTools: map[string]any{"model": "raccoon-8c4485", "stream": true,
				"input": "查北京天气", "tools": toolsResponses},
			without: map[string]any{"model": "raccoon-8c4485", "stream": true, "input": "你好"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/with-tools", func(t *testing.T) {
			var sessions, chats atomic.Int64
			var mu sync.Mutex
			var gotBody []byte
			env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				gotBody = raw
				mu.Unlock()
				writeJSON(w, 429, map[string]any{"error": map[string]any{
					"code":    200103,
					"message": "limiter_request_error",
					"details": "request exceed max time, retry after:0s",
					"type":    "rate_limit_error",
				}})
			}, func(mux *http.ServeMux) {
				mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
					sessions.Add(1)
					writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"session_id": "sess-1"}})
				})
				mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
					chats.Add(1)
					w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
					fmt.Fprint(w, `data:{"stage":"generated","payload":"不该走到这里","status":{"code":0}}`+"\n\n")
					fmt.Fprint(w, `data:[DONE]`+"\n\n")
				})
			})
			resp := env.post(t, tc.path, tc.withTools)
			if resp.StatusCode == 200 {
				t.Fatalf("带 tools 不应兜底成 200：HTTP %d", resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
				t.Fatalf("带 tools 不应返回 SSE，Content-Type=%q", ct)
			}
			if sessions.Load() != 0 || chats.Load() != 0 {
				t.Fatalf("带 tools 不应调 task 通道：sessions=%d chats=%d", sessions.Load(), chats.Load())
			}
			// 转到上游 v2 的 body 里必须真的有 tools（证明入口转换没有丢）。
			mu.Lock()
			raw := append([]byte(nil), gotBody...)
			mu.Unlock()
			var sent map[string]any
			if err := json.Unmarshal(raw, &sent); err != nil {
				t.Fatalf("上游 body 不是 JSON: %v", err)
			}
			if arr, _ := sent["tools"].([]any); len(arr) != 1 {
				t.Fatalf("上游 body 的 tools 应保留 1 个，实际 %v（body=%s）", sent["tools"], raw)
			}
		})
		t.Run(tc.name+"/without-tools", func(t *testing.T) {
			var sessions, chats atomic.Int64
			env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 429, map[string]any{"error": map[string]any{
					"code":    200103,
					"message": "limiter_request_error",
					"details": "request exceed max time, retry after:0s",
					"type":    "rate_limit_error",
				}})
			}, func(mux *http.ServeMux) {
				mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
					sessions.Add(1)
					writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"session_id": "sess-1"}})
				})
				mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
					chats.Add(1)
					w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
					fmt.Fprint(w, `data:{"stage":"generated","payload":"兜底","status":{"code":0}}`+"\n\n")
					fmt.Fprint(w, `data:[DONE]`+"\n\n")
				})
			})
			resp := env.post(t, tc.path, tc.without)
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("不带工具应兜底成 200，实际 HTTP %d: %s", resp.StatusCode, raw)
			}
			if sessions.Load() != 1 || chats.Load() != 1 {
				t.Fatalf("不带工具应兜底一次 task：sessions=%d chats=%d", sessions.Load(), chats.Load())
			}
		})
	}
}

// TestStreamWithToolsRotatesInsteadOfTaskFallback 守卫策略：
// 流式请求带工具时 v2 失败不降级 task，而是按换号重试去试下一个账号，
// 下一个账号正常时客户端拿到的是 v2 原生 tool_calls 流。
func TestStreamWithToolsRotatesInsteadOfTaskFallback(t *testing.T) {
	var sessions, chats, hitA, hitB atomic.Int64
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok-1001" {
			hitA.Add(1)
			writeJSON(w, 429, map[string]any{"error": map[string]any{
				"code":    200103,
				"message": "limiter_request_error",
				"details": "request exceed max time, retry after:0s",
				"type":    "rate_limit_error",
			}})
			return
		}
		hitB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"北京\"}"}}]},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
			sessions.Add(1)
			writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"session_id": "sess-1"}})
		})
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
			chats.Add(1)
			w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
			fmt.Fprint(w, `data:{"stage":"generated","payload":"不该走到这里","status":{"code":0}}`+"\n\n")
			fmt.Fprint(w, "data:[DONE]\n\n")
		})
	}, "1001", "1002")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "查北京天气"}},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "get_weather", "description": "查天气",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			},
		}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("应换到下一个账号拿到 200，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("应返回 SSE，Content-Type=%q", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"tool_calls"`) || !strings.Contains(string(raw), "get_weather") {
		t.Fatalf("客户端应拿到原生 tool_calls 流，实际 %s", raw)
	}
	if sessions.Load() != 0 || chats.Load() != 0 {
		t.Fatalf("带 tools 不应调 task 通道：sessions=%d chats=%d", sessions.Load(), chats.Load())
	}
	if hitA.Load() == 0 || hitB.Load() == 0 {
		t.Fatalf("应先在 A 失败再换到 B：A=%d B=%d", hitA.Load(), hitB.Load())
	}
}

// TestRiskLockCoolsAccountAndRotatesWithoutInPlaceRetry 守 200109 账号级风控锁
// 的处置：它不是瞬时限流，不能原地等 2s 重试；失败号按 risk_lock 长冷却后换号。
func TestRiskLockCoolsAccountAndRotatesWithoutInPlaceRetry(t *testing.T) {
	var calls, hitA, hitB atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer tok-1001" {
			hitA.Add(1)
			writeJSON(w, 429, map[string]any{"error": map[string]any{
				"code":    200109,
				"message": "检测到异常调用或非官方客户端访问，账号已临时限制使用，限制将在几小时后自动解除，期间不支持提前恢复 [200109]",
				"type":    "rate_limit_error",
			}})
			return
		}
		hitB.Add(1)
		sseChat("raccoon-8c4485", "换号成功")(w, r)
	}, "1001", "1002")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("应换到下一个账号拿到 200，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if hitA.Load() != 1 || hitB.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("200109 不该原地重试：A=%d B=%d 总调用=%d（期望 1/1/2）", hitA.Load(), hitB.Load(), calls.Load())
	}
	for _, e := range env.pool.List() {
		switch e.UID {
		case "1001":
			if e.CooldownKind != "risk_lock" {
				t.Fatalf("被锁号应记 risk_lock，实际 kind=%q note=%q", e.CooldownKind, e.CooldownNote)
			}
			if left := time.Until(time.Unix(e.CooldownUntil, 0)); left < 5*time.Hour+55*time.Minute || left > 6*time.Hour+5*time.Minute {
				t.Fatalf("200109 首次冷却应约 6 小时（对齐实测锁期，防到期重撞），实际 %s", left)
			}
		case "1002":
			if e.CooldownUntil != 0 {
				t.Fatalf("健康号不该被罚：%+v", e)
			}
		}
	}
}

// TestRiskLockSkipsTaskFallbackAndFixedPublicError 守 200109 两条边界：
// 1) 不走 task 兜底（锁的是账号，正确动作是冷却换号，不能拿同账号反复撞 v2/task）；
// 2) 全部账号锁死时返回固定公开文案，不回显上游原文。
func TestRiskLockSkipsTaskFallbackAndFixedPublicError(t *testing.T) {
	var sessions, chats atomic.Int64
	env := setupEnvWith(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 429, map[string]any{"error": map[string]any{
			"code":    200109,
			"message": "检测到异常调用或非官方客户端访问 INTERNAL-RISK-TEXT [200109]",
			"type":    "rate_limit_error",
		}})
	}, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
			sessions.Add(1)
			writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"session_id": "sess-1"}})
		})
		mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
			chats.Add(1)
			w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
			fmt.Fprint(w, `data:{"stage":"generated","payload":"不该走到这里","status":{"code":0}}`+"\n\n")
			fmt.Fprint(w, "data:[DONE]\n\n")
		})
	})

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("HTTP = %d，期望 429：%s", resp.StatusCode, raw)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("错误体不是 JSON: %s", raw)
	}
	errObj, _ := obj["error"].(map[string]any)
	if errObj["code"] != "rate_limit_exceeded" {
		t.Fatalf("error.code = %v", errObj["code"])
	}
	if msg, _ := errObj["message"].(string); msg == "" || strings.Contains(msg, "INTERNAL-RISK-TEXT") || strings.Contains(msg, "非官方客户端") {
		t.Fatalf("公开 message 应是固定文案，得到 %q", msg)
	}
	if sessions.Load() != 0 || chats.Load() != 0 {
		t.Fatalf("200109 不应走 task 兜底：sessions=%d chats=%d", sessions.Load(), chats.Load())
	}
	if env.chatV2Hits.Load() != 1 {
		t.Fatalf("200109 不应原地重试：v2 命中 %d 次，期望 1", env.chatV2Hits.Load())
	}
}

// TestRiskLockedAccountStillServesNonStream 守「200109 只锁流式」：
// 账号在 v2 流式撞 200109 进入风控冷却后，非流式走 v1 仍应选到同一个号并成功；
// 这次成功不能清掉风控冷却——后续流式请求仍被挡且不会再打上游 v2。
func TestRiskLockedAccountStillServesNonStream(t *testing.T) {
	var v1Hits, v2Hits atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/v2/") {
			v2Hits.Add(1)
			writeJSON(w, 429, map[string]any{"error": map[string]any{
				"code":    200109,
				"message": "检测到异常调用或非官方客户端访问 [200109]",
				"type":    "rate_limit_error",
			}})
			return
		}
		v1Hits.Add(1)
		sseChat("raccoon-8c4485", "非流式正常")(w, r)
	}, "1001")

	// 1) 流式撞 200109：账号进风控冷却，客户端拿到固定 429。
	streamReq := map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	resp := env.post(t, "/v1/chat/completions", streamReq)
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("流式 200109 应对外 429，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	if v2Hits.Load() != 1 || v1Hits.Load() != 0 {
		t.Fatalf("首次流式应只打 v2 一次：v1=%d v2=%d", v1Hits.Load(), v2Hits.Load())
	}

	// 2) 非流式：账号仍在风控冷却，但 v1 不走风控面 → 必须选到它并成功。
	resp = env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("风控冷却期内非流式应仍成功，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if obj["object"] != "chat.completion" {
		t.Fatalf("非流式响应体异常: %v", obj)
	}
	if v1Hits.Load() != 1 {
		t.Fatalf("非流式应命中 v1 一次，实际 %d", v1Hits.Load())
	}

	// 3) 非流式成功不能解除风控锁：再次流式仍被挡，且不再打上游 v2。
	resp = env.post(t, "/v1/chat/completions", streamReq)
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("风控冷却期内流式应被拒（503 no_account），实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	if v2Hits.Load() != 1 {
		t.Fatalf("风控冷却期内流式不应再打上游 v2：%d", v2Hits.Load())
	}
	for _, e := range env.pool.List() {
		if e.UID == "1001" {
			if e.CooldownKind != "risk_lock" {
				t.Fatalf("非流式成功不应清掉风控冷却: %+v", e)
			}
			if e.Success != 1 || e.Fail < 1 {
				t.Fatalf("非流式成功应正常记账（success=1）：%+v", e)
			}
		}
	}
	if st, ok := env.pool.Get("1001"); !ok || st.RiskLockLevel != 1 {
		t.Fatalf("非流式成功不应清掉风控退避等级: %+v", st)
	}
}

// TestRiskLockedAccountNonStreamFailureKeepsStreamLock：风控冷却期内非流式失败
// （这里构造 v1 网关超时 504 → gateway 分类）不能把 risk_lock 冷却槽改写成 15s
// 的 gateway 冷却，否则 15s 后该号会被放回流式候选；且熔断仍会挡整号。
func TestRiskLockedAccountNonStreamFailureKeepsStreamLock(t *testing.T) {
	var v1Hits, v2Hits atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/v2/") {
			v2Hits.Add(1)
			writeJSON(w, 429, map[string]any{"error": map[string]any{
				"code": 200109, "message": "检测到异常调用 [200109]", "type": "rate_limit_error",
			}})
			return
		}
		v1Hits.Add(1)
		// 504 网关超时：gateway（非流式侧偶发的链路问题）。
		writeJSON(w, 504, map[string]any{"error": map[string]any{"message": "gateway timeout"}})
	}, "1001")

	// 先用流式把号打成 risk_lock。
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("首次流式应 429，实际 %d", resp.StatusCode)
	}

	// 非流式撞 v1 504：对外 504，但冷却槽必须保持 risk_lock。
	resp = env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("非流式 504 应对外 504，实际 %d", resp.StatusCode)
	}
	if v1Hits.Load() != 1 {
		t.Fatalf("非流式应命中 v1: %d", v1Hits.Load())
	}
	for _, e := range env.pool.List() {
		if e.UID == "1001" && e.CooldownKind != "risk_lock" {
			t.Fatalf("非流式 gateway 错误覆盖了风控冷却槽: kind=%q note=%q", e.CooldownKind, e.CooldownNote)
		}
	}
	// 流式仍被挡，不打上游 v2。
	before := v2Hits.Load()
	resp = env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode == 200 || v2Hits.Load() != before {
		t.Fatalf("非流式 gateway 失败后流式仍应被风控锁挡住：HTTP %d, v2 %d->%d", resp.StatusCode, before, v2Hits.Load())
	}
}

// TestV2BudgetShapesStreamTraffic 守单账号 v2 token 预算（P0-1）：
// 流式请求预扣预算、结束后按真实 usage 对齐；预算耗尽的号退出 v2 选号，
// 全池耗尽且配置拒绝时对外 429（固定文案），非流式 v1 不受影响。
func TestV2BudgetShapesStreamTraffic(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.pool.Configure(func(c *pool.Config) {
		c.V2TokensPerMin = 5 // sseChat 回报 total_tokens=19，一次流式就透支
		c.V2BudgetReject = true
	})

	streamReq := map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	resp := env.post(t, "/v1/chat/completions", streamReq)
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("首次流式应成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if avail := env.pool.V2Avail("1001"); avail > 0 {
		t.Fatalf("按真实 usage(19) 对齐后预算应透支，avail=%v", avail)
	}

	// 第二次流式：全池预算耗尽且 reject=true -> 429，且不打上游。
	before := env.chatV2Hits.Load()
	resp = env.post(t, "/v1/chat/completions", streamReq)
	if resp.StatusCode != http.StatusTooManyRequests {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("预算耗尽应 429，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	errObj, _ := obj["error"].(map[string]any)
	if errObj["code"] != "rate_limit_exceeded" {
		t.Fatalf("error.code = %v，期望 rate_limit_exceeded", errObj["code"])
	}
	if msg, _ := errObj["message"].(string); msg == "" || strings.Contains(msg, "5") {
		t.Fatalf("公开文案应是固定文案且不回显预算值，得到 %q", msg)
	}
	if env.chatV2Hits.Load() != before {
		t.Fatalf("预算拒绝不应打上游：v2 命中 %d -> %d", before, env.chatV2Hits.Load())
	}
	// 拒绝不罚号：账号没被冷却、没被禁用。
	for _, e := range env.pool.List() {
		if e.CooldownUntil != 0 || e.Disabled {
			t.Fatalf("预算只影响选号，不应罚号: %+v", e)
		}
	}

	// 非流式走 v1，不占 v2 预算，仍然成功。
	plain := map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	resp = env.post(t, "/v1/chat/completions", plain)
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("非流式 v1 不应受 v2 预算影响，HTTP %d: %s", resp.StatusCode, raw)
	}
}

// TestV2BudgetSoftFallbackKeepsServing 软回退模式（默认）：全池预算耗尽仍放行，
// 只是记账 Overdrafts；服务不因预算而中断。
func TestV2BudgetSoftFallbackKeepsServing(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.pool.Configure(func(c *pool.Config) {
		c.V2TokensPerMin = 5
		c.V2BudgetReject = false
	})
	streamReq := map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	for i := 0; i < 2; i++ {
		resp := env.post(t, "/v1/chat/completions", streamReq)
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("第 %d 次流式软回退应仍成功，HTTP %d: %s", i+1, resp.StatusCode, raw)
		}
		_ = readSSE(t, resp)
	}
	if st := env.pool.V2Budget(); st.Overdrafts == 0 {
		t.Fatalf("应记录软回退次数，stats=%+v", st)
	}
}

// TestStreamSchedulingBalancesDailyUsage 守流式选号三级排序的端到端闭环：
// 两个号在途都是 0 时，优先选当天调用次数/ token 更少的号，所以连续两次
// 流式请求会落到不同账号上；服务完成后 handler 必须把当天请求数与 token
// 写回账号状态（NoteUsage），否则排序永远并列、退化成轮转。
func TestStreamSchedulingBalancesDailyUsage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001", "1002")
	streamReq := map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	for i := 0; i < 4; i++ {
		resp := env.post(t, "/v1/chat/completions", streamReq)
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("第 %d 次流式失败，HTTP %d: %s", i+1, resp.StatusCode, raw)
		}
		_ = readSSE(t, resp)
	}
	byUID := map[string]pool.Entry{}
	for _, e := range env.pool.List() {
		byUID[e.UID] = e
	}
	for _, uid := range []string{"1001", "1002"} {
		e := byUID[uid]
		if e.DailyRequests != 2 || e.DailyTokens != 2*19 {
			t.Fatalf("uid %s 当天统计 = %d 次/%d tok，期望 2 次/38 tok（sseChat total=19）；"+
				"四轮流式应被均匀摊到两个号上", uid, e.DailyRequests, e.DailyTokens)
		}
	}

	// 非流式 v1 也计入当天统计（排序依据是账号当天整体用量，不只流式）。
	plainReq := map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	resp := env.post(t, "/v1/chat/completions", plainReq)
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("非流式失败 HTTP %d: %s", resp.StatusCode, raw)
	}
	var sumReq, sumTok int64
	for _, e := range env.pool.List() {
		sumReq += e.DailyRequests
		sumTok += e.DailyTokens
	}
	if sumReq != 5 || sumTok != 5*19 {
		t.Fatalf("非流式成功后当天合计 = %d 次/%d tok，期望 5 次/95 tok", sumReq, sumTok)
	}
}

// TestPlanLimitPublicErrorIs429 守「账号池积分不足对外统一 429 insufficient_quota」。
//
// 上游 400 + code 1000007「积分余额不足」说的是网关账号池里某个号的余额，不能把
// 上游的 400 透给调用方（会被当成请求参数错）：对外按 OpenAI 语义统一成
// 429 + code=insufficient_quota + type=rate_limit_error，三个协议一致；公开体仍是
// 固定文案、不回显上游原文。
func TestPlanLimitPublicErrorIs429(t *testing.T) {
	const upstreamBody = `{"error":{"code":1000007,"message":"积分余额不足，请充值后重试","param":null,"type":"invalid_request_error"},"raccoon_request_id":"18f16dbdb5c77139-9eea68ba-69d0-41a0-b945-677ffba7d9f5-LEAK"}`
	planLimitUpstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(upstreamBody))
	}

	t.Run("chat", func(t *testing.T) {
		env := setupEnv(t, planLimitUpstream)
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("HTTP = %d，期望 429：%s", resp.StatusCode, raw)
		}
		for _, banned := range []string{"积分余额不足", "1000007", "raccoon_request_id", "LEAK", "invalid_request_error"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", banned, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		assertPublicErrorKeys(t, e)
		if e["code"] != "insufficient_quota" || e["type"] != "rate_limit_error" || e["message"] != "上游账号额度不足，请稍后重试" {
			t.Fatalf("公开错误体不对: %v", e)
		}
		// 改的只是对外状态码：账号仍按 plan_limit 冷却。
		locked := false
		for _, it := range env.pool.List() {
			if it.CooldownKind == "plan_limit" {
				locked = true
			}
		}
		if !locked {
			t.Fatalf("账号应记 plan_limit 冷却: %+v", env.pool.List())
		}
	})

	t.Run("messages", func(t *testing.T) {
		env := setupEnv(t, planLimitUpstream)
		resp := env.post(t, "/v1/messages", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 1024,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("HTTP = %d，期望 429：%s", resp.StatusCode, raw)
		}
		for _, banned := range []string{"积分余额不足", "1000007", "raccoon_request_id", "LEAK"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", banned, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if e["type"] != "rate_limit_error" || e["message"] != "上游账号额度不足，请稍后重试" {
			t.Fatalf("Anthropic 错误体不对: %v", e)
		}
	})

	t.Run("responses", func(t *testing.T) {
		env := setupEnv(t, planLimitUpstream)
		resp := env.post(t, "/v1/responses", map[string]any{
			"model": "raccoon-8c4485", "input": "hi",
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("HTTP = %d，期望 429：%s", resp.StatusCode, raw)
		}
		for _, banned := range []string{"积分余额不足", "1000007", "raccoon_request_id", "LEAK"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", banned, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if e["code"] != "insufficient_quota" || e["type"] != "rate_limit_error" {
			t.Fatalf("Responses 错误体不对: %v", e)
		}
	})
}

// TestPlanLimitStreamErrorFrameIsRateLimit 守「流已开始后的额度不足错误帧」：
// HTTP 200 已经发出、状态码改不了，错误帧与首包前失败的 429 对齐为
// code=insufficient_quota / type=rate_limit_error。
func TestPlanLimitStreamErrorFrameIsRateLimit(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"开头"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"error":{"code":1000007,"message":"积分余额不足，请充值后重试","type":"invalid_request_error"},"raccoon_request_id":"18f-LEAK"}`+"\n\n")
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP = %d: %s", resp.StatusCode, raw)
	}
	sawErr := false
	for _, f := range readSSE(t, resp) {
		if f[1] == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("坏帧: %s", f[1])
		}
		e, ok := chunk["error"].(map[string]any)
		if !ok {
			continue
		}
		sawErr = true
		assertPublicErrorKeys(t, e)
		if e["code"] != "insufficient_quota" || e["type"] != "rate_limit_error" {
			t.Fatalf("error frame = %v，期望 insufficient_quota / rate_limit_error", e)
		}
		if msg, _ := e["message"].(string); strings.Contains(msg, "积分余额不足") || strings.Contains(msg, "LEAK") {
			t.Fatalf("错误帧回显上游原文: %q", msg)
		}
	}
	if !sawErr {
		t.Fatal("流内额度不足应当发一帧 error")
	}
}

// TestSensitiveWordsPublicErrorIsContentFilter 守「上游敏感词拦截对外明确归类」。
//
// 2026-12-16 实际日志：
//
//	WARN: [chat] uid=8512981 model=sn-deepseek-v4-1-flash-1214 attempt=1 kind=client:
//	upstream client (http 400): {"biz_code":"COMMON_SENSITIVE_WORDS","code":100041,
//	"message":"sensitive_words_error","details":"content has sensitive words"}
//
// 以前落进兜底 ErrClient，对外文案是「参数不合法」，调用方会去改参数；现在单列
// content_filter：400 + code=content_filter，文案点明改内容；仍不换号、不罚号、
// 不回显上游原文，也不计入账号失败统计。
func TestSensitiveWordsPublicErrorIsContentFilter(t *testing.T) {
	const upstreamBody = `{"biz_code":"COMMON_SENSITIVE_WORDS","code":100041,"message":"sensitive_words_error","details":"content has sensitive words","raccoon_request_id":"18f-LEAK"}`
	sensitiveUpstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(upstreamBody))
	}
	const wantMsg = "请求内容包含敏感词，被上游内容审核拒绝，请修改内容后重试"
	banned := []string{"COMMON_SENSITIVE_WORDS", "100041", "sensitive_words_error", "content has sensitive words", "raccoon_request_id", "LEAK"}

	t.Run("chat", func(t *testing.T) {
		env := setupEnv(t, sensitiveUpstream, "1001", "1002", "1003")
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", b, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		assertPublicErrorKeys(t, e)
		if e["code"] != "content_filter" || e["type"] != "invalid_request_error" || e["message"] != wantMsg {
			t.Fatalf("公开错误体不对: %v", e)
		}
		if env.chatHits.Load() != 1 {
			t.Fatalf("敏感词拦截不该换号重试（chatHits=%d）", env.chatHits.Load())
		}
		if c := env.pool.Counts(); c.Cooling != 0 || c.Disabled != 0 {
			t.Fatalf("不该冷却/禁用账号: %+v", c)
		}
		for _, it := range env.pool.List() {
			if it.CooldownUntil != 0 || it.Fail != 0 || it.Total != 0 {
				t.Fatalf("敏感词拦截不该记进账号统计: %+v", it)
			}
		}
	})

	t.Run("messages", func(t *testing.T) {
		env := setupEnv(t, sensitiveUpstream, "1001", "1002")
		resp := env.post(t, "/v1/messages", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 1024,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", b, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if obj["type"] != "error" || e["type"] != "invalid_request_error" || e["message"] != wantMsg {
			t.Fatalf("Anthropic 错误体不对: %v", obj)
		}
	})

	t.Run("responses", func(t *testing.T) {
		env := setupEnv(t, sensitiveUpstream, "1001", "1002")
		resp := env.post(t, "/v1/responses", map[string]any{
			"model": "raccoon-8c4485", "input": "hi",
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				t.Fatalf("公开错误回显了上游内容 %q：%s", b, raw)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if e["code"] != "content_filter" || e["type"] != "invalid_request_error" || e["message"] != wantMsg {
			t.Fatalf("Responses 错误体不对: %v", e)
		}
	})

	t.Run("stream_error_frame", func(t *testing.T) {
		env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"开头"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"error":{"biz_code":"COMMON_SENSITIVE_WORDS","code":100041,"message":"sensitive_words_error","details":"content has sensitive words"},"raccoon_request_id":"18f-LEAK"}`+"\n\n")
		}, "1001", "1002")
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "stream": true,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP = %d: %s", resp.StatusCode, raw)
		}
		sawErr := false
		for _, f := range readSSE(t, resp) {
			if f[1] == "[DONE]" {
				continue
			}
			var chunk map[string]any
			if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
				t.Fatalf("坏帧: %s", f[1])
			}
			e, ok := chunk["error"].(map[string]any)
			if !ok {
				continue
			}
			sawErr = true
			assertPublicErrorKeys(t, e)
			if e["code"] != "content_filter" || e["type"] != "invalid_request_error" || e["message"] != wantMsg {
				t.Fatalf("error frame = %v", e)
			}
			msg, _ := e["message"].(string)
			for _, b := range banned {
				if strings.Contains(msg, b) {
					t.Fatalf("错误帧回显上游原文 %q: %q", b, msg)
				}
			}
		}
		if !sawErr {
			t.Fatal("流内敏感词拦截应当发一帧 error")
		}
	})
}

// TestParseChatRequestHasTools 守卫 tools/functions 的探测口径：
// 空数组/null/非法类型都不算带工具（不然会误伤普通流式请求的兜底）。
func TestParseChatRequestHasTools(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"model":"m","messages":[]}`, false},
		{`{"model":"m","tools":[],"messages":[]}`, false},
		{`{"model":"m","tools":null,"messages":[]}`, false},
		{`{"model":"m","tools":"bad","messages":[]}`, false},
		{`{"model":"m","tools":{},"messages":[]}`, false},
		{`{"model":"m","tools":[{"type":"function"}],"messages":[]}`, true},
		{`{"model":"m","functions":[{"name":"f"}],"messages":[]}`, true},
	}
	for _, tc := range cases {
		got, err := parseChatRequest([]byte(tc.body))
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", tc.body, err)
		}
		if got.HasTools != tc.want {
			t.Fatalf("%s: HasTools = %v，期望 %v", tc.body, got.HasTools, tc.want)
		}
	}
}

// TestChatEchoesAliasNotUpstreamID 守卫「出站模型名用客户端写的名字」。
//
// 上游帧里的 model 永远是内部 id（raccoon-chat-ml-5-5），客户端写的是 gpt-4o，
// 就该看到 gpt-4o。上面两个用例直接拿 raccoon-8c4485 当请求名，两个名字恰好相同，
// 所以这个差异一直没被抓到（实测 2026-10-26：非流式和流式都吐上游 id）。
func TestChatEchoesAliasNotUpstreamID(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-chat-ml-5-5", "ok"))

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "gpt-4o", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("非流式 HTTP %d", resp.StatusCode)
	}
	if obj := readJSON(t, resp); obj["model"] != "gpt-4o" {
		t.Fatalf("非流式 model = %v，应为客户端请求的 gpt-4o", obj["model"])
	}

	resp2 := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "gpt-4o", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("流式 HTTP %d", resp2.StatusCode)
	}
	sawFrame := false
	for _, f := range readSSE(t, resp2) {
		if f[1] == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("帧不是 JSON: %v", err)
		}
		if m, ok := chunk["model"].(string); ok {
			sawFrame = true
			if m != "gpt-4o" {
				t.Fatalf("流式帧 model = %q，应为 gpt-4o", m)
			}
		}
	}
	if !sawFrame {
		t.Fatal("流式没有任何带 model 的帧，断言没生效")
	}
}

func TestChatStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "第一段", "第二段"))
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	frames := readSSE(t, resp)
	var text strings.Builder
	sawDone := false
	for _, f := range frames {
		if f[1] == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("坏帧: %s", f[1])
		}
		choices := chunk["choices"].([]any)
		delta := choices[0].(map[string]any)["delta"].(map[string]any)
		if s, ok := delta["content"].(string); ok {
			text.WriteString(s)
		}
	}
	if text.String() != "第一段第二段" {
		t.Fatalf("拼出的内容 = %q", text.String())
	}
	if !sawDone {
		t.Fatal("缺少 [DONE]")
	}
}

func TestChatNonStreamUpstreamJSON(t *testing.T) {
	// 上游对 stream:false 回普通 JSON：网关要能包成 SSE 再聚合回来。
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"id": "chatcmpl-json", "object": "chat.completion", "created": 1, "model": "raccoon-8c4485",
			"choices": []any{map[string]any{"index": 0,
				"message":       map[string]any{"role": "assistant", "content": "直接 JSON"},
				"finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7},
		})
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	obj := readJSON(t, resp)
	msg := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "直接 JSON" {
		t.Fatalf("content = %q", msg["content"])
	}
}

func TestModelAlias(t *testing.T) {
	var gotModel atomic.Value
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel.Store(body["model"])
		sseChat("raccoon-chat-ml-5-5", "ok")(w, r)
	})
	// 先刷一次目录，让目录里有 raccoon-chat-ml-5-5。
	a := env.pool.FirstAvailable()
	if _, err := env.upstream.RefreshModels(context.Background(), a, true); err != nil {
		t.Fatal(err)
	}
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "gpt-4o", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	if got := gotModel.Load(); got != "raccoon-chat-ml-5-5" {
		t.Fatalf("上游收到的 model = %v（别名没生效）", got)
	}
}

// TestAliasHotReloadTakesEffect 守卫「面板保存别名后不用重启」。
//
// 面板有别名编辑框，保存回报 restart_required 为空；但别名原先只在启动时注入，
// 运行期读不到新表，用户加完别名仍然 400、以为没保存成功（2026-10-26 实测）。
func TestAliasHotReloadTakesEffect(t *testing.T) {
	const short = "deepseek-v4-1-flash-1017"
	env := setupEnv(t, sseChat("sn-deepseek-v4-1-flash-1017", "收到"))

	// 目录必须是「真目录」，否则 resolveModel 会走「目录不可用就透传」的兜底分支，
	// 短名直接被放行，测不出别名是否生效。
	a := env.pool.FirstAvailable()
	if _, err := env.upstream.RefreshModels(context.Background(), a, true); err != nil {
		t.Fatal(err)
	}

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": short, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("未加别名时应当 400（既不在别名表也不在目录），实际 %d", resp.StatusCode)
	}

	// 模拟面板保存：只换快照，不重建 handler、不重启进程。
	snap := env.handler.cfg.Live.Load()
	snap.Aliases = map[string]string{short: "sn-deepseek-v4-1-flash-1017"}
	env.handler.cfg.Live.Store(snap)

	resp2 := env.post(t, "/v1/chat/completions", map[string]any{
		"model": short, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("热更新别名后应当 200，实际 %d", resp2.StatusCode)
	}
	if obj := readJSON(t, resp2); obj["model"] != short {
		t.Fatalf("回显 model = %v，应为客户端请求的 %s", obj["model"], short)
	}
}

// TestModelsListsModelRedirects 守卫模型重定向 / 别名在 /v1/models 可见。
//
// 上游 id 常带 sn- 这类非标准前缀，客户端靠 /v1/models 发现模型；别名要列出
// 并带 alias_of 指回上游 id，能力/上下文从目标目录项继承；与目录同名的别名
// 不重复列，隐藏项不列。目标不在上游目录里的别名（上游已下线/改名的死链，
// 如 sn-kimi-k3 下线后仍指向它的 kimi-k3）不再列出，避免客户端选中必失败项。
func TestModelsListsModelRedirects(t *testing.T) {
	env := setupEnv(t, sseChat("sn-deepseek-v4-1-flash-1017", "ok"), "1001")
	if _, err := env.upstream.RefreshModels(context.Background(), env.pool.FirstAvailable(), true); err != nil {
		t.Fatal(err)
	}
	snap := env.handler.cfg.Live.Load()
	snap.Aliases = map[string]string{
		"deepseek-v4-1-flash-1017": "raccoon-chat-ml-5-5",
		"deepseek-flash":           "raccoon-chat-ml-5-5",
		"vision-alias":             "raccoon-chat-ml-5-5",
		"raccoon-8c4485":           "raccoon-chat-ml-5-5", // 与目录同名：不重复列
		"hidden-alias":             "raccoon-8c4485",
		"secret-alias":             "raccoon-hidden", // 目标在隐藏名单里
		"gone-alias":               "sn-kimi-k3",     // 目标已不在目录：死链不列
	}
	snap.HiddenModels = []string{"hidden-alias", "raccoon-hidden"}
	env.handler.cfg.Live.Store(snap)

	resp, err := http.Get(env.gateway.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	counts := map[string]int{}
	for _, m := range payload.Data {
		id, _ := m["id"].(string)
		if !strings.HasPrefix(id, "gpt-image") && !strings.HasPrefix(id, "dall-e") {
			counts[id]++
		}
		byID[id] = m
	}

	for _, want := range []string{"deepseek-v4-1-flash-1017", "deepseek-flash"} {
		m := byID[want]
		if m == nil {
			t.Fatalf("/v1/models 缺少重定向名 %s: %v", want, keysOf(byID))
		}
		if m["alias_of"] != "raccoon-chat-ml-5-5" {
			t.Fatalf("%s 的 alias_of = %v", want, m["alias_of"])
		}
		if m["name"] != "Raccoon ML" {
			t.Fatalf("目标在目录时 name 应继承目录名: %v", m["name"])
		}
	}
	vis := byID["vision-alias"]
	if vis == nil || vis["alias_of"] != "raccoon-chat-ml-5-5" {
		t.Fatalf("vision-alias 缺失或 alias_of 不对: %+v", vis)
	}
	if cl, _ := vis["context_length"].(float64); cl != 128000 {
		t.Fatalf("应继承目标的上下文长度 128000，实得 %v", vis["context_length"])
	}
	if caps, _ := vis["capabilities"].(map[string]any); caps["vision"] != true {
		t.Fatalf("应继承目标的 vision 能力: %+v", vis["capabilities"])
	}
	if counts["raccoon-8c4485"] != 1 {
		t.Fatalf("与目录同名的别名不该重复列（count=%d）", counts["raccoon-8c4485"])
	}
	if byID["hidden-alias"] != nil {
		t.Fatal("被隐藏的别名不该列出")
	}
	if byID["secret-alias"] != nil {
		t.Fatal("目标在隐藏名单里的别名不该列出")
	}
	if byID["gone-alias"] != nil {
		t.Fatal("目标不在上游目录的别名不该列出（上游下线模型后不能继续广告死重定向）")
	}
}

// TestModelRedirectToHiddenTargetRejected：给隐藏模型配别名不能绕过黑名单。
func TestModelRedirectToHiddenTargetRejected(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	if _, err := env.upstream.RefreshModels(context.Background(), env.pool.FirstAvailable(), true); err != nil {
		t.Fatal(err)
	}
	env.handler.cfg.Live.Store(livecfg.Snapshot{
		HiddenModels: []string{"raccoon-8c4485"},
		Aliases:      map[string]string{"my-alias": "raccoon-8c4485"},
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "my-alias", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 403 {
		t.Fatalf("重定向到隐藏模型应当 403, got %d", resp.StatusCode)
	}
	if env.chatHits.Load() != 0 {
		t.Fatal("隐藏目标不该打到上游")
	}
}

// TestModelRedirectRoutesToUpstream：重定向名要真正改写成上游 id 发出去，回显保留请求名。
func TestModelRedirectRoutesToUpstream(t *testing.T) {
	var gotModel atomic.Value
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		gotModel.Store(body.Model)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		sseChat("sn-deepseek-v4-1-flash-1017", "收到")(w, r)
	})
	if _, err := env.upstream.RefreshModels(context.Background(), env.pool.FirstAvailable(), true); err != nil {
		t.Fatal(err)
	}
	snap := env.handler.cfg.Live.Load()
	snap.Aliases = map[string]string{"deepseek-flash": "sn-deepseek-v4-1-flash-1017"}
	env.handler.cfg.Live.Store(snap)
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "deepseek-flash", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	if got := gotModel.Load(); got != "sn-deepseek-v4-1-flash-1017" {
		t.Fatalf("上游收到的 model = %v（重定向没生效）", got)
	}
	if obj := readJSON(t, resp); obj["model"] != "deepseek-flash" {
		t.Fatalf("响应回显 model = %v，应为请求名 deepseek-flash", obj["model"])
	}
}

func TestUnknownModelRejected(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "x"))
	a := env.pool.FirstAvailable()
	if _, err := env.upstream.RefreshModels(context.Background(), a, true); err != nil {
		t.Fatal(err)
	}
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "gpt-9-turbo", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("未知模型应当 400, got %d", resp.StatusCode)
	}
	if env.chatHits.Load() != 0 {
		t.Fatal("未知模型不该打到上游")
	}
}

// TestUnknownUpstreamModelTriggersOnlineRefresh：目录过期（这里是进程从磁盘恢复
// 旧目录的场景）时点名一个目录里没有的 sn-* 模型，先触发一次限流在线刷新；
// 上游刚新增的模型刷新后就能直接调用，不用重启网关。
func TestUnknownUpstreamModelTriggersOnlineRefresh(t *testing.T) {
	var catalogCalls atomic.Int64
	var gotModel atomic.Value
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		gotModel.Store(body.Model)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		sseChat(body.Model, "ok")(w, r)
	}, "1001")
	env.catalogOverride = func(w http.ResponseWriter, r *http.Request) bool {
		catalogCalls.Add(1)
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"categories": []any{
			map[string]any{"type": "对话", "models": []any{
				map[string]any{"name": "raccoon-8c4485", "visible": true, "context_window": 1000, "max_tokens": 100},
				map[string]any{"name": "sn-brand-new", "visible": true, "context_window": 1000, "max_tokens": 100},
			}},
		}}})
		return true
	}
	// SetCatalog 模拟「从磁盘恢复了旧目录」：catAt 被设为 11 分钟前 → 过期。
	env.upstream.SetCatalog([]upstream.ModelInfo{
		{ID: "raccoon-8c4485", Visible: true},
		{ID: "sn-old", Visible: true},
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "sn-brand-new", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	if got := gotModel.Load(); got != "sn-brand-new" {
		t.Fatalf("上游收到 model = %v", got)
	}
	if catalogCalls.Load() != 1 {
		t.Fatalf("应触发 1 次在线刷新，实际 %d", catalogCalls.Load())
	}
}

// TestRemovedModelRejectedWithoutTouchingUpstream：上游已下线的模型名不能放进
// 请求链路（以前 sn- 前缀放行 → 上游 404 → not_found 罚号换号 → 502）。
func TestRemovedModelRejectedWithoutTouchingUpstream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "x"), "1001")
	if _, err := env.upstream.RefreshModels(context.Background(), env.pool.FirstAvailable(), true); err != nil {
		t.Fatal(err)
	}
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "sn-kimi-k3", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 400 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("已下线模型应 400，得到 %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if errObj, _ := obj["error"].(map[string]any); errObj["code"] != "model_not_found" {
		t.Fatalf("error.code 应为 model_not_found: %v", obj)
	}
	if env.chatHits.Load() != 0 {
		t.Fatalf("已下线模型不该打到上游（chatHits=%d）", env.chatHits.Load())
	}
	if c := env.pool.Counts(); c.Cooling != 0 {
		t.Fatalf("不该冷却账号: %+v", c)
	}
}

// TestUpstreamModelMissingIsNotAnAccountFault：即使绕过目录预检打到上游
// 404 model not found，也按 model_missing 处理：不换号、不冷却、不回 502。
func TestUpstreamModelMissingIsNotAnAccountFault(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "model not found"}})
	}, "1001", "1002", "1003")
	// 不加载目录（兜底单条）：resolveModel 放行 sn-old，确保请求真的走到上游。
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "sn-old", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("上游 model not found 应回 400，得到 %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if errObj, _ := obj["error"].(map[string]any); errObj["code"] != "model_not_found" {
		t.Fatalf("error.code 应为 model_not_found: %v", obj)
	}
	if env.chatHits.Load() != 1 {
		t.Fatalf("model_missing 不该换号重试（chatHits=%d）", env.chatHits.Load())
	}
	if c := env.pool.Counts(); c.Cooling != 0 {
		t.Fatalf("不该冷却账号: %+v", c)
	}
}

// TestDanglingAliasUpstream404ReturnsModelNotFound：重定向目标已被上游下线时，
// 上游 404 model not found 走 model_missing（400 + model_not_found），不再 502。
func TestDanglingAliasUpstream404ReturnsModelNotFound(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "model not found"})
	}, "1001", "1002")
	snap := env.handler.cfg.Live.Load()
	snap.Aliases = map[string]string{"kimi-k3": "sn-kimi-k3"}
	env.handler.cfg.Live.Store(snap)
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "kimi-k3", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("死别名目标应回 400，得到 %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if errObj, _ := obj["error"].(map[string]any); errObj["code"] != "model_not_found" {
		t.Fatalf("error.code 应为 model_not_found: %v", obj)
	}
	if env.chatHits.Load() != 1 {
		t.Fatalf("不该换号重试（chatHits=%d）", env.chatHits.Load())
	}
	if c := env.pool.Counts(); c.Cooling != 0 {
		t.Fatalf("不该冷却账号: %+v", c)
	}
}

func TestHiddenModelRejected(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "x"))
	env.handler.cfg.Live.Store(livecfg.Snapshot{HiddenModels: []string{"raccoon-8c4485"}})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 403 {
		t.Fatalf("黑名单模型应当 403, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// 换号与冷却

func TestRotateOn429(t *testing.T) {
	var calls atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":429}}`))
			return
		}
		sseChat("raccoon-8c4485", "换号成功")(w, r)
	}, "1001", "1002")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("应当换号成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	msg := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "换号成功" {
		t.Fatalf("content = %v", msg["content"])
	}
	// 首次 429 不罚号：同一个号原地等 2s 重试就能成功。罚号会把一次瞬时
	// 过载放大成整池长时间冷却——2026-10-30 线上 8% 的 429 正是这样演变成
	// 75% 的 503（全池被锁 32 分钟到 1.1 小时）。所以这里应当零冷却。
	var cooling int
	for _, e := range env.pool.List() {
		if e.CooldownKind == "soft_rate" {
			cooling++
		}
	}
	if cooling != 0 {
		t.Fatalf("首次 429 不该罚号，got %d 个冷却 (%+v)", cooling, env.pool.List())
	}
}

// TestRepeated429CoolsDown 守「连续 429 才罚号」的另一半。
//
// 首次 429 是瞬时速率闸，原地重试即可；连着两次都 429 说明这个号确实被限，
// 得短冷却回避，否则每次请求都白撞它。封顶必须是分钟级：实测被判
// 「第 7 级退避、冷却 1.1h」的号直接打上游仍然 200，锁太久等于自己废号。
func TestRepeated429CoolsDown(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":429}}`))
	}, "1001", "1002")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 429 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("持续 429 应当把 429 透给客户端，HTTP %d: %s", resp.StatusCode, raw)
	}
	var cooling int
	for _, e := range env.pool.List() {
		if e.CooldownKind == "soft_rate" {
			cooling++
			if left := time.Until(time.Unix(e.CooldownUntil, 0)); left > 6*time.Minute {
				t.Fatalf("429 冷却封顶 5 分钟，got %s", left)
			}
		}
	}
	if cooling == 0 {
		t.Fatalf("连续 429 应当罚号，got 0 (%+v)", env.pool.List())
	}
}

func TestNoRotateOnClientError(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"context length exceeded"}}`))
	}, "1001", "1002")
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	if env.chatHits.Load() != 1 {
		t.Fatalf("参数错误不该换号重试（实际请求上游 %d 次）", env.chatHits.Load())
	}
	// 也不该罚号。
	for _, e := range env.pool.List() {
		if e.CooldownUntil != 0 {
			t.Fatalf("参数错误不该冷却账号: %+v", e)
		}
	}
}

func TestStreamErrorRotates(t *testing.T) {
	// HTTP 200 但首帧是 error：必须在写任何字节前识别出来并换号。
	var calls atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, `data: {"error":{"message":"额度不足，积分耗尽","status":429}}`+"\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			return
		}
		sseChat("raccoon-8c4485", "恢复")(w, r)
	}, "1001", "1002")
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	frames := readSSE(t, resp)
	var text strings.Builder
	for _, f := range frames {
		if f[1] == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(f[1]), &chunk) != nil {
			continue
		}
		if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
			delta := choices[0].(map[string]any)["delta"].(map[string]any)
			if s, ok := delta["content"].(string); ok {
				text.WriteString(s)
			}
		}
	}
	if text.String() != "恢复" {
		t.Fatalf("流内错误后换号，内容应为「恢复」，got %q", text.String())
	}
}

func TestEmptyStreamRotates(t *testing.T) {
	var calls atomic.Int64
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		sseChat("raccoon-8c4485", "第二次成功")(w, r)
	}, "1001", "1002")
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	obj := readJSON(t, resp)
	msg := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "第二次成功" {
		t.Fatalf("空流应当换号，content = %v", msg["content"])
	}
}

func TestRefreshOn401(t *testing.T) {
	var calls atomic.Int64
	var refreshed atomic.Bool
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		authz := r.Header.Get("Authorization")
		if authz == "Bearer tok-1001" && calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
			return
		}
		if authz == "Bearer new-access" {
			refreshed.Store(true)
		}
		sseChat("raccoon-8c4485", "续期后成功")(w, r)
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	if !refreshed.Load() {
		t.Fatal("401 后应当强制续期并用新 token 重试")
	}
}

// ---------------------------------------------------------------------------
// Anthropic Messages

func TestMessagesNonStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "Anthropic 回复"))
	resp := env.post(t, "/v1/messages", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 1024, "system": "你是助手",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if obj["type"] != "message" || obj["role"] != "assistant" {
		t.Fatalf("响应形状不对: %v", obj)
	}
	content := obj["content"].([]any)
	if len(content) == 0 {
		t.Fatal("content 为空")
	}
	first := content[0].(map[string]any)
	if first["type"] != "text" || first["text"] != "Anthropic 回复" {
		t.Fatalf("content[0] = %v", first)
	}
	if obj["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v", obj["stop_reason"])
	}
	usage := obj["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 12 || usage["output_tokens"].(float64) != 7 {
		t.Fatalf("usage = %v", usage)
	}
	if !strings.HasPrefix(obj["id"].(string), "msg_") {
		t.Fatalf("id = %v", obj["id"])
	}
}

func TestMessagesStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "流式", "回复"))
	resp := env.post(t, "/v1/messages", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 1024, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	frames := readSSE(t, resp)
	var events []string
	var text strings.Builder
	for _, f := range frames {
		events = append(events, f[0])
		if f[0] == "content_block_delta" {
			var payload map[string]any
			if json.Unmarshal([]byte(f[1]), &payload) != nil {
				continue
			}
			delta, _ := payload["delta"].(map[string]any)
			if t, _ := delta["text"].(string); t != "" {
				text.WriteString(t)
			}
		}
	}
	joined := strings.Join(events, ",")
	for _, required := range []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("缺少事件 %s（实际: %s）", required, joined)
		}
	}
	if text.String() != "流式回复" {
		t.Fatalf("拼出的文本 = %q", text.String())
	}
}

func TestMessagesToolCall(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":9,"total_tokens":14}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	// 客户端声明工具，验证入站转换（tools → chat functions）。
	resp := env.post(t, "/v1/messages", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 1024,
		"tools": []any{map[string]any{
			"name": "get_weather", "description": "查天气",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{
				"city": map[string]any{"type": "string"},
			}},
		}},
		"messages": []any{map[string]any{"role": "user", "content": "北京天气"}},
	})
	obj := readJSON(t, resp)
	content := obj["content"].([]any)
	var toolUse map[string]any
	for _, raw := range content {
		if block, ok := raw.(map[string]any); ok && block["type"] == "tool_use" {
			toolUse = block
		}
	}
	if toolUse == nil {
		t.Fatalf("没有 tool_use 块: %v", content)
	}
	if toolUse["name"] != "get_weather" {
		t.Fatalf("name = %v", toolUse["name"])
	}
	input := toolUse["input"].(map[string]any)
	if input["city"] != "北京" {
		t.Fatalf("input = %v", input)
	}
	if !strings.HasPrefix(toolUse["id"].(string), "toolu_") {
		t.Fatalf("tool id 应为 toolu_ 前缀: %v", toolUse["id"])
	}
	if obj["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v", obj["stop_reason"])
	}
}

// ---------------------------------------------------------------------------
// Responses

func TestResponsesNonStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "Responses 回复"))
	resp := env.post(t, "/v1/responses", map[string]any{
		"model": "raccoon-8c4485", "input": "hi", "instructions": "你是助手",
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if obj["object"] != "response" || obj["status"] != "completed" {
		t.Fatalf("响应形状不对: %v", obj)
	}
	output := obj["output"].([]any)
	if len(output) == 0 {
		t.Fatal("output 为空")
	}
	item := output[0].(map[string]any)
	if item["type"] != "message" {
		t.Fatalf("output[0].type = %v", item["type"])
	}
	parts := item["content"].([]any)
	if parts[0].(map[string]any)["text"] != "Responses 回复" {
		t.Fatalf("text = %v", parts[0])
	}
	usage := obj["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 12 {
		t.Fatalf("usage = %v", usage)
	}
	if !strings.HasPrefix(obj["id"].(string), "resp_") {
		t.Fatalf("id = %v", obj["id"])
	}
}

func TestResponsesStream(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "第一", "第二"))
	resp := env.post(t, "/v1/responses", map[string]any{
		"model": "raccoon-8c4485", "input": "hi", "stream": true,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	frames := readSSE(t, resp)
	var events []string
	var text strings.Builder
	for _, f := range frames {
		events = append(events, f[0])
		if f[0] == "response.output_text.delta" {
			var payload map[string]any
			if json.Unmarshal([]byte(f[1]), &payload) == nil {
				if d, ok := payload["delta"].(string); ok {
					text.WriteString(d)
				}
			}
		}
	}
	joined := strings.Join(events, ",")
	for _, required := range []string{"response.created", "response.output_item.added", "response.output_text.delta", "response.completed"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("缺少事件 %s（实际: %s）", required, joined)
		}
	}
	if text.String() != "第一第二" {
		t.Fatalf("拼出的文本 = %q", text.String())
	}
}

func TestResponsesFunctionCall(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"run","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	resp := env.post(t, "/v1/responses", map[string]any{
		"model": "raccoon-8c4485", "input": "hi",
		"tools": []any{map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}}},
	})
	obj := readJSON(t, resp)
	output := obj["output"].([]any)
	found := false
	for _, raw := range output {
		item, _ := raw.(map[string]any)
		if item["type"] == "function_call" {
			found = true
			if item["name"] != "run" {
				t.Fatalf("name = %v", item["name"])
			}
			if !strings.Contains(item["call_id"].(string), "call_1") {
				t.Fatalf("call_id = %v", item["call_id"])
			}
		}
	}
	if !found {
		t.Fatalf("没有 function_call 项: %v", output)
	}
}

// ---------------------------------------------------------------------------
// 鉴权

func TestAuthRequired(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "x"))
	env.handler.cfg.APIKey = "sk-secret"
	env.handler.cfg.Live.Store(livecfg.Snapshot{APIKey: "sk-secret"})

	// 无密钥
	resp := env.post(t, "/v1/chat/completions", map[string]any{"model": "raccoon-8c4485"})
	if resp.StatusCode != 401 {
		t.Fatalf("无密钥应当 401, got %d", resp.StatusCode)
	}
	// Anthropic 入口用 x-api-key
	req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/messages",
		strings.NewReader(`{"model":"raccoon-8c4485","max_tokens":10,"messages":[]}`))
	req.Header.Set("x-api-key", "sk-secret")
	req.Header.Set("Content-Type", "application/json")
	okResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer okResp.Body.Close()
	if okResp.StatusCode != 200 {
		raw, _ := io.ReadAll(okResp.Body)
		t.Fatalf("x-api-key 应当通过, HTTP %d: %s", okResp.StatusCode, raw)
	}
}

func TestHealthz(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "x"))
	resp, err := http.Get(env.gateway.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// 并发与粘性

func TestConcurrentRequestsNoLeak(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "并发"), "1001", "1002")
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{
				"model":    "raccoon-8c4485",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			resp, err := http.Post(env.gateway.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				errs <- fmt.Errorf("HTTP %d: %s", resp.StatusCode, raw)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发请求失败: %v", err)
	}
	// 在途计数必须归零，否则账号会在 max_in_flight 次之后永久不可用。
	for _, e := range env.pool.List() {
		if e.InFlight != 0 {
			t.Fatalf("账号 %s 在途泄漏: %d", e.UID, e.InFlight)
		}
		if e.Total == 0 {
			t.Fatalf("账号 %s 一次都没被用到（轮转失效）", e.UID)
		}
	}
}

func TestSessionSticky(t *testing.T) {
	// 网关不会把 X-Session-Id 透传给上游（它只是路由键），所以用
	// Authorization 序列判断「同一会话是否落在同一个号上」。
	var mu sync.Mutex
	var seq []string
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seq = append(seq, r.Header.Get("Authorization"))
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")

	send := func(sid string) {
		body, _ := json.Marshal(map[string]any{
			"model":    "raccoon-8c4485",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Id", sid)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	// 交替发：A、B、A、B，粘性生效时 A 的两次相同、B 的两次相同。
	send("sess-a")
	send("sess-b")
	send("sess-a")
	send("sess-b")

	mu.Lock()
	defer mu.Unlock()
	if len(seq) != 4 {
		t.Fatalf("上游收到 %d 次请求，期望 4: %v", len(seq), seq)
	}
	if seq[0] != seq[2] {
		t.Fatalf("会话 A 两次落在不同账号: %v", seq)
	}
	if seq[1] != seq[3] {
		t.Fatalf("会话 B 两次落在不同账号: %v", seq)
	}
	if seq[0] == seq[1] {
		t.Fatalf("两个不同会话落在同一账号，粘性没有分流作用: %v", seq)
	}
}

// ---------------------------------------------------------------------------
// 鉴权

// TestModelsListsUnlistedModels 守卫「/v1/models 不漏掉可调用的模型」。
//
// 上游的 visible=false 只表示「不在它官网的模型选择器里」。实测三个 raccoon-* 全被
// 标成 false，而默认模型就是其中之一——按 visible 过滤会让客户端（靠 /v1/models
// 发现模型）永远看不到默认模型，表现就是「网关说默认是 X，列表里却没有 X」。
func TestModelsListsUnlistedModels(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")

	fetch := func() map[string]map[string]any {
		resp, err := http.Get(env.gateway.URL + "/v1/models?refresh=1")
		if err != nil {
			t.Fatalf("GET /v1/models: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
		}
		var payload struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, m := range payload.Data {
			out[m["id"].(string)] = m
		}
		// 生图模型是网关合成的（不在上游目录里），这里只断言目录口径。
		// 别名（gpt-image-* / dall-e-*）与模型重定向条目同样不是目录项，一并摘掉。
		for id, m := range out {
			if upstream.IsImageModel(id, nil) || m["alias_of"] != nil {
				delete(out, id)
			}
		}
		return out
	}

	// 默认行为：上游未列出的模型也要列出，并标注 unlisted。
	got := fetch()
	if _, ok := got["raccoon-hidden"]; !ok {
		t.Fatalf("visible=false 的模型应当仍被列出（默认模型就在这类里）: %v", keysOf(got))
	}
	if got["raccoon-hidden"]["unlisted"] != true {
		t.Fatalf("应当标注 unlisted: %+v", got["raccoon-hidden"])
	}
	if got["raccoon-8c4485"]["unlisted"] != nil && got["raccoon-8c4485"]["unlisted"] != false {
		t.Fatalf("正常模型不该有 unlisted 标记: %+v", got["raccoon-8c4485"])
	}

	// 关掉开关：回到「只列上游展示的」。
	env.handler.cfg.ExcludeUpstreamHidden = true
	got = fetch()
	if _, ok := got["raccoon-hidden"]; ok {
		t.Fatalf("关掉 include_upstream_hidden 后不该再列出: %v", keysOf(got))
	}
	if len(got) != 2 {
		t.Fatalf("关掉后应当只剩 2 个，得到 %d: %v", len(got), keysOf(got))
	}
}

func keysOf(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---------------------------------------------------------------------------
// 生图（/v1/images/generations）

func postImage(t *testing.T, base string, body any) (*http.Response, []byte) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/images/generations", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/images/generations: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// TestImageGenerationsPassThrough 守卫生图主链路：图要原样回给客户端、
// usage 要记进账，并且**不能把客户端的 model 转发给上游**——
// 上游模型组固定是 raccoon-image-gen，传 dall-e-3 会让 LiteLLM 找不到组。
func TestImageGenerationsPassThrough(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")

	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"model": "dall-e-3", "prompt": "一只戴帽子的橘猫", "size": "1024x1024",
		"title": "生图联调",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
		Size  string         `json:"size"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, body)
	}
	if len(payload.Data) != 1 || payload.Data[0].B64 == "" {
		t.Fatalf("应当原样回图: %+v", payload)
	}
	if payload.Size != "1024x1024" {
		t.Fatalf("size 丢了: %q", payload.Size)
	}
	if got := env.imageHits.Load(); got != 1 {
		t.Fatalf("上游应当被调用 1 次，实际 %d", got)
	}

	// 上游收到的 body：有 prompt/size，**没有** model 与 title。
	var sent map[string]any
	env.imageMu.Lock()
	raw := append([]byte(nil), env.imageBody...)
	env.imageMu.Unlock()
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("上游收到的不是 JSON: %v", err)
	}
	if _, ok := sent["model"]; ok {
		t.Fatalf("不能把客户端的 model 转发给上游: %s", raw)
	}
	if _, ok := sent["title"]; ok {
		t.Fatalf("title 只走 Header，不该留在 body: %s", raw)
	}
	if sent["prompt"] != "一只戴帽子的橘猫" {
		t.Fatalf("prompt 被改坏了: %v", sent["prompt"])
	}
	if sent["size"] != "1024x1024" {
		t.Fatalf("size 应当透传: %v", sent["size"])
	}
}

// TestImageSizeClampedToMaxEdge 守「超上限尺寸在网关侧压到 3840」。
//
// 实测上游 4096x4096 不是立刻拒绝：先跑 106 秒再回 400
// "The longest edge must be less than or equal to 3840"。让用户白等两分钟
// 才拿到尺寸错误是不可接受的，所以网关提前等比压缩。
func TestImageSizeClampedToMaxEdge(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "size": "4096x4096",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	// 4096x4096 边长和像素都超：上游会静默给 2880x2880（= 3840x2160 的像素数），
	// 网关自己先算出来，避免客户端以为拿到了 4K。
	if got := resp.Header.Get("X-XHX-Image-Size"); got != "2880x2880" {
		t.Fatalf("响应头应当标注压后的尺寸，得到 %q", got)
	}
	var sent map[string]any
	env.imageMu.Lock()
	raw := append([]byte(nil), env.imageBody...)
	env.imageMu.Unlock()
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("上游收到的不是 JSON: %v", err)
	}
	if sent["size"] != "2880x2880" {
		t.Fatalf("上游应当收到压后的尺寸，得到 %v", sent["size"])
	}
}

// TestImageSizeWithinLimitUntouched 上限内的尺寸一个字都不该改。
func TestImageSizeWithinLimitUntouched(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "size": "3840x2160",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-XHX-Image-Size"); got != "" {
		t.Fatalf("没压就不该带响应头，得到 %q", got)
	}
	var sent map[string]any
	env.imageMu.Lock()
	raw := append([]byte(nil), env.imageBody...)
	env.imageMu.Unlock()
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("上游收到的不是 JSON: %v", err)
	}
	if sent["size"] != "3840x2160" {
		t.Fatalf("size 被改了: %v", sent["size"])
	}
}

// TestImageRetriesOnRateLimit 守「429 原地重试」。
//
// 实测上游 429 的正文是 code 200103 / limiter_request_error，`retry after: 0s`：
// 12 并发生图首发 10 成功 + 2 个 429，等 1 秒重试全部成功。所以这不该判成
// 账号故障（换号没用、罚号更没道理），而是等一小会原地重来。
func TestImageRetriesOnRateLimit(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.imageMu.Lock()
	env.imageRateLimit = 1
	env.imageMu.Unlock()

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("429 后应当原地重试成功，得到 %d: %s", resp.StatusCode, body)
	}
	if got := env.imageHits.Load(); got != 2 {
		t.Fatalf("应当打两次上游（429 → 重试），实际 %d", got)
	}
	// 用同一个账号重试：429 不是账号故障，换号会让「偶发过载」变成「全池被罚」。
	env.imageMu.Lock()
	tokens := append([]string(nil), env.imageHitsByModel...)
	env.imageMu.Unlock()
	if len(tokens) != 2 || tokens[0] != tokens[1] {
		t.Fatalf("应当用同一账号原地重试，实际 %v", tokens)
	}
}

// TestImageRateLimitGivesUpAfterAttempts 429 连着来时要放弃，不能无限重试。
func TestImageRateLimitGivesUpAfterAttempts(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.imageMu.Lock()
	env.imageRateLimit = 10 // 远多于 MaxRotate
	env.imageMu.Unlock()

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("持续 429 应当把 429 透给客户端，得到 %d: %s", resp.StatusCode, body)
	}
	if got := env.imageHits.Load(); got != 3 {
		t.Fatalf("MaxRotate=3 应当最多打 3 次，实际 %d", got)
	}
}

func TestImageGenerationsRequiresPrompt(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "   "})
	if resp.StatusCode != 400 {
		t.Fatalf("空 prompt 应当 400，得到 %d: %s", resp.StatusCode, body)
	}
	if env.imageHits.Load() != 0 {
		t.Fatal("空 prompt 不该打到上游（上游会回 400/500，白等一轮）")
	}
}

func TestImageGenerationsRejectsURLFormat(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat", "response_format": "url"})
	if resp.StatusCode != 400 {
		t.Fatalf("response_format=url 应当 400（上游没有 URL），得到 %d: %s", resp.StatusCode, body)
	}
	if env.imageHits.Load() != 0 {
		t.Fatal("不该打到上游")
	}
}

// TestImageGenerationsRotatesOnServerError 上游 500 要换号重试（与对话一致）。
func TestImageGenerationsRotatesOnServerError(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001", "1002")
	env.imageMu.Lock()
	env.imageFail = 1
	env.imageMu.Unlock()

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("第一次 500 后应当换号成功，得到 %d: %s", resp.StatusCode, body)
	}
	if got := env.imageHits.Load(); got != 2 {
		t.Fatalf("应当打两次上游（503 → 换号），实际 %d", got)
	}
	env.imageMu.Lock()
	tokens := append([]string(nil), env.imageHitsByModel...)
	env.imageMu.Unlock()
	if len(tokens) != 2 || tokens[0] == tokens[1] {
		t.Fatalf("两次应当用不同账号: %v", tokens)
	}
}

// TestModelsExposeImageModel 生图模型要出现在 /v1/models 里，否则客户端发现不了。
func TestModelsExposeImageModel(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, err := http.Get(env.gateway.URL + "/v1/models?refresh=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var payload struct {
		Data []struct {
			ID   string         `json:"id"`
			Caps map[string]any `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range payload.Data {
		if m.ID != upstream.ImageModelID {
			continue
		}
		found = true
		if m.Caps["image"] != true {
			t.Fatalf("生图模型应当标 image 能力: %+v", m.Caps)
		}
	}
	if !found {
		t.Fatalf("/v1/models 里没有 %s", upstream.ImageModelID)
	}
}

// TestChatRejectsImageModel 用生图模型调对话时要给明确指引，而不是打到上游。
func TestChatRejectsImageModel(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	body, _ := json.Marshal(map[string]any{
		"model":    upstream.ImageModelID,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	resp, err := http.Post(env.gateway.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "/v1/images/generations") {
		t.Fatalf("错误信息里应当指向生图端点: %s", raw)
	}
	if env.chatHits.Load() != 0 {
		t.Fatal("不该打到上游对话接口")
	}
}

// ---------------------------------------------------------------------------
// 生图别名（gpt-image-* / dall-e-*）
//
// 2026-10-26 真号实测：上游 /images/gen **完全忽略 model**——gpt-image-2、
// gpt-image-2.5、甚至捏造的名字都 200，1024x1024 的 image_tokens 都是 196。
// 所以别名不是真路由，只是让硬编码这些名字的客户端能选中并出图。

// TestImageAliasesExposedAndRoutable 守卫三件事：别名出现在 /v1/models、
// 带 alias_of 指回合成 id、用它生图时上游仍然收不到 model（上游不认）。
func TestImageAliasesExposedAndRoutable(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")

	resp, err := http.Get(env.gateway.URL + "/v1/models?refresh=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var listed struct {
		Data []struct {
			ID      string         `json:"id"`
			Caps    map[string]any `json:"capabilities"`
			AliasOf string         `json:"alias_of"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	aliasOf := map[string]string{}
	for _, m := range listed.Data {
		byID[m.ID] = m.Caps
		aliasOf[m.ID] = m.AliasOf
	}
	for _, want := range []string{"gpt-image-1", "gpt-image-2", "gpt-image-2.5", "dall-e-3"} {
		caps, ok := byID[want]
		if !ok {
			t.Fatalf("/v1/models 里应当有别名 %s", want)
		}
		if caps["image"] != true || caps["chat"] != false {
			t.Fatalf("%s 的 capabilities 不对: %+v", want, caps)
		}
		if aliasOf[want] != upstream.ImageModelID {
			t.Fatalf("%s 应当标 alias_of=%s，得到 %q", want, upstream.ImageModelID, aliasOf[want])
		}
	}
	// 合成 id 本身不该被标成别名。
	if v := aliasOf[upstream.ImageModelID]; v != "" {
		t.Fatalf("合成 id 不该有 alias_of，得到 %q", v)
	}

	// 用别名生图：正常出图，且上游 body 里没有 model。
	iresp, ibody := postImage(t, env.gateway.URL, map[string]any{
		"model": "gpt-image-2.5", "prompt": "一只猫", "size": "1536x1024",
	})
	if iresp.StatusCode != 200 {
		t.Fatalf("别名生图应当成功，得到 %d: %s", iresp.StatusCode, ibody)
	}
	env.imageMu.Lock()
	raw := append([]byte(nil), env.imageBody...)
	env.imageMu.Unlock()
	var sent map[string]any
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("上游收到的不是 JSON: %v", err)
	}
	if _, ok := sent["model"]; ok {
		t.Fatalf("别名也不该把 model 转发给上游: %s", raw)
	}
	if sent["size"] != "1536x1024" {
		t.Fatalf("size 应当透传（这是上游唯一真正生效的参数）: %v", sent["size"])
	}
}

// TestImageAliasesDisabled 显式 aliases=[] 时别名要全部消失，且调对话
// 不再被当成生图模型拦截（回落成普通未知模型判定）。
func TestImageAliasesDisabled(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.Live.Store(livecfg.Snapshot{ImageAliases: []string{}})

	resp, err := http.Get(env.gateway.URL + "/v1/models?refresh=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	for _, m := range listed.Data {
		if m.ID == "gpt-image-2" || m.ID == "dall-e-3" {
			t.Fatalf("aliases=[] 后不该再列 %s", m.ID)
		}
	}
	// 合成 id 仍在（它是通道本身，不是别名）。
	found := false
	for _, m := range listed.Data {
		if m.ID == upstream.ImageModelID {
			found = true
		}
	}
	if !found {
		t.Fatalf("aliases=[] 只关别名，不该连 %s 一起关掉", upstream.ImageModelID)
	}
}

// TestChatRejectsImageAlias 别名调对话要给指引，别打到上游白扣额度。
func TestChatRejectsImageAlias(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	for _, name := range []string{"gpt-image-2", "gpt-image-2.5", "dall-e-3"} {
		body, _ := json.Marshal(map[string]any{
			"model":    name,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		resp, err := http.Post(env.gateway.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("%s 调对话应当 400，得到 %d: %s", name, resp.StatusCode, raw)
		}
		if !strings.Contains(string(raw), name) || !strings.Contains(string(raw), "/v1/images/generations") {
			t.Fatalf("错误信息应当带上模型名并指向生图端点: %s", raw)
		}
	}
	if env.chatHits.Load() != 0 {
		t.Fatal("不该打到上游对话接口")
	}
}

// ---------------------------------------------------------------------------
// 思考吃光额度（reasoning_exhausted）

// sseReasoningBudget 模拟「只思考、不产出正文、额度耗尽」的上游流：
// finish_reason=length，usage.completion_tokens 精确等于请求的 max_tokens，
// 对应官网直连在思考吃光额度时的真实形状。
func sseReasoningBudget(model string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(raw, &req)
		mt := req.MaxTokens
		if mt <= 0 {
			mt = 16
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		frames := []map[string]any{
			{"id": "chatcmpl-r", "object": "chat.completion.chunk", "created": 1, "model": model,
				"choices": []any{map[string]any{"index": 0,
					"delta": map[string]any{"reasoning_content": "想了很久很久"}, "finish_reason": nil}}},
			{"id": "chatcmpl-r", "object": "chat.completion.chunk", "created": 1, "model": model,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "length"}}},
			{"id": "chatcmpl-r", "object": "chat.completion.chunk", "created": 1, "model": model,
				"choices": []any{},
				"usage": map[string]any{"total_tokens": mt + 12, "prompt_tokens": 12, "completion_tokens": mt,
					"completion_tokens_details": map[string]any{"reasoning_tokens": mt}}},
		}
		for _, f := range frames {
			raw, _ := json.Marshal(f)
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

// TestReasoningBudgetIsNotInflated 守「不放大、输出输入对上」：
//
// 客户端给 max_tokens=32，上游思考吃光额度回 finish_reason=length、
// completion_tokens=32。网关必须原样返回这个响应：不把 max_tokens 抬到
// 8192 重试、不伪造 reasoning_exhausted 错误，输出 token 与请求额度一致。
func TestReasoningBudgetIsNotInflated(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []float64
			env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var obj map[string]any
				_ = json.Unmarshal(raw, &obj)
				if v, ok := obj["max_tokens"].(float64); ok {
					mu.Lock()
					seen = append(seen, v)
					mu.Unlock()
				}
				sseReasoningBudget("raccoon-8c4485")(w, r)
			}, "1001")

			resp := env.post(t, "/v1/chat/completions", map[string]any{
				"model": "raccoon-8c4485", "max_tokens": 32, "stream": stream,
				"messages": []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
			})
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
			}
			if stream {
				sawFinish := false
				for _, f := range readSSE(t, resp) {
					if f[1] == "[DONE]" {
						continue
					}
					var chunk map[string]any
					if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
						t.Fatalf("坏帧: %s", f[1])
					}
					if _, ok := chunk["error"]; ok {
						t.Fatalf("不该伪造错误帧: %s", f[1])
					}
					choices, _ := chunk["choices"].([]any)
					if len(choices) > 0 {
						if finish, _ := choices[0].(map[string]any)["finish_reason"].(string); finish == "length" {
							sawFinish = true
							usage, _ := chunk["usage"].(map[string]any)
							if usage == nil || usage["completion_tokens"] != float64(32) {
								t.Fatalf("finish 帧 usage 应为 completion_tokens=32，得到 %v", chunk["usage"])
							}
						}
					}
				}
				if !sawFinish {
					t.Fatal("流应以 finish_reason=length 正常收尾")
				}
			} else {
				obj := readJSON(t, resp)
				choices, _ := obj["choices"].([]any)
				if len(choices) == 0 {
					t.Fatalf("choices 为空: %v", obj)
				}
				if finish, _ := choices[0].(map[string]any)["finish_reason"].(string); finish != "length" {
					t.Fatalf("finish_reason = %v, want length", choices[0].(map[string]any)["finish_reason"])
				}
				usage, _ := obj["usage"].(map[string]any)
				if usage == nil || usage["completion_tokens"] != float64(32) {
					t.Fatalf("usage.completion_tokens 应为 32，得到 %v", obj["usage"])
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 1 || seen[0] != 32 {
				t.Fatalf("只该按客户端 max_tokens=32 打一次上游，实际 %v", seen)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 图生图（/v1/images/edits）

// postImageEdit 按 OpenAI 客户端的方式发 multipart。
func postImageEdit(t *testing.T, base, prompt string, withFile bool, extra map[string]string) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if prompt != "" {
		_ = mw.WriteField("prompt", prompt)
	}
	for k, v := range extra {
		_ = mw.WriteField(k, v)
	}
	if withFile {
		fw, err := mw.CreateFormFile("image", "in.png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte("\x89PNG\r\n\x1a\nfake-image-bytes"))
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/images/edits", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/images/edits: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// TestImageEditsForwardsMultipart 守图生图主链路。
//
// 上游 /images/edits 只吃 multipart（实测传 JSON 回 415），所以网关必须把
// image 文件搬过去、并保持 multipart 形状；模型名则不能转发。
func TestImageEditsForwardsMultipart(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEdit(t, env.gateway.URL, "把背景换成海边日落", true,
		map[string]string{"size": "1024x1024", "model": "dall-e-3"})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "b64_json") {
		t.Fatalf("响应里没有图: %s", body)
	}
	if env.editHits.Load() != 1 {
		t.Fatalf("上游 edits 命中 %d 次，期望 1", env.editHits.Load())
	}
	env.imageMu.Lock()
	defer env.imageMu.Unlock()
	if !strings.HasPrefix(env.editCType, "multipart/form-data") {
		t.Fatalf("转发给上游的 Content-Type = %q，必须是 multipart", env.editCType)
	}
	if !env.editHasFile {
		t.Fatal("上游没收到 image 文件字段")
	}
	if env.editPrompt != "把背景换成海边日落" {
		t.Fatalf("prompt 透传错了: %q", env.editPrompt)
	}
}

// TestImageEditsRequiresImageField 缺 image 要 400，并且不该打到上游。
func TestImageEditsRequiresImageField(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEdit(t, env.gateway.URL, "换个背景", false, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("缺 image 应当 400，实际 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 0 {
		t.Fatal("参数不全不该打到上游")
	}
}

// TestImageEditsAcceptsJSONBodyWithBadImage 守错误定位：
// edits 现在收 JSON（语义与 generations 一致），但 image 不是合法 base64 时
// 必须明确说是「image 解码失败」，而不是笼统的「解析失败」。
func TestImageEditsAcceptsJSONBodyWithBadImage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	raw, _ := json.Marshal(map[string]any{"prompt": "换个背景", "image": "base64..."})
	req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/images/edits", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("非法 base64 应当 400，实际 %d: %s", resp.StatusCode, out)
	}
	if !strings.Contains(string(out), "image") {
		t.Fatalf("错误提示应当点名 image: %s", out)
	}
	if env.editHits.Load() != 0 || env.imageHits.Load() != 0 {
		t.Fatal("参数错误不该打到上游")
	}
}

// ---------------------------------------------------------------------------
// 图片 URL（images.return_url）

// TestImageURLRequiresConfig 守「默认关闭时要说人话」。
//
// 上游只回 base64，直接放行 response_format=url 会让客户端拿到 url:null。
// 关着的时候必须 400，并在提示里点名配置项，否则用户不知道该怎么开。
func TestImageURLRequiresConfig(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "response_format": "url",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("未开启 return_url 时应当 400，实际 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "return_url") {
		t.Fatalf("提示里应当点名 return_url: %s", body)
	}
}

// TestImageURLServedWhenEnabled 守开启后的完整链路：落盘 → 响应给 url →
// 显式要 url 时不再回 base64 → 该 url 能真的取到文件。
func TestImageURLServedWhenEnabled(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.ImageReturnURL = true
	env.handler.cfg.ImageDir = t.TempDir()

	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "response_format": "url",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	item := obj["data"].([]any)[0].(map[string]any)
	url, _ := item["url"].(string)
	if url == "" {
		t.Fatalf("没有 url: %s", body)
	}
	if _, has := item["b64_json"]; has {
		t.Fatal("显式要 url 时不该再回 b64_json（省带宽就是开它的目的）")
	}

	got, err := http.Get(url)
	if err != nil {
		t.Fatalf("取图失败: %v", err)
	}
	defer got.Body.Close()
	if got.StatusCode != 200 {
		t.Fatalf("图片地址返回 %d", got.StatusCode)
	}
	if cc := got.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("内容寻址的图应当可永久缓存，实际 Cache-Control=%q", cc)
	}
}

// enableImageURL 打开 url 能力并给一个临时目录（生产装配的等价最小形态）。
func enableImageURL(t *testing.T, env *testEnv) string {
	t.Helper()
	dir := t.TempDir()
	env.handler.cfg.ImageReturnURL = true
	env.handler.cfg.ImageDir = dir
	return dir
}

// imageItem 取响应里的第一张图，并解析成 map。
func imageItem(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("响应不是 JSON: %v (%s)", err, body)
	}
	items, _ := obj["data"].([]any)
	if len(items) == 0 {
		t.Fatalf("没有 data: %s", body)
	}
	item, _ := items[0].(map[string]any)
	if item == nil {
		t.Fatalf("data[0] 不是对象: %s", body)
	}
	return item
}

// TestImageDefaultsToURL 守产品口径：不传 response_format 就回 url。
//
// 默认形态是 url，且**不再附带** b64_json —— 一张 4K 图的 base64 有 8MB+，
// 两边都给等于默认形态白设。
func TestImageDefaultsToURL(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	dir := enableImageURL(t, env)

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	item := imageItem(t, body)
	url, _ := item["url"].(string)
	if url == "" {
		t.Fatalf("默认应当回 url: %s", body)
	}
	if !strings.Contains(url, "/v1/images/") {
		t.Fatalf("url 应当指向网关自己的静态路由，得到 %q", url)
	}
	if _, has := item["b64_json"]; has {
		t.Fatal("默认只回 url，不该再附 b64_json")
	}
	if got := resp.Header.Get("X-XHX-Image-URL"); got != "ok" {
		t.Fatalf("响应头应当标注 url 可用，得到 %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("默认落盘 1 张，实际 %d", len(entries))
	}

	// url 必须真能取到图。
	got, err := http.Get(url)
	if err != nil {
		t.Fatalf("取图失败: %v", err)
	}
	defer got.Body.Close()
	if got.StatusCode != 200 {
		t.Fatalf("图片地址返回 %d", got.StatusCode)
	}
}

// TestImageNullFormatReturnsURL 守「response_format=None 等同不传」。
//
// Python 侧写 response_format=None 会被序列化成 null；有些客户端还会把
// 字面量 "None" 原样发过来。两种都不算「明确要 base64」。
func TestImageNullFormatReturnsURL(t *testing.T) {
	for _, v := range []any{nil, "None", "null", "", "  "} {
		env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
		enableImageURL(t, env)
		resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat", "response_format": v})
		if resp.StatusCode != 200 {
			t.Fatalf("response_format=%v HTTP %d: %s", v, resp.StatusCode, body)
		}
		item := imageItem(t, body)
		if u, _ := item["url"].(string); u == "" {
			t.Fatalf("response_format=%v 应当回 url: %s", v, body)
		}
	}
}

// TestImageB64JSONKeepsBase64 守「客户端明确要 base64 就真的只给 base64」，
// 而且不该为它写盘（白占磁盘）。
func TestImageB64JSONKeepsBase64(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	dir := enableImageURL(t, env)

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat", "response_format": "b64_json"})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	item := imageItem(t, body)
	if b, _ := item["b64_json"].(string); b == "" {
		t.Fatalf("要 b64_json 时必须回 base64: %s", body)
	}
	if u, _ := item["url"].(string); u != "" {
		t.Fatalf("只要 b64_json 时不该附 url，得到 %q", u)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("只要 base64 时不该落盘，实际 %d 个文件", len(entries))
	}
	if got := resp.Header.Get("X-XHX-Image-URL"); got != "" {
		t.Fatalf("没走 url 链路时不该有 X-XHX-Image-URL，得到 %q", got)
	}
}

// TestImageBothFormatFromConfig 守 both：配置层同时给 url 与 base64。
func TestImageBothFormatFromConfig(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	enableImageURL(t, env)
	env.handler.cfg.ImageDefaultFormat = "both"

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	item := imageItem(t, body)
	if u, _ := item["url"].(string); u == "" {
		t.Fatalf("both 应当有 url: %s", body)
	}
	if b, _ := item["b64_json"].(string); b == "" {
		t.Fatalf("both 应当有 b64_json: %s", body)
	}
}

// TestImageURLFallbackWhenStorageMissing 守降级：配了 return_url 但既没有
// 落盘目录也没有对象存储时，默认形态必须回落 base64 而不是回 url:null。
func TestImageURLFallbackWhenStorageMissing(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.ImageReturnURL = true
	env.handler.cfg.ImageDir = "" // 没有落盘目录，也没有 uploader

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	item := imageItem(t, body)
	if b, _ := item["b64_json"].(string); b == "" {
		t.Fatalf("没有存储时应当回落 base64: %s", body)
	}
	if u, _ := item["url"].(string); u != "" {
		t.Fatalf("没有存储时不该编造 url，得到 %q", u)
	}
	if got := resp.Header.Get("X-XHX-Image-URL"); got != "" {
		t.Fatalf("根本没走 url 链路，不该有这个头（得到 %q）", got)
	}
}

// TestImageRejectsUnknownFormat 守「写错形态要报错，不能当没看见」。
func TestImageRejectsUnknownFormat(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	enableImageURL(t, env)

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat", "response_format": "png"})
	if resp.StatusCode != 400 {
		t.Fatalf("非法的 response_format 应当 400，得到 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "response_format") {
		t.Fatalf("提示里应当点名 response_format: %s", body)
	}
	if env.imageHits.Load() != 0 {
		t.Fatal("参数错误不该打到上游")
	}
}

// TestImageWriteFailureFallsBackToBase64 守「落盘失败不能丢图」：
// ImageDir 指向一个不可写的位置时，响应必须仍带 b64_json。
func TestImageWriteFailureFallsBackToBase64(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.ImageReturnURL = true
	// 用一个「文件」当目录：MkdirAll 会失败，整条 url 链路报错。
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.handler.cfg.ImageDir = f

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != 200 {
		t.Fatalf("落盘失败不该影响出图，HTTP %d: %s", resp.StatusCode, body)
	}
	item := imageItem(t, body)
	if b, _ := item["b64_json"].(string); b == "" {
		t.Fatalf("落盘失败时必须保留 base64: %s", body)
	}
	if got := resp.Header.Get("X-XHX-Image-URL"); got != "unavailable" {
		t.Fatalf("应当标注 url 不可用，得到 %q", got)
	}
}

// TestSweepImageDir 守容量闸门：超上限时只删最旧的**图片**文件。
func TestSweepImageDir(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, size int, age time.Duration) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, bytes.Repeat([]byte("a"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(-age)
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	// 三个 1MB 的图（30min / 20min / 1min 前）+ 一个不该被动的文件。
	mk("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png", 1<<20, 30*time.Minute)
	mk("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.png", 1<<20, 20*time.Minute)
	mk("cccccccccccccccccccccccccccccccc.png", 1<<20, time.Minute)
	mk("keep.txt", 1<<20, 60*time.Minute)

	resetImageSweepThrottle()
	files, freed := sweepImageDir(dir, 2)
	if files == 0 || freed == 0 {
		t.Fatalf("超过上限应当回收，实际 files=%d freed=%d", files, freed)
	}
	left, _ := os.ReadDir(dir)
	names := map[string]bool{}
	for _, e := range left {
		names[e.Name()] = true
	}
	if names["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"] {
		t.Fatal("最旧的图应当先被删")
	}
	if !names["keep.txt"] {
		t.Fatal("非图片文件一个都不能动")
	}
	if !names["cccccccccccccccccccccccccccccccc.png"] {
		t.Fatal("最新的图应当保留")
	}

	// 上限内不该删任何东西。
	resetImageSweepThrottle()
	if files, _ := sweepImageDir(dir, 100); files != 0 {
		t.Fatalf("没超上限不该删文件，实际删了 %d 个", files)
	}
	// 0 = 不限制。
	resetImageSweepThrottle()
	if files, _ := sweepImageDir(dir, 0); files != 0 {
		t.Fatalf("0 表示不限制，实际删了 %d 个", files)
	}
}

// ---------------------------------------------------------------------------
// image 字段的三种写法：字符串 / 数组 / 裸 base64

// TestEditsAcceptsBareBase64Array 守「数组 + 裸 base64」：
// 不带 data: 前缀也要认（很多客户端只发 base64 本体）。
func TestEditsAcceptsBareBase64Array(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "合成一张海报",
		"image":  []any{pngB64("a"), pngB64("b")},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatalf("应当打一次上游 edits，实际 %d", env.editHits.Load())
	}
	if env.editFileCount != 2 {
		t.Fatalf("两张裸 base64 都该转成文件发出去，实际 %d", env.editFileCount)
	}
}

// TestEditsAcceptsSingleBase64String 守「字符串 + 裸 base64」。
func TestEditsAcceptsSingleBase64String(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "把背景换成雪山",
		"image":  pngB64("only"),
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 || env.editFileCount != 1 {
		t.Fatalf("应当把 1 张裸 base64 转给 edits，实际 hits=%d files=%d",
			env.editHits.Load(), env.editFileCount)
	}
	if env.imageHits.Load() != 0 {
		t.Fatal("带图时不该再打 /images/gen（它会把 image 静默丢掉）")
	}
}

// TestGenerationsRejectsNonStringImageElement 守数组元素类型：
// 非字符串（数字/对象/嵌套数组）要明确报错，而不是静默丢掉一张图。
func TestEditsRejectsNonStringImageElement(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "cat",
		"image":  []any{pngB64("a"), 42},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("数组里的非法元素应当 400，得到 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "字符串") {
		t.Fatalf("提示应当说清只收字符串: %s", body)
	}
	if env.editHits.Load() != 0 || env.imageHits.Load() != 0 {
		t.Fatal("参数错误不该打到上游")
	}
}

// TestEditsAcceptsJSONBody 守「edits 也收 JSON」：语义与 generations 完全一致，
// 只因为传输方式不同就 415 没有道理。
func TestEditsAcceptsJSONBody(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	raw, _ := json.Marshal(map[string]any{
		"prompt": "把方块改成金色",
		"image":  "data:image/png;base64," + pngB64("json"),
	})
	resp, err := http.Post(env.gateway.URL+"/v1/images/edits", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("JSON 形态的 edits 应当 200，得到 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatalf("应当打上游 edits，实际 %d", env.editHits.Load())
	}
	if env.editPrompt != "把方块改成金色" {
		t.Fatalf("prompt 没透过去: %q", env.editPrompt)
	}
}

// TestEditsAcceptsBase64TextForm 守「multipart 里 image 是文本」：
// 把 JSON 硬转 multipart 的客户端会这么发，只认文件会让它拿到「image 必填」。
func TestEditsAcceptsBase64TextForm(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEdit(t, env.gateway.URL, "把天空换成晚霞", false,
		map[string]string{"image": pngB64("text-form")})
	if resp.StatusCode != 200 {
		t.Fatalf("文本形态的 image 应当被接受，得到 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 || env.editFileCount != 1 {
		t.Fatalf("应当转成 1 个文件发给上游，实际 hits=%d files=%d",
			env.editHits.Load(), env.editFileCount)
	}
}

// TestEditsAcceptsURLEncoded 守 curl -d 的默认编码。
//
// 关键陷阱：表单解码会把 base64 里的 `+` 变成空格。不还原的话，含 `+` 的图
// 要么解不出、要么静默解错。所以这里故意挑一个含 `+` 的 base64，并且**不做**
// URL 编码直接发（就是 `curl -d 'image=<b64>'` 的行为）。
func TestEditsAcceptsURLEncoded(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")

	// 找一个 base64 里真的含 '+' 的 PNG 头素材：PNG 魔数是 8 字节，
	// 不是 3 的倍数，手算对齐很容易翻车，直接扫一遍最省事。
	blob := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 24)...)
	b64 := ""
	for i := 0; i < 256; i++ {
		blob[8] = byte(i)
		if cand := base64.StdEncoding.EncodeToString(blob); strings.Contains(cand, "+") {
			b64 = cand
			break
		}
	}
	if b64 == "" {
		t.Fatal("找不到含 '+' 的测试素材")
	}

	body := "prompt=把背景换成雪山&image=" + b64 // 故意不转义
	req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/images/edits", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("urlencoded 形态应当被接受，得到 %d: %s", resp.StatusCode, out)
	}
	if env.editFileCount != 1 {
		t.Fatalf("应当转成 1 个文件发给上游，实际 %d", env.editFileCount)
	}
	if env.editPrompt != "把背景换成雪山" {
		t.Fatalf("prompt 没透过去: %q", env.editPrompt)
	}
}

// TestEditsAcceptsBase64TextArray 守「multipart 里同名文本字段重复」＝数组。
func TestEditsAcceptsBase64TextArray(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "合成一张海报")
	_ = mw.WriteField("image", pngB64("one"))
	_ = mw.WriteField("image", pngB64("two"))
	_ = mw.Close()

	resp, err := http.Post(env.gateway.URL+"/v1/images/edits", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if env.editFileCount != 2 {
		t.Fatalf("两个文本 image 都该转成文件，实际 %d", env.editFileCount)
	}
}

// TestImageNameValidation 守静态路由的文件名校验（纯函数，防路径穿越）。
func TestImageNameValidation(t *testing.T) {
	ok := []string{
		"0123456789abcdef0123456789abcdef.png",
		"0123456789abcdef0123456789abcdef.jpg",
		"0123456789abcdef0123456789abcdef.webp",
	}
	for _, n := range ok {
		if !imageNameOK(n) {
			t.Fatalf("%q 应当被接受", n)
		}
	}
	bad := []string{
		"", "abc.png", "../../etc/passwd", "0123456789abcdef0123456789abcdef",
		"0123456789ABCDEF0123456789abcdef.png", // 大写 hex 不接受
		"0123456789abcdef0123456789abcde.png",  // 长度不对
		"0123456789abcdef0123456789abcdef.gif",
		"0123456789abcdef0123456789abcdef.pn/../g",
	}
	for _, n := range bad {
		if imageNameOK(n) {
			t.Fatalf("%q 应当被拒绝", n)
		}
	}
}

// ---------------------------------------------------------------------------
// 图片对象存储（images.cos）

// fakeUploader 记录调用次数与参数，并可注入失败。
type fakeUploader struct {
	calls    int
	err      error
	url      string
	lastName string
	lastType string
}

func (f *fakeUploader) Put(ctx context.Context, name string, data []byte, contentType string) (string, error) {
	f.calls++
	f.lastName, f.lastType = name, contentType
	if f.err != nil {
		return "", f.err
	}
	return f.url, nil
}

// TestImageUploaderPreferred 守「配了对象存储就优先用它」：
// url 必须是存储返回的地址，且本地盘不该再多出一份。
func TestImageUploaderPreferred(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	dir := t.TempDir()
	up := &fakeUploader{url: "https://cdn.example.com/xhx/abc.png"}
	env.handler.cfg.ImageReturnURL = true
	env.handler.cfg.ImageUploader = up
	env.handler.cfg.ImageDir = dir

	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "response_format": "url",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if up.calls != 1 {
		t.Fatalf("上传调用 %d 次，期望 1", up.calls)
	}
	if up.lastType != "image/png" {
		t.Fatalf("Content-Type = %q，期望 image/png", up.lastType)
	}
	if !strings.HasSuffix(up.lastName, ".png") || len(up.lastName) != 36 {
		t.Fatalf("对象名应是 32 位内容哈希 + 扩展名，实际 %q", up.lastName)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	if got := obj["data"].([]any)[0].(map[string]any)["url"]; got != up.url {
		t.Fatalf("url = %v，期望对象存储返回的 %s", got, up.url)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("上传成功时不该再落本地盘，实际多了 %d 个文件", len(entries))
	}
}

// TestImageUploaderFallbackToLocal 守降级：对象存储挂了也要出图。
// 图仍然给到客户端（b64 + 本地地址），只是 url 变成网关自己的。
func TestImageUploaderFallbackToLocal(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	dir := t.TempDir()
	up := &fakeUploader{err: errors.New("cos 502")}
	env.handler.cfg.ImageReturnURL = true
	env.handler.cfg.ImageUploader = up
	env.handler.cfg.ImageDir = dir

	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "cat", "response_format": "url",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("上传失败不该影响出图，HTTP %d: %s", resp.StatusCode, body)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	item := obj["data"].([]any)[0].(map[string]any)
	url, _ := item["url"].(string)
	if !strings.Contains(url, "/v1/images/") {
		t.Fatalf("降级后 url 应当是网关本地地址，实际 %q", url)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("降级后本地应落 1 个文件，实际 %d", len(entries))
	}
}

// ---------------------------------------------------------------------------
// 图生图 / 多图（generations 统一入口）

// pngB64 造一小段合法 PNG 前缀的 base64，够网关嗅探扩展名即可。
func pngB64(tag string) string {
	return base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n" + tag))
}

// TestGenerationsWithImageRoutesToEdits 守**兼容开关**下的路由。
//
// 默认行为已改成「generations 带图 400 并指向 edits」（见
// TestGenerationsRejectsImagePointsToEdits）；这里守打开
// images.generations_accepts_image 之后，老的「有图就转 edits」仍然可用。
//
// 上游 /images/gen 收到 image 会静默忽略（实测 image_tokens=0、出无关新图），
// 所以走这条兼容路径时网关必须自己分流到 /images/edits，不能透传后假装支持。
func TestGenerationsWithImageRoutesToEdits(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.ImageGenerationsAcceptsImage = true
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "把背景换成雪山", "image": "data:image/png;base64," + pngB64("a"),
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatalf("应当打上游 /images/edits，实际 editHits=%d", env.editHits.Load())
	}
	if env.imageHits.Load() != 0 {
		t.Fatalf("带图时不该再打 /images/gen，实际 %d 次", env.imageHits.Load())
	}
	if !strings.HasPrefix(env.editCType, "multipart/form-data") {
		t.Fatalf("转发给上游必须是 multipart，实际 %q", env.editCType)
	}
}

// TestEditsMultiImage 守多图：image 数组要全部转过去。
func TestEditsMultiImage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "合成一张海报",
		"image":  []any{"data:image/png;base64," + pngB64("a"), pngB64("b")},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, body)
	}
	env.imageMu.Lock()
	defer env.imageMu.Unlock()
	if env.editFileCount != 2 {
		t.Fatalf("上游应收到 2 张图，实际 %d", env.editFileCount)
	}
}

// TestGenerationsNullImageIsTextToImage 守空值语义：null / [] / "" 都是「没有图」，
// 必须回到纯文生图，而不是报 400 —— 这是 OpenAI SDK 的两种常见写法。
func TestGenerationsNullImageIsTextToImage(t *testing.T) {
	for _, v := range []any{nil, []any{}, ""} {
		env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
		resp, body := postImage(t, env.gateway.URL, map[string]any{
			"prompt": "一只猫", "image": v,
		})
		if resp.StatusCode != 200 {
			t.Fatalf("image=%v 应当按文生图处理，实际 %d: %s", v, resp.StatusCode, body)
		}
		if env.imageHits.Load() != 1 || env.editHits.Load() != 0 {
			t.Fatalf("image=%v 应当走 /images/gen（gen=%d edit=%d）", v, env.imageHits.Load(), env.editHits.Load())
		}
	}
}

// postImageEditsJSON 用 JSON 形态打 /v1/images/edits。
//
// OpenAI 的 edits 规范写的是 multipart，但 JSON 是网关认的另一种编码；
// 图生图相关的用例统一走这里，避免依赖 multipart 组装的细节。
func postImageEditsJSON(t *testing.T, base string, body any) (*http.Response, []byte) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/images/edits", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/images/edits: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// TestGenerationsRejectsImagePointsToEdits 守双端点分工。
//
// OpenAI 的 generations 参数表里没有 image。静默忽略会让调用方以为图生图
// 生效、实际拿到一张无关新图（上游 /images/gen 正是这种行为），所以必须
// 明确失败并指向正确的端点。
func TestGenerationsRejectsImagePointsToEdits(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩", "image": "iVBORw0KGgo=",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("generations 带 image 应当 400，实际 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "/v1/images/edits") {
		t.Fatalf("提示里应指向 edits 端点: %s", body)
	}
	if env.imageHits.Load() != 0 || env.editHits.Load() != 0 {
		t.Fatal("被拒的请求不该打上游")
	}
}

// TestGenerationsAcceptsImageWhenEnabled 守兼容开关：老用法打开后仍然可用。
func TestGenerationsAcceptsImageWhenEnabled(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.ImageGenerationsAcceptsImage = true
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩", "image": "iVBORw0KGgo=",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("打开兼容开关后应当可用，实际 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatalf("有图必须走 /images/edits，实际命中 %d 次", env.editHits.Load())
	}
}

// TestEditsRejectsMaskWithMultipleImages 守 image-adapter §1.6.4：
// mask 只对单张底图有定义，多图 + mask 在语义上无处落地（区域 targeting
// 落在哪张图上没有答案）。上游收到这种组合的行为未测，不该赌。
func TestEditsRejectsMaskWithMultipleImages(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "只改左上角",
		"image":  []any{pngB64("a"), pngB64("b")},
		"mask":   pngB64("mask"),
	})
	if resp.StatusCode != 400 {
		t.Fatalf("多图 + mask 应当 400，实际 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "单张底图") {
		t.Fatalf("提示应说明只支持单张底图: %s", body)
	}
	if env.editHits.Load() != 0 {
		t.Fatal("参数被拒时不该打上游")
	}
}

// TestEditsRejectsMaskWithMultipleFiles 守同一条规则的 multipart 形态：
// 文件字段同样会凑出多张底图，不能只在 JSON 路径上拦。
func TestEditsRejectsMaskWithMultipleFiles(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "只改左上角")
	for _, tag := range []string{"a", "b"} {
		fw, err := mw.CreateFormFile("image", tag+".png")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(testPNG(tag))
	}
	fw, err := mw.CreateFormFile("mask", "mask.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(testPNG("mask"))
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/images/edits", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("多文件 + mask 应当 400，实际 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 0 {
		t.Fatal("参数被拒时不该打上游")
	}
}

// TestEditsAcceptsMaskWithSingleImage 反守上一条：别把守卫写成「有 mask 就拒」。
func TestEditsAcceptsMaskWithSingleImage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "只改左上角",
		"image":  pngB64("a"),
		"mask":   pngB64("mask"),
	})
	if resp.StatusCode != 200 {
		t.Fatalf("单图 + mask 应当可用，实际 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatal("应当打一次上游 edits")
	}
}

// pngOfSize 造一张指定尺寸的合法 PNG（base64），用于尺寸校验用例。
func pngOfSize(w, h int) string {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// TestEditsMaskSizeMustMatchImage 守「mask 与底图同尺寸」。
//
// image-adapter §1.6.1 要求尺寸不同就重采样；这里选择拒单（上游对不匹配的
// 反应没测过，静默转发可能变成整图重画）。读不出尺寸时放行，不误拒。
func TestEditsMaskSizeMustMatchImage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "只改左上角",
		"image":  pngOfSize(8, 8),
		"mask":   pngOfSize(8, 8),
	})
	if resp.StatusCode != 200 {
		t.Fatalf("同尺寸应当通过，实际 %d: %s", resp.StatusCode, body)
	}

	env2 := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp2, body2 := postImageEditsJSON(t, env2.gateway.URL, map[string]any{
		"prompt": "只改左上角",
		"image":  pngOfSize(8, 8),
		"mask":   pngOfSize(16, 16),
	})
	if resp2.StatusCode != 400 {
		t.Fatalf("尺寸不一致应当 400，实际 %d: %s", resp2.StatusCode, body2)
	}
	if !strings.Contains(string(body2), "不一致") {
		t.Fatalf("提示应说明尺寸不一致: %s", body2)
	}
	if env2.editHits.Load() != 0 {
		t.Fatal("参数被拒时不该打上游")
	}
}

// TestEditsErrorBodyDoesNotLeakUpstreamText 把「错误不回显上游」的守卫
// 补到图片路径：对话路径有 TestErrorBodyDoesNotLeakUpstreamText，
// 但那是另一个出口（chat 的 SSE 首帧），图生图走的是 serveImage → errorResponse。
func TestEditsErrorBodyDoesNotLeakUpstreamText(t *testing.T) {
	const secret = "INTERNAL-SECRET-9f3a"
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.imageMu.Lock()
	env.editFailMessage = secret + " at http://10.0.0.7/admin?token=abc"
	env.imageMu.Unlock()

	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩", "image": pngB64("a"),
	})
	if resp.StatusCode != 502 {
		t.Fatalf("上游 500 应当收敛成 502，实际 %d: %s", resp.StatusCode, body)
	}
	for _, banned := range []string{secret, "10.0.0.7", "token=abc"} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("公开错误回显了上游内容 %q：%s", banned, body)
		}
	}
	if !strings.Contains(string(body), "上游返回错误") {
		t.Fatalf("应当是网关自己的固定文案，实际：%s", body)
	}
	// 原文必须留在服务端（面板的账号 last_error 靠它排障）。
	found := false
	for _, it := range env.pool.List() {
		if strings.Contains(it.LastError, secret) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("上游原文应当留在账号 last_error 里")
	}
}

// TestEditsURLFailureHidesSignedQuery 守「下载失败的错误体不带链接的查询串」：
// 图源可能是带签名的对象存储地址，签名参数不该进客户端日志。
func TestEditsURLFailureHidesSignedQuery(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩",
		"image":  "http://127.0.0.1:18765/a.png?q-ak=AKIDSECRET123&q-signature=deadbeef",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("环回地址应当 400，实际 %d: %s", resp.StatusCode, body)
	}
	for _, banned := range []string{"127.0.0.1", "q-ak", "AKIDSECRET123", "q-signature", "deadbeef", "18765"} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("错误体不该带 URL 的查询串/端口 %q：%s", banned, body)
		}
	}
	if !strings.Contains(string(body), "不允许访问") {
		t.Fatalf("应当说明目标不允许访问: %s", body)
	}
}

// TestEditsAcceptsURLImageRef 守 URL 载体：收下链接、下载、转成上游的 multipart。
//
// 注入 transport 是因为图源是 httptest（127.0.0.1），会被 IP 守卫拦掉；
// 守卫本身由 TestImageRefAddrBlocked / TestImageRefFetcherRejectsLoopback 守。
func TestEditsAcceptsURLImageRef(t *testing.T) {
	png := testPNG("remote")
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(png)
	}))
	defer imgSrv.Close()

	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.imageFetchTransport = &http.Transport{}

	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩", "image": imgSrv.URL + "/a.png",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("URL 载体应当被接受，实际 %d: %s", resp.StatusCode, body)
	}
	if got := env.editHits.Load(); got != 1 {
		t.Fatalf("带图必须走 /images/edits，实际命中 %d 次", got)
	}
	if !strings.Contains(env.editCType, "multipart/form-data") {
		t.Fatalf("上游收到的应当是 multipart，实际 %q", env.editCType)
	}
	if !env.editHasFile {
		t.Fatal("下载到的图必须作为文件字段发给上游")
	}
}

// TestEditsRejectsPrivateURLImageRef 守 SSRF 边界：载体收下了，目标仍要过守卫。
func TestEditsRejectsPrivateURLImageRef(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	for _, ref := range []string{
		"http://127.0.0.1:1/a.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/a.png",
		"http://[::1]/a.png",
	} {
		resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
			"prompt": "改成水彩", "image": ref,
		})
		if resp.StatusCode != 400 {
			t.Fatalf("%s 应当 400，实际 %d: %s", ref, resp.StatusCode, body)
		}
		if !strings.Contains(string(body), "不允许访问") {
			t.Fatalf("%s 的提示应当说明目标不允许访问: %s", ref, body)
		}
	}
	if env.editHits.Load() != 0 {
		t.Fatal("参数被拒时不该打上游")
	}
}

// TestEditsReadsOwnImageURLFromDisk 守「自家的图直读盘」：
// 故意不注入 transport —— 一旦它去发网络请求，守卫会拦掉 127.0.0.1，测试就红。
func TestEditsReadsOwnImageURLFromDisk(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	dir := t.TempDir()
	png := testPNG("own")
	name := imageID(png) + ".png"
	if err := os.WriteFile(filepath.Join(dir, name), png, 0o600); err != nil {
		t.Fatal(err)
	}
	env.handler.cfg.ImageDir = dir
	env.handler.cfg.ImagePublicBase = env.gateway.URL

	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "再改一次", "image": env.gateway.URL + "/v1/images/" + name,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("自家图片应当直读成功，实际 %d: %s", resp.StatusCode, body)
	}
	if env.editHits.Load() != 1 {
		t.Fatal("应当走 /images/edits 一次")
	}
}

// TestEditsRejectsURLWhenDisabled 守开关：images.url_input=false 时回到纯 base64。
func TestEditsRejectsURLWhenDisabled(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.handler.cfg.DisableImageURLInput = true
	resp, body := postImageEditsJSON(t, env.gateway.URL, map[string]any{
		"prompt": "改成水彩", "image": "https://example.com/a.png",
	})
	if resp.StatusCode != 400 {
		t.Fatalf("关闭后 URL 应当 400，实际 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "url_input") {
		t.Fatalf("提示里应说明是 images.url_input 关着: %s", body)
	}
	if env.editHits.Load() != 0 {
		t.Fatal("参数被拒时不该打上游")
	}
}

// TestEditsAcceptsMultipleFiles 守 multipart 多图：两种字段名都要收。
func TestEditsAcceptsMultipleFiles(t *testing.T) {
	for _, field := range []string{"image", "image[]"} {
		env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("prompt", "合成")
		for _, tag := range []string{"a", "b"} {
			fw, err := mw.CreateFormFile(field, tag+".png")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte("\x89PNG\r\n\x1a\n" + tag))
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/images/edits", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s 两张图应当 200，实际 %d: %s", field, resp.StatusCode, out)
		}
		env.imageMu.Lock()
		n := env.editFileCount
		env.imageMu.Unlock()
		if n != 2 {
			t.Fatalf("%s 上游应收到 2 张图，实际 %d", field, n)
		}
	}
}

// TestMaskWithoutImageRejected 守语义：没有图就没有可遮罩的区域。
func TestMaskWithoutImageRejected(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	resp, body := postImage(t, env.gateway.URL, map[string]any{
		"prompt": "重绘天空", "mask": "data:image/png;base64," + pngB64("m"),
	})
	if resp.StatusCode != 400 {
		t.Fatalf("只有 mask 没有 image 应当 400，实际 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "mask") {
		t.Fatalf("提示应点名 mask: %s", body)
	}
}

// TestChatDropsTemperature 守「temperature 一律不外发」。
//
// 上游对 sn-kimi-k3 只接受 temperature=1，客户端带 0.7 会被 400；网关在
// bodyfix 里统一摘掉，上游收到的 body 不该再有这个字段（2026-11-02 线上
// 57% 的失败就是它）。
func TestChatDropsTemperature(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		got = obj
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "temperature": 0.7, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	_ = readSSE(t, resp)
	mu.Lock()
	defer mu.Unlock()
	if _, ok := got["temperature"]; ok {
		t.Fatalf("出站 body 仍带 temperature: %v", got)
	}
	if got["model"] != "raccoon-8c4485" {
		t.Fatalf("其他字段被改坏: %v", got)
	}
}

// TestChatClampsMaxTokensAndRetries 守「超出报文区间时收进区间再重试」。
//
// 线上原文：400 "Range of max_tokens should be [1, 131072]"。客户端常把负数
// 当「不限」传（这条 400 就来自这种写法）。这是客户端填错了，不该换号、不该
// 罚号，也不该把 400 直接甩出去——收一次就能成。
func TestChatClampsMaxTokensAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Range of max_tokens should be [1, 131072]","type":"invalid_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 200000, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("收额度后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	if v, _ := second["max_tokens"].(float64); v != 131072 {
		t.Fatalf("重试 body 的 max_tokens = %v, want 131072", second["max_tokens"])
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 {
			t.Fatalf("参数错不该记到账号头上: fail=%d fail_count=%d", e.Fail, e.FailCount)
		}
		if e.CooldownUntil != 0 {
			t.Fatalf("参数错不该冷却账号: %+v", e)
		}
	}
}

// TestChatFixesTopPAndRetries 守「top_p 被上游拒绝时按文案修正后同号重试」。
//
// 线上原文（2026-12-15，sn-kimi-k3-1-pro）：
//
//	400 Parameter 'top_p'=1.0 is not supported for kimi-k3 model.
//	400 `top_p` only 0.95 is allowed for this model
//
// 这是模型侧对采样参数的约束，与账号无关：不换号、不罚号，按报错修一次 body
// 就能成（未修前客户端连撞 5 个账号各吃一条 400）。
func TestChatFixesTopPAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Parameter 'top_p'=1.0 is not supported for kimi-k3 model.","type":"invalid_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "top_p": 1.0, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("修正 top_p 后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	if _, ok := second["top_p"]; ok {
		t.Fatalf("重试 body 仍带 top_p: %v", second)
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("模型侧参数约束不该记到账号头上: %+v", e)
		}
	}
}

// TestChatFixesTopPOnlyAllowedAndRetries 覆盖「只有 0.95 允许」那条文案：改成 0.95 重试。
func TestChatFixesTopPOnlyAllowedAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("{\"error\":{\"message\":\"`top_p` only 0.95 is allowed for this model\",\"type\":\"invalid_request_error\"}}"))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "top_p": 0.8, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("改成允许值后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	if v, _ := second["top_p"].(float64); v != 0.95 {
		t.Fatalf("重试 body 的 top_p = %v, want 0.95", second["top_p"])
	}
}

// TestChatFixesTopPImmutableAndRetries 覆盖 2026-12-16 15:42 线上原文
// （sn-kimi-k3-1-pro）：Parameter 'top_p' is immutable for kimi_k3 and must
// be 0.95 (thinking mode). Got 1.0。模型名带数字，旧正则跨不过去。
func TestChatFixesTopPImmutableAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"400","message":"请求参数有误：Parameter 'top_p' is immutable for kimi_k3 and must be 0.95 (thinking mode). Got 1.0。请按提示修改后重试。 (code: invalid_request, request id: 2026121607422693235084926248298tHk5fkIZ)  (type: invalid_request_error) (request_id: chatcmpl-e461d887d2b8414cafb0874e47b81d41)","param":null,"type":"invalid_request_error"},"raccoon_request_id":"18f1ac183565200a-0f0a2663-a992-40db-bde4-5403de3ba9ad"}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "top_p": 1.0, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("修正 immutable top_p 后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	if v, _ := second["top_p"].(float64); v != 0.95 {
		t.Fatalf("重试 body 的 top_p = %v, want 0.95", second["top_p"])
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("模型侧参数约束不该记到账号头上: %+v", e)
		}
	}
}

// TestChatFixesSamplingParamsSequentially 守「依次撞上多个采样参数约束时全部修完，
// 且不挤占 MaxRotate 的换号预算」。
//
// 2026-12-16 线上 sn-kimi-k3-1-pro：客户端同时带 top_p / presence_penalty /
// frequency_penalty，上游按顺序逐条 400。MaxRotate=3，三条约束修完已经是第 4 次
// 上游调用：若修正重试消耗换号次数，根本走不到成功那次。
func TestChatFixesSamplingParamsSequentially(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	replies := []string{
		`{"error":{"message":"top_p must be 0.95 for this Kimi model","type":"invalid_request_error"}}`,
		`{"error":{"message":"presence_penalty is fixed to 0 for this model, got 0.3","type":"invalid_request_error"}}`,
		"{\"error\":{\"message\":\"`frequency_penalty` only 0 is allowed for this model Request id: 123\"}}",
	}
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, obj)
		mu.Unlock()
		if n < len(replies) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(replies[n]))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "top_p": 0.8,
		"presence_penalty": 0.3, "frequency_penalty": 0.3, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("依次修正采样参数后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 4 {
		t.Fatalf("应重试三次（上游命中 4 次），实际 %d", n)
	}
	mu.Lock()
	last := bodies[len(bodies)-1]
	mu.Unlock()
	if v, _ := last["top_p"].(float64); v != 0.95 {
		t.Fatalf("重试 body 的 top_p = %v, want 0.95", last["top_p"])
	}
	if v, _ := last["presence_penalty"].(float64); v != 0 {
		t.Fatalf("重试 body 的 presence_penalty = %v, want 0", last["presence_penalty"])
	}
	if v, _ := last["frequency_penalty"].(float64); v != 0 {
		t.Fatalf("重试 body 的 frequency_penalty = %v, want 0", last["frequency_penalty"])
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("模型侧参数约束不该记到账号头上: %+v", e)
		}
	}
}

// TestChatFixesReasoningEffortNoneAndRetries 守「强制思考模型拒绝关闭思考时
// 删字段同号重试」。
//
// 2026-12-16 线上 sn-minimax-m4：客户端带 reasoning_effort=none（或 thinking
// type=disabled）直接吃 400「requires adaptive thinking (2013)」。与采样参数
// 同策：模型侧约束、与账号无关，不罚号；删掉该字段用上游默认 adaptive 重试。
func TestChatFixesReasoningEffortNoneAndRetries(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		gone string
	}{
		{"reasoning_effort=none", map[string]any{"reasoning_effort": "none"}, "reasoning_effort"},
		{"thinking.type=disabled", map[string]any{"thinking": map[string]any{"type": "disabled"}}, "thinking"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var obj map[string]any
				_ = json.Unmarshal(raw, &obj)
				mu.Lock()
				bodies = append(bodies, obj)
				first := len(bodies) == 1
				mu.Unlock()
				if first {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, model "MiniMax-M4" requires adaptive thinking; reasoning effort none is not allowed (2013)","type":"bad_request_error"}}`))
					return
				}
				sseChat("raccoon-8c4485", "ok")(w, r)
			}, "1001")
			req := map[string]any{"model": "raccoon-8c4485", "stream": true,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			for k, v := range tc.body {
				req[k] = v
			}
			resp := env.post(t, "/v1/chat/completions", req)
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("删掉关闭思考字段后应当成功，HTTP %d: %s", resp.StatusCode, raw)
			}
			_ = readSSE(t, resp)
			if n := env.chatHits.Load(); n != 2 {
				t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
			}
			mu.Lock()
			second := bodies[1]
			mu.Unlock()
			if _, ok := second[tc.gone]; ok {
				t.Fatalf("重试 body 仍带 %s: %v", tc.gone, second)
			}
			if _, ok := second["messages"]; !ok {
				t.Fatalf("重试 body 丢了 messages: %v", second)
			}
			for _, e := range env.pool.List() {
				if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
					t.Fatalf("模型侧参数约束不该记到账号头上: %+v", e)
				}
			}
		})
	}
}

// TestChatRepairsToolCallIDsAndRetries 守「工具调用历史 id 不一致时对齐后重试」。
//
// 2026-12-16 线上（sn-minimax-m4 / MiniMax 2013）：assistant.tool_calls[].id 与
// 后续 tool.tool_call_id 对不上，上游直接 400 invalid params, tool call id is
// invalid；与采样参数同策：模型侧校验、与账号无关，不罚号也不消耗换号预算，
// 对齐 id 同号重试一次即可。
func TestChatRepairsToolCallIDsAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call id is invalid (2013)","type":"bad_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "abc", "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "abd", "content": "ok"},
		},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("对齐 tool_call_id 后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	msgs, _ := second["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages 数量变了: %v", second["messages"])
	}
	tool, _ := msgs[1].(map[string]any)
	if got, _ := tool["tool_call_id"].(string); got != "abc" {
		t.Fatalf("重试 body 的 tool_call_id = %q, want abc", got)
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("工具调用 id 校验失败不该记到账号头上: %+v", e)
		}
	}
}

// TestChatNormalizesMissingToolParameters 守「无参工具省略 parameters / null /
// 空串时补标准空 schema」。
//
// 2026-12-16 线上 sn-minimax-m4：Go 客户端按 OpenAI 契约省略无参工具的
// parameters，上游回 400 invalid params, function parameters is empty (2013)。
// 出站前补 {"type":"object","properties":{}}，语义等价、不消耗重试。
func TestChatNormalizesMissingToolParameters(t *testing.T) {
	var mu sync.Mutex
	var captured map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		captured = obj
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "now", "description": "get time"}},
			map[string]any{"type": "function", "function": map[string]any{"name": "noop", "parameters": nil}},
			map[string]any{"type": "function", "function": map[string]any{"name": "blank", "parameters": ""}},
			map[string]any{"type": "function", "function": map[string]any{"name": "keep", "parameters": map[string]any{
				"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}},
			}}},
		},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("规整工具定义后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 1 {
		t.Fatalf("出站前规整不应多打上游（命中 1 次），实际 %d", n)
	}
	mu.Lock()
	tools, _ := captured["tools"].([]any)
	mu.Unlock()
	if len(tools) != 4 {
		t.Fatalf("tools 数量 = %d, want 4", len(tools))
	}
	for i := 0; i < 3; i++ {
		tool, _ := tools[i].(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		params, _ := fn["parameters"].(map[string]any)
		if params["type"] != "object" {
			t.Fatalf("tools[%d].function.parameters 未补成空对象 schema: %v", i, fn["parameters"])
		}
		if props, ok := params["properties"].(map[string]any); !ok || len(props) != 0 {
			t.Fatalf("tools[%d].function.parameters.properties 应为空对象: %v", i, fn["parameters"])
		}
	}
	tool, _ := tools[3].(map[string]any)
	fn, _ := tool["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["city"]; !ok {
		t.Fatalf("已有工具 schema 被改坏: %v", fn["parameters"])
	}
}

// TestChatNormalizesToolCallHistoryAndRetries 守「tool 结果被别的消息隔开时
// 拉回 assistant 正后方再重试」。
//
// 2026-12-16 线上 sn-minimax-m4：多轮 agent 历史里 tool 结果与调用之间夹了
// assistant/user 消息，上游 400 invalid params, tool call result does not follow
// tool call (2013)；同号修 body 重试、不罚号、不消耗换号预算。
func TestChatNormalizesToolCallHistoryAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call result does not follow tool call (2013)","type":"bad_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "fa", "arguments": "{}"}},
			}},
			map[string]any{"role": "assistant", "content": "checking"},
			map[string]any{"role": "tool", "tool_call_id": "a", "content": "A"},
		},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("规整工具历史后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	msgs, _ := second["messages"].([]any)
	wantRoles := []string{"user", "assistant", "tool", "assistant"}
	if len(msgs) != len(wantRoles) {
		t.Fatalf("messages 数量 = %d, want %d: %v", len(msgs), len(wantRoles), second["messages"])
	}
	for i, want := range wantRoles {
		m, _ := msgs[i].(map[string]any)
		if got, _ := m["role"].(string); got != want {
			t.Fatalf("messages[%d].role = %q, want %q（tool 必须紧跟 assistant）", i, got, want)
		}
	}
	tool, _ := msgs[2].(map[string]any)
	if got, _ := tool["tool_call_id"].(string); got != "a" {
		t.Fatalf("规格化后的 tool_call_id = %q, want a", got)
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("工具调用历史校验失败不该记到账号头上: %+v", e)
		}
	}
}

// TestChatFillsMissingToolResultAndRetries 守「只有 tool_call 没有结果时补明确
// missing 占位，而不是编造工具输出」。
//
// 客户端拼历史时丢了工具结果（超时/截断）上游报 does not follow (2013)；
// 补占位让会话能继续，模型能看到「结果未传入」，不罚号、不消耗换号预算。
func TestChatFillsMissingToolResultAndRetries(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call result does not follow tool call (2013)","type":"bad_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "fa", "arguments": "{}"}},
			}},
			map[string]any{"role": "user", "content": "next"},
		},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("补占位后应当成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if n := env.chatHits.Load(); n != 2 {
		t.Fatalf("应重试一次（上游命中 2 次），实际 %d", n)
	}
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	msgs, _ := second["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages 数量 = %d, want 3（assistant + 占位 tool + user）: %v", len(msgs), second["messages"])
	}
	placeholder, _ := msgs[1].(map[string]any)
	if role, _ := placeholder["role"].(string); role != "tool" {
		t.Fatalf("占位消息 role = %q, want tool", role)
	}
	if id, _ := placeholder["tool_call_id"].(string); id != "a" {
		t.Fatalf("占位消息 tool_call_id = %q, want a", id)
	}
	if content, _ := placeholder["content"].(string); content != missingToolResultContent {
		t.Fatalf("占位消息 content = %q, want %q", content, missingToolResultContent)
	}
	if next, _ := msgs[2].(map[string]any); next["content"] != "next" {
		t.Fatalf("user 消息被放到了占位之后: %v", msgs[2])
	}
	for _, e := range env.pool.List() {
		if e.Fail != 0 || e.FailCount != 0 || e.CooldownUntil != 0 {
			t.Fatalf("工具调用历史校验失败不该记到账号头上: %+v", e)
		}
	}
}

// TestChatLiftsNonPositiveMaxTokens 守「负数/0 在出站前就修掉」。
//
// max_tokens 原样透传给上游：不抬到 2048、不给没传的请求发明额度。
// 对齐官网调用方式，输出 token 必须与输入值对上。
func TestChatPassesMaxTokensThroughUnchanged(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		mu.Lock()
		bodies = append(bodies, obj)
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001")

	for _, mt := range []any{16, 512, -1, nil} {
		body := map[string]any{
			"model": "raccoon-8c4485", "stream": true,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
		if mt != nil {
			body["max_tokens"] = mt
		}
		mu.Lock()
		before := len(bodies)
		mu.Unlock()
		resp := env.post(t, "/v1/chat/completions", body)
		if resp.StatusCode != 200 {
			t.Fatalf("max_tokens=%v HTTP %d", mt, resp.StatusCode)
		}
		_ = readSSE(t, resp)
		mu.Lock()
		got := bodies[len(bodies)-1]
		mu.Unlock()
		if len(bodies) != before+1 {
			t.Fatalf("max_tokens=%v 只该打一次上游，实际 %d -> %d", mt, before, len(bodies))
		}
		if mt == nil {
			if _, has := got["max_tokens"]; has {
				t.Fatalf("没传 max_tokens 不该发明字段: %v", got["max_tokens"])
			}
			continue
		}
		want := float64(0)
		switch v := mt.(type) {
		case int:
			want = float64(v)
		case int64:
			want = float64(v)
		}
		if mt == -1 {
			want = -1
		}
		if v, _ := got["max_tokens"].(float64); v != want {
			t.Fatalf("出站 max_tokens = %v, want %v（不该放大/改写）", got["max_tokens"], want)
		}
	}
}

// TestSmallMaxTokensEmptyStreamNotBlamedOnAccount 守「额度太小导致的空流不算账号失败」。
//
// max_tokens 严格透传后，思考型模型收到很小的额度（2026-12-16 线上实测
// raccoon-090dd3 mt=16/300）会一帧不吐直接 [DONE]。若不区分，空流会按
// server 失败换号重试 3 个账号、各记一次失败甚至触发熔断——而问题在客户端
// 把额度设小了。改为回 400 reasoning_exhausted，不换号、不罚号。
func TestSmallMaxTokensEmptyStreamNotBlamedOnAccount(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int64
			env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(200)
				fmt.Fprint(w, "data: [DONE]\n\n")
			}, "1001", "1002", "1003")

			resp := env.post(t, "/v1/chat/completions", map[string]any{
				"model": "raccoon-8c4485", "max_tokens": 16, "stream": stream,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			if resp.StatusCode != 400 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("额度过小导致的空流应回 400 reasoning_exhausted，实际 HTTP %d: %s", resp.StatusCode, raw)
			}
			obj := readJSON(t, resp)
			e, _ := obj["error"].(map[string]any)
			if e["code"] != "reasoning_exhausted" {
				t.Fatalf("error.code = %v, want reasoning_exhausted（%v）", e["code"], obj)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("额度不足不该换号重试（上游应只收到 1 次），实际 %d", n)
			}
			for _, acc := range env.pool.List() {
				if acc.Fail != 0 || acc.FailCount != 0 || acc.CooldownUntil != 0 || acc.BreakerUntil != 0 {
					t.Fatalf("额度不足不该记到账号头上: fail=%d fail_count=%d cooldown=%d breaker=%d",
						acc.Fail, acc.FailCount, acc.CooldownUntil, acc.BreakerUntil)
				}
			}
		})
	}
}

// TestClientErrorNotCountedAgainstAccount 守账号口径：client/none 不进账号统计。
//
// 否则下游传错一次参数，账号页成功率就掉一截，连着几次还会触发降权
// （DegradeThresh），把本身健康的号排到后面。
func TestClientErrorNotCountedAgainstAccount(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid temperature: only 1 is allowed for this model"}}`))
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 400 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	_ = readJSON(t, resp)
	list := env.pool.List()
	if len(list) != 1 {
		t.Fatalf("账号数 = %d", len(list))
	}
	e := list[0]
	if e.Total != 0 || e.Fail != 0 || e.FailCount != 0 || e.Success != 0 {
		t.Fatalf("client 错误污染了账号统计: total=%d success=%d fail=%d fc=%d", e.Total, e.Success, e.Fail, e.FailCount)
	}
	if e.LastError == "" {
		t.Fatal("last_error 应保留（排障用）")
	}
}

// waitEvent 等一条请求记录落账。
//
// 记录发生在 ServeHTTP 的 defer 里，客户端读完流的那一刻可能还没执行到，
// 所以只能轮询——固定 sleep 在慢机器上会偶发失败。
func waitEvent(t *testing.T, rec *reqlog.Recorder) reqlog.Event {
	t.Helper()
	for i := 0; i < 200; i++ {
		if evs := rec.Recent(1); len(evs) > 0 {
			return evs[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等不到请求记录")
	return reqlog.Event{}
}

// TestRequestLogMarksMissingUsage 守「用量缺失」的口径。
//
// 上游把整段答案一次吐完、且流里不带 usage 时，三个 token 全是 0；但网关不自己
// 数 token，这个 0 只表示「没记上」。2026-11-03 线上出现过这种记录：200 / 3m32s /
// 0 token，TTFB 与总耗时相等、流里没有 usage。面板据此显示 ? 而不是 0，否则
// 这些记录会把 tokens 总量与均值一起拉低。
func TestRequestLogMarksMissingUsage(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"你好"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("读流失败: %v", err)
	}
	ev := waitEvent(t, env.reqLog)
	if ev.Status != 200 {
		t.Fatalf("status = %d", ev.Status)
	}
	if !ev.UsageMissing {
		t.Fatalf("上游没回 usage 时应标记 usage_missing，实际 %+v", ev)
	}
	if ev.Total != 0 {
		t.Fatalf("total = %d，期望 0（上游没给）", ev.Total)
	}
	// 面板「Token 总量」卡片要靠这个数说明「总量偏低是没记账，不是省」。
	if got := env.reqLog.Metrics().Unmetered; got != 1 {
		t.Fatalf("unmetered = %d，期望 1", got)
	}
}

// TestRequestLogKeepsRealUsage 是上一条的对照：真拿到 usage 时不能误标成缺失，
// 否则「?」会变成常态，等于把信号淹掉。
func TestRequestLogKeepsRealUsage(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "你好"))
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("读流失败: %v", err)
	}
	ev := waitEvent(t, env.reqLog)
	if ev.UsageMissing {
		t.Fatalf("有 usage 却标成缺失: %+v", ev)
	}
	if ev.Total != 19 {
		t.Fatalf("total = %d，期望 19", ev.Total)
	}
	if got := env.reqLog.Metrics().Unmetered; got != 0 {
		t.Fatalf("有 usage 却被记成未记账 %d 条", got)
	}
}

// TestRequestLogRecordsStreamAndTTFB 守面板「模式 / 首字耗时 / TPS」的数据源：
// 流式与非流式都要记 Stream，且首字耗时都得有值——流式是上游首帧到达，非流式
// 是完整响应到达（没有增量输出，首字即全文）。非流式原来不记 TTFBMS，面板那列
// 只对流式有数，两种模式没法放在一起对比。
func TestRequestLogRecordsStreamAndTTFB(t *testing.T) {
	// 本地回环响应太快，毫秒取整会把耗时抹成 0，给假上游一点延迟。
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(15 * time.Millisecond)
		sseChat("raccoon-8c4485", "你好")(w, r)
	})

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("非流式 HTTP %d", resp.StatusCode)
	}
	_ = readJSON(t, resp)
	ev := waitEvent(t, env.reqLog)
	if ev.Stream {
		t.Fatalf("非流式被记成流式: %+v", ev)
	}
	if ev.TTFBMS < 15 {
		t.Fatalf("非流式首字耗时 = %dms，期望 ≥15（完整响应到达时间）", ev.TTFBMS)
	}
	if ev.Completion != 7 {
		t.Fatalf("completion_tokens = %d，期望 7（面板 TPS 的分子）", ev.Completion)
	}

	// 清掉上一条，waitEvent 取的是最近一条。
	env.reqLog.Reset()
	resp2 := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp2.StatusCode != 200 {
		t.Fatalf("流式 HTTP %d", resp2.StatusCode)
	}
	_ = readSSE(t, resp2)
	ev2 := waitEvent(t, env.reqLog)
	if !ev2.Stream {
		t.Fatalf("流式没记成流式: %+v", ev2)
	}
	if ev2.TTFBMS < 15 {
		t.Fatalf("流式首字耗时 = %dms，期望 ≥15（上游首帧到达）", ev2.TTFBMS)
	}
}

// TestGatewayStreamsFirstFrameBeforeUpstreamEnds 守「流式请求真的是流式」：
// 上游发完首帧后停住（模拟思考模型还在长考），客户端必须马上收到首帧，而不是
// 等上游整段生成结束才一次性收下。peekFrame 曾用 io.ReadAll 收 bufio 剩余字节，
// 会一路读到上游 EOF 才让 ChatStream 返回——流式退化成整段攒完下发，面板
// 「首字耗时」≈ 总耗时（2026-12-15 线上 sn-minimax-m4 流式 26.6s / 26.6s）。
func TestGatewayStreamsFirstFrameBeforeUpstreamEnds(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseUpstream)

	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"首"},"finish_reason":null}]}`+"\n\n")
		if fl != nil {
			fl.Flush()
		}
		<-release // 上游还在生成：流不结束、也不再来新帧
		fmt.Fprint(w, `data: {"id":"chatcmpl-test","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"尾"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	})

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post(env.gateway.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"raccoon-8c4485","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("上游还没结束，客户端拿不到响应（流式被攒到整段结束？）: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}

	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		br := bufio.NewReader(resp.Body)
		for {
			line, rerr := br.ReadString('\n')
			if strings.TrimSpace(line) != "" {
				lines <- line
			}
			if rerr != nil {
				return
			}
		}
	}()

	deadline := time.After(2 * time.Second)
	sawFirst := false
	for !sawFirst {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("流在收到首帧之前就结束了")
			}
			if strings.Contains(line, `"content":"首"`) {
				sawFirst = true
			}
		case <-deadline:
			t.Fatal("上游还没结束，网关没有把首帧转发出来（流式被攒到整段结束）")
		}
	}
	// 放行上游：剩余帧（"尾" + [DONE]）仍须完整到达。
	releaseUpstream()
	var rest strings.Builder
	for line := range lines {
		rest.WriteString(line)
	}
	if !strings.Contains(rest.String(), `"content":"尾"`) || !strings.Contains(rest.String(), "[DONE]") {
		t.Fatalf("放行后的剩余流不完整: %s", rest.String())
	}
}

// TestGatewayDoesNotInjectThinkingLevel 守「对齐官网调用方式」：客户端没带
// raccoon_thinking_level 时网关不注入任何档位（由上游按模型默认值决定）；
// 客户端显式传的档位原样转发。
func TestGatewayDoesNotInjectThinkingLevel(t *testing.T) {
	var mu sync.Mutex
	var lastBody map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		lastBody = body
		mu.Unlock()
		sseChat("m", "ok")(w, r)
	}, "1001")
	env.catalogOverride = func(w http.ResponseWriter, r *http.Request) bool {
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"categories": []any{
			map[string]any{"type": "对话", "models": []any{
				map[string]any{"name": "sn-think", "visible": true, "tags": []any{"reasoning"},
					"params": map[string]any{"raccoon_thinking": map[string]any{
						"supported": true, "default_level": "off",
						"display_levels": []any{
							map[string]any{"value": "level_1", "label": "Minimal"},
							map[string]any{"value": "level_3", "label": "Medium"},
							map[string]any{"value": "level_5", "label": "Max"},
						},
					}}},
				map[string]any{"name": "sn-plain", "visible": true},
			}},
		}}})
		return true
	}
	if _, err := env.upstream.RefreshModels(context.Background(), env.pool.FirstAvailable(), true); err != nil {
		t.Fatal(err)
	}
	levelOfLast := func() (any, bool) {
		mu.Lock()
		defer mu.Unlock()
		v, ok := lastBody["raccoon_thinking_level"]
		return v, ok
	}
	send := func(model string, extra map[string]any) {
		body := map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		for k, v := range extra {
			body[k] = v
		}
		resp := env.post(t, "/v1/chat/completions", body)
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s HTTP %d: %s", model, resp.StatusCode, raw)
		}
		_ = readJSON(t, resp)
	}

	send("sn-think", nil)
	if v, ok := levelOfLast(); ok {
		t.Fatalf("缺省不该注入 raccoon_thinking_level，实际 %v", v)
	}
	send("sn-think", map[string]any{"raccoon_thinking_level": "off"})
	if v, ok := levelOfLast(); !ok || v != "off" {
		t.Fatalf("客户端显式 off 应原样转发，实际 %v (has=%v)", v, ok)
	}
	send("sn-think", map[string]any{"raccoon_thinking_level": "level_3"})
	if v, ok := levelOfLast(); !ok || v != "level_3" {
		t.Fatalf("客户端显式档位应原样转发，实际 %v (has=%v)", v, ok)
	}
	send("sn-plain", nil)
	if _, ok := levelOfLast(); ok {
		t.Fatal("没带档位的请求不该被注入 raccoon_thinking_level")
	}
}

// TestRequestLogRecordsIngressAndEgressIP 守请求账本的「IP 出入口」：入口
// （客户端来源）与出口（账号绑定的本机公网 IP）都要落进 Event，面板与归档
// 才能按同一行对上「从哪来、从哪出去」。
func TestRequestLogRecordsIngressAndEgressIP(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"))
	// 默认关来源记录（隐私开关），这里显式打开。
	env.handler.cfg.Live = livecfg.New(livecfg.Snapshot{RecordClientInfo: true})
	// 127.0.0.1 在任何平台都可绑，又能连到 httptest 的假上游：既验证出口
	// 被写进账本，又不会走「绑定失败回落直连」的旁路。
	env.upstream.SetEgress(upstream.EgressConfig{Mode: "local", LocalIPs: []string{"127.0.0.1"}}, env.pool.UIDs())

	req, err := http.NewRequest(http.MethodPost, env.gateway.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"raccoon-8c4485","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	// 客户端自带的第一段是伪造值：只能取反代追加的末段（198.51.100.9）。
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 198.51.100.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	ev := waitEvent(t, env.reqLog)
	if ev.ClientIP != "198.51.100.9" {
		t.Fatalf("client_ip = %q，期望入口 IP 198.51.100.9", ev.ClientIP)
	}
	if ev.EgressIP != "127.0.0.1" {
		t.Fatalf("egress_ip = %q，期望绑定的出口 127.0.0.1", ev.EgressIP)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"egress_ip":"127.0.0.1"`) {
		t.Fatalf("归档 JSON 缺 egress_ip 字段: %s", raw)
	}
}

// TestImageEndpointIgnoresModelName 守「按端点路由，model 随便填」。
//
// 上游 /images/gen 完全忽略 model（2026-10-26 真号实测：gpt-image-2、gpt-image-2.5
// 和捏造名都 200，image_tokens 一模一样），所以网关也不做任何模型名校验：只要请求
// 进了 /v1/images/* 就当生图。空串、别名、对话模型名、随手编的名字必须走同一条通道；
// 同时 model 不能转发给上游——透传 dall-e-3 这类名字曾让 LiteLLM 报
// "No fallback model group found"，等于白扣一次额度。
func TestImageEndpointIgnoresModelName(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	for _, model := range []string{"", "gpt-image-1", "dall-e-3", "raccoon-8c4485", "totally-made-up-xyz", "GPT-Image-2.5"} {
		body := map[string]any{"prompt": "一只戴帽子的橘猫", "size": "1024x1024"}
		if model != "" {
			body["model"] = model
		}
		resp, raw := postImage(t, env.gateway.URL, body)
		if resp.StatusCode != 200 {
			t.Fatalf("model=%q 应当出图，得到 HTTP %d: %s", model, resp.StatusCode, raw)
		}
		env.imageMu.Lock()
		sent := append([]byte(nil), env.imageBody...)
		env.imageMu.Unlock()
		var payload map[string]any
		if err := json.Unmarshal(sent, &payload); err != nil {
			t.Fatalf("model=%q 时上游收到的不是 JSON: %v (%s)", model, err, sent)
		}
		if _, ok := payload["model"]; ok {
			t.Fatalf("model=%q 被转发给上游了: %s", model, sent)
		}
	}
}

// TestImageEditsIgnoresModelName 是同一口径的改图面：multipart 里的 model 同样只是
// 标签，既不校验也不转发（上游 edits 也不读它）。
func TestImageEditsIgnoresModelName(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "把背景换成雪山")
	_ = mw.WriteField("model", "some-unknown-image-model")
	_ = mw.WriteField("image", pngB64("one"))
	_ = mw.Close()

	resp, err := http.Post(env.gateway.URL+"/v1/images/edits", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("任意 model 名都该改图成功，得到 %d: %s", resp.StatusCode, body)
	}
	if env.editFileCount != 1 {
		t.Fatalf("应当转成 1 个文件发给上游，实际 %d", env.editFileCount)
	}
	if env.editHasModel {
		t.Fatal("model 不该出现在发给上游的 multipart 里")
	}
}

// ---------------------------------------------------------------------------
// 流终态与流内错误契约（chat-adapter 的硬红线）

// sseNoFinish 模拟「上游说完半句就收流」：正文帧 + [DONE]，但没有 finish_reason。
func sseNoFinish(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"半句话"},"finish_reason":null}]}`+"\n\n")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// TestStreamInterruptedWithoutFinish 守「没有 finish_reason 就不算成功」。
//
// 以前网关会把 EOF/[DONE] 当成正常结束、补一个 stop：客户端把半截答案当完整
// 回复写进上下文，工具参数里的半截 JSON 还会被真的执行。现在必须发一帧
// stream_interrupted 再收流，且**不能**出现任何 finish_reason。
func TestStreamInterruptedWithoutFinish(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) { sseNoFinish(w) })
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("流已开始，HTTP 应为 200，得到 %d", resp.StatusCode)
	}
	sawErr, sawDone := false, false
	for _, f := range readSSE(t, resp) {
		if f[1] == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("坏帧: %s", f[1])
		}
		if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
			choice := choices[0].(map[string]any)
			if finish, ok := choice["finish_reason"].(string); ok && finish != "" {
				t.Fatalf("截断流不能出现 finish_reason=%q（伪造 stop 会让半截内容变完整）", finish)
			}
		}
		if e, ok := chunk["error"].(map[string]any); ok {
			sawErr = true
			if e["code"] != "stream_interrupted" {
				t.Fatalf("error.code = %v，期望 stream_interrupted", e["code"])
			}
			assertPublicErrorKeys(t, e)
		}
	}
	if !sawErr {
		t.Fatal("截断流应当发一帧 stream_interrupted")
	}
	if !sawDone {
		t.Fatal("错误帧之后应补 [DONE]")
	}
}

// TestNonStreamInterruptedIs502 是非流式的同一口径：聚合结果没有 finish_reason
// 时不能回一份「看起来完整」的 JSON。
func TestNonStreamInterruptedIs502(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) { sseNoFinish(w) })
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP = %d，期望 502", resp.StatusCode)
	}
	obj := readJSON(t, resp)
	e, _ := obj["error"].(map[string]any)
	if e["code"] != "stream_interrupted" {
		t.Fatalf("error.code = %v", e["code"])
	}
	assertPublicErrorKeys(t, e)
}

// TestStreamErrorFrameIsPublicShape 守「流内错误帧只允许四键、且不泄露上游原文」。
//
// 上游的 429 信封里带 details（含 retry after、内部文案）。以前网关把整个
// Raw 塞进 detail 字段、type 写成非标准的 proxy_error，还把这条流记成成功。
func TestStreamErrorFrameIsPublicShape(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"开头"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"code":200103,"message":"limiter_request_error","details":"request exceed max time, retry after:0s"}`+"\n\n")
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw := ""
	sawErr := false
	for _, f := range readSSE(t, resp) {
		raw += f[1] + "\n"
		if f[1] == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("坏帧: %s", f[1])
		}
		e, ok := chunk["error"].(map[string]any)
		if !ok {
			continue
		}
		sawErr = true
		assertPublicErrorKeys(t, e)
		if e["code"] != "rate_limit_exceeded" {
			t.Fatalf("error.code = %v，期望 rate_limit_exceeded", e["code"])
		}
	}
	if !sawErr {
		t.Fatal("上游流内报错时应当发 error 帧")
	}
	for _, banned := range []string{"limiter_request_error", "retry after", "details", "200103"} {
		if strings.Contains(raw, banned) {
			t.Fatalf("错误帧泄露了上游原文 %q:\n%s", banned, raw)
		}
	}
	// 流内错误不是成功：账号必须记一次失败（这里按限流进冷却）。
	if got := env.pool.Counts().Cooling; got == 0 {
		t.Fatal("流内 429 应当让账号进入冷却，而不是记成功")
	}
}

// TestSmallMaxTokensResponseMatchesRequest 守「输出输入对上」：客户端
// max_tokens=1 时上游回 200 + 空正文 + finish_reason=length + usage
// completion_tokens=1（真实上游形状）。网关必须原样回 200（不是 400
// reasoning_exhausted），completion_tokens 等于客户端请求的 max_tokens。
func TestSmallMaxTokensResponseMatchesRequest(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []float64
			env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var req struct {
					MaxTokens int `json:"max_tokens"`
				}
				_ = json.Unmarshal(raw, &req)
				mu.Lock()
				seen = append(seen, float64(req.MaxTokens))
				mu.Unlock()
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`+"\n\n")
					fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`+"\n\n")
					fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13,"completion_tokens_details":{"reasoning_tokens":1}}}`+"\n\n")
					fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				// 非流式走 v1，上游回普通 JSON（不是 SSE），与线上一致。
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				fmt.Fprint(w, `{"id":"c1","object":"chat.completion","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13,"completion_tokens_details":{"reasoning_tokens":1}}}`)
			}, "1001")

			resp := env.post(t, "/v1/chat/completions", map[string]any{
				"model": "raccoon-8c4485", "max_tokens": 1, "stream": stream,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("应当原样回 200，实际 HTTP %d: %s", resp.StatusCode, raw)
			}
			if stream {
				sawFinish := false
				for _, f := range readSSE(t, resp) {
					if f[1] == "[DONE]" {
						continue
					}
					var chunk map[string]any
					if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
						t.Fatalf("坏帧: %s", f[1])
					}
					if _, ok := chunk["error"]; ok {
						t.Fatalf("不该把合法的小额度响应改写成错误: %s", f[1])
					}
					choices, _ := chunk["choices"].([]any)
					if len(choices) > 0 {
						if finish, _ := choices[0].(map[string]any)["finish_reason"].(string); finish == "length" {
							sawFinish = true
							usage, _ := chunk["usage"].(map[string]any)
							if usage == nil || usage["completion_tokens"] != float64(1) {
								t.Fatalf("finish 帧 usage 应为 completion_tokens=1，得到 %v", chunk["usage"])
							}
						}
					}
				}
				if !sawFinish {
					t.Fatal("流应以 finish_reason=length 正常收尾")
				}
			} else {
				obj := readJSON(t, resp)
				choices, _ := obj["choices"].([]any)
				if len(choices) == 0 {
					t.Fatalf("choices 为空: %v", obj)
				}
				if finish, _ := choices[0].(map[string]any)["finish_reason"].(string); finish != "length" {
					t.Fatalf("finish_reason = %v, want length", choices[0].(map[string]any)["finish_reason"])
				}
				usage, _ := obj["usage"].(map[string]any)
				if usage == nil || usage["completion_tokens"] != float64(1) {
					t.Fatalf("usage.completion_tokens 应为 1，得到 %v", obj["usage"])
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 1 || seen[0] != 1 {
				t.Fatalf("上游只该收到 1 次 max_tokens=1，实际 %v", seen)
			}
		})
	}
}

// TestChatRoutesAroundLowCreditAccounts 守「残值号不被大请求打死」：
// 余额只剩 10 分的号遇到预估消耗远超余额的请求时跳过，让余额富足的号承接；
// 小额请求（预估 3 分）仍然会轮转到它，积分耗尽前继续发挥。
func TestChatRoutesAroundLowCreditAccounts(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")
	env.pool.NoteCredits("1001", 10)
	env.pool.Update("1001", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	env.pool.NoteCredits("1002", 5000)
	env.pool.Update("1002", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })

	takeSeen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
	send := func(content string) {
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "max_completion_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		})
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
		}
		_ = readJSON(t, resp)
	}

	// 大请求（6 万中文字 ≈ 30 分 + 余量）：10 分的号付不起，必须直接落到 1002。
	send(strings.Repeat("测", 60000))
	for _, auth := range takeSeen() {
		if auth != "Bearer tok-1002" {
			t.Fatalf("大请求不该落到余额 10 分的号上: %s", auth)
		}
	}

	// 小额请求：预估 3 分 <= 10 分，轮转应当同时用到 1001 与 1002。
	used := map[string]bool{}
	for i := 0; i < 4; i++ {
		send("hi")
		for _, auth := range takeSeen() {
			used[auth] = true
		}
	}
	if !used["Bearer tok-1001"] || !used["Bearer tok-1002"] {
		t.Fatalf("小额请求应继续用残值号 1001 与 1002，实际: %v", used)
	}
}

// TestStreamingSkipsSubFloorBalanceAccounts 守「流式不把残值号当首选」：
// 实测上游 v2 流式有最低余额门槛（余额 15/88/99 的号连 9 token prompt 也
// 回 1000007，x0 限免模型一样；余额 1239 正常）。流式选号必须按 100 分门槛
// 过滤，否则残值号会连续撞 1000007 把换号预算耗光（连打 3 个残值号后 429）。
// 非流式（v1）没有这道门槛，同样的小请求仍可落到残值号上。
func TestStreamingSkipsSubFloorBalanceAccounts(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")
	// 1001：99 分（低于流式门槛）；1002：5000 分。
	env.pool.NoteCredits("1001", 99)
	env.pool.Update("1001", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	env.pool.NoteCredits("1002", 5000)
	env.pool.Update("1002", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	takeSeen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}

	// 流式小请求：99 分 < 100 门槛 → 必须落到 1002。
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true, "max_completion_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	for _, auth := range takeSeen() {
		if auth != "Bearer tok-1002" {
			t.Fatalf("流式请求不该落到余额 99 分的号上: %s", auth)
		}
	}

	// 非流式小请求：无流式门槛，预估 3 分 <= 99 → 轮转仍会用到 1001。
	used := map[string]bool{}
	for i := 0; i < 2; i++ {
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "max_completion_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
		}
		_ = readJSON(t, resp)
		for _, auth := range takeSeen() {
			used[auth] = true
		}
	}
	if !used["Bearer tok-1001"] {
		t.Fatalf("非流式小请求应继续用 99 分残值号，实际: %v", used)
	}
}

// TestResidualPlanLimitUsesShortCooldown 守「残值号遇 1000007 不再锁 12h」：
// 余额 95 分的号触发 plan_limit 只进 5 分钟短冷却（plan_low），本次请求换到
// 余额富足的号成功返回。
func TestResidualPlanLimitUsesShortCooldown(t *testing.T) {
	var mu sync.Mutex
	var first = true
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isFirst := first
		first = false
		mu.Unlock()
		if isFirst {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":1000007,"message":"积分余额不足，请充值后重试","param":null,"type":"invalid_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")
	env.pool.NoteCredits("1001", 95)
	env.pool.Update("1001", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	env.pool.NoteCredits("1002", 5000)
	env.pool.Update("1002", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "max_completion_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("换号后应成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readJSON(t, resp)
	st, _ := env.pool.Get("1001")
	if st.CooldownKind != "plan_low" {
		t.Fatalf("残值号 plan_limit 应进 plan_low 短冷却，得到 %q（note=%q）", st.CooldownKind, st.CooldownNote)
	}
	rest := st.CooldownUntil - time.Now().Unix()
	if rest <= 0 || rest > 310 {
		t.Fatalf("短冷却应约 5 分钟，实际剩 %ds", rest)
	}
	if st.PlanBaseline != 0 {
		t.Fatalf("短冷却不该记 12h 冷却的余额基线: %+v", st)
	}
	if st.Credits != 95 {
		t.Fatalf("余额快照应保持 95: %d", st.Credits)
	}
}

// TestNoAffordableAccountFailsFastWithoutCoolingOrUpstreamCall 守「轮换前先判别」：
// 池里只剩已知余额不足的可用号时，选号阶段就判出 ErrInsufficientCredits，直接
// 429 insufficient_quota；不再退回不限余额拿残值号去撞上游 1000007（那会逐个
// 冷却账号、逐个失败）。账号不被冷却、不计失败，上游零调用。
func TestNoAffordableAccountFailsFastWithoutCoolingOrUpstreamCall(t *testing.T) {
	var mu sync.Mutex
	upstreamCalls := 0
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamCalls++
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")
	env.pool.NoteCredits("1001", 15)
	env.pool.Update("1001", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	env.pool.NoteCredits("1002", 99)
	env.pool.Update("1002", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	calls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return upstreamCalls
	}
	assertNoSideEffect := func(wantCredits map[string]int64) {
		t.Helper()
		if got := calls(); got != 0 {
			t.Fatalf("已知付不起时不该打上游，实际调用了 %d 次", got)
		}
		for _, uid := range []string{"1001", "1002"} {
			st, _ := env.pool.Get(uid)
			if st.CooldownKind != "" || st.CooldownUntil != 0 || st.Fail != 0 || st.FailCount != 0 {
				t.Fatalf("提前判别失败不该冷却/记失败 uid=%s: %+v", uid, st)
			}
			if st.Credits != wantCredits[uid] {
				t.Fatalf("uid=%s 余额快照应保持 %d: %+v", uid, wantCredits[uid], st)
			}
		}
	}

	// 流式门槛 100：99 分也付不起 → 直接 429，两个残值号都不被碰。
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true, "max_completion_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("流式无付得起的号应 429，HTTP %d: %s", resp.StatusCode, raw)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("错误体不是 JSON: %s", raw)
	}
	e, _ := obj["error"].(map[string]any)
	assertPublicErrorKeys(t, e)
	if e["code"] != "insufficient_quota" || e["type"] != "rate_limit_error" {
		t.Fatalf("错误体应为 insufficient_quota / rate_limit_error: %v", e)
	}
	assertNoSideEffect(map[string]int64{"1001": 15, "1002": 99})

	// 非流式大请求（约 11 万分，超过 99 分余额）：同样选号阶段 429，不打上游。
	resp = env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "max_completion_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 600000)}},
	})
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("非流式无付得起的号应 429，HTTP %d: %s", resp.StatusCode, raw)
	}
	assertNoSideEffect(map[string]int64{"1001": 15, "1002": 99})
}

// TestResidualPlanLimitNotRetriedAfterCooldown 守「同一个残值号不会反复冷却、
// 反复失败」：95 分的号在小请求上撞 1000007 后进 5 分钟短冷却并记下 PlanCap=2；
// 短冷却到期、余额刷新仍为同值 95 时，同样的请求直接绕过它交给富余号，
// 不再把它打一次上游、再冷却一轮。
func TestResidualPlanLimitNotRetriedAfterCooldown(t *testing.T) {
	var mu sync.Mutex
	hits1001, hits1002 := 0, 0
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		if auth == "Bearer tok-1001" {
			hits1001++
		} else if auth == "Bearer tok-1002" {
			hits1002++
		}
		mu.Unlock()
		if auth == "Bearer tok-1001" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":1000007,"message":"积分余额不足，请充值后重试","param":null,"type":"invalid_request_error"}}`))
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}, "1001", "1002")
	env.pool.NoteCredits("1001", 95)
	env.pool.Update("1001", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	env.pool.NoteCredits("1002", 5000)
	env.pool.Update("1002", func(st *pool.State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	hits := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return hits1001, hits1002
	}
	send := func() {
		t.Helper()
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "max_completion_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("应换到富余号成功，HTTP %d: %s", resp.StatusCode, raw)
		}
		_ = readJSON(t, resp)
	}

	send()
	if h1, h2 := hits(); h1 != 1 || h2 != 1 {
		t.Fatalf("首次请求应先在 1001 撞 1000007 再换 1002 成功，命中 %d/%d", h1, h2)
	}
	st, _ := env.pool.Get("1001")
	if st.CooldownKind != "plan_low" || st.PlanCap != 2 {
		t.Fatalf("撞 1000007 后应进 plan_low 且记 PlanCap=2: %+v", st)
	}
	// 模拟短冷却到期 + 定期余额刷新返回同值 95（余额没涨，不应清上限）。
	env.pool.Update("1001", func(st *pool.State) {
		st.CooldownUntil, st.CooldownKind, st.CooldownNote = 0, "", ""
	})
	env.pool.NoteCredits("1001", 95)
	send()
	if h1, h2 := hits(); h1 != 1 || h2 != 2 {
		t.Fatalf("第二次请求应直接绕过受限残值号落到 1002，命中 1001=%d 1002=%d", h1, h2)
	}
	st, _ = env.pool.Get("1001")
	if st.CooldownKind != "" || st.FailCount != 1 {
		t.Fatalf("受限残值号不该被再次冷却/记失败: %+v", st)
	}
}

// TestMaxCompletionTokensTakesEffectAcrossEntrypoints 守「max_completion_tokens
// 也生效」：OpenAI 新客户端用 max_completion_tokens 而不是 max_tokens。
//   - chat 入口：原样透传（上游实测两种字段等价、同时出现时 mct 优先）；
//   - messages / responses 入口：标准字段缺席时把 max_completion_tokens 折成
//     出站的 max_tokens，标准字段存在时仍以标准字段为准。
func TestMaxCompletionTokensTakesEffectAcrossEntrypoints(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		body    map[string]any
		want    float64 // 上游收到的 max_tokens 值；0 = 不该出现
		wantMCT float64 // 上游收到的 max_completion_tokens 值；0 = 不该出现
	}{
		{
			name: "chat 透传 mct",
			path: "/v1/chat/completions",
			body: map[string]any{"model": "raccoon-8c4485", "max_completion_tokens": 1,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			wantMCT: 1,
		},
		{
			name: "chat 两种都给时原样透传",
			path: "/v1/chat/completions",
			body: map[string]any{"model": "raccoon-8c4485", "max_tokens": 100, "max_completion_tokens": 1,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			want: 100, wantMCT: 1,
		},
		{
			name: "messages 兼容 mct",
			path: "/v1/messages",
			body: map[string]any{"model": "raccoon-8c4485", "max_completion_tokens": 1,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			want: 1,
		},
		{
			name: "messages 标准字段优先",
			path: "/v1/messages",
			body: map[string]any{"model": "raccoon-8c4485", "max_tokens": 64, "max_completion_tokens": 1,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			want: 64,
		},
		{
			name: "responses 兼容 mct",
			path: "/v1/responses",
			body: map[string]any{"model": "raccoon-8c4485", "max_completion_tokens": 1, "input": "hi"},
			want: 1,
		},
		{
			name: "responses 标准字段优先",
			path: "/v1/responses",
			body: map[string]any{"model": "raccoon-8c4485", "max_output_tokens": 32, "max_completion_tokens": 1, "input": "hi"},
			want: 32,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got map[string]any
			env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var obj map[string]any
				_ = json.Unmarshal(raw, &obj)
				mu.Lock()
				got = obj
				mu.Unlock()
				sseChat("raccoon-8c4485", "ok")(w, r)
			}, "1001")

			resp := env.post(t, tc.path, tc.body)
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			mu.Lock()
			defer mu.Unlock()
			v, _ := got["max_tokens"].(float64)
			if v != tc.want {
				t.Fatalf("出站 max_tokens = %v, want %v（body=%v）", got["max_tokens"], tc.want, got)
			}
			mv, _ := got["max_completion_tokens"].(float64)
			if mv != tc.wantMCT {
				t.Fatalf("出站 max_completion_tokens = %v, want %v（body=%v）", got["max_completion_tokens"], tc.wantMCT, got)
			}
		})
	}
}

// TestReasoningOnlyStreamFinishesNormally 守「思考吃光额度不伪造错误」：
// 上游思考帧之后给 finish_reason=length，网关原样收尾，不能补 error 帧。
func TestReasoningOnlyStreamFinishesNormally(t *testing.T) {
	env := setupEnv(t, sseReasoningBudget("raccoon-8c4485"))
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true, "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	sawFinish := false
	for _, f := range readSSE(t, resp) {
		if f[1] == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(f[1]), &chunk); err != nil {
			t.Fatalf("坏帧: %s", f[1])
		}
		if _, ok := chunk["error"]; ok {
			t.Fatalf("不该有错误帧: %s", f[1])
		}
		if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
			if finish, _ := choices[0].(map[string]any)["finish_reason"].(string); finish == "length" {
				sawFinish = true
			}
		}
	}
	if !sawFinish {
		t.Fatal("流应以 finish_reason=length 收尾")
	}
}

// assertPublicErrorKeys 断言公开错误体恰好四键。
func assertPublicErrorKeys(t *testing.T, e map[string]any) {
	t.Helper()
	if len(e) != 4 {
		t.Fatalf("公开错误只允许 4 个键，得到 %d 个: %v", len(e), e)
	}
	for _, k := range []string{"message", "type", "param", "code"} {
		if _, ok := e[k]; !ok {
			t.Fatalf("缺少 %q: %v", k, e)
		}
	}
}

// TestErrorBodyDoesNotLeakUpstreamText 守「错误不回显客户端，明细只留服务端」。
//
// 上游 500 的正文里可能有内部域名、账号、请求 ID、半截报文。公开体只能是网关
// 自己写的固定文案；原文必须留在服务端——账号 last_error（面板看得到）+ 日志。
func TestErrorBodyDoesNotLeakUpstreamText(t *testing.T) {
	const secret = "INTERNAL-SECRET-9f3a"
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 500, map[string]any{"error": map[string]any{
			"message": secret + " at http://10.0.0.7/admin?token=abc", "code": "internal",
		}})
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP = %d: %s", resp.StatusCode, raw)
	}
	for _, banned := range []string{secret, "10.0.0.7", "token=abc"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("公开错误回显了上游内容 %q：%s", banned, raw)
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("错误体不是 JSON: %s", raw)
	}
	e, _ := obj["error"].(map[string]any)
	if e["message"] != "上游返回错误，请稍后重试" {
		t.Fatalf("公开 message 应是固定文案，得到 %v", e["message"])
	}
	// 服务端必须留下原文：面板的账号 last_error 靠它排障。
	found := false
	for _, it := range env.pool.List() {
		if strings.Contains(it.LastError, secret) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("上游原文应当留在账号 last_error 里，实际 %+v", env.pool.List())
	}
}

// TestSessionDeadIs503 守「上游账号登录态失效」的状态码语义。
//
// 回 401 等于告诉客户端「你的 API key 错了」，它会去换 key / 重新认证；真正
// 要动的是网关侧的账号池。503 才是「服务端暂不可用」。
func TestSessionDeadIs503(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, map[string]any{"error": map[string]any{
			"message": "token expired", "code": "401",
		}})
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("HTTP = %d，期望 503：%s", resp.StatusCode, raw)
	}
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	e, _ := obj["error"].(map[string]any)
	if e["code"] != "account_session_expired" {
		t.Fatalf("error.code = %v", e["code"])
	}
}

// TestTruncatedNonStreamRetriesOnce 守「截断只换一次号」。
//
// 那次被截断的生成上游已经扣过费；重试是**新的真实生成**，要再扣一次。
// 上游系统性截断时按 MaxRotate 打满等于 3 倍成本换同一个失败，所以上限是 1。
func TestTruncatedNonStreamRetriesOnce(t *testing.T) {
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) { sseNoFinish(w) }, "1001", "1002", "1003")
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP = %d：%s", resp.StatusCode, raw)
	}
	if got := env.chatHits.Load(); got != 2 {
		t.Fatalf("截断应当只重试一次（共 2 次上游调用），实际 %d 次：每次重试都要计费", got)
	}
}

// TestNonstreamViaStreamAggregatesUpstreamSSE 守「非流式改走上游流式并聚合」：
//
// 名单里的模型收到 stream=false 的请求时，网关要改发上游 v2 SSE（body 里
// stream 置 true），把流式帧聚合成普通 chat.completion JSON 回给客户端；
// 客户端侧协议不变（object=chat.completion、model 回显、usage 正确），
// 选号/预算按 v2 流式口径走（V2 预算被按真实 total 扣减）。
func TestNonstreamViaStreamAggregatesUpstreamSSE(t *testing.T) {
	var mu sync.Mutex
	var gotPath string
	var gotStream bool
	var gotModel string
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		gotPath = r.URL.Path
		gotStream, _ = p["stream"].(bool)
		gotModel, _ = p["model"].(string)
		mu.Unlock()
		sseChat("raccoon-8c4485", "你好", "，世界")(w, r)
	})
	env.pool.Configure(func(c *pool.Config) {
		c.V2TokensPerMin = 100000
		c.V2BudgetReject = true
	})
	env.handler.cfg.Live.Store(livecfg.Snapshot{NonstreamViaStream: []string{"raccoon-8c4485"}})

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if obj["object"] != "chat.completion" {
		t.Fatalf("客户端仍应收到非流式 chat.completion，得到 object=%v", obj["object"])
	}
	choices := obj["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好，世界" {
		t.Fatalf("聚合正文 = %q", msg["content"])
	}
	if obj["model"] != "raccoon-8c4485" {
		t.Fatalf("model 应回显客户端模型名，得到 %v", obj["model"])
	}
	if usage := obj["usage"].(map[string]any); usage["total_tokens"].(float64) != 19 {
		t.Fatalf("usage = %v", usage)
	}
	mu.Lock()
	defer mu.Unlock()
	if env.chatV2Hits.Load() != 1 || env.chatV1Hits.Load() != 0 {
		t.Fatalf("改走流式后应只打 v2：v1=%d v2=%d", env.chatV1Hits.Load(), env.chatV2Hits.Load())
	}
	if !strings.Contains(gotPath, "/llm/v2/") {
		t.Fatalf("上游路径应为 v2，得到 %q", gotPath)
	}
	if !gotStream {
		t.Fatal("发往上游的 body 应把 stream 置为 true")
	}
	if gotModel != "raccoon-8c4485" {
		t.Fatalf("发往上游的 model 应解析为上游 id，得到 %q", gotModel)
	}
	// 非流式改走上游流式打的是 v2 流式面，但 v2 token 预算只针对客户端流式
	// 请求：不判定、不扣减，桶应保持满桶（否则非流式主流量把预算打穿、
	// 连带把流式请求 429 掉）。
	if avail := env.pool.V2Avail("1001"); avail != 100000 {
		t.Fatalf("非流式改走上游流式不应扣减 v2 预算，剩余 %v（期望满桶 100000）", avail)
	}
}

// TestNonstreamViaStreamNotBlockedByV2Budget 守「v2 token 预算只针对流式」：
// 非流式改走上游流式（nonstream_via_stream）虽打 v2 流式面，但不当流式请求
// 对待——全池 v2 预算已被流式打穿、流式已被 429 时，同模型的非流式仍应正常
// 返回，且不扣减预算（2026-12-16 23:28 线上实测：sn-minimax-m4 的 248 条
// 非流式被 v2_budget 429，而它正是 nonstream_via_stream 名单里的模型）。
func TestNonstreamViaStreamNotBlockedByV2Budget(t *testing.T) {
	env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
	env.pool.Configure(func(c *pool.Config) {
		c.V2TokensPerMin = 5 // sseChat 回报 total_tokens=19，一次流式就透支
		c.V2BudgetReject = true
	})
	env.handler.cfg.Live.Store(livecfg.Snapshot{NonstreamViaStream: []string{"raccoon-8c4485"}})

	streamReq := map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	resp := env.post(t, "/v1/chat/completions", streamReq)
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("首次流式应成功，HTTP %d: %s", resp.StatusCode, raw)
	}
	_ = readSSE(t, resp)
	if avail := env.pool.V2Avail("1001"); avail > 0 {
		t.Fatalf("按真实 usage(19) 对齐后预算应透支，avail=%v", avail)
	}
	// 第二次流式：全池预算耗尽且 reject=true -> 429（流式仍受预算约束）。
	resp = env.post(t, "/v1/chat/completions", streamReq)
	if resp.StatusCode != http.StatusTooManyRequests {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("预算耗尽后流式应 429，实际 HTTP %d: %s", resp.StatusCode, raw)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if st := env.pool.V2Budget(); st.Rejections != 1 {
		t.Fatalf("只有流式应计入预算拒绝，stats=%+v", st)
	}
	availBefore := env.pool.V2Avail("1001")

	// 同一模型同一时刻的非流式（改走上游流式）：不应被 v2 预算拒绝，也不扣预算。
	plain := map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	for i := 0; i < 2; i++ {
		resp = env.post(t, "/v1/chat/completions", plain)
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("第 %d 次非流式不应被 v2 预算挡下，HTTP %d: %s", i+1, resp.StatusCode, raw)
		}
		obj := readJSON(t, resp)
		if obj["object"] != "chat.completion" {
			t.Fatalf("非流式应返回 chat.completion，得到 %v", obj["object"])
		}
	}
	// 预算桶不因非流式扣减（按秒回填极小，只允许不变/略增，绝不能再被拉低）。
	if avail := env.pool.V2Avail("1001"); avail < availBefore {
		t.Fatalf("非流式不应扣减 v2 预算：avail %v -> %v", availBefore, avail)
	}
	if st := env.pool.V2Budget(); st.Rejections != 1 {
		t.Fatalf("非流式不应计入预算拒绝，stats=%+v", st)
	}
}

// TestNonstreamViaStreamOffByDefault 守默认关闭：名单为空时非流式仍走 v1
// 普通 JSON（不进 v2 风控面、不扣积分），行为与改造前一致。
func TestNonstreamViaStreamOffByDefault(t *testing.T) {
	var mu sync.Mutex
	var gotPath string
	var gotStream bool
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		mu.Lock()
		gotPath = r.URL.Path
		gotStream, _ = p["stream"].(bool)
		mu.Unlock()
		writeJSON(w, 200, map[string]any{
			"id": "chatcmpl-json", "object": "chat.completion", "created": 1, "model": "raccoon-8c4485",
			"choices": []any{map[string]any{"index": 0,
				"message":       map[string]any{"role": "assistant", "content": "直接 JSON"},
				"finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
		})
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	if obj["object"] != "chat.completion" {
		t.Fatalf("object = %v", obj["object"])
	}
	mu.Lock()
	defer mu.Unlock()
	if env.chatV1Hits.Load() != 1 || env.chatV2Hits.Load() != 0 {
		t.Fatalf("默认应仍走 v1：v1=%d v2=%d", env.chatV1Hits.Load(), env.chatV2Hits.Load())
	}
	if strings.Contains(gotPath, "/llm/v2/") || gotStream {
		t.Fatalf("默认不应改走 v2 流式：path=%q stream=%v", gotPath, gotStream)
	}
}

// TestPrefillHeartbeatKeepsClientAlive 验证：上游 prefill 慢（首帧晚于心跳起点）
// 时，客户端先收到 ": keep-alive" 注释帧而不是一直空等（经 new-api 不再被掐）。
func TestPrefillHeartbeatKeepsClientAlive(t *testing.T) {
	release := make(chan struct{})
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		sseChat("raccoon-8c4485", "你")(w, r)
	})
	env.handler.cfg.PrefillHeartbeat = 200 * time.Millisecond

	req, _ := http.NewRequest("POST", env.gateway.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"raccoon-8c4485","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.gateway.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read first line: %v", err)
	}
	if !strings.HasPrefix(line, ": keep-alive") {
		t.Fatalf("first line = %q, want keep-alive comment", line)
	}
	// 放行上游，读余下流：内容必须完整到达。
	close(release)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	if !strings.Contains(string(rest), `"finish_reason":"stop"`) {
		t.Fatalf("stream incomplete: %s", rest)
	}
	if strings.Contains(string(rest), "error") {
		t.Fatalf("unexpected error frame: %s", rest)
	}
}

// TestChatNormalizesKimiSamplingParamsBeforeUpstream 验证：出站前按模型约束
// 修正 Kimi 的 top_p/罚则（上游直接收到合法值，不再 400 往返）。
func TestChatNormalizesKimiSamplingParamsBeforeUpstream(t *testing.T) {
	var gotBody map[string]any
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		writeJSON(w, 200, map[string]any{
			"id": "chatcmpl-x", "object": "chat.completion", "created": 1, "model": "sn-kimi-k3-1-pro",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "好"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
		})
	})
	env.catalogOverride = func(w http.ResponseWriter, r *http.Request) bool {
		writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"categories": []any{
			map[string]any{"type": "对话", "models": []any{
				map[string]any{"name": "sn-kimi-k3-1-pro", "description": "Kimi", "visible": true,
					"context_window": 128000, "max_tokens": 32000, "billing_multiplier": 1.0},
			}},
		}}})
		return true
	}
	req, _ := http.NewRequest("POST", env.gateway.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"sn-kimi-k3-1-pro","messages":[{"role":"user","content":"hi"}],"top_p":1,"presence_penalty":0.5,"frequency_penalty":0.5}`))
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.gateway.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, b)
	}
	for key, want := range map[string]float64{"top_p": 0.95, "presence_penalty": 0, "frequency_penalty": 0} {
		got, _ := gotBody[key].(float64)
		if got != want {
			t.Fatalf("upstream got %s=%v, want %v (body=%v)", key, got, want, gotBody)
		}
	}
}
