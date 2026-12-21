package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

func claimTestAuth() *auth.Auth {
	return &auth.Auth{Data: auth.Data{UID: "9001", AccessToken: "tok-9001"}}
}

func writeJSONBody(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// 每日领取三步：setting_info → prepare → submit；已领取(409/1000204) 按成功处理。
func TestDailyClaimEndpoints(t *testing.T) {
	mux := http.NewServeMux()
	var gotCaptcha string
	var gotToken string
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimable", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"claim_token": "ct-123", "points": 300, "business_date": "2026-12-15",
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotToken, _ = body["claim_token"].(string)
		gotCaptcha, _ = body["captcha_param"].(string)
		if gotCaptcha == "bad-ticket" {
			writeJSONBody(w, 400, map[string]any{"code": 1000201, "message": "captcha_invalid", "details": "验证码票据无效"})
			return
		}
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetPersistHook(func(*auth.Auth) error { return nil })
	a := claimTestAuth()
	ctx := context.Background()

	st, err := c.DailyClaimState(ctx, a)
	if err != nil {
		t.Fatalf("DailyClaimState: %v", err)
	}
	if !st.Enabled || st.Status != "claimable" || st.Points != 300 {
		t.Fatalf("状态解析不对: %+v", st)
	}
	token, points, err := c.DailyClaimPrepare(ctx, a)
	if err != nil || token != "ct-123" || points != 300 {
		t.Fatalf("prepare: token=%q points=%d err=%v", token, points, err)
	}
	status, err := c.DailyClaimSubmit(ctx, a, token, "valid-ticket")
	if err != nil || status != "claimed" {
		t.Fatalf("submit: status=%q err=%v", status, err)
	}
	if gotToken != "ct-123" || gotCaptcha != "valid-ticket" {
		t.Fatalf("提交体不对: token=%q captcha=%q", gotToken, gotCaptcha)
	}
	// 无效票据必须原样报错，方便调度器识别并重试。
	if _, err := c.DailyClaimSubmit(ctx, a, token, "bad-ticket"); err == nil || !IsCaptchaInvalid(err) {
		t.Fatalf("坏票据应命中 IsCaptchaInvalid，实得 err=%v", err)
	}
}

// 领取令牌过期（claim_token_invalid）必须能被识别为可重试，否则调度器会把它
// 当成当天最终失败、白白浪费一次重试额度。
func TestDailyClaimRetryableErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"captcha_invalid", errors.New(`upstream client (http 400): 小浣熊 领取每日积分失败（HTTP 400）: captcha_invalid：验证失败，请重新验证`), true},
		{"claim_token_invalid", errors.New(`upstream client (http 400): 小浣熊 领取每日积分失败（HTTP 400）: claim_token_invalid：领取凭证无效或已过期，请重新领取`), true},
		{"plain_text", errors.New("领取凭证已过期"), true},
		{"other", errors.New("upstream server (http 502)"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := IsRetryableDailyClaimError(tc.err); got != tc.want {
			t.Errorf("%s: IsRetryableDailyClaimError=%v want %v", tc.name, got, tc.want)
		}
	}
	if IsClaimTokenInvalid(cases[0].err) {
		t.Error("captcha_invalid 不应被认成 claim_token_invalid")
	}
	if !IsClaimTokenInvalid(cases[1].err) {
		t.Error("claim_token_invalid 应命中 IsClaimTokenInvalid")
	}
}

func TestDailyClaimAlreadyClaimedIsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, 409, map[string]any{
			"biz_code": "POINTS_DAILY_CLAIM_ALREADY_CLAIMED", "code": 1000204,
			"message": "already_claimed", "details": "每日积分已领取",
		})
	}))
	defer srv.Close()
	c := New()
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	c.SetPersistHook(func(*auth.Auth) error { return nil })
	status, err := c.DailyClaimSubmit(context.Background(), claimTestAuth(), "ct", "ticket")
	if err != nil || status != "claimed" {
		t.Fatalf("已领取应视为成功: status=%q err=%v", status, err)
	}
}

