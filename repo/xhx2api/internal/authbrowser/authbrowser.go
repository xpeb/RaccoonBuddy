//go:build !iosgw

// Package authbrowser 自动走「浏览器授权」页：用账号 token 设置 xhx_token cookie →
// 打开官方授权页 → 点「确认授权」→ 人类轨迹过阿里云滑块 → 捕获授权回调里的 code。
//
// 这是 xhx_login.mjs 授权链路的 Go 版（只做授权页这一段；账号密码换 token 由调用方
// 用 upstream.LoginWithPassword 完成，拿到的 IAM 票即授权页认的 xhx_token）。
// 滑块的查找、拖动与重试轨迹全部复用 internal/captcha（与每日 300 共用同一份实现），
// 自动过不了由调用方转面板内嵌浏览器人工完成。
package authbrowser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	"github.com/rsfree/xhx2api/internal/captcha"
	"github.com/rsfree/xhx2api/internal/upstream"
)

const (
	defaultOrigin  = "https://xiaohuanxiong.com"
	defaultTimeout = 120 * time.Second
	defaultMaxTry  = 4
	// browserUA 与 captcha / xhx_login.mjs 的桌面 UA 保持一致。
	browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"
)

// Options 控制一次自动授权。
type Options struct {
	// ChromePath 浏览器可执行文件（空 = 自动查找 chromium / chrome）。
	ChromePath string
	// AuthorizeURL 授权页地址（Panel 的 DeviceLogin.AuthURL()，带 state 与回调 redirect）。
	AuthorizeURL string
	// Token 是 xhx_token cookie 的值（IAM 票 access_token，password 登录响应里的那个）。
	Token string
	// Origin 是 cookie 所属站点，空 = https://xiaohuanxiong.com。
	Origin string
	// MaxTries 滑块最多拖几次；<=0 用 4（与 xhx_login.mjs 的 --max-tries 一致）。
	MaxTries int
	// Timeout 整个自动授权流程的上限；<=0 用 120s。
	Timeout time.Duration
	// Logf 诊断日志（不打印 token / code）。
	Logf func(format string, args ...any)
}

// Result 是自动授权成功拿到的授权回调信息。
type Result struct {
	Code        string
	State       string
	CallbackURL string
}

type callbackCapture struct {
	mu    sync.Mutex
	code  string
	state string
	raw   string
}

// note 记录一条 URL；只关心授权回调（office-raccoon://auth/callback 或 http(s) 的
// /auth/callback?code=…）。state 可能为空（office-raccoon 回调不一定带）。
func (c *callbackCapture) note(raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	code, state, ok := upstream.ParseCallbackCode(raw)
	if !ok {
		return
	}
	c.mu.Lock()
	if c.code == "" {
		c.code, c.state, c.raw = code, state, raw
	}
	c.mu.Unlock()
}

func (c *callbackCapture) result() (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == "" {
		return Result{}, false
	}
	return Result{Code: c.code, State: c.state, CallbackURL: c.raw}, true
}

// pageState 是授权页当前状态的 JS 视图。
type pageState struct {
	HasButton bool   `json:"has_button"`
	Disabled  bool   `json:"disabled"`
	NeedLogin bool   `json:"need_login"`
	Busy      bool   `json:"busy"`
	Text      string `json:"text"`
	Href      string `json:"href"`
}

const pageStateJS = `(() => {
	const btn = [...document.querySelectorAll('button')].find(b => (b.innerText || '').includes('确认授权'));
	const text = (document.body && document.body.innerText) ? document.body.innerText.replace(/\s+/g, ' ') : '';
	return {
		has_button: !!btn,
		disabled: btn ? !!btn.disabled : false,
		need_login: text.includes('请先登录') || text.includes('登录并继续'),
		busy: text.includes('正在授权'),
		text: text.slice(0, 300),
		href: location.href,
	};
})()`

const clickConfirmJS = `(() => {
	const btn = [...document.querySelectorAll('button')].find(b => (b.innerText || '').includes('确认授权'));
	if (!btn || btn.disabled) return false;
	btn.click();
	return true;
})()`

