package pool

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

func newTestPool(t *testing.T, uids ...string) *Pool {
	t.Helper()
	p := New(Config{StateFile: t.TempDir() + "/state.json"})
	var auths []*auth.Auth
	for _, uid := range uids {
		auths = append(auths, &auth.Auth{Data: auth.Data{UID: uid, Nickname: uid, AccessToken: "tok"}})
	}
	p.SyncToDir(auths)
	return p
}

func TestPickRoundRobin(t *testing.T) {
	p := newTestPool(t, "a", "b", "c")
	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen[lease.UID]++
		lease.ReleaseSuccess(0)
	}
	for _, uid := range []string{"a", "b", "c"} {
		if seen[uid] != 2 {
			t.Fatalf("uid %s 被选中 %d 次，期望 2（轮转不均）: %v", uid, seen[uid], seen)
		}
	}
}

func TestPickExcludesFailed(t *testing.T) {
	p := newTestPool(t, "a", "b")
	exclude := map[string]bool{"a": true}
	for i := 0; i < 4; i++ {
		lease, err := p.Pick(exclude, 0)
		if err != nil {
			t.Fatal(err)
		}
		if lease.UID == "a" {
			t.Fatal("被排除的账号仍被选中")
		}
		lease.ReleaseSuccess(0)
	}
}

func TestNoAccount(t *testing.T) {
	p := newTestPool(t)
	if _, err := p.Pick(nil, 0); err != ErrNoAccount {
		t.Fatalf("空池应返回 ErrNoAccount, got %v", err)
	}
}

func TestPlanLimitCooldownThenRevive(t *testing.T) {
	p := newTestPool(t, "a")
	lease, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "plan_limit"
	lease.Release(&kind, "额度不足", time.Second)

	if _, err := p.Pick(nil, 0); err == nil {
		t.Fatal("额度冷却期间不该选到该账号")
	}
	entry := p.List()[0]
	if entry.CooldownKind != "plan_limit" || entry.CooldownUntil == 0 {
		t.Fatalf("冷却状态没落上: %+v", entry)
	}
	// 冷却不改变「可用账号」的语义，只是让 Pick 跳过。
	if counts := p.Counts(); counts.Cooling != 1 || counts.Healthy != 0 {
		t.Fatalf("Counts = %+v", counts)
	}
	// 人工解冻后恢复。
	if !p.Revive("a") {
		t.Fatal("Revive 失败")
	}
	if _, err := p.Pick(nil, 0); err != nil {
		t.Fatalf("解冻后应当可选: %v", err)
	}
}

