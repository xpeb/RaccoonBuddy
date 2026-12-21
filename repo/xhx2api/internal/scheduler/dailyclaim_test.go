package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// schedulerFor 与 newScheduler 相同，但允许传入自定义上游桩。
func schedulerFor(t *testing.T, up *upstream.Client, uids ...string) (*Scheduler, *pool.Pool) {
	t.Helper()
	p := pool.New(pool.Config{StateFile: ""})
	dir := t.TempDir()
	auths := make([]*auth.Auth, 0, len(uids))
	for _, uid := range uids {
		a := &auth.Auth{Data: auth.Data{
			UID: uid, Nickname: "号-" + uid, AccessToken: "tok-" + uid,
			ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
		}}
		a.FilePath = dir + "/" + auth.FileNameFor(uid)
		auths = append(auths, a)
	}
	p.SyncToDir(auths)
	return New(p, up, Config{}), p
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// fakeClaimUpstream 模拟「新版每日领取」上游；status 控制 setting_info 返回 claimable/claimed。
func fakeClaimUpstream(t *testing.T, status string) *upstream.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"available_points": 300, "daily_points": 300, "monthly_points": 0, "reward_points": 0, "topup_points": 0,
		}})
	})
	mux.HandleFunc("/api/web/points/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": status, "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct-1", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["captcha_param"] == "" {
			t.Errorf("daily-claim 缺少 captcha_param")
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })
	return up
}

// TestCheckinAutoDailyClaim：claimable 时自动 prepare→过验证码→提交，成功记为 ok。
func TestCheckinAutoDailyClaim(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mintCalls.Add(1)
		return `{"sceneId":"1pkmy0x3","certifyId":"x"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "5001")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5001"))
	if out.Status != "ok" {
		t.Fatalf("claimable 应自动领取成功，实得 %+v", out)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("应调用一次验证码铸造，实得 %d", mintCalls.Load())
	}
	if !strings.Contains(out.Message, "领取成功") {
		t.Fatalf("文案应说明领取成功: %s", out.Message)
	}
}

// TestCheckinAutoDailyClaimClaimedSkipsBrowser：status=claimed 时直接记 ok，不启动浏览器。
func TestCheckinAutoDailyClaimAlreadyClaimed(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		t.Fatal("claimed 状态不应调用验证码铸造")
		return "", nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimed")
	s, p := schedulerFor(t, up, "5002")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5002"))
	if out.Status != "ok" {
		t.Fatalf("claimed 应记 ok: %+v", out)
	}
	if !strings.Contains(out.Message, "已领") {
		t.Fatalf("文案应说明已领取: %s", out.Message)
	}
}

// TestCheckinAutoDailyClaimCaptchaRetry：首次票据被拒后换新票据重试并成功。
func TestCheckinAutoDailyClaimCaptchaRetry(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		n := mintCalls.Add(1)
		if n == 1 {
			return `{"retry":1}`, nil
		}
		return `{"retry":2}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	// 直接构造一个总是 1000201 再成功的 mux 太绕；改为验证失败路径的文案清晰即可：
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 1}})
	})
	mux.HandleFunc("/api/web/points/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimable", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct", "points": 300}})
	})
	var attempts atomic.Int64
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, p := schedulerFor(t, up, "5003")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5003"))
	if out.Status != "ok" {
		t.Fatalf("首次票据被拒应换票重试成功: %+v", out)
	}
	if mintCalls.Load() != 2 || attempts.Load() != 2 {
		t.Fatalf("应铸造两次验证码并提交两次，实得 mint=%d claim=%d", mintCalls.Load(), attempts.Load())
	}
}

