package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

// newBudgetPool 建一个两账号池并打开 v2 预算。
func newBudgetPool(t *testing.T, perMin int64, reject bool) *Pool {
	t.Helper()
	p := newTestPool(t, "a", "b")
	p.Configure(func(c *Config) {
		c.V2TokensPerMin = perMin
		c.V2BudgetReject = reject
	})
	return p
}

func TestV2BudgetSpillsOverToOtherAccount(t *testing.T) {
	p := newBudgetPool(t, 1000, true)

	lease, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatalf("首次选 a: %v", err)
	}
	lease.ChargeV2(1500)
	lease.ReleaseSuccess(0)

	// a 已透支：指定选 a 应被预算挡下，普通选号应溢出到 b。
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrV2Budget) {
		t.Fatalf("透支的 a 应返回 ErrV2Budget，got %v", err)
	}
	next, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatalf("溢出选号: %v", err)
	}
	if next.UID != "b" {
		t.Fatalf("预算溢出应选 b，实际选了 %s", next.UID)
	}
	next.ReleaseSuccess(0)

	// 非 v2 选号（v1 非流式 / 生图）不受预算影响：a 仍可被 Pick 选中。
	plain, err := p.PickUID("a", 0)
	if err != nil {
		t.Fatalf("v1 非流式不该受 v2 预算影响: %v", err)
	}
	plain.ReleaseSuccess(0)
}

func TestV2BudgetRejectWhenAllExhausted(t *testing.T) {
	p := newBudgetPool(t, 1000, true)
	for i := 0; i < 2; i++ { // 两个号都打满
		l, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次选号: %v", i+1, err)
		}
		l.ChargeV2(5000)
		l.ReleaseSuccess(0)
	}

	if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrV2Budget) {
		t.Fatalf("全池耗尽且配置拒绝时应返回 ErrV2Budget，got %v", err)
	}
	st := p.V2Budget()
	if st.Rejections != 1 || st.Overdrafts != 0 {
		t.Fatalf("计数不对: %+v", st)
	}
	// 拒绝不罚号：账号仍在池里、没有被冷却。
	for _, e := range p.List() {
		if e.CooldownUntil != 0 || e.CooldownKind != "" || e.Disabled {
			t.Fatalf("预算只该影响选号，不该罚号: %+v", e)
		}
	}
}

func TestV2BudgetSoftFallbackWhenAllExhausted(t *testing.T) {
	p := newBudgetPool(t, 1000, false)
	l, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.ChargeV2(5000)
	l.ReleaseSuccess(0)
	l2, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l2.ChargeV2(5000)
	l2.ReleaseSuccess(0)

	got, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatalf("软回退不应拒绝: %v", err)
	}
	if !got.OverBudget() {
		t.Fatal("全池透支后的放行应标记 OverBudget")
	}
	got.ReleaseSuccess(0)
	if st := p.V2Budget(); st.Overdrafts != 1 || st.Rejections != 0 {
		t.Fatalf("计数不对: %+v", st)
	}
}

func TestV2BudgetSoftFallbackSpreadsAcrossAccounts(t *testing.T) {
	p := newBudgetPool(t, 1000, false)
	// 两个号都打满。
	for i := 0; i < 2; i++ {
		l, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		l.ChargeV2(5000)
		l.ReleaseSuccess(0)
	}
	// 软回退不能把溢出流量全砸在同一个号上：轮转策略下应两个号都被选到。
	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		l, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次软回退: %v", i+1, err)
		}
		if !l.OverBudget() {
			t.Fatal("软回退应标记 OverBudget")
		}
		seen[l.UID]++
		l.ReleaseSuccess(0)
	}
	if seen["a"] == 0 || seen["b"] == 0 {
		t.Fatalf("软回退溢出流量应摊到多个号上，实际分布 %v", seen)
	}
}