// TestPlanLimitResidualBalanceShortsCooldown 守「积分还没用完不锁 12h」：
// plan_limit（1000007）是「本次请求预估消耗 > 余额」，不是账号没额度。
// 余额仍有残值（> 最低单次扣费 2 分）时只做短冷却（plan_low），让本次换号、
// 等余额刷新；账号短冷却到期后仍可承接选号判定付得起的小额请求。
func TestPlanLimitResidualBalanceShortsCooldown(t *testing.T) {
	p := newTestPool(t, "a")
	p.NoteCredits("a", 15)
	p.Update("a", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	lease, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "plan_limit"
	lease.Release(&kind, "额度不足", time.Second)

	st, _ := p.Get("a")
	if st.CooldownKind != "plan_low" {
		t.Fatalf("残值号应进 plan_low 短冷却，得到 %q（note=%q）", st.CooldownKind, st.CooldownNote)
	}
	if st.PlanBaseline != 0 {
		t.Fatalf("短冷却不该记额度冷却基线: %+v", st)
	}
	rest := st.CooldownUntil - time.Now().Unix()
	if rest <= 0 || rest > int64(planResidualCool.Seconds())+5 {
		t.Fatalf("短冷却时长应约 %s，实际剩 %ds", planResidualCool, rest)
	}
	// 短冷却到期后账号重新可选（不像 12h 冷却那样整半天退出）。
	p.Update("a", func(st *State) { st.CooldownUntil = 0 })
	if _, err := p.PickUID("a", 0); err != nil {
		t.Fatalf("短冷却结束后应可选: %v", err)
	}
}

// TestPlanLimitResidualRecordsPlanCapAndSkipsRepeatedFailure 守「短冷却到期后
// 不拿同一个残值号反复撞 1000007」：余额 15 分的号在需要 3 分的请求上被拒
// （余额快照偏高 / 实际更低）后记下 PlanCap=2；余额刷新返回同值不清上限，
// 后续付费请求直接跳过它；只有余额确实增长（到账）才放出来。
func TestPlanLimitResidualRecordsPlanCapAndSkipsRepeatedFailure(t *testing.T) {
	p := newTestPool(t, "a")
	p.NoteCredits("a", 15)
	p.Update("a", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	lease, err := p.Pick(nil, 3)
	if err != nil {
		t.Fatalf("余额 15 付得起 3 分: %v", err)
	}
	if lease.UID != "a" {
		t.Fatalf("应选到 a，得到 %s", lease.UID)
	}
	kind := "plan_limit"
	lease.Release(&kind, "额度不足", time.Second)
	st, _ := p.Get("a")
	if st.CooldownKind != "plan_low" {
		t.Fatalf("残值号应进 plan_low 短冷却: %+v", st)
	}
	if st.PlanCap != 2 || st.Credits != 15 {
		t.Fatalf("3 分请求失败应记 PlanCap=2 且保留余额快照 15: %+v", st)
	}
	// 模拟 5 分钟短冷却到期 + 余额刷新返回同值 15：上限保留，不再被选中。
	p.Update("a", func(st *State) {
		st.CooldownUntil, st.CooldownKind, st.CooldownNote = 0, "", ""
	})
	p.NoteCredits("a", 15)
	if _, err := p.Pick(nil, 3); err != ErrInsufficientCredits {
		t.Fatalf("短冷却到期但余额未增长，付费请求不应再选它，得到 %v", err)
	}
	if _, err := p.PickUID("a", 3); err != ErrInsufficientCredits {
		t.Fatalf("会话粘性同样不应再选受限号，得到 %v", err)
	}
	// x0 免费请求（minCredits=0）不收费，仍可走它。
	lease, err = p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("免费请求不该受余额上限影响: %v", err)
	}
	lease.ReleaseSuccess(0)
	// 余额到账（15 -> 315）才清掉上限。
	p.NoteCredits("a", 315)
	st, _ = p.Get("a")
	if st.PlanCap != 0 {
		t.Fatalf("余额增长应清掉 PlanCap: %+v", st)
	}
	if _, err := p.Pick(nil, 3); err != nil {
		t.Fatalf("余额增长后应可再选: %v", err)
	}
}

// TestPlanCapOnlyBlocksRequestsAtOrAboveFailedNeed 守 PlanCap 只封住「同等或
// 更大」的请求：余额 99 的号在需要 80 分的请求上失败后，需要 50 分的请求
// 仍可继续用它，不因一次失败把整个残值号废掉。
func TestPlanCapOnlyBlocksRequestsAtOrAboveFailedNeed(t *testing.T) {
	p := newTestPool(t, "a")
	p.NoteCredits("a", 99)
	p.Update("a", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	lease, err := p.Pick(nil, 80)
	if err != nil {
		t.Fatalf("余额 99 付得起 80 分: %v", err)
	}
	kind := "plan_limit"
	lease.Release(&kind, "额度不足", time.Second)
	st, _ := p.Get("a")
	if st.PlanCap != 79 {
		t.Fatalf("80 分请求失败应记 PlanCap=79: %+v", st)
	}
	p.Update("a", func(st *State) {
		st.CooldownUntil, st.CooldownKind, st.CooldownNote = 0, "", ""
	})
	if _, err := p.Pick(nil, 80); err != ErrInsufficientCredits {
		t.Fatalf("需要 80 分的请求应被 PlanCap 挡住，得到 %v", err)
	}
	lease, err = p.Pick(nil, 50)
	if err != nil {
		t.Fatalf("需要 50 分的请求仍应可用: %v", err)
	}
	lease.ReleaseSuccess(0)
}

// TestPlanLimitLowBalanceLongCooldownAndRevive 守「余额 <= 最低扣费才按 12h 冷却，
// 自动解冻只清额度冷却自身、不动人工暂停」。
func TestPlanLimitLowBalanceLongCooldownAndRevive(t *testing.T) {
	p := newTestPool(t, "a")
	p.NoteCredits("a", 2)
	p.Update("a", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	lease, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "plan_limit"
	lease.Release(&kind, "额度不足", time.Second)

	st, _ := p.Get("a")
	if st.CooldownKind != "plan_limit" || st.PlanBaseline != 2 {
		t.Fatalf("余额见底应走 12h plan_limit 并记录基线 2: %+v", st)
	}
	p.SetPaused("a", true)
	if !p.RevivePlanLimit("a") {
		t.Fatal("RevivePlanLimit 失败")
	}
	st, _ = p.Get("a")
	if st.CooldownKind != "" || st.CooldownUntil != 0 || st.PlanBaseline != 0 {
		t.Fatalf("额度冷却/基线应清掉: %+v", st)
	}
	if !st.Paused {
		t.Fatalf("自动解冻不该清除人工暂停: %+v", st)
	}
	if _, err := p.PickUID("a", 0); err == nil {
		t.Fatal("人工暂停的号解冻后仍不应被选中")
	}
	p.SetPaused("a", false)
	if _, err := p.PickUID("a", 0); err != nil {
		t.Fatalf("取消暂停后应可选: %v", err)
	}

	// 余额恰好 0：基线不能记 0（否则首次刷新到 300 会被当成基线写死）。
	p.NoteCredits("a", 0)
	lease, _ = p.PickUID("a", 0)
	lease.Release(&kind, "额度不足", time.Second)
	st, _ = p.Get("a")
	if st.CooldownKind != "plan_limit" || st.PlanBaseline != 1 {
		t.Fatalf("零余额冷却的基线应兜底为 1: %+v", st)
	}
	// 人工 Revive 仍保持全量清理语义（含基线）。
	p.Revive("a")
	st, _ = p.Get("a")
	if st.PlanBaseline != 0 || st.CooldownKind != "" {
		t.Fatalf("Revive 应清掉基线: %+v", st)
	}
}

// TestPickSkipsAccountsWithInsufficientCredits 守选号余额过滤：
// 已知余额低于 minCredits 的号（含余额 0 但刷新过的号）跳过；余额未知
// （从没刷过余额）不因过滤被排除；没有符合条件的号时返回 ErrNoAccount。
func TestPickSkipsAccountsWithInsufficientCredits(t *testing.T) {
	p := newTestPool(t, "low", "high", "zero", "unknown")
	p.NoteCredits("low", 10)
	p.Update("low", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	p.NoteCredits("high", 500)
	p.Update("high", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })
	p.Update("zero", func(st *State) { st.CreditAt = "2026-12-16T14:30:00+08:00" })

	// 需要 100 分：只有 high（500）够；low(10) 与 known-zero 被跳过；
	// unknown（Credits=0 且无 CreditAt）视为未知，也保留在候选。
	lease, err := p.Pick(nil, 100)
	if err != nil {
		t.Fatalf("应选到 high/unknown: %v", err)
	}
	got := map[string]bool{}
	if lease.UID != "high" && lease.UID != "unknown" {
		t.Fatalf("选到付不起的号: %s", lease.UID)
	}
	got[lease.UID] = true
	lease.ReleaseSuccess(0)
	for i := 0; i < 3; i++ {
		lease, err := p.Pick(nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if lease.UID == "low" || lease.UID == "zero" {
			t.Fatalf("余额不足的号不该被选中: %s", lease.UID)
		}
		lease.ReleaseSuccess(0)
	}

	// 把 high 与 unknown 都排除后，剩余可用号（low/zero）都被余额过滤排除 →
	// ErrInsufficientCredits（调用方直接按额度不足 429，不再退回不限余额去撞 1000007）。
	if _, err := p.Pick(map[string]bool{"high": true, "unknown": true}, 100); err != ErrInsufficientCredits {
		t.Fatalf("无付得起的号应返回 ErrInsufficientCredits, got %v", err)
	}
	// 没有可用账号（全冷却/禁用）才是 ErrNoAccount。
	if _, err := p.Pick(map[string]bool{"low": true, "high": true, "zero": true, "unknown": true}, 100); err != ErrNoAccount {
		t.Fatalf("全部被排除应返回 ErrNoAccount, got %v", err)
	}
	// 小额请求（需要 3 分）：low(10) 可用。
	if _, err := p.Pick(map[string]bool{"high": true, "unknown": true, "zero": true}, 3); err != nil {
		t.Fatalf("low 余额 10 应付得起 3 分: %v", err)
	}
}

// TestRestoreReleasesResidualPlanLimit 守重启时释放旧版「残值也锁 12h」的额度冷却：
// 旧代码对余额 95 分的号也锁 12h；新版残值号走 plan_low 短冷却 + 选号过滤，
// 重启恢复时应把这类残值冷却直接放出来（余额耗尽前继续承接小额请求）。
func TestRestoreReleasesResidualPlanLimit(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	until := time.Now().Add(12 * time.Hour).Unix()
	raw := `{"saved_at":"2026-12-15T22:00:00+08:00","pool":[{"uid":"a","cooldown_until":` +
		itoa(until) + `,"cooldown_kind":"plan_limit","cooldown_note":"额度不足","credits":95,"credit_at":"2026-12-16T14:30:00+08:00","total":5,"fail":5}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(Config{StateFile: path})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "tok"}}})
	if _, err := p.Restore(path); err != nil {
		t.Fatal(err)
	}
	st, ok := p.Get("a")
	if !ok || st.CooldownKind != "" || st.CooldownUntil != 0 || st.PlanBaseline != 0 {
		t.Fatalf("残值 95 的旧 plan_limit 冷却应被释放: %+v", st)
	}
	if st.Credits != 95 {
		t.Fatalf("余额应保留 95: %d", st.Credits)
	}
}

// TestRestoreLegacyPlanLimitRecordsBaseline 守余额见底的旧 plan_limit（credits=1）
// 仍保留冷却，且老状态没有 plan_baseline 时把已知余额记为基线。
func TestRestoreLegacyPlanLimitRecordsBaseline(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	until := time.Now().Add(12 * time.Hour).Unix()
	raw := `{"saved_at":"2026-12-15T22:00:00+08:00","pool":[{"uid":"a","cooldown_until":` +
		itoa(until) + `,"cooldown_kind":"plan_limit","cooldown_note":"额度不足","credits":1,"total":5,"fail":5}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(Config{StateFile: path})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "tok"}}})
	if _, err := p.Restore(path); err != nil {
		t.Fatal(err)
	}
	st, ok := p.Get("a")
	if !ok || st.CooldownKind != "plan_limit" || st.PlanBaseline != 1 {
		t.Fatalf("余额见底的老状态应保留冷却并记基线 1: %+v", st)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSoftRateBackoff(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.SoftRateBase = time.Second; c.SoftRateMax = 4 * time.Second })
	for i := 0; i < 3; i++ {
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次 Pick: %v", i, err)
		}
		kind := "soft_rate"
		lease.Release(&kind, "429", 0)
		// 退避是 1s→2s→4s，测试里不等真实时间：直接清掉冷却继续。
		p.Update("a", func(st *State) { st.CooldownUntil = 0 })
	}
	st, _ := p.Get("a")
	if st.SoftRateLevel < 2 {
		t.Fatalf("软冷却等级没有递增: %d", st.SoftRateLevel)
	}
	// 成功一次要清零退避等级。
	lease, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.ReleaseSuccess(time.Millisecond)
	st, _ = p.Get("a")
	if st.SoftRateLevel != 0 || st.CooldownUntil != 0 {
		t.Fatalf("成功后没清零: %+v", st)
	}
}

func TestRiskLockLongCooldownAndBackoff(t *testing.T) {
	p := newTestPool(t, "a")
	// 200109 只发生在 v2 流式选号上，用 PickV2 模拟真实命中路径（v1 命中会把
	// 整号一起锁，见 TestRiskLockOnNonStreamBlocksAllPicks）。
	lease, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	lease.Release(&kind, "200109", 0)
	st, _ := p.Get("a")
	if st.CooldownKind != "risk_lock" || st.CooldownNote == "" {
		t.Fatalf("风控锁定应记成 risk_lock: %+v", st)
	}
	if left := time.Until(time.Unix(st.CooldownUntil, 0)); left < riskLockBase-5*time.Second || left > riskLockBase+5*time.Second {
		t.Fatalf("首次风控冷却应约 %s，实际 %s", riskLockBase, left)
	}
	for i := 0; i < 8; i++ {
		p.Update("a", func(st *State) { st.CooldownUntil = 0 })
		lease, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次 PickV2: %v", i+2, err)
		}
		kind := "risk_lock"
		lease.Release(&kind, "200109", 0)
		st, _ = p.Get("a")
		if left := time.Until(time.Unix(st.CooldownUntil, 0)); left > riskLockMax+5*time.Second {
			t.Fatalf("第 %d 次风控冷却 %s 超过封顶 %s", i+2, left, riskLockMax)
		}
	}
	if st.RiskLockLevel < 5 {
		t.Fatalf("风控退避等级应当累加，got %d", st.RiskLockLevel)
	}
	p.Update("a", func(st *State) { st.CooldownUntil = 0 })
	lease, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.ReleaseSuccess(time.Millisecond)
	st, _ = p.Get("a")
	if st.RiskLockLevel != 0 || st.CooldownUntil != 0 || st.RiskBase != "" {
		t.Fatalf("成功后没清零: %+v", st)
	}
}

