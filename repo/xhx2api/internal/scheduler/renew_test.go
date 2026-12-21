package scheduler

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// iamStub 桩住密码登录链路用到的上游端点，并记录调用与解密后的密码。
type iamStub struct {
	mu            sync.Mutex
	uid           string
	loginCalls    int
	setCalls      int
	loginPassword string
	setPassword   string
	failLogin     bool
	rejectPwd     bool
	failSet       bool
	onSet         func()
	newExp        time.Time
}

func newIAMStub(t *testing.T, uid string) (*iamStub, *upstream.Client) {
	t.Helper()
	st := &iamStub{uid: uid, newExp: time.Now().Add(30 * 24 * time.Hour)}
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, body any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("/api/iam/v1/account/password/set", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		pwd := decryptCred(t, body["password"])
		st.mu.Lock()
		st.setCalls++
		st.setPassword = pwd
		hook := st.onSet
		fail := st.failSet
		st.mu.Unlock()
		if hook != nil {
			hook()
		}
		if fail {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"invalid password"}`)
			return
		}
		fmt.Fprint(w, `{"code":"OK","message":"success","data":{}}`)
	})
	mux.HandleFunc("/api/iam/v1/auth/login/password/phone", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		pwd := decryptCred(t, body["password"])
		st.mu.Lock()
		st.loginCalls++
		st.loginPassword = pwd
		fail, reject := st.failLogin, st.rejectPwd
		exp := st.newExp
		st.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":"AUTH_ACCOUNT_OR_PASSWORD_INVALID","message":"account or password invalid"}`)
			return
		}
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":"COMMON_ERROR","message":"boom"}`)
			return
		}
		token := fakeJWT(exp)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "OK", "message": "success", "data": map[string]any{"access_token": token},
		})
	})
	mux.HandleFunc("/api/web/auth/v1/iam/confirm", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
	})
	mux.HandleFunc("/api/web/auth/v1/user_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"id": st.uid, "name": "号-" + st.uid,
			"trusted_device": map[string]any{"bound": true, "device_bind_state": "bound"},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })
	return st, up
}

// fakeJWT 造一个 payload 带 exp 的假 JWT（签名不校验）。
func fakeJWT(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc([]byte(fmt.Sprintf(`{"sub":"pu-stub","exp":%d}`, exp.Unix()))) + ".sig"
}

// decryptCred 解密 EncryptCredential 的产物（base64(iv‖密文)）。
func decryptCred(t *testing.T, encrypted string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil || len(raw) <= aes.BlockSize {
		t.Fatalf("密文格式不对: %q (%v)", encrypted, err)
	}
	block, err := aes.NewCipher([]byte(upstream.CredentialKey))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(raw)-aes.BlockSize)
	cipher.NewCFBDecrypter(block, raw[:aes.BlockSize]).XORKeyStream(out, raw[aes.BlockSize:])
	return string(out)
}

func renewTestAccount(t *testing.T, dir, uid string, exp time.Time, phone, nation, password string) *auth.Auth {
	t.Helper()
	a := &auth.Auth{Data: auth.Data{
		UID: uid, Nickname: "号-" + uid, AccessToken: "tok-old",
		Phone: phone, Nation: nation, Password: password,
		ExpiresAt: exp.UnixMilli(),
	}}
	if password != "" {
		a.PasswordSetAt = time.Now().Add(-time.Hour).Format(time.RFC3339)
	}
	if err := a.Save(dir); err != nil {
		t.Fatal(err)
	}
	return a
}