func readPageState(tabCtx context.Context) (pageState, error) {
	var st pageState
	err := chromedp.Run(tabCtx, chromedp.Evaluate(pageStateJS, &st))
	return st, err
}

func clickConfirm(tabCtx context.Context) (bool, error) {
	var ok bool
	err := chromedp.Run(tabCtx, chromedp.Evaluate(clickConfirmJS, &ok))
	return ok, err
}

// pollResult 先看事件捕获结果，再兜底读 location（渲染器导航到回调地址时
// Network 事件偶尔来不及进入监听队列）。
func pollResult(tabCtx context.Context, cap *callbackCapture) (Result, bool) {
	if res, ok := cap.result(); ok {
		return res, true
	}
	var loc string
	if err := chromedp.Run(tabCtx, chromedp.Location(&loc)); err == nil {
		cap.note(loc)
		if res, ok := cap.result(); ok {
			return res, true
		}
	}
	return Result{}, false
}

// waitResult 在 d 时间内轮询授权回调。
func waitResult(tabCtx context.Context, cap *callbackCapture, d time.Duration) (Result, bool) {
	deadline := time.Now().Add(d)
	for {
		if res, ok := pollResult(tabCtx, cap); ok {
			return res, true
		}
		if time.Now().After(deadline) || tabCtx.Err() != nil {
			return Result{}, false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// Run 执行一次自动授权。错误信息只含阶段与页面文案，不含 token / code / state。
func Run(ctx context.Context, opt Options) (Result, error) {
	if strings.TrimSpace(opt.AuthorizeURL) == "" {
		return Result{}, errors.New("缺少授权页地址")
	}
	if strings.TrimSpace(opt.Token) == "" {
		return Result{}, errors.New("缺少登录 token（xhx_token）")
	}
	if opt.Origin == "" {
		opt.Origin = defaultOrigin
	}
	if opt.MaxTries <= 0 {
		opt.MaxTries = defaultMaxTry
	}
	if opt.Timeout <= 0 {
		opt.Timeout = defaultTimeout
	}
	logf := opt.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	chromePath, err := captcha.FindChrome(opt.ChromePath)
	if err != nil {
		return Result{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()

	profile, err := os.MkdirTemp("", "xhx-auth-")
	if err != nil {
		return Result{}, fmt.Errorf("创建临时用户目录失败: %w", err)
	}
	defer os.RemoveAll(profile)

	allocOpts := []chromedp.ExecAllocatorOption{
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("no-proxy-server", true),
		chromedp.Flag("lang", "zh-CN"),
		chromedp.WindowSize(1440, 920),
		chromedp.UserAgent(browserUA),
		chromedp.UserDataDir(profile),
		chromedp.ExecPath(chromePath),
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(runCtx, allocOpts...)
	defer allocCancel()
	silent := func(string, ...interface{}) {}
	tabCtx, tabCancel := chromedp.NewContext(allocCtx, chromedp.WithLogf(silent), chromedp.WithErrorf(silent))
	defer tabCancel()

	// 先无动作 Run 一次完成浏览器/target 初始化：chromedp 第一次 Run 的事件循环
	// 绑在该 ctx 上，若首次就用带 cancel 的子 ctx，超时会把 target 停掉。
	if err := chromedp.Run(tabCtx); err != nil {
		return Result{}, fmt.Errorf("启动无头浏览器失败: %w", err)
	}

	cap := &callbackCapture{}
	chromedp.ListenTarget(tabCtx, func(ev any) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			cap.note(e.Request.URL)
		case *page.EventFrameRequestedNavigation:
			cap.note(e.URL)
		}
	})

	// xhx_token cookie：与 xhx_login.mjs 一致（url=origin+"/", secure, SameSite=Lax）。
	withSecure := strings.HasPrefix(strings.ToLower(opt.Origin), "https://")
	if err := chromedp.Run(tabCtx, network.SetCookie("xhx_token", opt.Token).
		WithURL(strings.TrimRight(opt.Origin, "/")+"/").
		WithSecure(withSecure).
		WithSameSite(network.CookieSameSiteLax)); err != nil {
		return Result{}, fmt.Errorf("设置登录 cookie 失败: %w", err)
	}

	// 打开授权页：页面会从 /code/authorize 重定向到 /authorize（或直接渲染）。
	navCtx, navCancel := context.WithTimeout(tabCtx, 45*time.Second)
	err = chromedp.Run(navCtx, chromedp.Navigate(opt.AuthorizeURL))
	navCancel()
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return Result{}, fmt.Errorf("打开授权页失败: %w", err)
	}

	// 1) 等「确认授权」按钮可用；页面提示未登录说明 cookie 未被接受。
	waitDeadline := time.Now().Add(25 * time.Second)
	var st pageState
	for {
		if res, ok := pollResult(tabCtx, cap); ok {
			return res, nil
		}
		if s, perr := readPageState(tabCtx); perr == nil {
			st = s
			if s.HasButton && !s.Disabled {
				break
			}
			if s.NeedLogin && !s.HasButton {
				return Result{}, fmt.Errorf("授权页提示需要登录（xhx_token 未生效）：%s", s.Text)
			}
		}
		if time.Now().After(waitDeadline) {
			return Result{}, fmt.Errorf("授权页未出现可用的「确认授权」按钮：%s", st.Text)
		}
		if runCtx.Err() != nil {
			return Result{}, fmt.Errorf("等待授权页超时：%s", st.Text)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// 2) 点「确认授权」；若几秒后既无「正在授权」也无滑块/回调，再点一次（脚本同样最多点 2 次）。
	clickedAt := time.Now()
	if ok, cerr := clickConfirm(tabCtx); cerr != nil || !ok {
		return Result{}, fmt.Errorf("点击「确认授权」失败：%s", st.Text)
	}
	logf("已点击确认授权，等待安全验证/回调")

	reclicked := 0
	attempts := 0
	lastText := st.Text
	for {
		if res, ok := pollResult(tabCtx, cap); ok {
			return res, nil
		}
		if runCtx.Err() != nil {
			return Result{}, fmt.Errorf("等待授权回调超时：%s", lastText)
		}
		if s, perr := readPageState(tabCtx); perr == nil {
			st = s
			if s.Text != "" {
				lastText = s.Text
			}
		}
		// 滑块一旦出现：人类轨迹拖过，再等最多 4s 拿回调；失败重来，最多 MaxTries 次。
		if g, ok, ferr := captcha.FindSlider(tabCtx); ferr == nil && ok {
			attempts++
			if attempts > opt.MaxTries {
				return Result{}, fmt.Errorf("自动过安全验证失败（滑块 %d 次未通过）：%s", opt.MaxTries, lastText)
			}
			logf("发现安全验证滑块，第 %d/%d 次人类轨迹拖动（dist=%.0f）", attempts, opt.MaxTries, g.Dist)
			if derr := captcha.DragHuman(tabCtx, g.SX, g.SY, g.Dist); derr != nil {
				logf("拖动滑块出错：%v", derr)
				time.Sleep(500 * time.Millisecond)
				continue
			}
			if res, ok := waitResult(tabCtx, cap, 4*time.Second); ok {
				return res, nil
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		// 首次点击未触发「正在授权」/滑块：3 秒后再点一次。
		if attempts == 0 && reclicked == 0 && time.Since(clickedAt) > 3*time.Second &&
			!st.Busy && st.HasButton && !st.Disabled {
			if ok, cerr := clickConfirm(tabCtx); cerr == nil && ok {
				reclicked++
				clickedAt = time.Now()
				logf("首次点击未触发授权流程，已再点一次确认授权")
			}
		}
		// 点了 20 秒仍无任何进展：直接判失败（页面文案帮助排查：登录态失效 / 按钮禁用 / 风控页）。
		if attempts == 0 && time.Since(clickedAt) > 20*time.Second && !st.Busy {
			if st.NeedLogin {
				return Result{}, fmt.Errorf("授权页要求重新登录：%s", lastText)
			}
			return Result{}, fmt.Errorf("点击确认授权后未出现安全验证或授权回调：%s", lastText)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