// TestRiskLockBaseMarkerSurvivesRestart 守 risk_base 标记落盘：6h 基数写入的
// 冷却带标记，重启恢复时原样保留剩余时长（哪怕只剩不足 3h），不再按剩余
// 时长补满——否则 12h 冷却剩 2h 时重启会被再推回 12h，白等 10h。
func TestRiskLockBaseMarkerSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	p := New(Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	lease, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	lease.Release(&kind, "200109", 0)
	st, _ := p.Get("a")
	if st.RiskBase != riskBaseVersion {
		t.Fatalf("6h 基数写入的风控冷却应带 risk_base=%q: %+v", riskBaseVersion, st)
	}
	// 再撞一次升到第 2 级（12h），然后模拟已过 10h、只剩 2h 时重启。
	p.Update("a", func(s *State) { s.CooldownUntil = 0 })
	lease, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(&kind, "200109", 0)
	st, _ = p.Get("a")
	if st.RiskLockLevel != 2 {
		t.Fatalf("退避等级应升到 2，got %d", st.RiskLockLevel)
	}
	short := time.Now().Add(2 * time.Hour).Unix()
	p.Update("a", func(s *State) { s.CooldownUntil = short })
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	p2 := New(Config{StateFile: dir + "/state.json"})
	p2.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	if _, err := p2.Restore(dir + "/state.json"); err != nil {
		t.Fatal(err)
	}
	st, _ = p2.Get("a")
	if st.CooldownUntil != short {
		t.Fatalf("带标记的风控冷却重启不应被延长: got %d want %d", st.CooldownUntil, short)
	}
	if st.RiskBase != riskBaseVersion {
		t.Fatalf("risk_base 标记未随状态恢复: %+v", st)
	}
}

// TestConcurrentSuccessDoesNotClearActiveRiskLock 守 2026-12-16 线上回归：
// 账号被 200109 风控锁冷却后，锁定前就在途的另一次请求成功返回，
// ReleaseSuccess 不能把 risk_lock 冷却与退避等级清零——否则 30 秒后锁定号
// 又被选号撞出第二次 200109，退避永远回到第 1 级。
func TestConcurrentSuccessDoesNotClearActiveRiskLock(t *testing.T) {
	p := newTestPool(t, "a")
	// 200109 是 v2 流式面的锁：用 PickV2 走真实命中路径。
	inflight, err := p.PickV2(nil, 0) // 锁定前就在途的请求
	if err != nil {
		t.Fatal(err)
	}
	locked, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	locked.Release(&kind, "200109", 0)

	inflight.ReleaseSuccess(time.Millisecond) // 晚到的成功不能清冷却
	st, _ := p.Get("a")
	if st.CooldownKind != "risk_lock" || st.RiskLockLevel != 1 || st.CooldownUntil == 0 {
		t.Fatalf("晚到的成功把风控冷却清零了: %+v", st)
	}
	if _, err := p.PickV2(nil, 0); err != ErrNoAccount {
		t.Fatalf("风控锁冷却期内不该还能被流式选到，err=%v", err)
	}

	// 冷却到期后再撞一次 200109 必须升级到第 2 级（2×riskLockBase），而不是从基数重新开始。
	p.Update("a", func(s *State) { s.CooldownUntil = 0 })
	lease, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(&kind, "200109", 0)
	st, _ = p.Get("a")
	if st.RiskLockLevel != 2 {
		t.Fatalf("第二次风控退避应累加到 2 级，got %d", st.RiskLockLevel)
	}
	if left := time.Until(time.Unix(st.CooldownUntil, 0)); left < riskLockBase*2-5*time.Second {
		t.Fatalf("第 2 级风控冷却应约 %s，实际 %s", riskLockBase*2, left)
	}
}

