package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

func TestTaskStreamTranslatesAgentSSE(t *testing.T) {
	var mu sync.Mutex
	var sessionBody, chatBody string
	var stopHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sessionBody = string(b)
		mu.Unlock()
		fmt.Fprint(w, `{"biz_code":"OK","code":0,"message":"success","data":{"session_id":"sid-1"}}`)
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		chatBody = string(b)
		mu.Unlock()
		if r.URL.Path != "/api/web/office/v3/agent/sessions/sid-1/chat" {
			t.Errorf("chat path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		fmt.Fprint(w, `data:{"stage":"user_input_uuid","payload":"u","status":{"code":0,"message":""}}`+"\n\n")
		fmt.Fprint(w, `data:{"stage":"generated","payload":"你","status":{"code":0,"message":""}}`+"\n\n")
		fl.Flush()
		fmt.Fprint(w, `data:{"stage":"heartbeat"}`+"\n\n")
		fmt.Fprint(w, `data:{"stage":"tool_calls","payload":{}}`+"\n\n")
		fmt.Fprint(w, `data:{"stage":"generated","payload":"好","status":{"code":0,"message":""}}`+"\n\n")
		fmt.Fprint(w, `data:[DONE]`+"\n\n")
		fl.Flush()
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/stop", func(w http.ResponseWriter, r *http.Request) {
		stopHits.Add(1)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"code":0,"data":{"outcome":"stopping"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}

	stream, status, _, err := c.TaskStream(context.Background(), a,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"嗨"}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("status = %d", status)
	}
	obj, err := Aggregate(stream, "client-model")
	_ = stream.Close()
	if err != nil {
		t.Fatal(err)
	}
	choice := obj["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "你好" {
		t.Fatalf("content = %v", msg["content"])
	}
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %v", choice["finish_reason"])
	}
	if obj["model"] != "client-model" {
		t.Fatalf("model = %v", obj["model"])
	}
	mu.Lock()
	sb, cb := sessionBody, chatBody
	mu.Unlock()
	if !strings.Contains(sb, `"agent_type":"data_analysis_agent"`) {
		t.Fatalf("建会话请求体 = %s", sb)
	}
	if !strings.Contains(cb, `"input":"嗨"`) {
		t.Fatalf("任务对话请求体 = %s", cb)
	}
	if stopHits.Load() != 0 {
		t.Fatalf("正常结束不该调 stop，实际 %d 次", stopHits.Load())
	}
}

func TestTaskStreamCloseStopsUnfinishedSession(t *testing.T) {
	stopCalled := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"session_id":"sid-2"}}`)
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `data:{"stage":"generated","payload":"一","status":{"code":0,"message":""}}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/stop", func(w http.ResponseWriter, r *http.Request) {
		select {
		case stopCalled <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"code":0}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u2", AccessToken: "tok"}}

	stream, _, _, err := c.TaskStream(context.Background(), a,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"写长文"}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	n, rerr := stream.Read(buf)
	if rerr != nil || n == 0 {
		t.Fatalf("首块读取失败 n=%d err=%v", n, rerr)
	}
	if !strings.Contains(string(buf[:n]), "一") {
		t.Fatalf("首块内容 = %q", buf[:n])
	}
	// 客户端中途断开：Close 必须显式 stop，否则上游唯一 running 名额被占着。
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("Close 后没有调用 stop 接口")
	}
}