// TestV2BudgetNotAppliedToNoBudgetPicks 守「v2 token 预算只针对流式」：
// 非流式改走上游流式（nonstream_via_stream）走 v2 流式面（排除风控冷却号、
// 占 v2 并发槽、流式排序），但不判定预算、不拒绝、不扣减预算。
func TestV2BudgetNotAppliedToNoBudgetPicks(t *testing.T) {
	p := newBudgetPool(t, 1000, true)
	ctx := context.Background()

	// 流式把两个号的预算都打穿（全池耗尽，PickV2 应返回 ErrV2Budget）。
	for i := 0; i < 2; i++ {
		l, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatalf("第 %d 次流式选号: %v", i+1, err)
		}
		l.ChargeV2(5000)
		l.ReleaseSuccess(0)
	}
	if _, err := p.PickV2(nil, 0); !errors.Is(err, ErrV2Budget) {
		t.Fatalf("全池预算耗尽且 reject=true 时流式应 ErrV2Budget，got %v", err)
	}

	// 不判预算的选号（非流式改走上游流式）两个入口都应放行，且不扣预算。
	// 令牌桶按秒回填，只看「不能比选号前更低」（被 ChargeV2 扣 9999 会明显更低）。
	availBefore := map[string]float64{"a": p.V2Avail("a"), "b": p.V2Avail("b")}
	l, err := p.PickWaitV2NoBudget(ctx, nil, 0, 0)
	if err != nil {
		t.Fatalf("不判预算的 v2 选号不应被预算拒绝: %v", err)
	}
	l.ChargeV2(9999) // 不判预算的租约：ChargeV2 必须是 no-op
	l.ReleaseSuccess(0)
	l2, err := p.PickUIDV2NoBudget(l.UID, 0)
	if err != nil {
		t.Fatalf("PickUIDV2NoBudget 不应被预算拒绝: %v", err)
	}
	l2.ChargeV2(9999)
	l2.ReleaseSuccess(0)
	for _, uid := range []string{"a", "b"} {
		if got := p.V2Avail(uid); got < availBefore[uid] {
			t.Fatalf("不判预算的租约不应扣减预算：%s avail %v -> %v", uid, availBefore[uid], got)
		}
	}
	// 预算耗尽计数只由流式触发：只有前面那次 PickV2 拒绝，不判预算的选号不记拒绝。
	if st := p.V2Budget(); st.Rejections != 1 {
		t.Fatalf("不判预算的选号不应计入 Rejections: %+v", st)
	}

	// 仍走 v2 流式面：风控冷却号排除。
	kind := "risk_lock"
	locked, err := p.PickUIDV2NoBudget("a", 0)
	if err != nil {
		t.Fatalf("标记前选 a: %v", err)
	}
	locked.Release(&kind, "200109", 0)
	if _, err := p.PickUIDV2NoBudget("a", 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("不判预算的 v2 路径仍应排除风控冷却号，got %v", err)
	}
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("流式 v2 路径仍应排除风控冷却号，got %v", err)
	}

	// 仍占 v2 并发槽：V2MaxInFlight=1 时占满后再选是 ErrNoCapacity（用未锁的 b）。
	p.Configure(func(c *Config) { c.V2MaxInFlight = 1 })
	held, err := p.PickUIDV2NoBudget("b", 0)
	if err != nil {
		t.Fatalf("选 b 占 v2 槽: %v", err)
	}
	if _, err := p.PickUIDV2NoBudget("b", 0); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("不判预算的 v2 路径仍应受 v2 并发上限约束，got %v", err)
	}
	held.ReleaseSuccess(0)
	if _, err := p.PickUIDV2NoBudget("b", 0); err != nil {
		t.Fatalf("释放后 v2 槽应归还: %v", err)
	}
}

func TestV2BudgetDisabledByZero(t *testing.T) {
	p := newTestPool(t, "a")
	l, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.ChargeV2(1 << 40)
	l.ReleaseSuccess(0)
	// 预算关闭（0）：无论扣多少都还能选到 a。
	if _, err := p.PickV2(nil, 0); err != nil {
		t.Fatalf("预算关闭时不应拦选号: %v", err)
	}
	if avail := p.V2Avail("a"); avail != 0 {
		t.Fatalf("预算关闭时 V2Avail 应返回 0，got %v", avail)
	}
}

func TestV2BudgetRefillsOverTime(t *testing.T) {
	p := newBudgetPool(t, 6000, true) // 100 token/秒
	l, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	l.ChargeV2(2000) // 桶容量 6000 -> 剩 4000；这里再打满
	l.ReleaseSuccess(0)
	l2, err := p.PickUIDV2("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	l2.ChargeV2(5000) // 透支 1000
	l2.ReleaseSuccess(0)
	if _, err := p.PickUIDV2("a", 0); !errors.Is(err, ErrV2Budget) {
		t.Fatalf("透支时应被拦，got %v", err)
	}

	// 把桶的 last 往前拨 20 秒：按 100 token/秒回填 2000，透支 -1000 应回到 +1000。
	p.mu.Lock()
	p.v2["a"].last = time.Now().Add(-20 * time.Second)
	p.mu.Unlock()
	if _, err := p.PickUIDV2("a", 0); err != nil {
		t.Fatalf("回填后应可再选 a: %v", err)
	}
}

func TestV2BudgetCapDoesNotExceedCapacity(t *testing.T) {
	p := newBudgetPool(t, 60000, true)
	p.mu.Lock()
	p.v2["a"] = &v2Bucket{avail: 100, last: time.Now().Add(-24 * time.Hour)}
	p.mu.Unlock()
	if avail := p.V2Avail("a"); avail != 60000 {
		t.Fatalf("长时间闲置后应回满到容量 60000，got %v", avail)
	}
}

func TestChargeV2IgnoresNonV2Lease(t *testing.T) {
	p := newBudgetPool(t, 1000, true)
	l, err := p.PickUID("a", 0) // 非 v2 租约
	if err != nil {
		t.Fatal(err)
	}
	l.ChargeV2(9999)
	l.ReleaseSuccess(0)
	if avail := p.V2Avail("a"); avail != 1000 {
		t.Fatalf("非 v2 租约不应扣 v2 预算，avail=%v", avail)
	}
}