// TestRiskLockOnlyBlocksStreamPicks 守「200109 只锁流式」：账号在 v2 撞 200109
// 进入风控冷却后，流式（v2）选号选不到它，非流式（v1）仍可选到并成功；非流式
// 上的成功不能解除风控锁，非流式上的其它错误也不能覆盖风控冷却槽（否则短冷却
// 到期后该号会被放回 v2 候选）。
func TestRiskLockOnlyBlocksStreamPicks(t *testing.T) {
	p := newTestPool(t, "a")
	locked, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	locked.Release(&kind, "200109", 0)
	st, _ := p.Get("a")
	origUntil := st.CooldownUntil

	// 流式：全部入口都选不到。
	if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("风控冷却期内 PickV2 不该选到该号，err=%v", err)
	}
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("风控冷却期内 PickUIDV2 不该选到该号，err=%v", err)
	}
	// 非流式：照常可选（整个池只有这一个号，也必须成功）。
	lease, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("风控冷却只该锁流式，非流式仍应选到该号: %v", err)
	}
	if lease.UID != "a" {
		t.Fatalf("非流式选到 %q，期望 a", lease.UID)
	}
	// 非流式成功不能解除风控锁：统计照记，冷却/等级原样保留。
	lease.ReleaseSuccess(time.Millisecond)
	st, _ = p.Get("a")
	if st.CooldownKind != "risk_lock" || st.RiskLockLevel != 1 || st.CooldownUntil != origUntil {
		t.Fatalf("非流式成功把风控冷却改掉了: %+v", st)
	}
	if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("非流式成功之后流式仍应被挡，err=%v", err)
	}

	// 非流式路径上的其它错误：不能覆盖风控冷却槽，冷却期内 v2 依然选不到。
	for _, k := range []string{"gateway", "busy", "not_found", "soft_rate"} {
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatalf("%s 前非流式应能选到该号: %v", k, err)
		}
		kk := ErrKind(k)
		lease.Release(&kk, "v1-side "+k, 0)
		st, _ = p.Get("a")
		if st.CooldownKind != "risk_lock" || st.CooldownUntil != origUntil || st.RiskLockLevel != 1 {
			t.Fatalf("非流式错误 %s 覆盖了风控冷却槽: %+v", k, st)
		}
		if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrNoAccount) {
			t.Fatalf("非流式错误 %s 之后流式仍应被挡（该号不该回到 v2 候选），err=%v", k, err)
		}
	}

	// server 连续失败仍按熔断挡住整号（BreakerUntil），同样不改写风控冷却槽。
	// 前面 4 次非流式失败已把 FailCount 累到阈值以上，这一次 server 失败就应熔断。
	lease, err = p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("熔断前非流式应能选到该号: %v", err)
	}
	sk := ErrKind("server")
	lease.Release(&sk, "upstream 5xx", 0)
	st, _ = p.Get("a")
	if st.CooldownKind != "risk_lock" || st.CooldownUntil != origUntil {
		t.Fatalf("server 熔断改写了风控冷却槽: %+v", st)
	}
	if st.BreakerUntil <= time.Now().Unix() {
		t.Fatalf("FailCount 已过阈值，server 失败应触发熔断: %+v", st)
	}
	if _, err := p.Pick(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("熔断期间非流式也不该选到该号，err=%v", err)
	}
}

// TestPickWaitSkipRiskLockedExcludesRiskLocked：生图走 /llm/v2 网关，不享受
// 「风控锁只锁流式」对 v1 非流式 chat 的放行，冷却中的号照样不参选。
func TestPickWaitSkipRiskLockedExcludesRiskLocked(t *testing.T) {
	p := newTestPool(t, "a")
	locked, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	locked.Release(&kind, "200109", 0)

	if _, err := p.PickWaitSkipRiskLocked(context.Background(), nil, 0, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("生图选号入口不该选到风控冷却中的号，err=%v", err)
	}
	// 对照：v1 非流式入口仍可。
	lease, err := p.PickWait(context.Background(), nil, 0, 0)
	if err != nil || lease.UID != "a" {
		t.Fatalf("v1 非流式入口应仍可选到: lease=%v err=%v", lease, err)
	}
	lease.ReleaseSuccess(0)
}

// TestRiskLockOnNonStreamBlocksAllPicks：若 200109 在非流式（v1）路径上也命中，
// 置 RiskLockAll，冷却期内整号退出选号（v1/v2 都选不到）；冷却过期后正常清掉标记。
func TestRiskLockOnNonStreamBlocksAllPicks(t *testing.T) {
	p := newTestPool(t, "a")
	lease, err := p.Pick(nil, 0) // v1 非流式选到的租约
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	lease.Release(&kind, "200109", 0)
	st, _ := p.Get("a")
	if !st.RiskLockAll {
		t.Fatalf("非流式命中 200109 应置 RiskLockAll: %+v", st)
	}
	if st.CooldownKind != "risk_lock" {
		t.Fatalf("冷却类型应为 risk_lock: %+v", st)
	}
	if _, err := p.Pick(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("非流式也命中过 200109 时不该再被非流式选到，err=%v", err)
	}
	if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("非流式也命中过 200109 时不该再被流式选到，err=%v", err)
	}
	if _, err := p.PickUID("a", 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("非流式也命中过 200109 时粘性入口也不该放行，err=%v", err)
	}

	// 冷却过期后恢复正常；下一次若只在流式命中，不再沿用「整号锁」。
	p.Update("a", func(s *State) { s.CooldownUntil = 0 })
	lease, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.ReleaseSuccess(time.Millisecond)
	st, _ = p.Get("a")
	if st.RiskLockAll || st.RiskLockLevel != 0 || st.CooldownUntil != 0 {
		t.Fatalf("冷却过期后的成功应清掉风控标记: %+v", st)
	}

	lease, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(&kind, "200109", 0)
	st, _ = p.Get("a")
	if st.RiskLockAll {
		t.Fatalf("过期后重新在 v2 命中：不应沿用旧的整号锁标记: %+v", st)
	}
	if _, err := p.Pick(nil, 0); err != nil {
		t.Fatalf("v2 命中后非流式仍应可用: %v", err)
	}
}

