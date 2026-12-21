package captcha

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

// TestHumanDragSteps 守「人类轨迹」的几个可验证性质（吸收自 xhx_login.mjs）：
//   - 点密度足够（约 90-110 个 mousemove，远高于旧版 30 步，这是票据被上游接受的前提）；
//   - 起点在 (sx,sy) 附近、终点贴近 sx+dist（允许末段 -1.5px 的手抖回缩）；
//   - y 抖动有界（±2px 以内），不是大幅乱画；
//   - 中段速度明显快于起步（easeInOutCubic 缓入缓出），且有一次中途微停顿；
//   - 总时长落在 700-1100ms（+停顿）量级。
func TestHumanDragSteps(t *testing.T) {
	const sx, sy, dist = 120.0, 300.0, 280.0
	rng := rand.New(rand.NewSource(42))
	for trial := 0; trial < 200; trial++ {
		steps := HumanDragSteps(rng, sx, sy, dist)
		if len(steps) < 40 || len(steps) > 180 {
			t.Fatalf("trial %d: 轨迹点数 %d 异常（期望 40-180）", trial, len(steps))
		}
		first, last := steps[0], steps[len(steps)-1]
		if math.Abs(first.X-sx) > 0.11 {
			t.Fatalf("trial %d: 起点 x=%.2f 应贴近 %.2f", trial, first.X, sx)
		}
		if math.Abs(first.Y-sy) > 2.0 {
			t.Fatalf("trial %d: 起点 y=%.2f 偏离 %.2f 超过 2px", trial, first.Y, sy)
		}
		if last.X < sx+dist-1.6 || last.X > sx+dist+0.1 {
			t.Fatalf("trial %d: 终点 x=%.2f 应在 [%.2f, %.2f]", trial, last.X, sx+dist-1.6, sx+dist)
		}
		var totalDelay time.Duration
		var maxDelay time.Duration
		hasPause := false
		for i, st := range steps {
			if i == 0 && st.Delay != 0 {
				t.Fatalf("trial %d: 第一个点不应有前置等待，得到 %v", trial, st.Delay)
			}
			totalDelay += st.Delay
			if st.Delay > maxDelay {
				maxDelay = st.Delay
			}
			// 单步间隔 floor(7-14)ms = 7-13ms，加一次 35-75ms 的中途停顿。
			if st.Delay > 14*time.Millisecond && st.Delay < 35*time.Millisecond {
				t.Fatalf("trial %d: 步 %d 延迟 %v 不在允许区间（间隔 7-13ms / 停顿 35-75ms）", trial, i, st.Delay)
			}
			if st.Delay > 35*time.Millisecond {
				hasPause = true
			}
			if math.Abs(st.Y-sy) > 2.01 {
				t.Fatalf("trial %d: 步 %d y 抖动 %.2f 超过 ±2px", trial, i, st.Y-sy)
			}
			if st.X < sx-0.1 || st.X > sx+dist+0.1 {
				t.Fatalf("trial %d: 步 %d x=%.2f 越界", trial, i, st.X)
			}
		}
		if !hasPause {
			t.Fatalf("trial %d: 缺少 p>0.55 处的中途微停顿（最大延迟 %v）", trial, maxDelay)
		}
		if totalDelay < 650*time.Millisecond || totalDelay > 1350*time.Millisecond {
			t.Fatalf("trial %d: 轨迹总等待 %v 异常（期望 700-1100ms + 停顿）", trial, totalDelay)
		}
		// 缓入缓出：中段（p∈[0.35,0.65] 附近）单步位移应明显大于起步前几步。
		firstN := 4
		var firstAvg float64
		for i := 1; i < firstN; i++ {
			firstAvg += steps[i].X - steps[i-1].X
		}
		firstAvg /= float64(firstN - 1)
		var midMax float64
		lo, hi := len(steps)/3, len(steps)*2/3
		for i := lo + 1; i < hi; i++ {
			if dx := steps[i].X - steps[i-1].X; dx > midMax {
				midMax = dx
			}
		}
		if midMax < 5 || midMax < firstAvg*3 {
			t.Fatalf("trial %d: 中段位移 %.2f 应远大于起步平均 %.2f（easeInOut 不成立）", trial, midMax, firstAvg)
		}
	}
}
