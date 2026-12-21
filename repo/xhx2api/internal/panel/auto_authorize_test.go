package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/authbrowser"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

func autoAuthPanel(t *testing.T, up *upstream.Client) (*Panel, *pool.Pool) {
	t.Helper()
	pl := pool.New(pool.Config{StateFile: ""})
	return New(Config{
		Pool: pl, Upstream: up, AuthDir: t.TempDir(),
		CallbackBase: "http://127.0.0.1:17867", AppName: "办公小浣熊客户端",
		StartedAt: time.Now(),
	}), pl
}

// TestLoginDeviceAutoValidation 守住参数校验在起浏览器之前完成。
func TestLoginDeviceAutoValidation(t *testing.T) {
	p, pl := autoAuthPanel(t, upstream.New())
	pl.Add(&auth.Auth{Data: auth.Data{UID: "55", Phone: "13800000000"}}) // 无密码

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/login/device/auto", strings.NewReader(body))
		p.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(`{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺手机号密码应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"phone":"13800000000"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺密码应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"uid":"nope"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知 uid 应 404: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"uid":"55"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("账号未存密码应 400: %d %s", rec.Code, rec.Body.String())
	}
}

// TestLoginDeviceAutoFallsBackToManual：自动过滑块失败时接口必须返回 200 +
// {ok:false, manual:true, id, url, error}，并且这个 DeviceLogin 会话仍然活着
// （前端拿 id/url 开内嵌浏览器人工完成后继续 pollDevice）。
func TestLoginDeviceAutoFallsBackToManual(t *testing.T) {
	oldLogin, oldRun := autoAuthorizeLogin, autoAuthorizeRun
	defer func() { autoAuthorizeLogin, autoAuthorizeRun = oldLogin, oldRun }()

	var gotOpts authbrowser.Options
	autoAuthorizeLogin = func(ctx context.Context, up *upstream.Client, nation, phone, password string) (*auth.Auth, error) {
		if phone != "13800000001" || password != "pw-1" {
			t.Errorf("登录凭据传递不对: phone=%q password=%q", phone, password)
		}
		return &auth.Auth{Data: auth.Data{UID: "7001", AccessToken: "iam-token-7001"}}, nil
	}
	autoAuthorizeRun = func(ctx context.Context, opt authbrowser.Options) (authbrowser.Result, error) {
		gotOpts = opt
		return authbrowser.Result{}, errors.New("自动过安全验证失败（滑块 4 次未通过）：请完成安全验证")
	}

	p, _ := autoAuthPanel(t, upstream.New())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/login/device/auto",
		strings.NewReader(`{"phone":"13800000001","password":"pw-1"}`))
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("自动失败应回 200 + manual 标记，得到 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK     bool   `json:"ok"`
		Manual bool   `json:"manual"`
		ID     string `json:"id"`
		URL    string `json:"url"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应: %v (%s)", err, rec.Body.String())
	}
	if out.OK || !out.Manual || out.ID == "" || out.URL == "" || !strings.Contains(out.Error, "自动过安全验证失败") {
		t.Fatalf("manual 回退响应不对: %+v", out)
	}
	// 自动化拿到的参数应是这次 DeviceLogin 会话的授权 URL 与 IAM 票。
	if gotOpts.AuthorizeURL != out.URL {
		t.Fatalf("自动流程用的授权 URL 与会话不一致: %q vs %q", gotOpts.AuthorizeURL, out.URL)
	}
	if gotOpts.Token != "iam-token-7001" || !strings.Contains(gotOpts.AuthorizeURL, "state="+out.ID) {
		t.Fatalf("自动流程未带上 token/state: token=%q url=%q", gotOpts.Token, gotOpts.AuthorizeURL)
	}
	if gotOpts.MaxTries != 4 || gotOpts.Timeout <= 0 {
		t.Fatalf("自动流程默认参数不对: %+v", gotOpts)
	}
	// 会话还在：poll 返回 done:false，等待人工在内嵌浏览器里完成。
	prec := httptest.NewRecorder()
	preq := httptest.NewRequest(http.MethodGet, "/panel/api/login/device/poll?id="+out.ID, nil)
	p.ServeHTTP(prec, preq)
	if prec.Code != http.StatusOK || !strings.Contains(prec.Body.String(), `"done":false`) {
		t.Fatalf("失败后应保留 DeviceLogin 会话给人工授权: %d %s", prec.Code, prec.Body.String())
	}
	// 同一时刻只允许一个自动授权：占住 busy 后第二次请求 409。
	p.autoAuthBusy.Store(true)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/panel/api/login/device/auto",
		strings.NewReader(`{"phone":"13800000001","password":"pw-1"}`))
	p.ServeHTTP(rec2, req2)
	p.autoAuthBusy.Store(false)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("并发自动授权应 409: %d %s", rec2.Code, rec2.Body.String())
	}
}

