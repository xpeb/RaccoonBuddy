//go:build !iosgw

// Package captcha 用无头浏览器过阿里云验证码 2.0，产出 captchaVerifyParam。
//
// 为什么必须真跑浏览器：上游「每日 300 积分」从 2026-12-09 起改成手动领取
// （POST /api/web/points/v2/daily-claim），且绑定了阿里云验证码 2.0
// （SceneId=1pkmy0x3、prefix=hk1r5l）。无痕验证当次给回的票据上游一律
// 1000201 captcha_invalid——必须让 SDK 弹出滑块、模拟真人把滑块拖到最右，
// SDK 才会用内部风控通过后的 certify 产出第二份 captchaVerifyParam。
//
// 2026-12-15 实测：Chrome 新无头模式（--headless=new）在 CDP 鼠标事件下可以
// 走完「初次回调失败 → 滑块 → 通过 → 第二次回调」全流程，产出的票据上游
// 认（拿已领取账号调用 daily-claim 返回 409 already_claimed 而不是 1000201）。
package captcha

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

// 阿里云验证码 2.0：每日领取与短信发码共用同一个场景。
const (
	DefaultSceneID   = "1pkmy0x3"
	DefaultPrefix    = "hk1r5l"
	DefaultPageURL   = "https://xiaohuanxiong.com/work?lang=zh"
	DefaultScriptURL = "https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js"
)

// 与网页端一致的浏览器 UA（Linux 无头 Chrome 会被验证码判为高危，用桌面 UA 更像普通用户）。
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

// Options 控制一次验证码铸造。
type Options struct {
	// ChromePath 浏览器可执行文件（空 = 自动查找 chromium / chrome）。
	ChromePath string
	// SceneID / Prefix 是阿里云验证码场景参数（空 = 默认每日领取场景）。
	SceneID string
	Prefix  string
	// PageURL 需要在真实站点下加载 SDK（阿里云按域名校验）；空 = 默认官网工作台。
	PageURL string
	// ScriptURL SDK 地址（空 = 默认 alicdn）。
	ScriptURL string
	// Timeout 整次铸造的超时（含启动浏览器与重试）。<=0 时用 90s。
	Timeout time.Duration
	// MaxTries 完整尝试轮数（每轮失败重载页面重来）；<=0 时用 DefaultMintTries。
	MaxTries int
}

func (o Options) withDefaults() Options {
	if o.SceneID == "" {
		o.SceneID = DefaultSceneID
	}
	if o.Prefix == "" {
		o.Prefix = DefaultPrefix
	}
	if o.PageURL == "" {
		o.PageURL = DefaultPageURL
	}
	if o.ScriptURL == "" {
		o.ScriptURL = DefaultScriptURL
	}
	if o.Timeout <= 0 {
		o.Timeout = 90 * time.Second
	}
	return o
}

// mu 串行化浏览器实例：同一时间只跑一个无头浏览器，避免并发验证码互相
// 干扰（也防止多账号同时领取把容器内存打满）。
var mu sync.Mutex

// DefaultMintTries 是单次 Mint 的默认完整尝试次数：每轮失败会重载页面重新来
// （首轮风控拒票 / 滑块抖动出手感偏差时，后面几轮往往能过）。与 xhx_login.mjs
// 的 --max-tries 4 同一思路，每日领取场景定 3 轮以控制总耗时。
const DefaultMintTries = 3

const (
	// mintSliderWait 每轮等滑块弹出的上限。
	mintSliderWait = 15 * time.Second
	// mintResultWait 拖完滑块后等第二次回调（__done）的上限。失败时 SDK 通常
	// 1-2 秒内就会重置滑块，不必像旧版那样干等 20 秒才判失败。
	mintResultWait = 8 * time.Second
	// mintRetrySettle 每轮失败后重载前的停顿（让上一轮网络请求收尾、风控冷却一点）。
	mintRetrySettle = 700 * time.Millisecond
)

