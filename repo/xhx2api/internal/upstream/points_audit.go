// points_audit.go 积分体检：这个号还能从哪拿到分、哪些已经领过了。
//
// 2026-12-15 起上游积分是「任务制 + 每日领取」混合（官网 events/tasks）：
//
//	每日积分     上游改为手动领取 300（points/v2/daily-claim，需过阿里云滑块验证码），
//	             网关调度器用无头浏览器自动代领
//	新人任务     新人注册礼包 3000 / 桌面端登录 3000 / 移动端登录 3000（一次性）
//	受邀专属任务 7 日活跃 3 天 1000 / 30 日首次付费 2000（仅受邀注册的号）
//	邀请好友     邀请人 1500×2/人（活动加码时注册奖励翻倍，以接口为准），上限 20 人
//	限时活动     冬季 21 天打卡挑战（scheduler 自动跑）/ AI 真任务挑战赛（人工投稿）
//
// 网关能自动化的只有「每日 300 领取、新人三笔一次性奖励、冬季打卡」；其余任务
// 要么要新号/付费，要么要人工投稿，自动化不了。所以体检除了看流水，还要把上游
// 任务面板（TaskBoard）原样摆出来：任务进度以 points/v1/tasks 为准，流水只用来
// 核对已经到账多少分；上游加减任务、调整活动金额时面板自动跟着变，不用改网关。
package upstream

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// PointSource 是一个积分来源。
type PointSource struct {
	Key     string `json:"key"`     // new_user / desktop_login / mobile_login / daily / invite / activity / other
	Name    string `json:"name"`    // 中文名
	Points  int64  `json:"points"`  // 已到账合计
	Count   int    `json:"count"`   // 到账笔数
	LastAt  string `json:"last_at"` // 最近一次到账时间
	Claimed bool   `json:"claimed"`
	// Hint 说明这一类还能不能补领。
	Hint string `json:"hint,omitempty"`
}

// PointAudit 是一个号的积分体检结果。
type PointAudit struct {
	UID     string        `json:"uid"`
	Remain  int64         `json:"remain"`
	Daily   int64         `json:"daily"`
	Reward  int64         `json:"reward"`
	Topup   int64         `json:"topup"`
	Expire  int64         `json:"expire"` // unix 秒，0 = 不过期
	Sources []PointSource `json:"sources"`
	// DailyClaim 是「每日 300」当前领取态（setting_info.daily_point_claim）；
	// 老上游没有这套字段时为空，前端退回按余额/流水推断。
	DailyClaim *DailyClaimState `json:"daily_claim,omitempty"`
	// Tasks 是上游积分任务面板（points/v1/tasks）的实时状态；老上游没有该接口时为空。
	Tasks *TaskBoard `json:"tasks,omitempty"`
	// TasksError 是任务面板拉取失败的原因（非致命，余额/流水体检照常返回）。
	TasksError string `json:"tasks_error,omitempty"`
	// Spent7d 是近 7 天消耗的积分（负数流水取绝对值）。
	Spent7d int64 `json:"spent_7d"`
	// SpentToday 是今天（东八区）已经消耗的积分。
	SpentToday int64 `json:"spent_today"`
	// BurnPerDay 是近 7 天的日均消耗，0 = 不消耗。
	BurnPerDay float64 `json:"burn_per_day"`
	// DaysLeft 是按日均消耗估算的可用天数；-1 = 不消耗（用不完）。
	DaysLeft float64 `json:"days_left"`
	// NextDailyAt 是下一次每日发放的预计时间（次日 00:00 东八区）。
	NextDailyAt string `json:"next_daily_at"`
	// Note 是给人看的结论（例如「今天 300 已领取」「今日每日 300 待领取」）。
	Note string `json:"note"`
}

