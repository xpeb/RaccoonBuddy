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
	"github.com/rsfree/xhx2api/internal/upstream"
)

func testUpstream(t *testing.T, base string) *upstream.Client {
	t.Helper()
	up := upstream.New()
	up.SetAgentHosts(base+"/api/web/llm/v2", base+"/api/web/auth/v1")
	up.SetAPIHosts(base+"/api/web/points/v1", base)
	up.SetPersistHook(func(*auth.Auth) error { return nil })
	return up
}

// TestCheckinManualWhenCaptchaMintFails：自动过验证失败不是普通失败，要标成
// manual 并记下待手动标记（面板据此给出内嵌浏览器入口）。
func TestCheckinManualWhenCaptchaMintFails(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		return "", errFake("验证码未弹出滑块")
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "8101")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("8101"))
	if out.Status != "manual" {
		t.Fatalf("验证码失败应标 manual，实得 %+v", out)
	}
	if !strings.Contains(out.Message, "内嵌浏览器") {
		t.Fatalf("文案应指引用户去内嵌浏览器手动完成: %s", out.Message)
	}
	pending := s.ManualClaimPending()
	if pending["8101"] == "" {
		t.Fatalf("应记下待手动标记，实得 %v", pending)
	}
	// 批量签到：manual 计入 Failed 且单独计数 Manual。
	res := s.CheckinAll(context.Background())
	if res.Manual != 1 || res.Failed != 1 {
		t.Fatalf("批量签到应计入 Failed 且 Manual=1: %+v", res)
	}
}

