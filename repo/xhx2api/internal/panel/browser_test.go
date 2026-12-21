package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/scheduler"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// TestBrowserAllowedURLOnlyUpstreamOrigin 守内嵌浏览器不能变成任意 URL 的
// 服务端浏览器代理：只放行上游站点 host。
func TestBrowserAllowedURLOnlyUpstreamOrigin(t *testing.T) {
	p := New(Config{Upstream: upstream.New()})
	if !p.allowedBrowserURL("https://xiaohuanxiong.com/code/authorize?login_source=desktop") {
		t.Fatal("上游授权页应放行")
	}
	for _, bad := range []string{
		"https://evil.example.com/",
		"http://127.0.0.1:7867/panel/",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"",
	} {
		if p.allowedBrowserURL(bad) {
			t.Fatalf("非法 URL 不应放行: %q", bad)
		}
	}
}

// TestBrowserStartValidation：启动接口的参数校验在开浏览器之前完成。
func TestBrowserStartValidation(t *testing.T) {
	pl := pool.New(pool.Config{StateFile: ""})
	up := upstream.New()
	sch := scheduler.New(pl, up, scheduler.Config{})
	p := New(Config{Pool: pl, Upstream: up, Scheduler: sch, StartedAt: time.Now()})

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/browser/start", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		p.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(`{"kind":"daily_claim","uid":"nope"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"kind":"url","url":"https://evil.example.com/"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("站外 URL 应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"kind":"bogus"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("未知类型应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"kind":"daily_claim"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 uid 应 400: %d %s", rec.Code, rec.Body.String())
	}
}

// TestBrowserStartDailyClaimAlreadyClaimed：今日已领取时不必开浏览器，直接 409
// 并写今日签到标记。
func TestBrowserStartDailyClaimAlreadyClaimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/web/office/v3/setting_info" {
			_, _ = w.Write([]byte(`{"code":0,"data":{"daily_point_claim":{"enabled":true,"status":"claimed","points":300}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)

	pl := pool.New(pool.Config{StateFile: ""})
	pl.Add(&auth.Auth{Data: auth.Data{
		UID: "9001", Nickname: "n", AccessToken: "tok",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}})
	sch := scheduler.New(pl, up, scheduler.Config{})
	p := New(Config{Pool: pl, Upstream: up, Scheduler: sch, StartedAt: time.Now()})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/browser/start",
		strings.NewReader(`{"kind":"daily_claim","uid":"9001"}`))
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("已领取应 409: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "已领取") {
		t.Fatalf("应说明已领取: %s", rec.Body.String())
	}
	if entry, _ := pl.Get("9001"); entry.CheckedInAt == "" {
		t.Fatal("已领取时应顺手写今日签到标记")
	}
}

// TestOverviewCarriesManualClaimMap 守「新增字段不能漏进 overview 手写 map」：
// 前端账号行/积分页靠 scheduler.manual_claim 显示「过验证」入口。
func TestOverviewCarriesManualClaimMap(t *testing.T) {
	pl := pool.New(pool.Config{StateFile: ""})
	up := upstream.New()
	sch := scheduler.New(pl, up, scheduler.Config{})
	p := New(Config{Pool: pl, Upstream: up, Scheduler: sch, StartedAt: time.Now()})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panel/api/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Scheduler map[string]json.RawMessage `json:"scheduler"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析 overview: %v", err)
	}
	if _, ok := payload.Scheduler["manual_claim"]; !ok {
		t.Fatalf("overview.scheduler 缺少 manual_claim: %s", rec.Body.String())
	}
}
