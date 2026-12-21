package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/upstream"
)

// TestEstimateChatInputTokensSkipsImageData 守「图片 data URI 不算输入 token」：
// 按字节数会把几 MB 的 base64 估成几十万 token，把合法的视觉请求误判成超限。
func TestEstimateChatInputTokensSkipsImageData(t *testing.T) {
	dataURI := "data:image/png;base64," + strings.Repeat("A", 2<<20)
	body, err := json.Marshal(map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "看看这张图"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if est := estimateChatInputTokens(body); est > 50 {
		t.Fatalf("图片 data URI 不该计入输入 token：估算 %d", est)
	}
}

// TestEstimateChatInputTokensCountsTextAndTools 守文本/工具声明的估算口径。
func TestEstimateChatInputTokensCountsTextAndTools(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": strings.Repeat("abcd", 250)}, // 1000 ASCII → 250
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{
					"name": "lookup", "arguments": strings.Repeat("x", 400), // 100
				}},
			}},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "lookup", "description": strings.Repeat("y", 400), // 100
			"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	est := estimateChatInputTokens(body)
	if est < 400 || est > 560 {
		t.Fatalf("输入估算 = %d，期望约 450（1000+400+400 ASCII 字符及工具名）", est)
	}
}

// TestContextLimitExceeded 守「输入 + 输出额度 > 目录上下文上限」的边界：
// 等于上限不拒、超过才拒、窗口未知不拒。
func TestContextLimitExceeded(t *testing.T) {
	if contextLimitExceeded(1000, 0, 1000) {
		t.Fatal("输入恰等于目录上限不应拒绝")
	}
	if !contextLimitExceeded(1001, 0, 1000) {
		t.Fatal("输入超过目录上限应拒绝")
	}
	if contextLimitExceeded(900, 100, 1000) {
		t.Fatal("输入 + 输出额度恰等于目录上限不应拒绝")
	}
	if !contextLimitExceeded(900, 101, 1000) {
		t.Fatal("输入 + 输出额度超过目录上限应拒绝")
	}
	if contextLimitExceeded(999999, 0, 0) {
		t.Fatal("目录未给上下文窗口时不能判定超限")
	}
}

func assertPoolUntouched(t *testing.T, env *testEnv) {
	t.Helper()
	if c := env.pool.Counts(); c.Cooling != 0 || c.Disabled != 0 {
		t.Fatalf("不该冷却/禁用账号: %+v", c)
	}
	for _, it := range env.pool.List() {
		if it.CooldownUntil != 0 || it.Fail != 0 || it.Total != 0 {
			t.Fatalf("不该记进账号统计: %+v", it)
		}
	}
}

// TestContextLimitFastFail 守「输入超过目录上下文上限时选号前直接 400」：
// 不调上游、不动账号池、三个协议对外都是 400 + context_length_exceeded。
func TestContextLimitFastFail(t *testing.T) {
	const window = 1000
	big := strings.Repeat("a", 8000) // ASCII 8000 → 估算约 2000 tokens > 1000*1.2
	newEnv := func(t *testing.T) *testEnv {
		env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001", "1002")
		env.upstream.SetCatalog([]upstream.ModelInfo{{
			ID: "raccoon-8c4485", Visible: true, ContextWindow: window, MaxOutput: 100, Credits: "x1",
		}})
		return env
	}

	t.Run("chat", func(t *testing.T) {
		env := newEnv(t)
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model":    "raccoon-8c4485",
			"messages": []any{map[string]any{"role": "user", "content": big}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		assertPublicErrorKeys(t, e)
		if e["code"] != "context_length_exceeded" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("公开错误体不对: %v", e)
		}
		if env.chatHits.Load() != 0 {
			t.Fatalf("超限请求不该调用上游（chatHits=%d）", env.chatHits.Load())
		}
		assertPoolUntouched(t, env)
		events := env.reqLog.Recent(1)
		if len(events) != 1 || events[0].Status != 400 || events[0].ErrorKind != "context_length_exceeded" {
			t.Fatalf("请求日志应记录超限：%+v", events)
		}
		if events[0].RequestBytes == 0 || events[0].EstimatedInputTokens <= window {
			t.Fatalf("请求日志应记录请求体大小与超限估算值：%+v", events[0])
		}
		if strings.Contains(string(raw), "2000") || strings.Contains(string(raw), "8000") {
			t.Fatalf("公开错误体不该带估算细节: %s", raw)
		}
	})

	t.Run("under_threshold_passes", func(t *testing.T) {
		env := newEnv(t)
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model":    "raccoon-8c4485",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP = %d：%s", resp.StatusCode, raw)
		}
		if env.chatHits.Load() != 1 {
			t.Fatalf("未超限请求应照常调用上游（chatHits=%d）", env.chatHits.Load())
		}
	})

	t.Run("responses", func(t *testing.T) {
		env := newEnv(t)
		resp := env.post(t, "/v1/responses", map[string]any{
			"model": "raccoon-8c4485", "input": big,
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if e["code"] != "context_length_exceeded" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("Responses 错误体不对: %v", obj)
		}
		if env.chatHits.Load() != 0 {
			t.Fatalf("超限请求不该调用上游（chatHits=%d）", env.chatHits.Load())
		}
	})

	t.Run("messages", func(t *testing.T) {
		env := newEnv(t)
		resp := env.post(t, "/v1/messages", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": big}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		e, _ := obj["error"].(map[string]any)
		if obj["type"] != "error" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("Anthropic 错误体不对: %v", obj)
		}
		if env.chatHits.Load() != 0 {
			t.Fatalf("超限请求不该调用上游（chatHits=%d）", env.chatHits.Load())
		}
	})
}