// TestDailyClaimMintsBeforePrepareAndRetriesClaimTokenInvalid 守住 2026-12-16 的两个线上问题：
//  1. 必须先铸造验证码、再 prepare 申请 claim_token、马上提交——先 prepare 再排队等
//     浏览器会让 token 在排队期间过期（claim_token_invalid）；
//  2. claim_token_invalid 与 captcha_invalid 一样应换新票据 + 新 token 重试一次，
//     而不是当天直接判死。
func TestDailyClaimMintsBeforePrepareAndRetriesClaimTokenInvalid(t *testing.T) {
	oldMint := mintCaptchaParam
	var mu sync.Mutex
	var order []string
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mu.Lock()
		order = append(order, "mint")
		mu.Unlock()
		return `{"sceneId":"1pkmy0x3","certifyId":"x"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	var submits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 300}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimable", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, "prepare")
		mu.Unlock()
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct-order", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, "submit")
		mu.Unlock()
		if submits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{
				"code": 1000202, "message": "claim_token_invalid", "details": "领取凭证无效或已过期，请重新领取",
			})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, p := schedulerFor(t, up, "5004")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5004"))
	if out.Status != "ok" {
		t.Fatalf("claim_token_invalid 应换新票据重试成功: %+v", out)
	}
	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	want := "mint,prepare,submit,mint,prepare,submit"
	if got != want {
		t.Fatalf("调用顺序应为 %s（先取票再申请 token 并立即提交），实得 %s", want, got)
	}
}

// TestMintCaptchaPacedSerialAndSpaced：并发领取时验证码铸造必须全局串行（同一时刻
// 只有一个浏览器），且两次铸造之间至少间隔 DailyClaimMinInterval 秒。
func TestMintCaptchaPacedSerialAndSpaced(t *testing.T) {
	oldMint := mintCaptchaParam
	var mu sync.Mutex
	var starts []time.Time
	var inflight, maxInflight int
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mu.Lock()
		starts = append(starts, time.Now())
		inflight++
		if inflight > maxInflight {
			maxInflight = inflight
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inflight--
		mu.Unlock()
		return `{"sceneId":"1pkmy0x3","certifyId":"paced"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "7001")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 1 })

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.mintCaptchaPaced(context.Background()); err != nil {
				t.Errorf("mintCaptchaPaced: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(starts) != 3 {
		t.Fatalf("应铸造 3 次，实得 %d", len(starts))
	}
	if maxInflight != 1 {
		t.Fatalf("铸造必须串行，最大并发=%d", maxInflight)
	}
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < 900*time.Millisecond {
			t.Fatalf("第 %d/第 %d 次铸造间隔 %v，应 >= 1s", i, i+1, gap)
		}
	}
}

// TestMintCaptchaPacedHonorsContextWhileQueued：排队等闸门时 ctx 取消要立刻返回，
// 不能卡在锁上（关停 / 面板请求超时）。
func TestMintCaptchaPacedHonorsContextWhileQueued(t *testing.T) {
	oldMint := mintCaptchaParam
	release := make(chan struct{})
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		<-release
		return `{"ok":true}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "7002")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 30 })
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = s.mintCaptchaPaced(context.Background())
	}()
	// 等第一个请求拿到闸门并进入铸造。
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := s.mintCaptchaPaced(ctx); err == nil {
		t.Fatal("第二个请求在排队时应随 ctx 超时返回错误")
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("排队取消失效，等了 %v", elapsed)
	}
	close(release)
	<-firstDone
}

// TestWinterJobResultCounts：winterAll 的不同结果要正确归到 ok/skipped/failed。
func TestWinterJobResultCounts(t *testing.T) {
	today := time.Now().In(shanghai()).Format("2006-01-02")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/community/v1/activities/2026-winter/checkin/calendar", func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		switch uid {
		case "4001": // 不活跃 → skipped
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{"activity_status": "ended", "cycles": []any{}}})
		case "4002": // 今天已打卡 → ok（already 计成功）
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{
				"activity_status": "active",
				"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "checked_auto"}}}},
			}})
		default: // 4003：今天要打卡，但 consent 500 → failed
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{
				"activity_status": "active",
				"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "today"}}}},
			}})
		}
	})
	mux.HandleFunc("/api/web/community/v1/winter/consent", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]any{"code": 404}) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetCommunityBase(srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, _ := schedulerFor(t, up, "4001", "4002", "4003")
	s.Configure(func(c *Config) { c.Concurrency = 1 })
	res := s.WinterCheckinAll(context.Background())
	if res.OK != 1 || res.Skipped != 1 || res.Failed != 1 {
		t.Fatalf("计数不对: ok=%d skipped=%d failed=%d details=%v", res.OK, res.Skipped, res.Failed, res.Details)
	}
}
