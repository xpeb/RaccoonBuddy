package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/usage"
)

// sseWithUsage 返回一段带指定 usage 的 OpenAI SSE（末帧把 usage 挂在 finish 帧）。
func sseWithUsage(model, text string, usage map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n", model, text)
		last, _ := json.Marshal(map[string]any{
			"id": "c1", "object": "chat.completion.chunk", "created": 1, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   usage,
		})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", last)
	}
}

// TestRequestLogAndUsageRecordCacheTokens 守前缀缓存进入请求账本与用量汇总。
func TestRequestLogAndUsageRecordCacheTokens(t *testing.T) {
	env := setupEnv(t, sseWithUsage("raccoon-8c4485", "ok", map[string]any{
		"prompt_tokens": 1000, "completion_tokens": 10, "total_tokens": 1010,
		// 真实命中在嵌套字段，顶层兼容别名是 0：取最大值，不能被 0 带偏。
		"prompt_tokens_details": map[string]any{"cached_tokens": 640},
		"cached_tokens":         0,
	}))
	rec := usage.New("")
	env.handler.cfg.Usage = rec

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("读流失败: %v", err)
	}

	ev := waitEvent(t, env.reqLog)
	if ev.CacheHitTokens != 640 || ev.CacheMissTokens != 360 {
		t.Fatalf("请求账本缓存字段 = %d/%d，期望 640/360", ev.CacheHitTokens, ev.CacheMissTokens)
	}
	m := env.reqLog.Metrics()
	if m.CacheHitTokens != 640 || m.CacheMissTokens != 360 || m.CacheHitRate != 64 {
		t.Fatalf("请求指标缓存 = %+v", m)
	}

	snap := rec.Snapshot()
	life := snap.Lifetime
	if life.CacheHitTokens != 640 || life.CacheMissTokens != 360 || life.CacheHitRate != 64 {
		t.Fatalf("用量 lifetime 缓存 = %+v", life)
	}
	if len(snap.Accounts) != 1 || snap.Accounts[0].CacheHitRate != 64 || snap.Accounts[0].CacheHitTokens != 640 {
		t.Fatalf("用量 account 缓存 = %+v", snap.Accounts)
	}
	if len(snap.Days) != 1 || snap.Days[0].CacheHitTokens != 640 || snap.Days[0].CacheMissTokens != 360 {
		t.Fatalf("用量 day 缓存 = %+v", snap.Days)
	}
}

// TestRequestLogAssumesMissWhenCacheFieldMissing 守「上游只报命中、不报 0」时
// 也不能把缓存率抬成 100%：没给缓存维度的文本请求按整段未命中进分母。
func TestRequestLogAssumesMissWhenCacheFieldMissing(t *testing.T) {
	env := setupEnv(t, sseWithUsage("raccoon-8c4485", "ok", map[string]any{
		"prompt_tokens": 300, "completion_tokens": 5, "total_tokens": 305,
	}))
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	_, _ = io.Copy(io.Discard, resp.Body)
	ev := waitEvent(t, env.reqLog)
	if ev.CacheHitTokens != 0 || ev.CacheMissTokens != 300 {
		t.Fatalf("缺缓存字段应整段记未命中，实际 %d/%d", ev.CacheHitTokens, ev.CacheMissTokens)
	}
}