// 冬季打卡必须严格按「登记 turn 在发对话之前」的顺序走，且 pending 会重试。
func TestRunWinterCheckinOrderAndRetry(t *testing.T) {
	var mu sync.Mutex
	var order []string
	var completeCalls int
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	today := todayInShanghai()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/community/v1/activities/2026-winter/checkin/calendar", func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, 200, map[string]any{"biz_code": "success", "data": map[string]any{
			"activity_status": "active",
			"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "today"}}}},
		}})
	})
	mux.HandleFunc("/api/web/community/v1/winter/consent", func(w http.ResponseWriter, r *http.Request) {
		record("consent-" + r.Method)
		if r.Method == http.MethodGet {
			writeJSONBody(w, 200, map[string]any{"biz_code": "success", "data": map[string]any{"accepted": false}})
			return
		}
		writeJSONBody(w, 200, map[string]any{"biz_code": "success", "data": map[string]any{"accepted": true}})
	})
	mux.HandleFunc("/api/web/office/v3/activity_cases", func(w http.ResponseWriter, r *http.Request) {
		record("cases")
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"activity_code": "2026-winter",
			"cases": []any{map[string]any{
				"activity_code": "2026-winter", "date": today, "name": "测试案例",
				"prompt": "写一份 CSV", "available": true, "files": []any{},
			}},
		}})
	})
	var regSession, regTurn string
	mux.HandleFunc("/api/web/office/v3/activity_cases/local_turns", func(w http.ResponseWriter, r *http.Request) {
		record("register")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		regSession, _ = body["session_id"].(string)
		regTurn, _ = body["turn_id"].(string)
		if body["activity_code"] != "2026-winter" || len(regSession) != 36 {
			t.Errorf("register 请求体不对: %+v", body)
		}
		if want := winterFirstTurnID(regSession, "2026-winter"); regTurn != want {
			t.Errorf("turn_id 应为确定性 UUIDv5 %s，实得 %s", want, regTurn)
		}
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": body})
	})
	mux.HandleFunc("/api/web/llm/v2/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		record("chat")
		if got := r.Header.Get("X-RACCOON-Session-ID"); got != regSession {
			t.Errorf("chat 的 Session-ID=%q，应为登记的 %q", got, regSession)
		}
		if got := r.Header.Get("X-RACCOON-Turn-ID"); got != regTurn {
			t.Errorf("chat 的 Turn-ID=%q，应为登记的 %q", got, regTurn)
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("chat 缺 Authorization")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != false || body["model"] == nil {
			t.Errorf("chat 请求体不对: %+v", body)
		}
		writeJSONBody(w, 200, map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": body["model"],
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "好的"}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	})
	mux.HandleFunc("/api/web/office/v3/activity_cases/local_turns/complete", func(w http.ResponseWriter, r *http.Request) {
		record("complete")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["session_id"] != regSession || body["turn_id"] != regTurn {
			t.Errorf("complete 的 (session,turn)=(%v,%v)，应与登记一致 (%q,%q)", body["session_id"], body["turn_id"], regSession, regTurn)
		}
		mu.Lock()
		completeCalls++
		n := completeCalls
		mu.Unlock()
		if n == 1 {
			writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
				"activity_code": "2026-winter", "session_id": regSession, "turn_id": regTurn,
				"checkin": map[string]any{"status": "pending"},
			}})
			return
		}
		writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
			"activity_code": "2026-winter", "session_id": regSession, "turn_id": regTurn,
			"checkin": map[string]any{"status": "first_success", "receipt_id": "rcpt-1", "checkin_date": today},
		}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	oldDelay := winterCompleteRetryDelay
	winterCompleteRetryDelay = 5 * time.Millisecond
	defer func() { winterCompleteRetryDelay = oldDelay }()

	c := New()
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetCommunityBase(srv.URL)
	c.SetPersistHook(func(*auth.Auth) error { return nil })

	res := c.RunWinterCheckin(context.Background(), claimTestAuth())
	if res.Status != "ok" {
		t.Fatalf("应打卡成功，实得 %+v", res)
	}
	if res.ReceiptID != "rcpt-1" || res.CheckinStatus != "first_success" || res.SessionID == "" {
		t.Fatalf("结果字段不完整: %+v", res)
	}

	// 顺序断言：register 必须在 chat 之前，complete 在最后；并验证 pending 重试。
	idx := func(name string) int {
		for i, v := range order {
			if v == name {
				return i
			}
		}
		return -1
	}
	if r, ch, cp := idx("register"), idx("chat"), idx("complete"); r < 0 || ch < 0 || cp < 0 || !(r < ch && ch < cp) {
		t.Fatalf("调用顺序不对（register 必须在 chat 之前）: %v", order)
	}
	if completeCalls != 2 {
		t.Fatalf("pending 应重试一次，complete 实际调用 %d 次", completeCalls)
	}
}