// TestLoginDeviceAutoSuccess：自动授权成功 → 用授权码换桌面端票并入池，
// 账号上补手机号/密码（供后续密码续期），未用的 DeviceLogin 会话被清理。
func TestLoginDeviceAutoSuccess(t *testing.T) {
	oldLogin, oldRun := autoAuthorizeLogin, autoAuthorizeRun
	defer func() { autoAuthorizeLogin, autoAuthorizeRun = oldLogin, oldRun }()

	var mu sync.Mutex
	var exchangeCode string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/auth/v1/login_with_authorization_code", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		exchangeCode = body["authorization_code"]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"desk-access","refresh_token":"desk-refresh","user_id":"pu-x"}}`))
	})
	mux.HandleFunc("/api/web/auth/v1/user_info", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer desk-access" {
			t.Errorf("换票后取资料应带新票")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"id":"8801","name":"自动授权号"}}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	var runCalls int
	autoAuthorizeLogin = func(ctx context.Context, up *upstream.Client, nation, phone, password string) (*auth.Auth, error) {
		return &auth.Auth{Data: auth.Data{UID: "8801", AccessToken: "iam-token-8801"}}, nil
	}
	autoAuthorizeRun = func(ctx context.Context, opt authbrowser.Options) (authbrowser.Result, error) {
		runCalls++
		return authbrowser.Result{Code: "ac_auto_001", CallbackURL: "http://127.0.0.1:17867/auth/callback?code=ac_auto_001&state=x"}, nil
	}

	p, pl := autoAuthPanel(t, up)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/login/device/auto",
		strings.NewReader(`{"phone":"13800000002","password":"pw-2","nation_code":"86"}`))
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("自动授权应 200: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK         bool   `json:"ok"`
		Manual     bool   `json:"manual"`
		UID        string `json:"uid"`
		Nickname   string `json:"nickname"`
		HasRefresh bool   `json:"has_refresh"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if !out.OK || out.Manual || out.UID != "8801" || out.Nickname != "自动授权号" || !out.HasRefresh {
		t.Fatalf("自动授权成功响应不对: %+v", out)
	}
	if runCalls != 1 {
		t.Fatalf("应调用一次自动授权，实得 %d", runCalls)
	}
	mu.Lock()
	gotCode := exchangeCode
	mu.Unlock()
	if gotCode != "ac_auto_001" {
		t.Fatalf("换票用的授权码不对: %q", gotCode)
	}
	account := pl.AuthByUID("8801")
	if account == nil {
		t.Fatal("自动授权后账号应入池")
	}
	snap := account.Snapshot()
	if snap.RefreshToken != "desk-refresh" || snap.Phone != "13800000002" || snap.Password != "pw-2" || snap.Nation != "86" {
		t.Fatalf("入池账号字段不对: refresh=%q phone=%q nation=%q hasPwd=%v", snap.RefreshToken, snap.Phone, snap.Nation, snap.Password != "")
	}
	if n := p.logins.sessionsCount(); n != 0 {
		t.Fatalf("自动授权成功后应清理 DeviceLogin 会话，剩 %d 个", n)
	}
}

// TestLoginDeviceAutoByUIDUsesSavedPassword：手机号/密码留空时从账号池已保存凭据取，
// 让设过密码的号也能一键自动重授权拿 refresh_token。
func TestLoginDeviceAutoByUIDUsesSavedPassword(t *testing.T) {
	oldLogin, oldRun := autoAuthorizeLogin, autoAuthorizeRun
	defer func() { autoAuthorizeLogin, autoAuthorizeRun = oldLogin, oldRun }()

	var gotPhone, gotPwd, gotNation string
	autoAuthorizeLogin = func(ctx context.Context, up *upstream.Client, nation, phone, password string) (*auth.Auth, error) {
		gotNation, gotPhone, gotPwd = nation, phone, password
		return nil, upstream.ErrPasswordRejected // 立刻停，不再进入浏览器阶段
	}
	p, pl := autoAuthPanel(t, upstream.New())
	pl.Add(&auth.Auth{Data: auth.Data{
		UID: "66", Phone: "13800000066", Nation: "86", Password: "saved-pw-66", AccessToken: "t",
	}})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/login/device/auto", strings.NewReader(`{"uid":"66"}`))
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("密码被拒应 400: %d %s", rec.Code, rec.Body.String())
	}
	if gotPhone != "13800000066" || gotPwd != "saved-pw-66" || gotNation != "86" {
		t.Fatalf("应从账号池取已存凭据: phone=%q nation=%q pwdSet=%v", gotPhone, gotNation, gotPwd != "")
	}
}