// TestContextLimitPublicErrorIsContextLengthExceeded 守「上游报上下文超限时的
// 归类与对外响应」：400 + context_length_exceeded，不回显上游原文，不换号不罚号。
func TestContextLimitPublicErrorIsContextLengthExceeded(t *testing.T) {
	const upstreamBody = `{"error":{"code":"400","message":"Input exceeds the context limit (1048568 tokens). Please shorten the input. Request id: 021797425498429b4e0bc0073cada600bba6770fad31d81c2adb3 (type: invalid_request_error)","param":null,"type":"invalid_request_error"},"raccoon_request_id":"18f-LEAK"}`
	limitUpstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(upstreamBody))
	}
	banned := []string{"1048568", "021797425498", "raccoon_request_id", "LEAK"}

	t.Run("chat", func(t *testing.T) {
		env := setupEnv(t, limitUpstream, "1001", "1002", "1003")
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
		if e["code"] != "context_length_exceeded" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("公开错误体不对: %v", e)
		}
		if env.chatHits.Load() != 1 {
			t.Fatalf("上下文超限不该换号重试（chatHits=%d）", env.chatHits.Load())
		}
		assertPoolUntouched(t, env)
	})

	t.Run("messages", func(t *testing.T) {
		env := setupEnv(t, limitUpstream, "1001", "1002")
		resp := env.post(t, "/v1/messages", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 16,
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
		if obj["type"] != "error" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("Anthropic 错误体不对: %v", obj)
		}
	})

	t.Run("responses", func(t *testing.T) {
		env := setupEnv(t, limitUpstream, "1001", "1002")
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
		if e["code"] != "context_length_exceeded" || e["type"] != "invalid_request_error" || e["message"] != contextLimitPublicMsg {
			t.Fatalf("Responses 错误体不对: %v", e)
		}
	})
}

// TestContextLimitMaxOutputBudget 守「输出额度计入上下文窗口」的两个方向：
// 输入本身没超、但输入 + max_tokens 超窗口 → 选号前 400；
// max_tokens 填得离谱（会被上游区间钳回目录 max_output_tokens）→ 不能误拒。
func TestContextLimitMaxOutputBudget(t *testing.T) {
	const window = 1000
	newEnv := func(t *testing.T, maxOutput int64) *testEnv {
		env := setupEnv(t, sseChat("raccoon-8c4485", "ok"), "1001")
		env.upstream.SetCatalog([]upstream.ModelInfo{{
			ID: "raccoon-8c4485", Visible: true, ContextWindow: window, MaxOutput: maxOutput, Credits: "x1",
		}})
		return env
	}

	t.Run("output_pushes_over", func(t *testing.T) {
		env := newEnv(t, 600)
		// 2400 个字母 ≈ 600 tokens（低于窗口 1000），加 max_tokens 500 后 1100 > 1000。
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 500,
			"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 2400)}},
		})
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP = %d，期望 400：%s", resp.StatusCode, raw)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("错误体不是 JSON: %s", raw)
		}
		if e, _ := obj["error"].(map[string]any); e["code"] != "context_length_exceeded" {
			t.Fatalf("error.code 应为 context_length_exceeded: %v", obj)
		}
		if env.chatHits.Load() != 0 {
			t.Fatalf("不该调用上游（chatHits=%d）", env.chatHits.Load())
		}
	})

	t.Run("oversized_max_tokens_clamped_not_rejected", func(t *testing.T) {
		env := newEnv(t, 100)
		resp := env.post(t, "/v1/chat/completions", map[string]any{
			"model": "raccoon-8c4485", "max_tokens": 50000,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP = %d：%s", resp.StatusCode, raw)
		}
		if env.chatHits.Load() != 1 {
			t.Fatalf("应照常调用上游（chatHits=%d）", env.chatHits.Load())
		}
	})
}

// TestUpstreamRequestTooLargePublicError 守上游 413（Litellm body 16MB 上限）的
// 对外口径：413 + request_too_large，提示缩短输入、不回显上游原文。
func TestUpstreamRequestTooLargePublicError(t *testing.T) {
	const upstreamBody = `{"error":{"code":"413","message":"litellm.BadRequestError: raccoonException - Exceeded limit on max bytes to request body : 16777216","param":null,"type":"invalid_request_error"},"raccoon_request_id":"18f-LEAK"}`
	env := setupEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(upstreamBody))
	}, "1001", "1002")
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model": "raccoon-8c4485", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("HTTP = %d，期望 413：%s", resp.StatusCode, raw)
	}
	for _, b := range []string{"litellm", "16777216", "raccoon_request_id", "LEAK"} {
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
	if e["code"] != "request_too_large" || e["type"] != "invalid_request_error" {
		t.Fatalf("公开错误体不对: %v", e)
	}
}