// 今天已打卡（checked_auto）时直接跳过，不应创建会话/发消息。
func TestRunWinterCheckinAlreadyCheckedSkips(t *testing.T) {
	today := todayInShanghai()
	var hits int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/community/v1/activities/2026-winter/checkin/calendar", func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, 200, map[string]any{"biz_code": "success", "data": map[string]any{
			"activity_status": "active",
			"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "checked_auto"}}}},
		}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hits++
		writeJSONBody(w, 404, map[string]any{"code": 404})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := New()
	c.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	c.SetCommunityBase(srv.URL)
	c.SetPersistHook(func(*auth.Auth) error { return nil })

	res := c.RunWinterCheckin(context.Background(), claimTestAuth())
	if res.Status != "already" {
		t.Fatalf("已打卡应返回 already，实得 %+v", res)
	}
	if hits != 0 {
		t.Fatalf("已打卡不应再请求其他接口，实际命中 %d 次", hits)
	}
}

// drainTaskSSE：流内 status.code 非 0 与提前 EOF 都必须报错，不能当成功去 complete。
func TestDrainTaskSSEErrors(t *testing.T) {
	if err := drainTaskSSE(context.Background(), ioNopReader("data: {\"stage\":\"generated\",\"payload\":\"hi\"}\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatalf("正常流不应报错: %v", err)
	}
	err := drainTaskSSE(context.Background(), ioNopReader("data: {\"stage\":\"generated\",\"payload\":\"hi\"}\n\n"))
	if err == nil || !strings.Contains(err.Error(), "[DONE]") {
		t.Fatalf("没有 [DONE] 应报错，实得 %v", err)
	}
	err = drainTaskSSE(context.Background(), ioNopReader("data: {\"stage\":\"error\",\"status\":{\"code\":1000006,\"message\":\"too many running task\"}}\n\ndata: [DONE]\n\n"))
	if err == nil || !strings.Contains(err.Error(), "too many running task") {
		t.Fatalf("流内错误码应浮出来，实得 %v", err)
	}
}

type sseStringReader struct {
	s string
	i int
}

func (r *sseStringReader) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}

func (r *sseStringReader) Close() error { return nil }

func ioNopReader(s string) *sseStringReader { return &sseStringReader{s: s} }

// 桌面端抓包验证过的确定性 turn_id 推导必须一模一样（否则 register 过了但结算不认）。
func TestWinterFirstTurnIDMatchesDesktopCapture(t *testing.T) {
	got := winterFirstTurnID("6ac51bad-80c1-4158-8c9c-622523383000", "2026-winter")
	if got != "40252fbe-f0ce-54c4-adea-04186e730670" {
		t.Fatalf("turn_id 推导不对：得到 %s", got)
	}
}
