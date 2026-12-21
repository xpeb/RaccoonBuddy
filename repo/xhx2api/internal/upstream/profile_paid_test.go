package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestUserProfileParsesPaidPlan 守「付费号 / 普号」判据：user_info 的
// pro_office_enabled + pro_office_expired_time 决定账号是否付费会员。
// 实测付费号 7772869：enabled=true + 到期 2027-12-16；普号 enabled=false。
func TestUserProfileParsesPaidPlan(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer tok-paid":
			writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
				"id": "7772869", "name": "RaccoonAva",
				"created_at":               "2026-10-26T09:42:45.92469+08:00",
				"pro_office_enabled":       true,
				"pro_office_expired_time":  "2027-12-16T23:59:59+08:00",
				"pro_office_reserved":      true,
				"pro_office_reserved_time": "2028-03-15T23:59:59+08:00",
				"trusted_device":           map[string]any{"bound": true, "device_bind_state": "bound"},
			}})
		case "Bearer tok-expired":
			// 会员到期时间在过去、且没有保留期：不再算付费号。
			writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
				"id": "7000001", "name": "Expired",
				"pro_office_enabled":      true,
				"pro_office_expired_time": "2025-01-01T23:59:59+08:00",
				"pro_office_reserved":     false,
			}})
		case "Bearer tok-free":
			writeJSONBody(w, 200, map[string]any{"code": 0, "data": map[string]any{
				"id": "8569828", "name": "RaccoonAndrew",
				"created_at":              "2026-12-16T20:27:56.051652+08:00",
				"pro_office_enabled":      false,
				"pro_office_expired_time": "2025-05-06T08:00:00+08:00",
				"pro_office_reserved":     false,
				"trusted_device":          map[string]any{"bound": true, "device_bind_state": "bound"},
			}})
		default:
			writeJSONBody(w, 401, map[string]any{"code": 200003, "message": "unauthorized"})
		}
	}))
	defer srv.Close()

	c := New()
	c.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL, srv.URL)
	c.SetPersistHook(func(*auth.Auth) error { return nil })

	paid, err := c.UserProfile(context.Background(), &auth.Auth{Data: auth.Data{UID: "7772869", AccessToken: "tok-paid"}})
	if err != nil {
		t.Fatalf("paid UserProfile: %v", err)
	}
	if !paid.Paid || paid.PaidUntil != "2027-12-16T23:59:59+08:00" {
		t.Fatalf("付费号判据不对: %+v", paid)
	}
	if !paid.ProOffice || !paid.ProReserved || paid.CreatedAt.Year() != 2026 {
		t.Fatalf("会员原始字段/注册时间解析不对: %+v", paid)
	}

	free, err := c.UserProfile(context.Background(), &auth.Auth{Data: auth.Data{UID: "8569828", AccessToken: "tok-free"}})
	if err != nil {
		t.Fatalf("free UserProfile: %v", err)
	}
	if free.Paid {
		t.Fatalf("pro_office_enabled=false 不应判成付费号: %+v", free)
	}
	if free.PaidUntil != "2025-05-06T08:00:00+08:00" {
		t.Fatalf("到期时间应如实记录（展示用）: %+v", free)
	}

	exp, err := c.UserProfile(context.Background(), &auth.Auth{Data: auth.Data{UID: "7000001", AccessToken: "tok-expired"}})
	if err != nil {
		t.Fatalf("expired UserProfile: %v", err)
	}
	if exp.Paid {
		t.Fatalf("会员已过期且无保留期不应算付费号: %+v", exp)
	}

	// ApplyProfilePlan 把权益写进账号快照并带上检查时刻。
	a := &auth.Auth{Data: auth.Data{UID: "7772869"}}
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	ApplyProfilePlan(a, paid, now)
	snap := a.Snapshot()
	if !snap.Paid || snap.PaidUntil == "" || snap.PlanCheckedAt == "" {
		t.Fatalf("ApplyProfilePlan 没写进快照: %+v", snap)
	}
}