// TestMessagesAndResponsesExposeCacheTokens 守 Anthropic / Responses 出口的缓存字段透传。
//
// 这两个字段是客户端算钱的唯一依据（缓存读取按折扣计价）；旧实现里
// Anthropic 只转 input/output、Responses 把 cached_tokens 写死 0。
func TestMessagesAndResponsesExposeCacheTokens(t *testing.T) {
	usageMap := map[string]any{
		"prompt_tokens": 2025, "completion_tokens": 8, "total_tokens": 2033,
		"prompt_cache_hit_tokens": 1792,
		"cached_tokens":           0, // 兼容别名 0 不能盖住真实命中
	}
	env := setupEnv(t, sseWithUsage("raccoon-8c4485", "回复", usageMap))

	// Anthropic 非流式
	resp := env.post(t, "/v1/messages", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 1024,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	anth := readJSON(t, resp)
	au, _ := anth["usage"].(map[string]any)
	if au["input_tokens"] != float64(2025) || au["output_tokens"] != float64(8) {
		t.Fatalf("Anthropic usage = %v", au)
	}
	if au["cache_read_input_tokens"] != float64(1792) {
		t.Fatalf("Anthropic cache_read_input_tokens = %v，期望 1792", au["cache_read_input_tokens"])
	}

	// Responses 非流式
	resp = env.post(t, "/v1/responses", map[string]any{
		"model": "raccoon-8c4485", "input": "hi",
	})
	respObj := readJSON(t, resp)
	ru, _ := respObj["usage"].(map[string]any)
	details, _ := ru["input_tokens_details"].(map[string]any)
	if details["cached_tokens"] != float64(1792) {
		t.Fatalf("Responses cached_tokens = %v，期望 1792（usage=%v）", details["cached_tokens"], ru)
	}

	// Anthropic 流式：message_delta 的 usage 带 input_tokens 与缓存命中
	resp = env.post(t, "/v1/messages", map[string]any{
		"model": "raccoon-8c4485", "max_tokens": 1024, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	var deltaUsage map[string]any
	for _, f := range readSSE(t, resp) {
		if f[0] != "message_delta" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(f[1]), &payload) == nil {
			deltaUsage, _ = payload["usage"].(map[string]any)
		}
	}
	if deltaUsage["input_tokens"] != float64(2025) || deltaUsage["cache_read_input_tokens"] != float64(1792) {
		t.Fatalf("Anthropic 流式 usage = %v", deltaUsage)
	}

	// Responses 流式：response.completed 的 usage 带 cached_tokens
	resp = env.post(t, "/v1/responses", map[string]any{
		"model": "raccoon-8c4485", "input": "hi", "stream": true,
	})
	var streamDetails map[string]any
	for _, f := range readSSE(t, resp) {
		if f[0] != "response.completed" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(f[1]), &payload) == nil {
			rObj, _ := payload["response"].(map[string]any)
			rUsage, _ := rObj["usage"].(map[string]any)
			streamDetails, _ = rUsage["input_tokens_details"].(map[string]any)
		}
	}
	if streamDetails["cached_tokens"] != float64(1792) {
		t.Fatalf("Responses 流式 cached_tokens = %v，期望 1792", streamDetails["cached_tokens"])
	}
}

// TestFailedRequestKeepsFullUpstreamError 守「失败日志全存」：上游完整错误原文
// 进请求账本与账号 last_error，不再被 200/300/500 字截断；公开错误体仍不回显。
func TestFailedRequestKeepsFullUpstreamError(t *testing.T) {
	const secret = "TAIL-MARKER-req-6a7e"
	long := strings.Repeat("上游拒绝原因", 200) + secret
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 500, map[string]any{"error": map[string]any{
			"message": long, "type": "server_error", "code": "internal",
		}})
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("公开错误体泄露了上游原文: %s", raw)
	}
	ev := waitEvent(t, env.reqLog)
	if !strings.Contains(ev.Error, secret) {
		t.Fatalf("请求账本的 error 被截断（%d 字节）: %s", len(ev.Error), ev.Error)
	}
	found := false
	for _, it := range env.pool.List() {
		if strings.Contains(it.LastError, secret) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("账号 last_error 被截断: %+v", env.pool.List())
	}
}

// TestStreamInBandErrorKeepsRawInRequestLog 守流内错误帧：原文进请求账本，
// 但写给客户端的 error 帧仍是固定文案。
func TestStreamInBandErrorKeepsRawInRequestLog(t *testing.T) {
	const secret = "TAIL-MARKER-stream-8d1f"
	long := strings.Repeat("流内原因", 200) + secret
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"一半"},"finish_reason":null}]}`+"\n\n")
		frame, _ := json.Marshal(map[string]any{"error": map[string]any{"message": long, "status": 500}})
		fmt.Fprintf(w, "data: %s\n\n", frame)
	})
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("流式公开错误帧泄露了上游原文: %s", raw)
	}
	ev := waitEvent(t, env.reqLog)
	if ev.ErrorKind == "" {
		t.Fatalf("流内错误应记录 error_kind: %+v", ev)
	}
	if !strings.Contains(ev.Error, secret) {
		t.Fatalf("请求账本的流内错误被截断（%d 字节）: %s", len(ev.Error), ev.Error)
	}
}