// TestConcurrentSuccessDoesNotClearActivePlanCooldown 同守 plan_limit / plan_low：
// 早于欠费拒绝就在途的小额请求成功，不能把额度冷却清掉让号立刻再撞 1000007。
func TestConcurrentSuccessDoesNotClearActivePlanCooldown(t *testing.T) {
	p := newTestPool(t, "a")
	p.Update("a", func(s *State) { s.Credits = 100 })
	inflight, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kind := "plan_limit"
	rejected.Release(&kind, "1000007", 0)
	inflight.ReleaseSuccess(time.Millisecond)
	st, _ := p.Get("a")
	if st.CooldownKind == "" || st.CooldownUntil == 0 {
		t.Fatalf("晚到的成功把额度冷却清零了: %+v", st)
	}
}

func TestSessionDeadDisablesAfterThree(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.SoftRateBase = time.Second })
	for i := 0; i < 3; i++ {
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次 Pick: %v", i, err)
		}
		kind := "session_dead"
		lease.Release(&kind, "401", 0)
		// 冷却 2 分钟（生产值），测试里直接清掉。
		p.Update("a", func(st *State) { st.CooldownUntil = 0 })
	}
	st, _ := p.Get("a")
	if !st.Disabled {
		t.Fatalf("连续 3 次 401 应当自动禁用: %+v", st)
	}
	if _, err := p.Pick(nil, 0); err == nil {
		t.Fatal("禁用账号不该被选中")
	}
}

func TestBreakerTrips(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.BreakerThresh = 2; c.BreakerCool = time.Second })
	for i := 0; i < 2; i++ {
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		kind := "server"
		lease.Release(&kind, "500", 0)
	}
	st, _ := p.Get("a")
	if st.BreakerUntil == 0 {
		t.Fatalf("连续 5xx 应当熔断: %+v", st)
	}
	if _, err := p.Pick(nil, 0); err == nil {
		t.Fatal("熔断期间不该被选中")
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := p.Pick(nil, 0); err != nil {
		t.Fatalf("熔断到期后应恢复: %v", err)
	}
}

func TestClientErrorDoesNotPunish(t *testing.T) {
	p := newTestPool(t, "a")
	lease, _ := p.Pick(nil, 0)
	kind := "client"
	lease.Release(&kind, "invalid model", 0)
	st, _ := p.Get("a")
	if st.CooldownUntil != 0 || st.Disabled {
		t.Fatalf("参数错误不该罚号: %+v", st)
	}
	if _, err := p.Pick(nil, 0); err != nil {
		t.Fatalf("仍应可选: %v", err)
	}
}

func TestContextLimitReleaseDoesNotPunish(t *testing.T) {
	p := newTestPool(t, "a")
	lease, _ := p.Pick(nil, 0)
	kind := "context_length_exceeded"
	lease.Release(&kind, "input exceeds context limit", 0)
	st, _ := p.Get("a")
	if st.CooldownUntil != 0 || st.Disabled || st.Fail != 0 || st.FailCount != 0 || st.Total != 0 {
		t.Fatalf("上下文超限不该罚号或进账号统计: %+v", st)
	}
	if st.LastError == "" {
		t.Fatal("应保留 last_error 供排障")
	}
	if _, err := p.Pick(nil, 0); err != nil {
		t.Fatalf("仍应可选: %v", err)
	}
}

func TestPickUIDAndPause(t *testing.T) {
	p := newTestPool(t, "a", "b")
	lease, err := p.PickUID("b", 0)
	if err != nil {
		t.Fatal(err)
	}
	if lease.UID != "b" {
		t.Fatalf("PickUID 选到了 %s", lease.UID)
	}
	lease.ReleaseSuccess(0)
	p.SetPaused("b", true)
	if _, err := p.PickUID("b", 0); err == nil {
		t.Fatal("暂停账号不该被选中")
	}
	p.SetPaused("b", false)
	if _, err := p.PickUID("b", 0); err != nil {
		t.Fatalf("恢复后应可选: %v", err)
	}
}

func TestStatePersistRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := New(Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	lease, _ := p.Pick(nil, 0)
	kind := "plan_limit"
	lease.Release(&kind, "欠费", time.Second)
	// 余额见底（2 分）才保留 12h plan_limit 冷却；残值 >2 分的旧冷却在 Restore
	// 时会被释放（见 TestRestoreReleasesResidualPlanLimit）。
	p.NoteCredits("a", 2)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}

	p2 := New(Config{StateFile: dir + "/state.json"})
	p2.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	restored, err := p2.Restore(dir + "/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if restored != 1 {
		t.Fatalf("恢复数量 = %d", restored)
	}
	st, ok := p2.Get("a")
	if !ok || st.CooldownKind != "plan_limit" || st.Credits != 2 {
		t.Fatalf("状态没恢复: %+v", st)
	}
	if st.InFlight != 0 {
		t.Fatal("在途计数不该被持久化")
	}
}

// TestStateRiskLockAllPersistAndExpiry 守 RiskLockAll 落盘/恢复：冷却未过期时
// 重启后仍要整号退出选号；冷却已过期时 Restore 要清掉标记（不能带到下一次
// 无关的请求上）。
func TestStateRiskLockAllPersistAndExpiry(t *testing.T) {
	dir := t.TempDir()
	p := New(Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	lease, err := p.Pick(nil, 0) // 非流式命中 200109
	if err != nil {
		t.Fatal(err)
	}
	kind := "risk_lock"
	lease.Release(&kind, "200109", 0)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}

	p2 := New(Config{StateFile: dir + "/state.json"})
	p2.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	if _, err := p2.Restore(dir + "/state.json"); err != nil {
		t.Fatal(err)
	}
	st, _ := p2.Get("a")
	if !st.RiskLockAll || st.CooldownKind != "risk_lock" {
		t.Fatalf("RiskLockAll 未随状态恢复: %+v", st)
	}
	if _, err := p2.Pick(nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("重启后冷却未过期，非流式也应被整号锁挡住: %v", err)
	}

	// 把冷却改成已过期再落盘恢复：标记与冷却都应被 Restore 清掉。
	p2.Update("a", func(s *State) { s.CooldownUntil = time.Now().Add(-time.Minute).Unix() })
	if err := p2.Flush(); err != nil {
		t.Fatal(err)
	}
	p3 := New(Config{StateFile: dir + "/state.json"})
	p3.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	if _, err := p3.Restore(dir + "/state.json"); err != nil {
		t.Fatal(err)
	}
	st, _ = p3.Get("a")
	if st.RiskLockAll || st.CooldownKind != "" {
		t.Fatalf("过期恢复后应清掉风控标记: %+v", st)
	}
	if _, err := p3.PickV2(nil, 0); err != nil {
		t.Fatalf("冷却过期后流式应恢复可选: %v", err)
	}
}