// PointAudit 拉余额 + 领取态 + 任务面板 + 近期流水，推出各来源的到账情况。
func (c *Client) PointAudit(ctx context.Context, a *auth.Auth) (*PointAudit, error) {
	usage, uerr := c.UserEntUsageDetailWithExpiry(ctx, a)
	if uerr != nil {
		return nil, uerr
	}
	bills, berr := c.RecentBills(ctx, a, 100)
	if berr != nil {
		// 流水查不到不是致命：余额已经拿到了，就按「什么都没领」展示。
		bills = nil
	}
	audit := &PointAudit{
		UID: a.UID, Remain: usage.Remain, Daily: usage.Daily,
		Reward: usage.Reward, Topup: usage.Topup, Expire: usage.Expire,
	}
	// 领取态与任务面板都是「锦上添花」：失败不拖垮体检，只把错误挂出来。
	if claim, cerr := c.DailyClaimState(ctx, a); cerr == nil {
		audit.DailyClaim = &claim
	}
	if tasks, terr := c.Tasks(ctx, a); terr == nil {
		audit.Tasks = tasks
	} else if !tasksUnsupported(terr) {
		audit.TasksError = terr.Error()
	}

	agg := map[string]*PointSource{}
	add := func(key, name string, row BillRow) {
		src := agg[key]
		if src == nil {
			src = &PointSource{Key: key, Name: name}
			agg[key] = src
		}
		src.Points += row.Points
		src.Count++
		if row.CreatedAt > src.LastAt {
			src.LastAt = row.CreatedAt
		}
	}
	today := time.Now().In(shanghaiTZ).Format("2006-01-02")
	dailyToday := false
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, row := range bills {
		if row.Points < 0 {
			// 消耗单独统计：近 7 天 + 今天，用来估算还能撑几天。
			at, perr := time.Parse(time.RFC3339, row.CreatedAt)
			if perr != nil {
				continue
			}
			if at.After(cutoff) {
				audit.Spent7d += -row.Points
			}
			if at.In(shanghaiTZ).Format("2006-01-02") == today {
				audit.SpentToday += -row.Points
			}
			continue
		}
		if row.Points == 0 {
			continue
		}
		label := row.EventName
		switch {
		case row.BizType == "daily_grant":
			add("daily", "每日积分", row)
			// created_at 是「2026-10-26T09:42:11+08:00」这种形状，取前 10 位比时间。
			if strings.HasPrefix(row.CreatedAt, today) {
				dailyToday = true
			}
		case strings.Contains(label, "新人"):
			add("new_user", "新人注册礼包", row)
		case strings.Contains(label, "桌面"):
			add("desktop_login", "桌面端登录奖励", row)
		case strings.Contains(label, "手机") || strings.Contains(label, "移动"):
			// 上游流水里写的是「移动端登录奖励」，客户端 i18n 里叫 Mobile，
			// 只匹配「手机」会把它归到 other（实测踩过）。
			add("mobile_login", "移动端登录奖励", row)
		case strings.Contains(label, "邀请"):
			add("invite", "邀请奖励", row)
		case strings.Contains(label, "活跃") || strings.Contains(label, "付费") ||
			strings.Contains(label, "打卡") || strings.Contains(label, "抽奖") || strings.Contains(label, "挑战赛"):
			// 受邀专属任务（7 日活跃 / 首次付费）与限时活动（打卡抽奖等）的流水名
			// 上游还没公开样例，先按关键词归类；认不出的仍落进 other，不会丢账。
			add("activity", "活动与受邀任务奖励", row)
		default:
			add("other", "其它奖励", row)
		}
	}

	order := []struct{ key, name, hint string }{
		{"new_user", "新人注册礼包", "一次性，注册时自动发放"},
		{"desktop_login", "桌面端登录奖励", "一次性；入池后自动补领"},
		{"mobile_login", "移动端登录奖励", "一次性；入池后自动补领（与桌面端额度独立）"},
		{"daily", "每日积分", "网关自动领取 300（无头浏览器过验证码）；有效期 7 天"},
		{"invite", "邀请奖励", "邀请好友注册/完成任务发放；金额与加码以任务面板为准"},
		{"activity", "活动与受邀任务奖励", "冬季打卡抽奖、7 日活跃、首次付费等限时任务"},
		{"other", "其它奖励", "活动/兑换码等"},
	}
	for _, item := range order {
		src := agg[item.key]
		if src == nil {
			src = &PointSource{Key: item.key, Name: item.name}
		}
		src.Claimed = src.Count > 0
		src.Hint = item.hint
		audit.Sources = append(audit.Sources, *src)
	}

	audit.BurnPerDay = float64(audit.Spent7d) / 7
	if audit.BurnPerDay > 0 {
		audit.DaysLeft = float64(audit.Remain) / audit.BurnPerDay
	} else {
		audit.DaysLeft = -1
	}

	now := time.Now().In(shanghaiTZ)
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghaiTZ).Add(24 * time.Hour)
	audit.NextDailyAt = next.Format(time.RFC3339)
	claimStatus := ""
	if audit.DailyClaim != nil && audit.DailyClaim.Enabled {
		claimStatus = audit.DailyClaim.Status
	}
	switch {
	case claimStatus == "claimed":
		audit.Note = "今日每日 300 已领取"
	case claimStatus == "claimable":
		audit.Note = "今日每日 300 待领取（网关会自动领取）"
	case usage.Daily == 0 && !dailyToday:
		audit.Note = fmt.Sprintf("今日 300 分未到账，下一轮 %s", next.Format("01-02 15:04"))
	case dailyToday:
		audit.Note = "今日每日积分已到账"
	default:
		audit.Note = "今日每日积分在账（余额口径）"
	}
	return audit, nil
}