// TestCheckinManualWhenCaptchaRejected：两次票据都被上游判 captcha_invalid
// 时同样转 manual（而不是普通 failed）。
func TestCheckinManualWhenCaptchaRejected(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		return `{"sceneId":"1pkmy0x3","certifyId":"x"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 0}})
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
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := testUpstream(t, srv.URL)

	s, p := schedulerFor(t, up, "8102")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("8102"))
	if out.Status != "manual" {
		t.Fatalf("票据被拒应标 manual，实得 %+v", out)
	}
	if s.ManualClaimPending()["8102"] == "" {
		t.Fatal("应记下待手动标记")
	}
}

// TestManualDailyClaimSuccess：手动拿到票据后 prepare → submit 成功，清掉
// 待手动标记、写签到、当天不再自动重领；租约归还可再次占用闸门。
func TestManualDailyClaimSuccess(t *testing.T) {
	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "8201")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true; c.DailyClaimMinInterval = 0 })
	s.noteManualClaim("8201", "自动过验证失败")

	lease, err := s.BeginManualClaim(context.Background(), "8201")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	out, retry := s.ManualDailyClaim(context.Background(), lease, `{"sceneId":"1pkmy0x3","certifyId":"manual"}`)
	if out.Status != "ok" || retry {
		t.Fatalf("手动领取应成功: out=%+v retry=%v", out, retry)
	}
	if !strings.Contains(out.Message, "领取成功") {
		t.Fatalf("文案应说明领取成功: %s", out.Message)
	}
	if len(s.ManualClaimPending()) != 0 {
		t.Fatalf("成功后应清掉待手动标记: %v", s.ManualClaimPending())
	}
	entry, _ := p.Get("8201")
	if entry.CheckedInAt == "" {
		t.Fatal("成功后应写入今日签到标记")
	}
	if entry.Credits != 300 {
		t.Fatalf("领取后应刷新余额快照，实得 %d", entry.Credits)
	}
	// 当天已 done：再调用自动领取直接跳过、不再开浏览器。
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		t.Fatal("当天已领后不应再铸造验证码")
		return "", nil
	}
	defer func() { mintCaptchaParam = oldMint }()
	if oc := s.ClaimDailyFor(context.Background(), p.AuthByUID("8201")); oc.Status != "skipped" {
		t.Fatalf("当天已领后应跳过，实得 %+v", oc)
	}
	// 归还租约后闸门应可再次占用（幂等 Release 不多还信号量）。
	lease.Release()
	lease.Release()
	lease2, err := s.BeginManualClaim(context.Background(), "8201")
	if err != nil {
		t.Fatalf("Release 后应能再次占用闸门: %v", err)
	}
	lease2.Release()
}

// TestManualDailyClaimRetriesOnCaptchaInvalid：上游第一次判票据无效时返回
// retry=true（前端重新加载页面再拖），第二次成功。
func TestManualDailyClaimRetriesOnCaptchaInvalid(t *testing.T) {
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
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		if submits.Add(1) == 1 {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["captcha_param"] == "" {
				t.Error("提交缺少 captcha_param")
			}
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := testUpstream(t, srv.URL)

	s, _ := schedulerFor(t, up, "8202")
	lease, err := s.BeginManualClaim(context.Background(), "8202")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	defer lease.Release()
	out1, retry1 := s.ManualDailyClaim(context.Background(), lease, `{"certifyId":"bad"}`)
	if out1.Status != "failed" || !retry1 {
		t.Fatalf("票据被拒应返回 retry=true: out=%+v retry=%v", out1, retry1)
	}
	out2, retry2 := s.ManualDailyClaim(context.Background(), lease, `{"certifyId":"good"}`)
	if out2.Status != "ok" || retry2 {
		t.Fatalf("第二次应成功: out=%+v retry=%v", out2, retry2)
	}
}

// TestManualClaimBlocksAutoMintAndSingleSession：手动会话占着闸门期间，
// 其他手动会话与自动验证码铸造都快速失败/跳过，不会并发开第二个浏览器。
func TestManualClaimBlocksAutoMintAndSingleSession(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mintCalls.Add(1)
		return `{"sceneId":"1pkmy0x3","certifyId":"auto"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, _ := schedulerFor(t, up, "8301", "8302")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 0 })

	lease, err := s.BeginManualClaim(context.Background(), "8301")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	if _, err := s.BeginManualClaim(context.Background(), "8301"); err == nil {
		t.Fatal("同一账号不能同时开两个领取动作")
	}
	if _, err := s.BeginManualClaim(context.Background(), "8302"); err != ErrManualSessionBusy {
		t.Fatalf("另一个账号的手动会话应返回 ErrManualSessionBusy，得到 %v", err)
	}
	begin := time.Now()
	if _, err := s.mintCaptchaPaced(context.Background()); err != errManualCaptchaBusy {
		t.Fatalf("手动会话占用时自动铸造应返回 errManualCaptchaBusy，得到 %v", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("自动铸造不应排队干等，实际耗时 %v", elapsed)
	}
	if mintCalls.Load() != 0 {
		t.Fatalf("手动会话占用时不应调用自动铸造，实际 %d 次", mintCalls.Load())
	}
	lease.Release()
	if _, err := s.mintCaptchaPaced(context.Background()); err != nil {
		t.Fatalf("Release 后自动铸造应恢复: %v", err)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("Release 后应恰好铸造一次，实际 %d 次", mintCalls.Load())
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

// TestManualClaimPreemptsAutoMint 守「手动优先」：自动验证码铸造正在跑（节流等待
// 或浏览器过滑块，可能持续几十秒）时点「手动过验证」不应该直接报忙，而要取消
// 在途自动铸造、等闸门释放后拿到租约——这正是线上 22:41 的报错场景
// （部署后 pointsAutoAll 启动即跑，用户点过验证撞「验证码浏览器正忙」）。
func TestManualClaimPreemptsAutoMint(t *testing.T) {
	oldMint := mintCaptchaParam
	var once sync.Once
	started := make(chan struct{})
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return "", ctx.Err()
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "8401", "8402")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 0 })

	autoDone := make(chan error, 1)
	go func() {
		_, err := s.mintCaptchaPaced(context.Background())
		autoDone <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("自动铸造未启动")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	lease, err := s.BeginManualClaim(ctx, "8401")
	if err != nil {
		t.Fatalf("手动请求应抢占自动铸造拿到闸门，实得: %v", err)
	}
	if waited := time.Since(begin); waited > 3*time.Second {
		t.Fatalf("抢占耗时过长: %v", waited)
	}
	select {
	case err := <-autoDone:
		if err == nil {
			t.Fatal("被抢占的自动铸造应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("自动铸造未被取消退出")
	}
	// 手动持有期间自动铸造仍然快速让路。
	if _, err := s.mintCaptchaPaced(context.Background()); err != errManualCaptchaBusy {
		t.Fatalf("手动持有期间自动铸造应返回 errManualCaptchaBusy，实得 %v", err)
	}
	lease.Release()
}

// TestManualClaimPreemptsPacingWait 守节流等待也能被打断：自动铸造刚完成一次、
// 正在 DailyClaimMinInterval 的长等待里占着闸门，此时手动请求应立刻中断等待并
// 拿到闸门，而不是等完 30 秒或直接报忙。
func TestManualClaimPreemptsPacingWait(t *testing.T) {
	oldMint := mintCaptchaParam
	var calls atomic.Int64
	var mu sync.Mutex
	starts := []time.Time{}
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		calls.Add(1)
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		return `{"sceneId":"1pkmy0x3","certifyId":"quick"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "8501")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 30 })
	if _, err := s.mintCaptchaPaced(context.Background()); err != nil {
		t.Fatalf("首轮铸造: %v", err)
	}
	// 首轮已结束，lastMint 刚写入：下一次自动铸造会卡在 30 秒节流等待里。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	lease, err := s.BeginManualClaim(ctx, "8501")
	if err != nil {
		t.Fatalf("节流等待期间手动请求应抢占成功: %v", err)
	}
	if waited := time.Since(begin); waited > 3*time.Second {
		t.Fatalf("节流等待不应拖慢手动抢占，耗时 %v", waited)
	}
	lease.Release()
	if calls.Load() != 1 {
		t.Fatalf("抢占不应再触发额外的自动铸造，实得 %d 次", calls.Load())
	}
}

// TestManualClaimWaiterBeatsQueuedAuto 守排队公平性：多个自动铸造排队等闸门时，
// 手动请求置位 manualBusy 后，被唤醒的自动等待者不能把刚释放的闸门抢走——
// 它们必须复查 manualBusy 并让路，手动请求最终拿到租约。
func TestManualClaimWaiterBeatsQueuedAuto(t *testing.T) {
	oldMint := mintCaptchaParam
	started := make(chan struct{})
	var once sync.Once
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return "", ctx.Err()
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "8601", "8602", "8603")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 0 })

	// 第一个自动铸造占住闸门并阻塞。
	first := make(chan error, 1)
	go func() { _, err := s.mintCaptchaPaced(context.Background()); first <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("首个自动铸造未启动")
	}
	// 第二个自动铸造排队等闸门。
	second := make(chan error, 1)
	go func() { _, err := s.mintCaptchaPaced(context.Background()); second <- err }()
	time.Sleep(120 * time.Millisecond) // 让它进入等待循环

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := s.BeginManualClaim(ctx, "8601")
	if err != nil {
		t.Fatalf("手动请求应拿到闸门: %v", err)
	}
	select {
	case err := <-first:
		if err == nil {
			t.Fatal("首个自动铸造应被取消")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("首个自动铸造未退出")
	}
	select {
	case err := <-second:
		if err != errManualCaptchaBusy {
			t.Fatalf("排队的自动铸造应让路返回 errManualCaptchaBusy，得到 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("排队的自动铸造未让路")
	}
	lease.Release()
}

// TestManualClaimWaitTimesOutCleanly：等闸门超时/取消时必须回滚 manualBusy 与
// 单号锁，不能把闸门永久占死。
func TestManualClaimWaitTimesOutCleanly(t *testing.T) {
	oldMint := mintCaptchaParam
	started := make(chan struct{})
	var once sync.Once
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return "", ctx.Err()
	}
	defer func() { mintCaptchaParam = oldMint }()

	s, _ := schedulerFor(t, upstream.New(), "8701")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 0 })
	autoDone := make(chan error, 1)
	go func() { _, err := s.mintCaptchaPaced(context.Background()); autoDone <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("自动铸造未启动")
	}
	// 给一个已经取消的 ctx：BeginManualClaim 取消自动铸造后来不及等闸门就超时。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.BeginManualClaim(ctx, "8701"); err == nil {
		t.Fatal("已取消的 ctx 应返回错误")
	}
	// 等自动铸造真正退出后，manualBusy 已回滚、单号锁已释放，可以重新申请。
	<-autoDone
	lease, err := s.BeginManualClaim(context.Background(), "8701")
	if err != nil {
		t.Fatalf("超时回滚后应能重新申请手动会话: %v", err)
	}
	lease.Release()
}
