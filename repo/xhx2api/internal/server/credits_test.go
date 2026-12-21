package server

import (
	"strings"
	"testing"
)

// TestCreditMultiplier 守倍率串解析：x0 免费不限制；未知/空按 1 保守处理。
func TestCreditMultiplier(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"x1", 1}, {"x0.25", 0.25}, {"X0.5", 0.5}, {"x0", 0},
		{"", 1}, {"bad", 1}, {"x-1", 1},
	}
	for _, tc := range cases {
		if got := creditMultiplier(tc.in); got != tc.want {
			t.Fatalf("creditMultiplier(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestEstimateRequestCredits 守「预估消耗」的三个基本口径：
// 免费模型（x0）不限制；小额请求按最低扣费＋余量；大 prompt 随 token 线性增长。
func TestEstimateRequestCredits(t *testing.T) {
	small := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if got := estimateRequestCredits(small, "x0"); got != 0 {
		t.Fatalf("x0 限免模型不该做余额过滤，得到 %d", got)
	}
	// 小请求 cost 取下限 2 分 × 1.5 余量 = 3。
	if got := estimateRequestCredits(small, "x1"); got != 3 {
		t.Fatalf("小请求预估 = %d, want 3", got)
	}
	// 6 万中文字（约 6 万 token，x1 约 30 分）→ 需要约 45+ 分。
	big := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("测", 60000) + `"}]}`)
	got := estimateRequestCredits(big, "x1")
	if got < 44 || got > 50 {
		t.Fatalf("6 万中文字预估 = %d, want 44~50", got)
	}
	// 倍率越高，预估越高；同文本 x0.25 明显低于 x1。
	if low := estimateRequestCredits(big, "x0.25"); low >= got {
		t.Fatalf("x0.25 预估 %d 应低于 x1 的 %d", low, got)
	}
	// 目录未加载/模型不在目录：按 x1 保守估算，不能退化成 0 放行（否则重启后
	// 目录就绪前的大请求会打到残值号上撞 1000007）。
	if unknown := requestMinCredits(big, "", false, false); unknown != got {
		t.Fatalf("目录未知时预估 = %d, want x1 的 %d", unknown, got)
	}
	if known := requestMinCredits(big, "x0", true, false); known != 0 {
		t.Fatalf("目录已知 x0 非流式应不限制，得到 %d", known)
	}
	// 流式有上游 v2 最低余额门槛（实测 99 分连 x0 限免模型的小请求都 1000007），
	// 任何模型的流式请求余额下限都至少 100；预估超过 100 时取预估。
	if floor := requestMinCredits(small, "x0", true, true); floor != streamBalanceFloor {
		t.Fatalf("x0 流式下限 = %d, want %d", floor, streamBalanceFloor)
	}
	if floor := requestMinCredits(small, "x1", true, true); floor != streamBalanceFloor {
		t.Fatalf("小请求流式下限 = %d, want %d", floor, streamBalanceFloor)
	}
	// 预估还没超过 100 分门槛（6 万中文字约 46 分）→ 流式仍按 100 分门槛。
	if bigStream := requestMinCredits(big, "x1", true, true); bigStream != streamBalanceFloor {
		t.Fatalf("6 万字流式预估 = %d, want 门槛 %d", bigStream, streamBalanceFloor)
	}
	// 预估超过门槛时取预估值。
	huge := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("测", 300000) + `"}]}`)
	if hugeStream := requestMinCredits(huge, "x1", true, true); hugeStream <= streamBalanceFloor {
		t.Fatalf("30 万字流式预估 = %d, 应大于门槛 %d", hugeStream, streamBalanceFloor)
	}
}
