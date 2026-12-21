// tasks.go 上游积分任务面板（GET /api/web/points/v1/tasks）的实时状态。
//
// 2026-12-15 用真号（7772869）实测，积分任务页 https://xiaohuanxiong.com/events/tasks
// 的数据源就是这一个接口：
//
//	data.new_user_task_states   新人任务：[{key, status}]（register_pack / desktop_login / mobile_login）
//	data.invitee_task_states    受邀专属任务：[{key, status, active_days?, deadline?}]
//	                            （active_7d / first_payment，仅受邀注册的号非空）
//	data.invite                 邀请好友：{invite_code, register_reward_points,
//	                            granted_points, registered_invitee_count,
//	                            remaining_reward_invitees, marketing_text}
//
// 任务集合和金额都是上游可变的：12-14 才新增受邀专属任务，12-15 邀请注册奖励
// 因「赛事加码·双倍积分」从 1500 临时变成 3000（API 直接返回 3000）。所以这里
// 不把任务清单写死——已知 key 只补中文名与奖励积分（对齐官方前端常量表），未知
// key / 未知状态原样透传给面板，上游加减任务不需要改网关。
package upstream

import (
	"context"
	"errors"
	"net/http"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TasksPath 追加在 pointsBase() 后面：与 balance/bills 同域，代理作用域 points
// 也能覆盖到（/api/web/points/ 前缀有按出口 IP 的 403 风控，不能漏走直连）。
const TasksPath = "/tasks"

// taskMeta 是官方任务页的固定文案与奖励积分（见任务页前端常量表，2026-12-15）。
// 上游任务状态里不带积分，只能由已知 key 映射；如果上游将来在状态里下发
// points 字段，以它为准（见 parseTaskStates）。
var taskMeta = map[string]struct {
	Name   string
	Points int64
}{
	"register_pack": {Name: "新人注册礼包", Points: 3000},
	"desktop_login": {Name: "桌面端登录奖励", Points: 3000},
	"mobile_login":  {Name: "移动端登录奖励", Points: 3000},
	"active_7d":     {Name: "7 日活跃奖励", Points: 1000},
	"first_payment": {Name: "首次付费奖励", Points: 2000},
}

// active7dTargetDays 是 7 日活跃奖励的达标天数（「7 日内累计活跃 3 天即得」）。
const active7dTargetDays = 3

// TaskState 是上游一条任务状态。
//
// Name/Points 来自已知 key 映射；未知任务（上游新加）Name 为空、Points 为 0，
// Key/Status 照常输出，面板显示原始 key，不至于被静默吞掉。
type TaskState struct {
	Key          string `json:"key"`
	Name         string `json:"name,omitempty"`
	Status       string `json:"status"`
	StatusLabel  string `json:"status_label"`
	Points       int64  `json:"points,omitempty"`
	ActiveDays   int    `json:"active_days,omitempty"`
	ActiveTarget int    `json:"active_target,omitempty"`
	Deadline     string `json:"deadline,omitempty"`
}

// InviteInfo 是邀请好友活动的汇总（金额以接口为准：活动加码时会变）。
type InviteInfo struct {
	InviteCode           string `json:"invite_code"`
	RegisterRewardPoints int64  `json:"register_reward_points"`
	GrantedPoints        int64  `json:"granted_points"`
	RegisteredInvitees   int    `json:"registered_invitee_count"`
	RemainingInvitees    int    `json:"remaining_reward_invitees"`
	MarketingText        string `json:"marketing_text,omitempty"`
}

// TaskBoard 是一个号的积分任务面板快照。
type TaskBoard struct {
	NewUser []TaskState `json:"new_user_tasks"`
	Invitee []TaskState `json:"invitee_tasks"`
	Invite  *InviteInfo `json:"invite,omitempty"`
}

// Tasks 拉取上游积分任务面板。
func (c *Client) Tasks(ctx context.Context, a *auth.Auth) (*TaskBoard, error) {
	data, err := c.webCall(ctx, a, http.MethodGet, c.pointsBase()+TasksPath, nil, "查询积分任务")
	if err != nil {
		return nil, err
	}
	board := &TaskBoard{
		NewUser: parseTaskStates(data["new_user_task_states"]),
		Invitee: parseTaskStates(data["invitee_task_states"]),
	}
	if invite, ok := data["invite"].(map[string]any); ok {
		board.Invite = &InviteInfo{
			InviteCode:           text(invite, "invite_code"),
			RegisterRewardPoints: nonNegative(invite["register_reward_points"]),
			GrantedPoints:        nonNegative(invite["granted_points"]),
			RegisteredInvitees:   int(nonNegative(invite["registered_invitee_count"])),
			RemainingInvitees:    int(nonNegative(invite["remaining_reward_invitees"])),
			MarketingText:        text(invite, "marketing_text"),
		}
	}
	return board, nil
}

// parseTaskStates 把上游的 [{key,status,...}] 归一成 TaskState 列表。
// 非数组/非对象元素直接跳过——任务面板是锦上添花，不能让一条脏数据把整个体检打挂。
func parseTaskStates(raw any) []TaskState {
	items, _ := raw.([]any)
	out := make([]TaskState, 0, len(items))
	for _, item := range items {
		node, _ := item.(map[string]any)
		if node == nil {
			continue
		}
		key := text(node, "key")
		if key == "" {
			continue
		}
		state := TaskState{
			Key:         key,
			Status:      text(node, "status"),
			StatusLabel: taskStatusLabel(text(node, "status")),
			Deadline:    text(node, "deadline"),
		}
		if meta, known := taskMeta[key]; known {
			state.Name = meta.Name
			state.Points = meta.Points
		}
		if points := mustInt(node["points"]); points > 0 {
			state.Points = points
		}
		if key == "active_7d" {
			state.ActiveTarget = active7dTargetDays
		}
		if days := mustInt(node["active_days"]); days >= 0 {
			state.ActiveDays = int(days)
		}
		out = append(out, state)
	}
	return out
}

// taskStatusLabel 把上游状态翻成展示文案；未知状态原样返回。
func taskStatusLabel(status string) string {
	switch status {
	case "completed":
		return "已完成"
	case "unfinished":
		return "未完成"
	case "in_progress":
		return "进行中"
	case "expired":
		return "已过期"
	default:
		return status
	}
}

// nonNegative 读非负整数；缺失/非法按 0（邀请汇总里字段缺失时不该显示 -1）。
func nonNegative(value any) int64 {
	if n := mustInt(value); n > 0 {
		return n
	}
	return 0
}

// tasksUnsupported 判断 Tasks 的失败是不是「老上游没有这个接口」——
// 与每日领取的 ErrDailyClaimUnsupported 同口径：404 不算错误，安静退回。
func tasksUnsupported(err error) bool {
	if err == nil {
		return false
	}
	var ue *Error
	return errors.As(err, &ue) && (ue.Status == http.StatusNotFound || ue.Kind == ErrNotFound)
}