func TestStateDropsRemovedAccount(t *testing.T) {
	dir := t.TempDir()
	p := New(Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	_ = p.Flush()

	// 账号文件被删掉后，状态不该阴魂不散地留在池里。
	p2 := New(Config{StateFile: dir + "/state.json"})
	p2.SyncToDir(nil)
	restored, err := p2.Restore(dir + "/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if restored != 0 {
		t.Fatalf("已删除账号的状态仍被恢复 %d 条", restored)
	}
}

func TestExpiredCooldownClearedOnRestore(t *testing.T) {
	dir := t.TempDir()
	p := New(Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	p.Update("a", func(st *State) { st.CooldownUntil = time.Now().Add(-time.Hour).Unix(); st.CooldownKind = "soft_rate" })
	_ = p.Flush()

	p2 := New(Config{StateFile: dir + "/state.json"})
	p2.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	if _, err := p2.Restore(dir + "/state.json"); err != nil {
		t.Fatal(err)
	}
	st, _ := p2.Get("a")
	if st.CooldownUntil != 0 || st.CooldownKind != "" {
		t.Fatalf("过期冷却没清理: %+v", st)
	}
}

func TestMaxInFlightSoftCap(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.MaxInFlight = 1 })
	first, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 第二个请求仍然能选到（软上限）：宁可多排一个，也不要把请求直接拒掉。
	second, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("软上限不该拒绝请求: %v", err)
	}
	st, _ := p.Get("a")
	if st.InFlight != 2 {
		t.Fatalf("在途 = %d, want 2", st.InFlight)
	}
	first.ReleaseSuccess(0)
	second.ReleaseSuccess(0)
	st, _ = p.Get("a")
	if st.InFlight != 0 {
		t.Fatalf("释放后仍在途 %d", st.InFlight)
	}
}

func TestNextPlanReset(t *testing.T) {
	// 凌晨 3 点：重置应在当天 4 点。
	loc := shanghai()
	at3 := time.Date(2026, 10, 26, 3, 0, 0, 0, loc)
	reset := NextPlanReset(at3)
	if reset.Hour() != 4 || reset.Day() != 26 {
		t.Fatalf("3 点 → %v", reset)
	}
	// 上午 10 点：重置应推到次日 4 点。
	at10 := time.Date(2026, 10, 26, 10, 0, 0, 0, loc)
	reset = NextPlanReset(at10)
	if reset.Hour() != 4 || reset.Day() != 27 {
		t.Fatalf("10 点 → %v", reset)
	}
}

// TestPickWaitQueuesWhenFull 守卫「在途满时先等、不硬塞给上游」。
//
// 上游单账号并发 12 起回 429 limiter_request_error（实测）。所以名额满的时候
// 等一会儿比打过去换一个 60 秒冷却划算。
func TestPickWaitQueuesWhenFull(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.MaxInFlight = 1 })

	lease, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("第一个请求应当拿到号: %v", err)
	}
	// 200ms 后归还名额。
	go func() {
		time.Sleep(200 * time.Millisecond)
		lease.ReleaseSuccess(0)
	}()

	start := time.Now()
	lease2, err := p.PickWait(context.Background(), nil, 0, 2*time.Second)
	waited := time.Since(start)
	if err != nil {
		t.Fatalf("等待后应当拿到号: %v", err)
	}
	defer lease2.ReleaseSuccess(0)
	if waited < 150*time.Millisecond {
		t.Fatalf("应当真的等了（实际 %v）", waited)
	}
	if waited > 1500*time.Millisecond {
		t.Fatalf("等太久（实际 %v）", waited)
	}
}

// TestPickWaitFallsBackWhenTimeout 等不到名额时软回退（宁可多排一个也别 503）。
func TestPickWaitFallsBackWhenTimeout(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.MaxInFlight = 1 })
	lease, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.ReleaseSuccess(0)

	start := time.Now()
	lease2, err := p.PickWait(context.Background(), nil, 0, 120*time.Millisecond)
	if err != nil {
		t.Fatalf("软回退不该报错: %v", err)
	}
	defer lease2.ReleaseSuccess(0)
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("应当等满再回退（实际 %v）", elapsed)
	}
	if lease2.UID != "a" {
		t.Fatalf("回退也要选到唯一那个号: %q", lease2.UID)
	}
}

// TestPickWaitContextCanceled 客户端断开时立刻返回，不占着名额空等。
func TestPickWaitContextCanceled(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.MaxInFlight = 1 })
	lease, _ := p.Pick(nil, 0)
	defer lease.ReleaseSuccess(0)

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.PickWait(ctx, nil, 0, 5*time.Second); err == nil {
		t.Fatal("ctx 取消后应当返回错误")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("不该等满 5s（实际 %v）", elapsed)
	}
}

// TestSoftRateDefaultsAreMinutes 守「429 冷却默认值必须是分钟级」。
//
// 2026-10-30 线上事故：上游 429 是秒级恢复的（被判「第 7 级退避、冷却 1.1h」
// 的账号直接打上游，两个出口 IP 各 2 个请求全部 200），而网关按 60s 起、
// 2h 封顶做指数退避。一个客户端连撞几次就把全池锁死，75% 的请求变成
// 503「没有可用账号」。默认值就是那次事故的修复：一次抖动只该损失一个回合。
func TestSoftRateDefaultsAreMinutes(t *testing.T) {
	p := New(Config{StateFile: ""})
	cfg := p.Config()
	if cfg.SoftRateBase > 30*time.Second {
		t.Fatalf("SoftRateBase 应 ≤30s（上游秒级恢复），got %s", cfg.SoftRateBase)
	}
	if cfg.SoftRateMax > 10*time.Minute {
		t.Fatalf("SoftRateMax 应 ≤10min（锁太久等于自己废号），got %s", cfg.SoftRateMax)
	}
}

// TestSoftRateCooldownNeverExceedsMax 守「连续 429 也不会把号锁几十分钟」。
func TestSoftRateCooldownNeverExceedsMax(t *testing.T) {
	p := newTestPool(t, "a")
	limit := p.Config().SoftRateMax
	for i := 0; i < 12; i++ {
		p.Update("a", func(st *State) { st.CooldownUntil = 0 })
		lease, err := p.Pick(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次 Pick: %v", i+1, err)
		}
		kind := "soft_rate"
		lease.Release(&kind, "429", 0)
		st, _ := p.Get("a")
		if left := time.Until(time.Unix(st.CooldownUntil, 0)); left > limit+2*time.Second {
			t.Fatalf("第 %d 次 429 冷却 %s 超过封顶 %s", i+1, left, limit)
		}
	}
	st, _ := p.Get("a")
	if st.SoftRateLevel < 5 {
		t.Fatalf("连续 429 时退避等级应当累加，got %d", st.SoftRateLevel)
	}
}

// 账号集合变更要通知注册方（本地多 IP 出口靠它同步绑定）。
func TestPoolChangeHookFires(t *testing.T) {
	p := New(Config{StateFile: t.TempDir() + "/state.json"})
	var mu sync.Mutex
	fired := 0
	var last []string
	p.SetChangeHook(func(uids []string) {
		mu.Lock()
		fired++
		last = append([]string(nil), uids...)
		mu.Unlock()
	})
	p.Add(&auth.Auth{Data: auth.Data{UID: "a", AccessToken: "t"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "b", AccessToken: "t"}})
	p.Remove("a")
	mu.Lock()
	defer mu.Unlock()
	if fired != 3 {
		t.Fatalf("回调次数 = %d，应为 3（两次 Add + 一次 Remove）", fired)
	}
	if len(last) != 1 || last[0] != "b" {
		t.Fatalf("最后一次 uid 快照 = %v，应为 [b]", last)
	}
}

