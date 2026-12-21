package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

// 失败请求的上游原文必须全量保留（供请求归档 / 面板请求明细 / 账号 last_error
// 排障）：旧实现按 200/300/500 字截断，LiteLLM 的长报文恰好把根因截没。
func TestChatStreamHTTPErrorKeepsFullBody(t *testing.T) {
	const tail = "TAIL-MARKER-http-7f3a"
	long := strings.Repeat("原因", 400) + tail
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/llm/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"message":%q,"type":"invalid_request_error"}}`, long)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
	_, _, raw, err := c.ChatStream(context.Background(), a, []byte(`{"model":"m"}`), "")
	if err == nil {
		t.Fatal("期望上游错误")
	}
	if !strings.Contains(err.Error(), tail) {
		t.Fatalf("错误文本被截断了，缺少尾部标记: %s", err.Error())
	}
	if !strings.Contains(string(raw), tail) {
		t.Fatalf("返回的 raw 错误体不完整: %d 字节", len(raw))
	}
}

func TestChatStreamFirstFrameErrorKeepsRaw(t *testing.T) {
	const tail = "TAIL-MARKER-firstframe-9c2b"
	long := strings.Repeat("x", 900) + tail
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/llm/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"error\":{\"message\":%q,\"status\":500}}\n\n", long)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
	_, _, _, err := c.ChatStream(context.Background(), a, []byte(`{"model":"m","stream":true}`), "")
	if err == nil {
		t.Fatal("期望流内首帧错误")
	}
	if !strings.Contains(err.Error(), tail) {
		t.Fatalf("首帧错误丢了上游原文: %s", err.Error())
	}
}

func TestStreamInBandErrorKeepsRawButPublicFrameIsFixed(t *testing.T) {
	const secret = "INTERNAL-SECRET-stream-4e1d"
	long := strings.Repeat("y", 700) + secret
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/llm/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"raccoon-8c4485","choices":[{"index":0,"delta":{"content":"先给一段"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprintf(w, "data: {\"error\":{\"message\":%q,\"status\":500}}\n\n", long)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
	stream, _, _, err := c.ChatStream(context.Background(), a, []byte(`{"model":"m","stream":true}`), "")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	var captured string
	_, err = StreamWithError(rec, stream, func(se *StreamError) { captured = se.Msg }, "client")
	_ = stream.Close()
	if err == nil {
		t.Fatal("期望流内错误返回 error")
	}
	if !strings.Contains(captured, secret) {
		t.Fatalf("onErr 的 Msg 丢了上游原文: %s", captured)
	}
	if !strings.Contains(err.Error(), secret) {
		t.Fatalf("返回的 error 丢了上游原文: %s", err.Error())
	}
	// 公开给客户端的 error 帧只能是固定文案，不能回显原文。
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("公开流帧泄露了上游原文: %s", rec.Body.String())
	}
	var publicErr map[string]any
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) == nil {
			if e, ok := obj["error"].(map[string]any); ok {
				publicErr = e
			}
		}
	}
	if publicErr == nil {
		t.Fatalf("没有找到公开错误帧: %s", rec.Body.String())
	}
	if publicErr["message"] != "上游返回错误，请稍后重试" {
		t.Fatalf("公开错误帧 message 不是固定文案: %v", publicErr["message"])
	}
}

func TestCapErrorTextKeepsTailWithinLimit(t *testing.T) {
	// 超过上限时才收缩，且叠加 " …" 前缀截断（不切断 UTF-8）。
	huge := strings.Repeat("汉字", errTextLimit) // 远超字节上限
	got := capErrorText(huge)
	if len(got) > errTextLimit+len(" …") {
		t.Fatalf("超过上限后仍 %d 字节", len(got))
	}
	if strings.Contains(got, "\ufffd") {
		t.Fatal("截断切坏了 UTF-8 字符")
	}
}
