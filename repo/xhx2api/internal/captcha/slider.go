//go:build !iosgw

// slider.go 阿里云验证码滑块的人类轨迹拖动（吸收自 xhx_login.mjs 的 humanDrag）。
//
// 为什么单独一份：同一条滑块验证既出现在「每日 300 每日领取」（工作台页注入 SDK），
// 也出现在「浏览器授权」页（点确认授权后弹出的安全验证）。两处页面不同，但
// 滑块是同一个阿里云验证码 2.0 组件、同样的风控按轨迹判人机。轨迹算法只写一份：
//
//   - 入场两段：随机偏移飞近手柄，停顿 60-140ms / 40-120ms，再停顿 40-100ms 后按下；
//   - 拖动：时间驱动（总时长随机 700-1100ms），easeInOutCubic 缓入缓出，
//     y 轴 sin(3πp) 波形抖动（幅度 0.6-1.8px 随机），p>0.55 处中途微停顿 35-75ms，
//     p>0.96 处 50% 概率做一次 -0.5~-1.5px 的末段微修正（拟真手抖回弹）；
//     每步间隔 7-14ms、坐标保留 1 位小数；
//   - 结束：停顿 30-90ms 后抬起。
//
// 轨迹点密度（约 90-110 个 mousemove）是票据被服务端接受的前提之一：2026-12-15
// 实测旧版每步仅 1 点的 30 步轨迹虽然 SDK 本地回通过，票据 data 只有 ~700 字节，
// daily-claim 提交被判 captcha_invalid。因此 HumanDragSteps 的输出必须保持足够密。
package captcha