// 登录态连续失效（3 次）自动禁用要打 AutoDisabled 标记；密码重登成功换票后
// 只恢复这种自动禁用与 session_dead 计数，人工禁用绝不能被自动续期悄悄解开。
func TestNoteTokenRenewedClearsOnlyAutoDisable(t *testing.T) {
	p := New(Config{StateFile: t.TempDir() + "/state.json"})
	a := &auth.Auth{Data: auth.Data{UID: "a", Nickname: "a", AccessToken: "tok", Phone: "16500000001", Password: "Pwd!12345"}}
	b := &auth.Auth{Data: auth.Data{UID: "b", Nickname: "b", AccessToken: "tok"}}
	p.SyncToDir([]*auth.Auth{a, b})

	p.mu.Lock()
	st := p.states["a"]
	for i := 0; i < 3; i++ {
		p.applyPenaltyLocked(st, "session_dead", time.Now(), 0, true)
	}
	p.mu.Unlock()
	stA, _ := p.Get("a")
	if !stA.Disabled || !stA.AutoDisabled || stA.SessionDead != 3 {
		t.Fatalf("3 次登录态失效应自动禁用并打标: %+v", stA)
	}

	// 人工禁用 + 残留 session_dead 计数：续期只清计数，不解除禁用。
	p.mu.Lock()
	stB := p.states["b"]
	stB.Disabled = true
	stB.SessionDead = 2
	stB.CooldownKind = "session_dead"
	p.mu.Unlock()

	p.NoteTokenRenewed("a")
	p.NoteTokenRenewed("b")
	gotA, _ := p.Get("a")
	if gotA.Disabled || gotA.AutoDisabled || gotA.SessionDead != 0 || gotA.CooldownKind != "" {
		t.Fatalf("自动禁用的号续期成功后应恢复可用: %+v", gotA)
	}
	gotB, _ := p.Get("b")
	if !gotB.Disabled || gotB.SessionDead != 0 || gotB.CooldownKind != "" {
		t.Fatalf("人工禁用的号续期后仍应禁用，只清登录态计数: %+v", gotB)
	}

	// 面板视图带 has_password / has_phone（布尔，不回显凭据）。
	for _, e := range p.List() {
		if e.UID == "a" && (!e.HasPassword || !e.HasPhone) {
			t.Fatalf("有手机号密码的号应标记 has_password/has_phone: %+v", e)
		}
		if e.UID == "b" && (e.HasPassword || e.HasPhone) {
			t.Fatalf("无手机号密码的号不应标记: %+v", e)
		}
	}
}

// TestV2MaxInFlightCapsStreamConcurrency 守第 4 项：v2 单号并发上限。
//
// 流式是 200109 的命中面，「多会话同时打一个号」是已知风控特征；V2MaxInFlight
// 比 MaxInFlight 更严、只管 v2：同号 v2 槽位满时 requireUnder 路径返回
// ErrNoCapacity（PickWaitV2 等 QueueWait），不阻塞 v1 选号，也不影响别的号。
func TestV2MaxInFlightCapsStreamConcurrency(t *testing.T) {
	p := newTestPool(t, "a", "b")
	p.Configure(func(c *Config) { c.V2MaxInFlight = 1 })

	l1, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	// a 的 v2 槽位已满：粘性再指 a 应拒绝（交给普通选号），普通 v2 选号落到 b。
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a 已占满 v2 并发，PickUIDV2 应返回 ErrNoCapacity，got %v", err)
	}
	l2, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l2.UID != "b" {
		t.Fatalf("a 满 v2 并发时应溢出到 b，实际 %s", l2.UID)
	}
	// 两个号 v2 槽位都满：requireUnder 路径（PickWaitV2 的核心）应等不到位。
	p.mu.Lock()
	_, err = p.pickLocked(nil, 0, true, true, false, true)
	p.mu.Unlock()
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("全池 v2 并发已满时 requireUnder 应返回 ErrNoCapacity，got %v", err)
	}
	// v1 非流式不受 v2 并发上限约束（InFlight 还 < MaxInFlight）。
	l3, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatalf("v1 选号不该被 v2 并发上限挡住: %v", err)
	}
	l3.ReleaseSuccess(0)
	// 释放一个 v2 租约后槽位回来。
	l1.ReleaseSuccess(0)
	l4, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatalf("释放后 a 的 v2 槽位应恢复: %v", err)
	}
	l2.ReleaseSuccess(0)
	l4.ReleaseSuccess(0)
	st, _ := p.Get("a")
	if st.V2InFlight != 0 || st.InFlight != 0 {
		t.Fatalf("全部释放后计数应归零: v2=%d all=%d", st.V2InFlight, st.InFlight)
	}
}

// TestV1InFlightLimitSeparateFromV2 守 v1（非流式）单号在途上限与 v2 分开：
// 默认 v1=10、v2=2；各看各的在途计数（V1InFlight / V2InFlight），互不占槽——
// v2 在途不占 v1 的名额，v1 打满也不挡 v2。
func TestV1InFlightLimitSeparateFromV2(t *testing.T) {
	p := newTestPool(t, "a")
	cfg := p.Config()
	if cfg.MaxInFlight != 10 || cfg.V2MaxInFlight != 2 {
		t.Fatalf("默认上限应为 v1=10、v2=2，得到 v1=%d v2=%d", cfg.MaxInFlight, cfg.V2MaxInFlight)
	}
	p.Configure(func(c *Config) { c.MaxInFlight = 2; c.V2MaxInFlight = 1 })

	v2a, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatalf("v2 选号: %v", err)
	}
	// v2 在途 1 个不占 v1 名额：v1 仍可放行 2 个。
	v1a, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatalf("v2 在途不应占 v1 名额: %v", err)
	}
	v1b, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatalf("v1 第 2 个选号: %v", err)
	}
	// v1 到上限：粘性 PickUID 交回普通选号（ErrNoCapacity），严格选号也 ErrNoCapacity。
	if _, err := p.PickUID("a", 0); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("v1 在途满时 PickUID 应 ErrNoCapacity，got %v", err)
	}
	p.mu.Lock()
	_, errV1 := p.pickLocked(nil, 0, true, false, true, false)
	p.mu.Unlock()
	if !errors.Is(errV1, ErrNoCapacity) {
		t.Fatalf("v1 在途满时严格选号应 ErrNoCapacity，got %v", errV1)
	}
	st, _ := p.Get("a")
	if st.InFlight != 3 || st.V1InFlight != 2 || st.V2InFlight != 1 {
		t.Fatalf("分通道在途计数不对: all=%d v1=%d v2=%d", st.InFlight, st.V1InFlight, st.V2InFlight)
	}
	// v1 打满不挡 v2：释放 v2 槽后，v2 仍能选。
	v2a.ReleaseSuccess(0)
	v2b, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatalf("v1 在途满不应挡住 v2: %v", err)
	}
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("v2 槽位满时 PickUIDV2 应 ErrNoCapacity，got %v", err)
	}
	// 释放一个 v1 名额后 v1 可再选。
	v1a.ReleaseSuccess(0)
	v1c, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatalf("释放 v1 后应可再选: %v", err)
	}
	// v1 释放只减 V1InFlight，不动 V2InFlight；全部释放后都归零。
	v1b.ReleaseSuccess(0)
	v1c.ReleaseSuccess(0)
	v2b.ReleaseSuccess(0)
	st, _ = p.Get("a")
	if st.InFlight != 0 || st.V1InFlight != 0 || st.V2InFlight != 0 {
		t.Fatalf("释放后计数应归零: all=%d v1=%d v2=%d", st.InFlight, st.V1InFlight, st.V2InFlight)
	}
}