// 有密码的临期号：保活里走密码重登换新票；成功后续期、落盘，并恢复
// 「登录态连续失效被自动禁用」的账号（人工禁用不在此列）。
func TestKeepaliveRenewsExpiringAccountWithPassword(t *testing.T) {
	st, up := newIAMStub(t, "8248001")
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248001", time.Now().Add(48*time.Hour), "+85293765534", "852", "Old!Passw0rd#1")
	p := pool.New(pool.Config{})
	p.Add(a)
	// 模拟已被池因连续 401 自动禁用。
	p.Update("8248001", func(s *pool.State) {
		s.Disabled, s.AutoDisabled = true, true
		s.SessionDead, s.CooldownKind, s.LastError = 3, "session_dead", "401"
	})
	s := New(p, up, Config{KeepaliveEnabled: true, TokenRenewEnabled: true, TokenRenewDays: 3})

	res := s.KeepaliveAll(context.Background())
	if res.OK != 1 || res.Failed != 0 {
		t.Fatalf("应续期成功 1 个：%+v", res)
	}
	st.mu.Lock()
	logins, pwd := st.loginCalls, st.loginPassword
	st.mu.Unlock()
	if logins != 1 || pwd != "Old!Passw0rd#1" {
		t.Fatalf("密码重登应 1 次且用已存密码，实际 calls=%d pwd=%q", logins, pwd)
	}
	snap := a.Snapshot()
	if snap.AccessToken == "tok-old" || snap.AccessToken != fakeJWT(st.newExp) {
		t.Fatalf("池里票没换新: %q", snap.AccessToken)
	}
	if got := snap.ExpiresAt - st.newExp.UnixMilli(); got < -1000 || got > 1000 {
		t.Fatalf("到期时间没更新: %d vs %d", snap.ExpiresAt, st.newExp.UnixMilli())
	}
	if snap.Password != "Old!Passw0rd#1" || snap.Phone != "+85293765534" {
		t.Fatalf("凭据字段被抹了: %+v", snap)
	}
	// 落盘必须是新票。
	raw, _ := os.ReadFile(a.FilePath)
	var disk struct {
		AccessToken string `json:"access_token"`
		Password    string `json:"password"`
		ExpiresAt   int64  `json:"expires_at"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.AccessToken != snap.AccessToken || disk.Password != "Old!Passw0rd#1" {
		t.Fatalf("落盘文件没同步新票/密码: %+v", disk)
	}
	// 池状态：登录态计数与自动禁用被清掉。
	entry, _ := p.Get("8248001")
	if entry.Disabled || entry.AutoDisabled || entry.SessionDead != 0 || entry.CooldownKind != "" {
		t.Fatalf("续期成功后应恢复自动禁用并清 session_dead: %+v", entry)
	}
}

// 未临期的号一个请求都不打。
func TestRenewNotDueSkips(t *testing.T) {
	_, up := newIAMStub(t, "8248002")
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248002", time.Now().Add(10*24*time.Hour), "+85293765534", "852", "Old!Passw0rd#1")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "skipped" {
		t.Fatalf("未临期应 skipped，实得 %+v", oc)
	}
	if a.Snapshot().AccessToken != "tok-old" {
		t.Fatal("未临期不该换票")
	}
}

// 没密码的临期号：先用当前有效票设密（密码先落盘、再调上游），再用同一
// 新密码重登换票；新密码与密码设置时刻固化在账号文件里，下一轮不再设密。
func TestRenewWithoutPasswordAutoSetsAndPersists(t *testing.T) {
	st, up := newIAMStub(t, "8248003")
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248003", time.Now().Add(48*time.Hour), "+85293765534", "852", "")
	var diskPwdAtSet string
	st.onSet = func() {
		raw, _ := os.ReadFile(a.FilePath)
		var disk struct {
			Password string `json:"password"`
		}
		_ = json.Unmarshal(raw, &disk)
		diskPwdAtSet = disk.Password
	}
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "renewed_password_set" {
		t.Fatalf("应自动设密并续期成功，实得 %+v", oc)
	}
	st.mu.Lock()
	setCalls, loginCalls, setPwd, loginPwd := st.setCalls, st.loginCalls, st.setPassword, st.loginPassword
	st.mu.Unlock()
	if setCalls != 1 || loginCalls != 1 {
		t.Fatalf("应设密 1 次、重登 1 次，实际 %d/%d", setCalls, loginCalls)
	}
	// 核心断言：调设密接口时磁盘已经有密码，且设密与重登用的是同一个密码。
	if diskPwdAtSet == "" || diskPwdAtSet != setPwd || setPwd != loginPwd {
		t.Fatalf("密码一致性失败: disk=%q set=%q login=%q", diskPwdAtSet, setPwd, loginPwd)
	}
	if len(setPwd) < 16 || !passwordClasses(setPwd) {
		t.Fatalf("随机密码不符合强度规则: %q", setPwd)
	}
	snap := a.Snapshot()
	if snap.Password != setPwd || snap.PasswordSetAt == "" {
		t.Fatalf("内存账号没带上新密码: %+v", snap)
	}
	if snap.AccessToken != fakeJWT(st.newExp) {
		t.Fatalf("票没换新: %q", snap.AccessToken)
	}
	raw, _ := os.ReadFile(a.FilePath)
	var disk struct {
		Password      string `json:"password"`
		PasswordSetAt string `json:"password_set_at"`
		AccessToken   string `json:"access_token"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.Password != setPwd || disk.PasswordSetAt == "" || disk.AccessToken != snap.AccessToken {
		t.Fatalf("密码/新票没固化到账号文件: %+v", disk)
	}
	// 第二轮：已换 30 天新票 → 未临期，不再设密也不再重登。
	oc2 := s.RenewAccountToken(context.Background(), a)
	if oc2.Status != "skipped" {
		t.Fatalf("续期后应未临期跳过，实得 %+v", oc2)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.setCalls != 1 || st.loginCalls != 1 {
		t.Fatalf("第二轮不该再打上游: set=%d login=%d", st.setCalls, st.loginCalls)
	}
}

// 设密被上游拒绝：回滚内存与磁盘上的密码，不尝试密码重登。
func TestRenewWithoutPasswordRollsBackWhenSetFails(t *testing.T) {
	st, up := newIAMStub(t, "8248004")
	st.failSet = true
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248004", time.Now().Add(48*time.Hour), "16500658404", "", "")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "failed" {
		t.Fatalf("上游拒绝设密应 failed，实得 %+v", oc)
	}
	if snap := a.Snapshot(); snap.Password != "" || snap.PasswordSetAt != "" {
		t.Fatalf("失败后内存密码应回滚: %+v", snap)
	}
	raw, _ := os.ReadFile(a.FilePath)
	var disk struct {
		Password string `json:"password"`
	}
	_ = json.Unmarshal(raw, &disk)
	if disk.Password != "" {
		t.Fatalf("失败后磁盘密码应回滚，实际 %q", disk.Password)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loginCalls != 0 {
		t.Fatalf("设密失败后不该再密码重登，实际 %d 次", st.loginCalls)
	}
}

// 无手机号：无法密码重登，直接 failed 且不请求上游。
func TestRenewWithoutPhoneFails(t *testing.T) {
	st, up := newIAMStub(t, "8248005")
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248005", time.Now().Add(48*time.Hour), "", "", "Old!Passw0rd#1")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "failed" || !strings.Contains(oc.Message, "手机号") {
		t.Fatalf("无手机号应 failed 且点明原因，实得 %+v", oc)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loginCalls != 0 || st.setCalls != 0 {
		t.Fatalf("无手机号不该打上游: %+v", st)
	}
}

// 无密码且票已过期：设密需要有效票，只能 failed 提示重新登录。
func TestRenewExpiredWithoutPasswordFails(t *testing.T) {
	st, up := newIAMStub(t, "8248006")
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248006", time.Now().Add(-time.Hour), "+85293765534", "852", "")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "failed" || !strings.Contains(oc.Message, "过期") {
		t.Fatalf("已过期无密码应 failed，实得 %+v", oc)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.setCalls != 0 || st.loginCalls != 0 {
		t.Fatalf("票已过期不该尝试设密/登录: set=%d login=%d", st.setCalls, st.loginCalls)
	}
}

// 密码被拒：进入退避，下一轮（同一进程内）不再每小时拿错误密码撞上游。
func TestRenewWrongPasswordBacksOff(t *testing.T) {
	st, up := newIAMStub(t, "8248007")
	st.rejectPwd = true
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248007", time.Now().Add(48*time.Hour), "+85293765534", "852", "Wrong!Passw0rd#9")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "failed" {
		t.Fatalf("密码错误应 failed，实得 %+v", oc)
	}
	oc2 := s.RenewAccountToken(context.Background(), a)
	if oc2.Status != "skipped" || !strings.Contains(oc2.Message, "退避") {
		t.Fatalf("失败后退避中应 skipped，实得 %+v", oc2)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loginCalls != 1 {
		t.Fatalf("退避期内不该重试上游，实际 login=%d", st.loginCalls)
	}
}

// 密码重登返回的 uid 与账号不一致：拒绝替换（防止把别的号票写进来）。
func TestRenewRejectsMismatchedUID(t *testing.T) {
	st, up := newIAMStub(t, "9999999") // user_info 返回别的 uid
	dir := t.TempDir()
	a := renewTestAccount(t, dir, "8248008", time.Now().Add(48*time.Hour), "+85293765534", "852", "Old!Passw0rd#1")
	p := pool.New(pool.Config{})
	p.Add(a)
	s := New(p, up, Config{TokenRenewEnabled: true, TokenRenewDays: 3})

	oc := s.RenewAccountToken(context.Background(), a)
	if oc.Status != "failed" || !strings.Contains(oc.Message, "不一致") {
		t.Fatalf("uid 不一致应 failed，实得 %+v", oc)
	}
	if a.Snapshot().AccessToken != "tok-old" {
		t.Fatal("uid 不一致时不能覆盖账号票")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.loginCalls != 1 {
		t.Fatalf("应调用 1 次登录，实际 %d", st.loginCalls)
	}
}

func TestGenerateLoginPassword(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		pwd, err := generateLoginPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(pwd) != 20 || !passwordClasses(pwd) || strings.ContainsAny(pwd, `"'\\ `) {
			t.Fatalf("随机密码不合规: %q", pwd)
		}
		if seen[pwd] {
			t.Fatalf("随机密码重复: %q", pwd)
		}
		seen[pwd] = true
	}
}

func passwordClasses(pwd string) bool {
	var lower, upper, digit, special bool
	for _, r := range pwd {
		if r < 0x21 || r > 0x7e {
			return false
		}
		switch {
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= '0' && r <= '9':
			digit = true
		default:
			special = true
		}
	}
	n := 0
	for _, ok := range []bool{lower, upper, digit, special} {
		if ok {
			n++
		}
	}
	return n >= 3
}