func TestTaskStreamBusyMapsToBusyAndReleasesSlot(t *testing.T) {
	var chats atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"session_id":"sid-3"}}`)
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
		chats.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"biz_code":"AGENT_TOO_MANY_RUNNING_TASK","code":1000006,"message":"agent_too_many_running_task","details":"agent too many running tasks"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u3", AccessToken: "tok"}}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	for i := 0; i < 2; i++ {
		_, _, _, err := c.TaskStream(context.Background(), a, body, "")
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != ErrBusy {
			t.Fatalf("第 %d 次错误 = %v，期望 ErrBusy", i+1, err)
		}
	}
	if chats.Load() != 2 {
		t.Fatalf("失败后槽位没释放，第二次没打到 chat（chats=%d）", chats.Load())
	}
}

func TestTaskPromptFromChat(t *testing.T) {
	got, err := taskPromptFromChat([]byte(`{"messages":[{"role":"user","content":"你好"}]}`))
	if err != nil || got != "你好" {
		t.Fatalf("单条 user = %q, err=%v", got, err)
	}
	multi := []byte(`{"messages":[
		{"role":"system","content":"你是助手"},
		{"role":"user","content":[{"type":"text","text":"第一句"}]},
		{"role":"assistant","content":"好的"},
		{"role":"user","content":"继续"}
	]}`)
	got, err = taskPromptFromChat(multi)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"【系统】\n你是助手", "【用户】\n第一句", "【助手】\n好的", "【用户】\n继续"} {
		if !strings.Contains(got, want) {
			t.Fatalf("多轮输入缺少 %q：%q", want, got)
		}
	}
	if _, err := taskPromptFromChat([]byte(`{"messages":[]}`)); err == nil {
		t.Fatal("空 messages 应当报错")
	}
}

// 多轮 tool 历史：assistant.tool_calls（content 为 null）不能被跳过，
// tool 消息要带 name/tool_call_id，否则后续轮次不知道调了什么、传了什么。
func TestTaskPromptFromChatToolHistory(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":"查北京和上海天气"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_001","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}},
			{"id":"call_002","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"上海\"}"}}
		]},
		{"role":"tool","tool_call_id":"call_001","name":"get_weather","content":"晴，25℃"},
		{"role":"tool","tool_call_id":"call_002","name":"get_weather","content":"小雨，19℃"},
		{"role":"user","content":"刚才调了什么工具？"}
	]}`)
	got, err := taskPromptFromChat(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"【助手】",
		`[工具调用] get_weather({"city":"北京"}) id=call_001`,
		`[工具调用] get_weather({"city":"上海"}) id=call_002`,
		"【工具】(name=get_weather, tool_call_id=call_001)\n晴，25℃",
		"【工具】(name=get_weather, tool_call_id=call_002)\n小雨，19℃",
		"【用户】\n刚才调了什么工具？",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("tool 历史缺少 %q：%q", want, got)
		}
	}

	// 端到端：TaskStream 发往上游 /chat 的 payload.input 必须带上工具调用详情，
	// 而不只是 tool 结果的文本。
	var sentInput string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"session_id":"sid-tool"}}`)
	})
	mux.HandleFunc("POST /api/web/office/v3/agent/sessions/{sid}/chat", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Payload struct {
				Input string `json:"input"`
			} `json:"payload"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sentInput = req.Payload.Input
		w.Header().Set("Content-Type", "text/event-stream;charset=utf-8")
		fmt.Fprint(w, `data:{"stage":"generated","payload":"ok","status":{"code":0}}`+"\n\n")
		fmt.Fprint(w, `data:[DONE]`+"\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u-tool", AccessToken: "tok"}}
	stream, _, _, err := c.TaskStream(context.Background(), a, body, "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(stream)
	_ = stream.Close()
	for _, want := range []string{
		`[工具调用] get_weather({"city":"北京"}) id=call_001`,
		"【工具】(name=get_weather, tool_call_id=call_001)\n晴，25℃",
	} {
		if !strings.Contains(sentInput, want) {
			t.Fatalf("上游收到的 input 缺少 %q：%q", want, sentInput)
		}
	}

	// content 为 null、只有 tool_calls 的单条 assistant 消息也不能判成「没有文本内容」。
	onlyCalls := []byte(`{"messages":[{"role":"assistant","content":null,"tool_calls":[
		{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`)
	got, err = taskPromptFromChat(onlyCalls)
	if err != nil {
		t.Fatalf("只有 tool_calls 时不应报错：%v", err)
	}
	if !strings.Contains(got, `[工具调用] f({}) id=c1`) {
		t.Fatalf("只有 tool_calls 时输出 = %q", got)
	}

	// 有正文又有 tool_calls：两者都要保留。
	mixed := []byte(`{"messages":[{"role":"assistant","content":"我先查一下","tool_calls":[
		{"id":"c2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]}]}`)
	got, err = taskPromptFromChat(mixed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "我先查一下") || !strings.Contains(got, `[工具调用] get_weather({"city":"北京"}) id=c2`) {
		t.Fatalf("正文+tool_calls 输出 = %q", got)
	}
}