// TestV2MaxInFlightDoesNotBlockV1 守并发上限只在流式路径生效：v1/生图可以
// 把号占满 MaxInFlight，但 v2 槽位仍按自己的上限算。
func TestV2MaxInFlightDoesNotBlockV1(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.V2MaxInFlight = 2; c.MaxInFlight = 5 })
	v1a, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	v1b, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 两个 v1 在途不影响 v2 的独立计数。
	v2, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatalf("v1 在途不应占用 v2 并发槽位: %v", err)
	}
	if st, _ := p.Get("a"); st.V2InFlight != 1 || st.InFlight != 3 {
		t.Fatalf("计数不对: v2=%d all=%d", st.V2InFlight, st.InFlight)
	}
	// 释放 v1 只减总在途，不减 v2 在途。
	v1a.ReleaseSuccess(0)
	if st, _ := p.Get("a"); st.V2InFlight != 1 || st.InFlight != 2 {
		t.Fatalf("释放 v1 误动了 v2 计数: v2=%d all=%d", st.V2InFlight, st.InFlight)
	}
	v1b.ReleaseSuccess(0)
	v2.ReleaseSuccess(0)
}

// TestRestoreExtendsShortLegacyRiskLock 守升级迁移：旧版按 30m 基数写的
// risk_lock（无 risk_base 标记、note 是旧基数时长）重启恢复时补足到该等级
// 应有的冷却；带标记或本标记上线前由 6h 基数写入的存量，一律不再延长时长。
func TestRestoreExtendsShortLegacyRiskLock(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	p := newTestPool(t, "a")
	p.Configure(func(c *Config) { c.StateFile = path })
	writeAndRestore := func(raw string) State {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Restore(path); err != nil {
			t.Fatal(err)
		}
		st, _ := p.Get("a")
		return st
	}
	now := time.Now()
	// 旧版 30m 基数 lvl1 的尾巴（15m 后到期）→ 补到 6h。
	shortUntil := now.Add(15 * time.Minute).Unix()
	st := writeAndRestore(`{"saved_at":"2026-01-01T00:00:00Z","pool":[{"uid":"a","cooldown_until":` +
		itoa64(shortUntil) + `,"cooldown_kind":"risk_lock","cooldown_note":"风控锁定（200109），冷却 30m（第 1 级退避）","risk_lock_level":1}]}`)
	if st.CooldownKind != "risk_lock" || st.RiskLockLevel != 1 {
		t.Fatalf("风控冷却类型/等级应保留: %+v", st)
	}
	if left := time.Until(time.Unix(st.CooldownUntil, 0)); left < riskLockBase-5*time.Second || left > riskLockBase+5*time.Second {
		t.Fatalf("剩余不足 6h 的旧风控冷却应补足到约 %s，实际 %s", riskLockBase, left)
	}
	if st.RiskBase != riskBaseVersion {
		t.Fatalf("迁移后应打上 risk_base 标记: %+v", st)
	}
	// 高等级旧尾巴（30m 基数下 lvl3 也只剩 20 分钟）应补到封顶 12h，而不是 6h。
	shortLvl3 := now.Add(20 * time.Minute).Unix()
	st = writeAndRestore(`{"saved_at":"2026-01-01T00:00:00Z","pool":[{"uid":"a","cooldown_until":` +
		itoa64(shortLvl3) + `,"cooldown_kind":"risk_lock","risk_lock_level":3}]}`)
	if left := time.Until(time.Unix(st.CooldownUntil, 0)); left < riskLockMax-5*time.Second || left > riskLockMax+5*time.Second {
		t.Fatalf("lvl3 旧尾巴应补到封顶 %s，实际 %s", riskLockMax, left)
	}
	// 回归：带 risk_base 标记的 12h 冷却只剩 2h 时重启，不得再按剩余时长补满
	// （旧逻辑「剩余 < 3h」把新基数快到期误判成旧尾巴，会白等 10h）。
	shortNew := now.Add(2 * time.Hour).Unix()
	st = writeAndRestore(`{"saved_at":"2026-01-01T00:00:00Z","pool":[{"uid":"a","cooldown_until":` +
		itoa64(shortNew) + `,"cooldown_kind":"risk_lock","cooldown_note":"风控锁定（200109），冷却 12.0h（第 2 级退避）","risk_lock_level":2,"risk_base":"6h"}]}`)
	if st.CooldownUntil != shortNew {
		t.Fatalf("带标记的 6h 基数冷却不应被重启延长: got %d want %d", st.CooldownUntil, shortNew)
	}
	// 标记上线前的存量：6h 基数写入（note 为 12.0h / 6.0h）但没有 risk_base 字段，
	// 只补标记，不动到期时间（线上「重启时按 12.0h 冷却补足」的号就是这种）。
	midLegacy := now.Add(11*time.Hour + 19*time.Minute).Unix()
	st = writeAndRestore(`{"saved_at":"2026-01-01T00:00:00Z","pool":[{"uid":"a","cooldown_until":` +
		itoa64(midLegacy) + `,"cooldown_kind":"risk_lock","cooldown_note":"风控锁定（200109），重启时按 12.0h 冷却补足","risk_lock_level":2}]}`)
	if st.CooldownUntil != midLegacy || st.RiskBase != riskBaseVersion {
		t.Fatalf("6h 基数存量应只补标记不改到期: %+v", st)
	}
	// 没有标记但剩余超过旧版 8h 封顶的记录只可能是新基数写入，同样不动到期时间。
	longUntil := now.Add(10 * time.Hour).Unix()
	st = writeAndRestore(`{"saved_at":"2026-01-01T00:00:00Z","pool":[{"uid":"a","cooldown_until":` +
		itoa64(longUntil) + `,"cooldown_kind":"risk_lock","risk_lock_level":2}]}`)
	if st.CooldownUntil != longUntil {
		t.Fatalf("剩余 ≥8h 的风控冷却不应被改: got %d want %d", st.CooldownUntil, longUntil)
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
