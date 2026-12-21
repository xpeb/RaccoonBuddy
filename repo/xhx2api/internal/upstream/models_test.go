package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestRefreshModelsThrottledCoalescesProbes：请求路径的按需刷新在窗口内最多
// 真正打一次上游；窗口内再问直接当作「刚核对过」，强制刷新不受窗口限制。
func TestRefreshModelsThrottledCoalescesProbes(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"code":0,"data":{"categories":[{"type":"对话","models":[{"name":"m1","visible":true}]}]}}`)
	}))
	defer srv.Close()
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	a := &auth.Auth{Data: auth.Data{UID: "1", AccessToken: "t", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	refreshed, err := c.RefreshModelsThrottled(context.Background(), a, time.Minute)
	if err != nil || !refreshed {
		t.Fatalf("首次按需刷新 = (%v, %v)", refreshed, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d", hits.Load())
	}
	refreshed, err = c.RefreshModelsThrottled(context.Background(), a, time.Minute)
	if err != nil || !refreshed {
		t.Fatalf("窗口内二次 = (%v, %v)", refreshed, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("窗口内二次不该再请求上游，hits=%d", hits.Load())
	}
	if _, err := c.RefreshModels(context.Background(), a, true); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("强制刷新后 hits=%d", hits.Load())
	}
}

// TestRefreshModelsThrottledRemembersFailure：目录接口故障时，失败本身也要在
// 窗口内节流，否则每个未知模型请求都会去撞一次故障接口。
func TestRefreshModelsThrottledRemembersFailure(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))
	defer srv.Close()
	c := New()
	c.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	a := &auth.Auth{Data: auth.Data{UID: "1", AccessToken: "t", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	refreshed, err := c.RefreshModelsThrottled(context.Background(), a, time.Minute)
	if refreshed || err == nil {
		t.Fatalf("失败刷新应返回 (false, err)，得到 (%v, %v)", refreshed, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d", hits.Load())
	}
	refreshed, err = c.RefreshModelsThrottled(context.Background(), a, time.Minute)
	if refreshed || err != nil {
		t.Fatalf("窗口内二次 = (%v, %v)", refreshed, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("失败后窗口内不该重试，hits=%d", hits.Load())
	}
}
