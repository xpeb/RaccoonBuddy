package pool

import (
	"testing"
	"time"
)

// TestStreamPickOrderInflightThenDaily 守流式（v2）选号的三级排序：
// 在途最少 → 当天调用最少 → 当天 token 最少；并列才轮转。
func TestStreamPickOrderInflightThenDaily(t *testing.T) {
	p := newTestPool(t, "a", "b", "c")
	today := dailyDateOf(time.Now())
	// b 在途 1（租约未释放），a/c 在途 0：先排除在途多的。
	inB, err := p.PickUID("b", 0)
	if err != nil {
		t.Fatal(err)
	}

	// 在途都为 0 时，a 当天调用 2 次、c 5 次 -> 选 a。
	p.Update("a", func(s *State) { s.DailyDate = today; s.DailyRequests = 2; s.DailyTokens = 999999 })
	p.Update("c", func(s *State) { s.DailyDate = today; s.DailyRequests = 5; s.DailyTokens = 1 })
	l, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l.UID != "a" {
		t.Fatalf("在途相同应选当天调用最少的 a，得到 %s", l.UID)
	}
	l.ReleaseSuccess(0)

	// 在途、当天调用数都相同 -> 比当天 token。
	l, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l.UID != "a" {
		t.Fatalf("a(2 次/999999tok) 与 c(5 次) 比调用数应选 a，得到 %s", l.UID)
	}
	l.ReleaseSuccess(0)

	// 把 a、c 的调用数对齐：a 2 次 1000 token，c 2 次 10 token -> 选 c。
	p.Update("a", func(s *State) { s.DailyDate = today; s.DailyRequests = 2; s.DailyTokens = 1000 })
	p.Update("c", func(s *State) { s.DailyDate = today; s.DailyRequests = 2; s.DailyTokens = 10 })
	l, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l.UID != "c" {
		t.Fatalf("在途与调用数相同应选当天 token 最少的 c，得到 %s", l.UID)
	}
	l.ReleaseSuccess(0)
	inB.ReleaseSuccess(0)

	// 在途优先于当天统计：让 c 在途 +1 后，即便 a 当天更重也应选在途更少的 a。
	inC, err := p.PickUID("c", 0)
	if err != nil {
		t.Fatal(err)
	}
	l, err = p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l.UID != "a" && l.UID != "b" {
		t.Fatalf("在途优先：c 在途应被跳过，得到 %s", l.UID)
	}
	l.ReleaseSuccess(0)
	inC.ReleaseSuccess(0)
}

// TestStreamPickTiesRoundRobin 三级指标完全并列时走轮转，不能总打第一个。
func TestStreamPickTiesRoundRobin(t *testing.T) {
	p := newTestPool(t, "a", "b", "c")
	seen := map[string]int{}
	for i := 0; i < 9; i++ {
		l, err := p.PickV2(nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen[l.UID]++
		l.ReleaseSuccess(0)
	}
	for _, uid := range []string{"a", "b", "c"} {
		if seen[uid] != 3 {
			t.Fatalf("并列时应轮转，%s 被选 %d 次（期望 3）: %v", uid, seen[uid], seen)
		}
	}
}

// TestDailyUsageRecordedOnlyOnServedRelease 守当天统计口径：
// 只有调过 NoteUsage 的真实收尾才计请求数与 token；重试前主动 ReleaseSuccess 不计。
func TestDailyUsageRecordedOnlyOnServedRelease(t *testing.T) {
	p := newTestPool(t, "a")
	// 假成功（例如修参数后重试）：不计当天。
	l, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.ReleaseSuccess(time.Millisecond)
	st, _ := p.Get("a")
	if st.DailyRequests != 0 || st.DailyTokens != 0 {
		t.Fatalf("未调 NoteUsage 的释放不应计入当天统计: req=%d tok=%d", st.DailyRequests, st.DailyTokens)
	}
	// 真实收尾：计 1 次 + token。
	l2, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l2.NoteUsage(12345)
	l2.ReleaseSuccess(time.Millisecond)
	st, _ = p.Get("a")
	if st.DailyRequests != 1 || st.DailyTokens != 12345 {
		t.Fatalf("当天统计 = req:%d tok:%d，期望 1/12345", st.DailyRequests, st.DailyTokens)
	}
}

// TestDailyCountersResetAcrossDays 跨天后当天计数自动归零（选号前与恢复时）。
func TestDailyCountersResetAcrossDays(t *testing.T) {
	p := newTestPool(t, "a", "b")
	today := dailyDateOf(time.Now())
	yesterday := dailyDateOf(time.Now().AddDate(0, 0, -1))
	p.Update("a", func(s *State) { s.DailyDate = yesterday; s.DailyRequests = 50; s.DailyTokens = 9999999 })
	p.Update("b", func(s *State) { s.DailyDate = today; s.DailyRequests = 3; s.DailyTokens = 10 })
	l, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l.UID != "a" {
		t.Fatalf("a 的计数属于昨天应归零后优先被选中，得到 %s", l.UID)
	}
	l.ReleaseSuccess(0)
	st, _ := p.Get("a")
	if st.DailyDate != today || st.DailyRequests != 0 || st.DailyTokens != 0 {
		t.Fatalf("选号时应把 a 跨天归零: %+v", st)
	}
	// 真实服务一次后 a 计入今天。
	l2, err := p.PickV2(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	l2.NoteUsage(500)
	l2.ReleaseSuccess(0)
	st, _ = p.Get("a")
	if st.DailyRequests != 1 || st.DailyTokens != 500 {
		t.Fatalf("a 今天应记 1 次/500 tok: %+v", st)
	}
}
