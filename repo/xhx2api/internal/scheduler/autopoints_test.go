package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// TestPointsAutoRetriesWelcomeGrantsUntilSettled 守卫「新人一次性奖励失败自动重试」：
// 桌面端 grant 首次回 500（线上实测过），下轮自动重试成功后才记 settled，
// 之后不再重复打上游。
func TestPointsAutoRetriesWelcomeGrantsUntilSettled(t *testing.T) {
	var desktopCalls, mobileCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 9000}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimed", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/desktop/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		if desktopCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"code": 500, "message": "boom"})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": true}})
	})
	mux.HandleFunc("/api/web/mobile/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		// 第一次真发，后续都表示已领过。
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": mobileCalls.Add(1) == 1}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, p := schedulerFor(t, up, "6001")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })

	first := s.pointsAutoAll(context.Background())
	if first.Failed != 1 || first.OK != 0 {
		t.Fatalf("首次桌面端 500 应记失败等待重试: %+v", first)
	}
	if desktopCalls.Load() != 1 || mobileCalls.Load() != 1 {
		t.Fatalf("首次应各请求一次: desktop=%d mobile=%d", desktopCalls.Load(), mobileCalls.Load())
	}
	second := s.pointsAutoAll(context.Background())
	if second.OK != 1 || second.Failed != 0 {
		t.Fatalf("重试应成功入账: %+v", second)
	}
	if desktopCalls.Load() != 2 || mobileCalls.Load() != 2 {
		t.Fatalf("重试应再各请求一次: desktop=%d mobile=%d", desktopCalls.Load(), mobileCalls.Load())
	}
	third := s.pointsAutoAll(context.Background())
	if third.Skipped != 1 || third.OK != 0 || third.Failed != 0 {
		t.Fatalf("已结算后应跳过: %+v", third)
	}
	if desktopCalls.Load() != 2 || mobileCalls.Load() != 2 {
		t.Fatalf("settled 后不应再打 grant 接口: desktop=%d mobile=%d", desktopCalls.Load(), mobileCalls.Load())
	}
	entry, _ := p.Get("6001")
	if entry.Credits != 9000 {
		t.Fatalf("到账后应刷新余额快照，实得 %d", entry.Credits)
	}
}

// TestPointsAutoDailyClaimOncePerDay 守卫「每日 300 自动领取」：claimable 时
// 自动 prepare → 过验证码 → 提交；当天成功后内存记 done，同一天再次轮询不再
// 请求 setting_info / 不再开浏览器。
func TestPointsAutoDailyClaimOncePerDay(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mintCalls.Add(1)
		return `{"sceneId":"1pkmy0x3","certifyId":"auto"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	var stateCalls, prepareCalls atomic.Int64
	claimed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 600}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		stateCalls.Add(1)
		status := "claimable"
		if claimed {
			status = "claimed"
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": status, "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		prepareCalls.Add(1)
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct-auto", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		claimed = true
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	mux.HandleFunc("/api/web/desktop/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	mux.HandleFunc("/api/web/mobile/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, p := schedulerFor(t, up, "6002")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	first := s.pointsAutoAll(context.Background())
	if first.OK != 1 || first.Failed != 0 {
		t.Fatalf("应自动领取成功: %+v", first)
	}
	if stateCalls.Load() != 1 || prepareCalls.Load() != 1 || mintCalls.Load() != 1 {
		t.Fatalf("应只领取一次: state=%d prepare=%d mint=%d", stateCalls.Load(), prepareCalls.Load(), mintCalls.Load())
	}
	if entry, _ := p.Get("6002"); entry.CheckedInAt == "" {
		t.Fatal("领取成功应写入今日签到标记")
	}
	second := s.pointsAutoAll(context.Background())
	if second.Skipped != 1 || second.OK != 0 || second.Failed != 0 {
		t.Fatalf("当天已领后应跳过: %+v", second)
	}
	if stateCalls.Load() != 1 || prepareCalls.Load() != 1 || mintCalls.Load() != 1 {
		t.Fatalf("当天成功后不应再请求上游: state=%d prepare=%d mint=%d", stateCalls.Load(), prepareCalls.Load(), mintCalls.Load())
	}
}

// TestPointsAutoDailyRetriesAfterFailure 守卫「每日 300 失败自动重试」：
// 第一轮验证码铸造失败不算当天结束，下一小时轮询重试成功。
func TestPointsAutoDailyRetriesAfterFailure(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		if mintCalls.Add(1) == 1 {
			return "", errors.New("chrome crashed")
		}
		return `{"sceneId":"1pkmy0x3","certifyId":"retry"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	var prepareCalls atomic.Int64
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
		prepareCalls.Add(1)
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct-retry", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	mux.HandleFunc("/api/web/desktop/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	mux.HandleFunc("/api/web/mobile/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, _ := schedulerFor(t, up, "6003")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	first := s.pointsAutoAll(context.Background())
	if first.Failed != 1 || first.OK != 0 {
		t.Fatalf("首轮验证码失败应记失败: %+v", first)
	}
	if len(first.Details) == 0 || !strings.Contains(first.Details[0], "每日 300") {
		t.Fatalf("失败明细应带每日 300: %v", first.Details)
	}
	second := s.pointsAutoAll(context.Background())
	if second.OK != 1 || second.Failed != 0 {
		t.Fatalf("次轮应自动重试成功: %+v", second)
	}
	// 首轮在铸造验证码阶段就失败了（先取票、后 prepare），所以 prepare 只会在
	// 次轮成功铸票后调用一次；验证码铸造则共两次。
	if mintCalls.Load() != 2 || prepareCalls.Load() != 1 {
		t.Fatalf("应重试一轮: mint=%d prepare=%d", mintCalls.Load(), prepareCalls.Load())
	}
}

// TestPointsAutoSkipsDailyWhenDisabled 关掉每日自动领取后仍自动补新人奖励，
// 但不再碰 daily-claim 接口。
func TestPointsAutoSkipsDailyWhenDisabled(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		t.Fatal("关掉每日自动领取后不应铸造验证码")
		return "", nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("关掉每日自动领取后不应查询 setting_info")
	})
	mux.HandleFunc("/api/web/desktop/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	mux.HandleFunc("/api/web/mobile/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, _ := schedulerFor(t, up, "6004")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = false })
	res := s.pointsAutoAll(context.Background())
	if res.Skipped != 1 || res.Failed != 0 {
		t.Fatalf("关掉每日领取应跳过: %+v", res)
	}
}