// Mint 打开无头浏览器、触发阿里云滑块验证码并拖动通过，返回通过后的
// captchaVerifyParam（JSON 字符串，原样作为 daily-claim 的 captcha_param 提交）。
//
// 「优先用脚本过」：同一页面/同一轨迹最多完整尝试 MaxTries 轮（默认 3）。
// 每轮失败后重载页面、重新注入、重新拖；全部失败才把最后一次错误交给调用方，
// 由调度器转成「需手动验证」→ 面板内嵌浏览器人工完成。
//
// 返回的字符串很长（约 2.4KB）且只在当前时刻有效，调用方应立即提交领取。
func Mint(ctx context.Context, opt Options) (string, error) {
	opt = opt.withDefaults()
	chromePath, err := FindChrome(opt.ChromePath)
	if err != nil {
		return "", err
	}

	mu.Lock()
	defer mu.Unlock()

	runCtx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()

	profile, err := os.MkdirTemp("", "xhx-captcha-")
	if err != nil {
		return "", fmt.Errorf("创建临时用户目录失败: %w", err)
	}
	defer os.RemoveAll(profile)

	opts := []chromedp.ExecAllocatorOption{
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		// 新版无头模式：旧 --headless 在 Chrome 132+ 已等价，但显式写 new 更稳。
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		// 直连上游，不走系统代理（macOS 系统代理会把验证码域名带到别处，出口 IP 也会变）。
		chromedp.Flag("no-proxy-server", true),
		chromedp.Flag("lang", "zh-CN"),
		chromedp.WindowSize(1280, 900),
		chromedp.UserAgent(browserUA),
		chromedp.UserDataDir(profile),
		chromedp.ExecPath(chromePath),
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(runCtx, opts...)
	defer allocCancel()
	// 静默 chromedp 的协议事件日志：旧版 cdproto 不认识新版 Chrome 的个别事件枚举，
	// 每次启动都会刷一串无害的 unmarshal 报错，留着只会淹掉网关自己的日志。
	silent := func(string, ...interface{}) {}
	tabCtx, tabCancel := chromedp.NewContext(allocCtx, chromedp.WithLogf(silent), chromedp.WithErrorf(silent))
	defer tabCancel()

	// 先无动作 Run 一次完成浏览器/target 初始化：chromedp 第一次 Run 的事件循环
	// 绑定在该 ctx 上，若首轮直接用可取消的子 ctx 做导航，超时取消会把 target
	// 停掉（remotebrowser 实测踩过：注入脚本失败 context canceled）。
	if err := chromedp.Run(tabCtx); err != nil {
		return "", fmt.Errorf("启动无头浏览器失败: %w", err)
	}

	tries := opt.MaxTries
	if tries <= 0 {
		tries = DefaultMintTries
	}
	var lastErr error
	attempted := 0
	for attempt := 1; attempt <= tries; attempt++ {
		if err := runCtx.Err(); err != nil {
			break
		}
		attempted = attempt
		param, mErr := mintOnce(tabCtx, opt)
		if mErr == nil {
			return param, nil
		}
		lastErr = mErr
		if attempt < tries {
			select {
			case <-runCtx.Done():
				return "", fmt.Errorf("%w（已尝试 %d 次）", lastErr, attempted)
			case <-time.After(mintRetrySettle):
			}
		}
	}
	if attempted == 0 {
		if err := runCtx.Err(); err != nil {
			return "", err
		}
		return "", errors.New("验证码铸造失败")
	}
	if lastErr == nil {
		lastErr = errors.New("验证码铸造失败")
	}
	return "", fmt.Errorf("%w（已尝试 %d 次）", lastErr, attempted)
}

// mintOnce 完成一轮：打开页面 → 注入容器与 SDK → 点触发按钮逼出滑块 →
// 用人类轨迹拖过 → 等第二次回调产出 captchaVerifyParam。
//
// 每轮都重新 Navigation 而不是在同一页面上重拖：initJS 故意让第一次
// captchaVerifyCallback 返回失败来逼出滑块；若原地重试时 SDK 再次走无痕验证，
// 第二次回调会被误当成「滑块通过」的票据。重载后 __calls/__done/__param 归零。
func mintOnce(tabCtx context.Context, opt Options) (string, error) {
	if err := chromedp.Run(tabCtx, chromedp.Navigate(opt.PageURL)); err != nil {
		return "", fmt.Errorf("打开验证码站点失败: %w", err)
	}
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(setupJS(opt.Prefix), nil)); err != nil {
		return "", fmt.Errorf("准备验证码容器失败: %w", err)
	}
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(loadSDKJS(opt.ScriptURL), nil)); err != nil {
		return "", fmt.Errorf("加载验证码 SDK 失败: %w", err)
	}
	if err := waitFor(tabCtx, `window.__sdkReady === true`, 15*time.Second); err != nil {
		return "", withPageError(tabCtx, fmt.Errorf("验证码 SDK 未加载完成: %w", err))
	}
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(initJS(opt.SceneID), nil)); err != nil {
		return "", fmt.Errorf("初始化验证码失败: %w", err)
	}
	// 等 SDK 实例就绪（getInstance 回调）再点击：initAliyunCaptcha 内部要异步建
	// 实例并给 #capbtn 绑 click 监听，固定 sleep 600ms 在慢环境/冷启动时可能早于
	// 绑定，点击丢失 → 滑块永远不弹（线上 2026-12-16 多次「未弹出滑块」的疑因）。
	if err := waitFor(tabCtx, `window.__inst === true`, 8*time.Second); err != nil {
		return "", withPageError(tabCtx, fmt.Errorf("验证码 SDK 未初始化完成: %w", err))
	}

	// 点击触发按钮：SDK 会先走一次无痕验证并回调 captchaVerifyCallback，
	// initJS 对「滑块没弹出过」的回调一律回 false，把它逼到滑块。
	clickBtn := func() error {
		var btn struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		if err := chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const r = document.getElementById('capbtn').getBoundingClientRect();
			return {x: r.x + r.width / 2, y: r.y + r.height / 2};
		})()`, &btn)); err != nil {
			return fmt.Errorf("定位验证码按钮失败: %w", err)
		}
		if err := mouseClick(tabCtx, btn.X, btn.Y); err != nil {
			return fmt.Errorf("点击验证码按钮失败: %w", err)
		}
		return nil
	}
	if err := clickBtn(); err != nil {
		return "", err
	}

	// 等滑块出现（无痕验证失败后 SDK 会渲染滑块条）。点击 3 秒仍无滑块且还没
	// 收到过回调时再点一次（首次点击丢失的兜底）。
	var geom SliderGeom
	clicks := 1
	lastClick := time.Now()
	sliderDeadline := time.Now().Add(mintSliderWait)
	for {
		g, ok, err := FindSlider(tabCtx)
		if err == nil && ok {
			geom = g
			break
		}
		if time.Now().After(sliderDeadline) {
			return "", withPageError(tabCtx, errors.New("验证码未弹出滑块（等待超时）"))
		}
		if clicks < 2 && time.Since(lastClick) >= 3*time.Second {
			if cerr := clickBtn(); cerr == nil {
				clicks++
				lastClick = time.Now()
			}
		}
		select {
		case <-tabCtx.Done():
			return "", tabCtx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err := DragHuman(tabCtx, geom.SX, geom.SY, geom.Dist); err != nil {
		return "", fmt.Errorf("拖动滑块失败: %w", err)
	}

	if err := waitFor(tabCtx, `window.__done === true`, mintResultWait); err != nil {
		return "", withPageError(tabCtx, fmt.Errorf("滑块未通过: %w", err))
	}
	var param string
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(`window.__param || ''`, &param)); err != nil {
		return "", fmt.Errorf("读取验证码票据失败: %w", err)
	}
	param = strings.TrimSpace(param)
	if !json.Valid([]byte(param)) {
		return "", errors.New("验证码票据不是合法 JSON")
	}
	return param, nil
}

// FindChrome 找可用的 Chrome/Chromium 二进制。
func FindChrome(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		if found, err := exec.LookPath(p); err == nil {
			return found, nil
		}
		return "", fmt.Errorf("配置的浏览器路径不存在: %s", p)
	}
	candidates := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome", "headless_shell", "headless-shell"}
	if runtime.GOOS == "darwin" {
		candidates = append([]string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}, candidates...)
	}
	for _, c := range candidates {
		if strings.Contains(c, "/") {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c, nil
			}
			continue
		}
		if found, err := exec.LookPath(c); err == nil {
			return found, nil
		}
	}
	return "", errors.New("找不到 Chrome/Chromium：请安装 chromium，或在配置里填写 schedule.browser_path")
}

func setupJS(prefix string) string {
	prefixJSON, _ := json.Marshal(prefix)
	return fmt.Sprintf(`(() => {
		window.__calls = 0; window.__param = ''; window.__done = false;
		window.__err = ''; window.__sdkReady = false; window.__sdkLoading = false;
		window.__inst = false; window.__sliderSeen = false;
		for (const id of ['capbtn', 'cap']) { const el = document.getElementById(id); if (el) el.remove(); }
		const btn = document.createElement('button');
		btn.id = 'capbtn'; btn.textContent = 'claim';
		btn.style.cssText = 'position:fixed;left:220px;top:300px;z-index:2147483647;width:120px;height:40px;background:#f00;color:#fff';
		document.body.appendChild(btn);
		const host = document.createElement('div');
		host.id = 'cap'; host.style.cssText = 'position:fixed;left:220px;top:350px;z-index:2147483647';
		document.body.appendChild(host);
		window.AliyunCaptchaConfig = {region: 'cn', prefix: %s};
		setInterval(() => {
			const el = document.getElementById('aliyunCaptcha-sliding-slider') || document.querySelector('.aliyunCaptcha-sliding-slider');
			if (el) { const r = el.getBoundingClientRect(); if (r.width > 0 && r.height > 0) window.__sliderSeen = true; }
		}, 120);
		return true;
	})()`, prefixJSON)
}

func loadSDKJS(url string) string {
	urlJSON, _ := json.Marshal(url)
	return fmt.Sprintf(`(() => {
		if (window.__sdkLoading) return true;
		window.__sdkLoading = true;
		const s = document.createElement('script');
		s.src = %s;
		s.onload = () => { window.__sdkReady = true; };
		s.onerror = () => { window.__err = 'sdk_load_failed'; };
		document.head.appendChild(s);
		return true;
	})()`, urlJSON)
}

func initJS(sceneID string) string {
	sceneJSON, _ := json.Marshal(sceneID)
	return fmt.Sprintf(`(() => {
		try {
			window.initAliyunCaptcha({
				SceneId: %s, mode: 'popup', element: '#cap', button: '#capbtn', language: 'cn',
				slideStyle: {width: 320, height: 40},
				getInstance(instance) { window.__inst = !!instance; },
				captchaVerifyCallback(param) {
					window.__calls++;
					// 无痕验证票据上游必拒（1000201 captcha_invalid）：只要滑块还没
					// 出现过（含再次点击触发的新一轮无痕验证），一律回 false 逼出滑块；
					// 滑块拖过后的回调才是通过的票据。
					if (!window.__sliderSeen) {
						return Promise.resolve({captchaResult: false, bizResult: false});
					}
					window.__param = param;
					window.__done = true;
					return Promise.resolve({captchaResult: true, bizResult: true});
				},
				onBizResultCallback() {},
				onError(e) { window.__err = String(e); },
				onClose() {},
			});
			return true;
		} catch (e) {
			window.__err = String(e);
			return false;
		}
	})()`, sceneJSON)
}

func mouseEvent(kind input.MouseType, x, y float64, button input.MouseButton, buttons, clickCount int64) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		return input.DispatchMouseEvent(kind, x, y).
			WithButton(button).WithButtons(buttons).WithClickCount(clickCount).Do(ctx)
	})
}

func mouseClick(ctx context.Context, x, y float64) error {
	return chromedp.Run(ctx,
		mouseEvent(input.MouseMoved, x, y, input.None, 0, 0),
		mouseEvent(input.MousePressed, x, y, input.Left, 1, 1),
		mouseEvent(input.MouseReleased, x, y, input.Left, 0, 1),
	)
}

// waitFor 轮询页面里的布尔表达式，直到为 true 或超时。
func waitFor(ctx context.Context, cond string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ok bool
		if err := chromedp.Run(ctx, chromedp.Evaluate(cond, &ok)); err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("等待页面条件超时")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// withPageError 把页面里记录的 __err 附到错误上，便于排查 SDK 报错。
func withPageError(ctx context.Context, err error) error {
	var perr string
	if e := chromedp.Run(ctx, chromedp.Evaluate(`window.__err || ''`, &perr)); e == nil && strings.TrimSpace(perr) != "" {
		return fmt.Errorf("%w（页面错误: %s）", err, strings.TrimSpace(perr))
	}
	return err
}

// Defaults 返回默认验证码场景参数（供宿主 App 用系统 WebView 渲染人工验证页）。
func Defaults() (sceneID, prefix, pageURL, scriptURL string) {
	return DefaultSceneID, DefaultPrefix, DefaultPageURL, DefaultScriptURL
}

// ManualHarnessJS 返回人工过验证页面的初始化脚本（与面板内嵌浏览器同一套）。
func ManualHarnessJS() string {
	return HarnessScript(DefaultSceneID, DefaultPrefix, DefaultScriptURL)
}
