package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// 设密码必须先把密码落盘、再调上游：设密成功后旧票立即失效，密码没存住
// 账号就永久失联（2026-12-16 实测丢过 1 个）。这里断言「上游收到请求的那一刻，
// 账号文件里已经有新密码」，以及失败时回滚。
func TestAccountSetPasswordPersistsBeforeUpstreamCall(t *testing.T) {
	dir := t.TempDir()
	const newPwd = "Str0ng!Passw0rd#X"
	var (
		mu           sync.Mutex
		onDiskAtCall string
		calls        int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut && r.URL.Path == "/api/iam/v1/account/password/set" {
			raw, _ := os.ReadFile(filepath.Join(dir, "8248809.json"))
			var d struct {
				Password string `json:"password"`
			}
			_ = json.Unmarshal(raw, &d)
			mu.Lock()
			onDiskAtCall = d.Password
			calls++
			mu.Unlock()
			fmt.Fprint(w, `{"code":"OK","message":"success","data":{}}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL, srv.URL)

	a := &auth.Auth{Data: auth.Data{UID: "8248809", Nickname: "RaccoonAvery", AccessToken: "tok-old"}}
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Config{})
	p.Add(a)
	pn := New(Config{Pool: p, Upstream: up, APIKey: "test-key", AuthDir: dir})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/8248809/set-password", strings.NewReader(`{"password":"`+newPwd+`"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	pn.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotAtCall, n := onDiskAtCall, calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("上游设置密码应调用 1 次，实际 %d", n)
	}
	// 核心断言：上游被调用时磁盘上已经是新密码（先落盘再调上游）。
	if gotAtCall != newPwd {
		t.Fatalf("调用上游时磁盘密码 = %q，新密码没有先落盘", gotAtCall)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "8248809.json"))
	var disk struct {
		Password      string `json:"password"`
		PasswordSetAt string `json:"password_set_at"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.Password != newPwd || disk.PasswordSetAt == "" {
		t.Fatalf("落盘缺密码或时刻: %+v", disk)
	}
	if snap := p.AuthByUID("8248809").Snapshot(); snap.Password != newPwd || snap.PasswordSetAt == "" {
		t.Fatalf("内存里的账号没带上密码: %+v", snap)
	}
}

// 上游拒绝（弱密码/被拒）时回滚：没生效的密码不能留在文件里。
func TestAccountSetPasswordRollsBackOnUpstreamFailure(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/account/password/set") {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"invalid password"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL, srv.URL)

	a := &auth.Auth{Data: auth.Data{UID: "8248809", AccessToken: "tok-old", Password: "Old!Passw0rd#1", PasswordSetAt: "2026-12-16T13:00:00+08:00"}}
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Config{})
	p.Add(a)
	pn := New(Config{Pool: p, Upstream: up, APIKey: "test-key", AuthDir: dir})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/8248809/set-password", strings.NewReader(`{"password":"An0ther!Passw0rd#2"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	pn.ServeHTTP(rec, req)
	if rec.Code == 200 {
		t.Fatalf("上游拒绝时不应返回 200: %s", rec.Body.String())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "8248809.json"))
	var disk struct {
		Password      string `json:"password"`
		PasswordSetAt string `json:"password_set_at"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.Password != "Old!Passw0rd#1" || disk.PasswordSetAt != "2026-12-16T13:00:00+08:00" {
		t.Fatalf("失败后应保留旧密码，实际 %+v", disk)
	}
	if snap := p.AuthByUID("8248809").Snapshot(); snap.Password != "Old!Passw0rd#1" {
		t.Fatalf("内存里应回滚旧密码，实际 %q", snap.Password)
	}
}

// 设密成功后旧票失效：知道手机号就立刻用新密码重登换新票（relogged=true），
// 否则下一次选号就是 401 session_dead。
func TestAccountSetPasswordReloginsWithNewPassword(t *testing.T) {
	dir := t.TempDir()
	const newPwd = "Str0ng!Passw0rd#X"
	fakeJWT := "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiJwdS0wMWEyM2E4ZiIsImV4cCI6MTc5OTk4OTQxM30" + ".sig"
	var (
		mu      sync.Mutex
		nation  string
		logins  int
		gotBody map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/iam/v1/account/password/set":
			fmt.Fprint(w, `{"code":"OK","message":"success","data":{}}`)
		case r.URL.Path == "/api/iam/v1/auth/login/password/phone":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			logins++
			nation, gotBody = body["nation_code"], body
			mu.Unlock()
			fmt.Fprintf(w, `{"code":"OK","message":"success","data":{"access_token":%q}}`, fakeJWT)
		case r.URL.Path == "/api/web/auth/v1/user_info":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"id":"8248809","name":"RaccoonAvery","trusted_device":{"bound":true,"device_bind_state":"bound"}}}`)
		default:
			fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
		}
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL, srv.URL)

	a := &auth.Auth{Data: auth.Data{UID: "8248809", AccessToken: "tok-old",
		Phone: "+85293765534", Nation: "852"}}
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Config{})
	p.Add(a)
	pn := New(Config{Pool: p, Upstream: up, APIKey: "test-key", AuthDir: dir})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/8248809/set-password", strings.NewReader(`{"password":"`+newPwd+`"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	pn.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["relogged"] != true {
		t.Fatalf("应已用新密码重登换票，resp=%v", resp)
	}
	mu.Lock()
	ln, nat, body := logins, nation, gotBody
	mu.Unlock()
	if ln != 1 || nat != "852" {
		t.Fatalf("重登应 1 次且 nation_code=852，实际 login=%d nation=%q", ln, nat)
	}
	if body["phone"] == "93765534" || body["password"] == newPwd {
		t.Fatalf("重登凭据不能明文发送: %v", body)
	}
	snap := p.AuthByUID("8248809").Snapshot()
	if snap.AccessToken != fakeJWT {
		t.Fatalf("池里的票没换成新票: %q", snap.AccessToken)
	}
	if snap.Phone != "+85293765534" || snap.Nation != "852" || snap.Password != newPwd || snap.PasswordSetAt == "" {
		t.Fatalf("重登后登录凭据丢了: %+v", snap)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "8248809.json"))
	var disk struct {
		Password string `json:"password"`
		Phone    string `json:"phone"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.Password != newPwd || disk.Phone != "+85293765534" {
		t.Fatalf("磁盘上的凭据不对: %+v", disk)
	}
}

// 手机号/区号归一：大陆号存纯数字、境外号存 +区号+号码；拆分给密码登录时对得上。
func TestCredentialPhoneNormalization(t *testing.T) {
	cases := []struct {
		nation, phone, wantStore, wantNation string
	}{
		{"852", "93765534", "+85293765534", "852"},
		{"+852", "9376 5534", "+85293765534", "852"},
		{"", "16500658404", "16500658404", "86"},
		{"+86", "16500658404", "16500658404", "86"},
		{"86", "8616500658404", "16500658404", "86"},
	}
	for _, tc := range cases {
		store, nation := normalizeCredentialPhone(tc.nation, tc.phone)
		if store != tc.wantStore || nation != tc.wantNation {
			t.Errorf("normalizeCredentialPhone(%q,%q) = (%q,%q), want (%q,%q)", tc.nation, tc.phone, store, nation, tc.wantStore, tc.wantNation)
		}
	}
	parts := []struct {
		phone, nation, wantNation, wantLocal string
		ok                                   bool
	}{
		{"+85293765534", "852", "852", "93765534", true},
		{"16500658404", "86", "86", "16500658404", true},
		{"16500658404", "", "86", "16500658404", true},
		{"+85293765534", "", "852", "93765534", true},
		{"", "86", "", "", false},
	}
	for _, tc := range parts {
		n, local, ok := credentialLoginParts(tc.phone, tc.nation)
		if ok != tc.ok || (ok && (n != tc.wantNation || local != tc.wantLocal)) {
			t.Errorf("credentialLoginParts(%q,%q) = (%q,%q,%v), want (%q,%q,%v)", tc.phone, tc.nation, n, local, ok, tc.wantNation, tc.wantLocal, tc.ok)
		}
	}
}