import (
	"context"
	"math"
	"math/rand"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

// SliderGeom 是阿里云滑块手柄中心坐标与需要拖动的水平距离（CSS 像素，视口坐标）。
type SliderGeom struct {
	SX   float64 `json:"sx"`
	SY   float64 `json:"sy"`
	Dist float64 `json:"dist"`
}

// dragStep 是一个 mousemove 步骤：Delay 为发出该点之前需要等待的时长。
type dragStep struct {
	X     float64
	Y     float64
	Delay time.Duration
}

// HumanDragSteps 生成人类化滑块轨迹（纯函数，rng 可注入便于测试复现）。
//
// 几何口径与 xhx_login.mjs 一致：从手柄中心 (sx, sy) 出发、水平移动 dist 像素；
// x 走 easeInOutCubic，y 在 sy 附近做 3 个周期的微量正弦抖动。
func HumanDragSteps(rng *rand.Rand, sx, sy, dist float64) []dragStep {
	rnd := func(a, b float64) float64 { return a + rng.Float64()*(b-a) }
	totalMS := math.Floor(rnd(700, 1100))
	elapsed := 0.0
	pending := 0.0
	paused := false
	steps := make([]dragStep, 0, 96)
	for {
		p := math.Min(1, elapsed/totalMS)
		var e float64
		if p < 0.5 {
			e = 4 * p * p * p
		} else {
			q := -2*p + 2
			e = 1 - (q*q*q)/2
		}
		x := sx + dist*e
		if p > 0.96 {
			// 末段修正：一半概率精确到终点，一半概率稍微回缩 0.5-1.5px（拟真手抖）。
			if rng.Float64() < 0.5 {
				x = sx + dist
			} else {
				x = sx + dist - rnd(0.5, 1.5)
			}
		}
		y := sy + math.Sin(p*math.Pi*3)*rnd(0.6, 1.8)
		delayMS := pending
		if !paused && p > 0.55 {
			paused = true
			delayMS += math.Floor(rnd(35, 75))
		}
		steps = append(steps, dragStep{
			X:     round1(x),
			Y:     round1(y),
			Delay: time.Duration(delayMS) * time.Millisecond,
		})
		if p >= 1 {
			break
		}
		pending = math.Floor(rnd(7, 14))
		elapsed += pending
	}
	return steps
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// DragHuman 用人类化轨迹把滑块从 (sx, sy) 拖到距起点 dist 像素处。
//
// 入场、按压、拖动、抬起四段与 xhx_login.mjs 的 humanDrag 一一对应；
// 每一小步都单独 DispatchMouseEvent，与旧版（每步两点、固定间隔）相比点更密、
// 时长与节奏更接近真人。
func DragHuman(ctx context.Context, sx, sy, dist float64) error {
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	rnd := func(a, b float64) float64 { return a + rng.Float64()*(b-a) }

	// 入场：从手柄左下方/右上方随机偏移处飞近，再微调一次。
	if err := chromedp.Run(ctx, mouseEvent(input.MouseMoved, sx-rnd(20, 40), sy+rnd(-6, 6), input.None, 0, 0)); err != nil {
		return err
	}
	time.Sleep(time.Duration(math.Floor(rnd(60, 140))) * time.Millisecond)
	if err := chromedp.Run(ctx, mouseEvent(input.MouseMoved, sx+rnd(-1, 1), sy+rnd(-1, 1), input.None, 0, 0)); err != nil {
		return err
	}
	time.Sleep(time.Duration(math.Floor(rnd(40, 120))) * time.Millisecond)
	if err := chromedp.Run(ctx, mouseEvent(input.MousePressed, sx, sy, input.Left, 1, 1)); err != nil {
		return err
	}
	time.Sleep(time.Duration(math.Floor(rnd(40, 100))) * time.Millisecond)

	lastX := sx
	steps := HumanDragSteps(rng, sx, sy, dist)
	for i, st := range steps {
		if i > 0 && st.Delay > 0 {
			time.Sleep(st.Delay)
		}
		if err := chromedp.Run(ctx, mouseEvent(input.MouseMoved, st.X, st.Y, input.Left, 1, 0)); err != nil {
			return err
		}
		lastX = st.X
	}
	time.Sleep(time.Duration(math.Floor(rnd(30, 90))) * time.Millisecond)
	return chromedp.Run(ctx, mouseEvent(input.MouseReleased, lastX, sy, input.Left, 0, 1))
}

// findSliderJS 查找当前页面可见的阿里云滑块手柄与轨道。
//
// 选择器沿用 xhx_login.mjs：slider 用 .aliyunCaptcha-sliding-slider（兼容我们旧版
// 使用的同名 id），轨道按 text-box → body → wrapper 顺序找，距离口径为
// 「轨道右缘 - 手柄右缘」。没有可见滑块返回 null。
const findSliderJS = `(() => {
	const pick = (id, cls) => document.getElementById(id) || document.querySelector(cls);
	const el = pick('aliyunCaptcha-sliding-slider', '.aliyunCaptcha-sliding-slider');
	if (!el) return null;
	const r = el.getBoundingClientRect();
	if (!r || r.width <= 0 || r.height <= 0) return null;
	const track = pick('aliyunCaptcha-sliding-text-box', '.aliyunCaptcha-sliding-text-box')
		|| pick('aliyunCaptcha-sliding-body', '.aliyunCaptcha-sliding-body')
		|| pick('aliyunCaptcha-sliding-wrapper', '.aliyunCaptcha-sliding-wrapper');
	const tr = track ? track.getBoundingClientRect() : null;
	let dist = 320;
	if (tr && tr.width > 0) dist = (tr.x + tr.width) - (r.x + r.width);
	if (!(dist > 0)) return null;
	return { sx: r.x + r.width / 2, sy: r.y + r.height / 2, dist: dist };
})()`

// FindSlider 在页面里查找可见的阿里云滑块；ok=false 表示当前没有滑块。
func FindSlider(ctx context.Context) (geom SliderGeom, ok bool, err error) {
	var raw *SliderGeom
	if err := chromedp.Run(ctx, chromedp.Evaluate(findSliderJS, &raw)); err != nil {
		return SliderGeom{}, false, err
	}
	if raw == nil {
		return SliderGeom{}, false, nil
	}
	return *raw, true, nil
}

// AutoPassSlider 若页面当前有可见的阿里云滑块就用人类轨迹拖过并返回 true；
// 没有滑块返回 false（调用方视为无需验证 / 无痕验证通过）。
func AutoPassSlider(ctx context.Context) (bool, error) {
	g, ok, err := FindSlider(ctx)
	if err != nil || !ok {
		return false, err
	}
	return true, DragHuman(ctx, g.SX, g.SY, g.Dist)
}
