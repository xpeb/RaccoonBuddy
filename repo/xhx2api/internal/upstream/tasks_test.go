package upstream

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestTasksParsesKnownAndUnknown 守卫任务面板解析：
//   - 已知 key（新人三件套 / 受邀专属 / 邀请）补中文名与积分；
//   - 未知 key 与未知状态原样透传，上游新加任务不需要改网关（自动更新）；
//   - 邀请金额以接口为准（赛事加码时 1500→3000，不能写死）；
//   - active_7d 带进度天数与目标 3 天。
func TestTasksParsesKnownAndUnknown(t *testing.T) {
	var gotPath, gotAuth string
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/points/tasks": func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			fmt.Fprint(w, `{"biz_code":"OK","code":0,"message":"success","data":{
				"new_user_task_states":[
					{"key":"register_pack","status":"completed"},
					{"key":"desktop_login","status":"completed"},
					{"key":"mobile_login","status":"unfinished"},
					{"key":"future_bonus","status":"in_progress","points":500}
				],
				"invitee_task_states":[
					{"key":"active_7d","status":"in_progress","active_days":2,"deadline":"2026-12-22T23:59:59+08:00"},
					{"key":"first_payment","status":"expired"}
				],
				"invite":{
					"invite_code":"ac67aab6e25c4e1a8c6ecfd083a7438c",
					"register_reward_points":3000,
					"granted_points":1500,
					"registered_invitee_count":1,
					"remaining_reward_invitees":19,
					"marketing_text":""
				}
			}}`)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "7772869", AccessToken: "tok"}}
	board, err := c.Tasks(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/points/tasks" || gotAuth != "Bearer tok" {
		t.Fatalf("请求不对：path=%q auth=%q", gotPath, gotAuth)
	}
	if len(board.NewUser) != 4 {
		t.Fatalf("新人任务应 4 条，实得 %d: %+v", len(board.NewUser), board.NewUser)
	}
	register := board.NewUser[0]
	if register.Name != "新人注册礼包" || register.Points != 3000 || register.StatusLabel != "已完成" {
		t.Fatalf("register_pack 映射不对: %+v", register)
	}
	mobile := board.NewUser[2]
	if mobile.Name != "移动端登录奖励" || mobile.StatusLabel != "未完成" {
		t.Fatalf("mobile_login 映射不对: %+v", mobile)
	}
	future := board.NewUser[3]
	if future.Key != "future_bonus" || future.Name != "" || future.Points != 500 ||
		future.Status != "in_progress" || future.StatusLabel != "进行中" {
		t.Fatalf("未知任务应原样透传并保留上游 points: %+v", future)
	}

	if len(board.Invitee) != 2 {
		t.Fatalf("受邀任务应 2 条，实得 %+v", board.Invitee)
	}
	active := board.Invitee[0]
	if active.Name != "7 日活跃奖励" || active.ActiveDays != 2 || active.ActiveTarget != 3 ||
		active.Deadline == "" || active.StatusLabel != "进行中" {
		t.Fatalf("active_7d 映射不对: %+v", active)
	}
	payment := board.Invitee[1]
	if payment.Name != "首次付费奖励" || payment.Points != 2000 || payment.StatusLabel != "已过期" {
		t.Fatalf("first_payment 映射不对: %+v", payment)
	}

	if board.Invite == nil {
		t.Fatal("缺少 invite 汇总")
	}
	inv := board.Invite
	if inv.InviteCode != "ac67aab6e25c4e1a8c6ecfd083a7438c" ||
		inv.RegisterRewardPoints != 3000 || inv.GrantedPoints != 1500 ||
		inv.RegisteredInvitees != 1 || inv.RemainingInvitees != 19 {
		t.Fatalf("invite 解析不对: %+v", inv)
	}
}

// TestPointAuditCarriesTasksAndDailyClaim 守卫积分页新增的三块数据：
// 每日领取态（不再把 claimable 说成「下一轮」）、任务面板、邀请/活动流水归类。
func TestPointAuditCarriesTasksAndDailyClaim(t *testing.T) {
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/points/balance": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"code":0,"data":{"available_points":700,"daily_points":0,"monthly_points":0,"reward_points":700,"topup_points":0}}`)
		},
		"/points/bills": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"code":0,"data":{"items":[
				{"biz_type":"reward_grant","event_name":"邀请好友注册奖励","points":1500,"created_at":"2026-12-14T10:00:00+08:00"},
				{"biz_type":"reward_grant","event_name":"冬季打卡抽奖奖励","points":100,"created_at":"2026-12-14T11:00:00+08:00"}
			]}}`)
		},
		"/api/web/office/v3/setting_info": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"code":0,"data":{"daily_point_claim":{"enabled":true,"status":"claimable","points":300}}}`)
		},
		"/points/tasks": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"code":0,"data":{
				"new_user_task_states":[{"key":"register_pack","status":"completed"}],
				"invitee_task_states":[],
				"invite":{"invite_code":"code1","register_reward_points":3000,"granted_points":0,"registered_invitee_count":0,"remaining_reward_invitees":20}
			}}`)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u1", AccessToken: "tok"}}
	audit, err := c.PointAudit(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if audit.DailyClaim == nil || audit.DailyClaim.Status != "claimable" {
		t.Fatalf("应带 daily_claim 状态: %+v", audit.DailyClaim)
	}
	if !strings.Contains(audit.Note, "待领取") {
		t.Fatalf("claimable 时 Note 应提示待领取，实得 %q", audit.Note)
	}
	if audit.Tasks == nil || audit.Tasks.Invite == nil || audit.Tasks.Invite.RegisterRewardPoints != 3000 {
		t.Fatalf("应带任务面板与邀请金额: %+v err=%q", audit.Tasks, audit.TasksError)
	}
	byKey := map[string]PointSource{}
	for _, src := range audit.Sources {
		byKey[src.Key] = src
	}
	if got := byKey["invite"]; !got.Claimed || got.Points != 1500 {
		t.Fatalf("邀请奖励流水应归到 invite: %+v", got)
	}
	if got := byKey["activity"]; !got.Claimed || got.Points != 100 {
		t.Fatalf("打卡抽奖流水应归到 activity: %+v", got)
	}
}

// TestPointAuditDegradesWhenTasksUnavailable 任务面板拿不到不能拖垮体检：
// 404（老上游）安静跳过；其它错误挂 TasksError，余额与流水照常返回。
func TestPointAuditDegradesWhenTasksUnavailable(t *testing.T) {
	cases := []struct {
		name       string
		tasksCode  int
		tasksBody  string
		wantErrMsg bool
	}{
		{"old_upstream_404", http.StatusNotFound, `{"code":404,"message":"not found"}`, false},
		{"server_error", http.StatusInternalServerError, `{"code":500,"message":"boom"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
				"/points/balance": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"code":0,"data":{"available_points":500,"daily_points":0,"monthly_points":0,"reward_points":0,"topup_points":0}}`)
				},
				"/points/bills": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"code":0,"data":{"items":[]}}`)
				},
				"/api/web/office/v3/setting_info": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"code":0,"data":{}}`)
				},
				"/points/tasks": func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.tasksCode)
					fmt.Fprint(w, tc.tasksBody)
				},
			})
			a := &auth.Auth{Data: auth.Data{UID: "u2", AccessToken: "tok"}}
			audit, err := c.PointAudit(context.Background(), a)
			if err != nil {
				t.Fatalf("任务面板失败不应让体检失败: %v", err)
			}
			if audit.Remain != 500 {
				t.Fatalf("余额应照常返回: %+v", audit)
			}
			if audit.Tasks != nil {
				t.Fatalf("失败时不该有 tasks: %+v", audit.Tasks)
			}
			if tc.wantErrMsg && audit.TasksError == "" {
				t.Fatal("5xx 应挂 TasksError 供面板展示")
			}
			if !tc.wantErrMsg && audit.TasksError != "" {
				t.Fatalf("老上游 404 不该报错: %q", audit.TasksError)
			}
			if audit.DailyClaim != nil {
				t.Fatalf("缺少 daily_point_claim 字段时不该有 DailyClaim: %+v", audit.DailyClaim)
			}
		})
	}
}
