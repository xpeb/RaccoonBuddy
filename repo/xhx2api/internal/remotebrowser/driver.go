//go:build !iosgw

// driver.go chromedp 侧的会话驱动：启动浏览器、注入脚本、推流、回放输入、轮询结果。
//
// 线程模型（与 login-adapter 的 remote.py 一致）：
//   - chromedp 的 ListenTarget 回调只做「解码 + 入队」，绝不直接调 CDP（会死锁）；
//   - 所有 chromedp.Run 都在本文件 run() 这一条 goroutine 里串行执行；
//   - WebSocket 写协程只消费事件/最新帧队列，不碰 CDP。
package remotebrowser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	"github.com/rsfree/xhx2api/internal/captcha"
)

// 与 internal/captcha 的 Mint 保持同一套无头 Chrome 口径：同样的 UA 与反自动化
// 标记，保证手动验证页面看到的浏览器指纹与自动领取一致。
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

var (
	errStopped     = errors.New("会话已停止")
	errStopCommand = errors.New("前端请求关闭会话")
)

func chromeOptions(chromePath, profile string) []chromedp.ExecAllocatorOption {
	return []chromedp.ExecAllocatorOption{
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-background-networking", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		// 与上游验证码同一条直连出口：不要被系统代理带到别处。
		chromedp.Flag("no-proxy-server", true),
		chromedp.Flag("lang", "zh-CN"),
		chromedp.WindowSize(DefaultWidth, DefaultHeight),
		chromedp.UserAgent(browserUA),
		chromedp.UserDataDir(profile),
		chromedp.ExecPath(chromePath),
	}
}

func (s *Session) run(runCtx context.Context) {
	err := s.serve(runCtx)
	state, msg := "closed", ""
	if err != nil && !errors.Is(err, errStopped) && !errors.Is(err, errStopCommand) {
		state, msg = "error", err.Error()
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.finish(state, msg)
	if s.opt.OnClose != nil {
		s.opt.OnClose()
	}
	s.manager.endSession(s)
	close(s.done)
}

func (s *Session) serve(runCtx context.Context) error {
	chromePath, err := captcha.FindChrome(s.opt.ChromePath)
	if err != nil {
		return err
	}
	profile, err := os.MkdirTemp("", "xhx-remote-")
	if err != nil {
		return fmt.Errorf("创建临时用户目录失败: %w", err)
	}
	defer os.RemoveAll(profile)

	allocCtx, allocCancel := chromedp.NewExecAllocator(runCtx, chromeOptions(chromePath, profile)...)
	defer allocCancel()
	// 静默 chromedp 的协议事件日志：旧版 cdproto 不认识新版 Chrome 的个别事件枚举，
	// 每次启动都会刷一串无害的 unmarshal 报错。
	silent := func(string, ...interface{}) {}
	tabCtx, tabCancel := chromedp.NewContext(allocCtx, chromedp.WithLogf(silent), chromedp.WithErrorf(silent))
	defer tabCancel()

	// 只做拷贝 + 入队：在这里调 chromedp 会和事件分发互等。
	chromedp.ListenTarget(tabCtx, func(ev any) {
		if frame, ok := ev.(*page.EventScreencastFrame); ok {
			s.onScreencastFrame(frame)
		}
	})

	// 必须先无动作 Run 一次完成浏览器/标签页初始化：chromedp 第一次 Run 会把
	// 浏览器与 target 的事件循环绑在这个 ctx 上，若第一次就用带 cancel 的子
	// ctx（如导航超时），超时取消会把整个 target 的事件循环停掉（实测报
	// 「注入页面脚本失败: context canceled」）。
	if err := chromedp.Run(tabCtx); err != nil {
		return s.wrapCtxErr(runCtx, fmt.Errorf("启动无头浏览器失败: %w", err))
	}
	// 读真实视口：无头 Chrome 的 innerHeight 比 --window-size 小（实测
	// 1280×800 窗口 → innerHeight 661；1280×900 → 761）。前端按这个尺寸把
	// 帧 1:1 画到 canvas 并反算鼠标坐标，才能和 Input.dispatchMouseEvent 对齐。
	s.readViewport(tabCtx)

	if err := s.navigateAndPrepare(runCtx, tabCtx); err != nil {
		return err
	}
	s.readViewport(tabCtx)
	// JPEG 质量 55 + 隔帧 2：登录页不是视频，WAN 下带宽约 5Mbps，足够看清滑块。
	// 不设 MaxWidth/MaxHeight：让帧保持视口原始像素尺寸，与 meta/鼠标坐标同一口径。
	if err := chromedp.Run(tabCtx, page.StartScreencast().
		WithFormat(page.ScreencastFormatJpeg).
		WithQuality(55).
		WithEveryNthFrame(2)); err != nil {
		return s.wrapCtxErr(runCtx, fmt.Errorf("启动画面推送失败: %w", err))
	}
	s.markLive()
	return s.loop(runCtx, tabCtx)
}

// readViewport 把页面真实视口（window.innerWidth/innerHeight）写进会话 meta。
func (s *Session) readViewport(tabCtx context.Context) {
	var vp struct {
		W int `json:"w"`
		H int `json:"h"`
	}
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(`({w: window.innerWidth, h: window.innerHeight})`, &vp)); err != nil {
		return
	}
	if vp.W > 0 && vp.H > 0 {
		s.setMeta(Viewport{Width: vp.W, Height: vp.H})
	}
}

// navigateAndPrepare 打开起始页并完成脚本注入 → 等就绪 → 点触发按钮。
func (s *Session) navigateAndPrepare(runCtx, tabCtx context.Context) error {
	navCtx, cancel := context.WithTimeout(tabCtx, 45*time.Second)
	err := chromedp.Run(navCtx, chromedp.Navigate(s.opt.URL))
	cancel()
	if err != nil {
		return s.wrapCtxErr(runCtx, fmt.Errorf("打开页面失败: %w", err))
	}
	return s.afterLoad(runCtx, tabCtx)
}

// afterLoad 跑页面准备三件套：注入脚本、等就绪、点一次触发按钮。
func (s *Session) afterLoad(runCtx, tabCtx context.Context) error {
	if s.opt.SetupScript != "" {
		if err := chromedp.Run(tabCtx, chromedp.Evaluate(s.opt.SetupScript, nil)); err != nil {
			return s.wrapCtxErr(runCtx, fmt.Errorf("注入页面脚本失败: %w", err))
		}
	}
	if s.opt.ReadyScript != "" {
		if err := s.waitReady(runCtx, tabCtx); err != nil {
			return err
		}
	}
	if s.opt.ClickSelector != "" {
		if err := clickSelector(tabCtx, s.opt.ClickSelector); err != nil {
			if runCtx.Err() != nil {
				return errStopped
			}
			// 点击失败不终止：按钮就在页面上，用户自己点一次即可。
			s.notice("自动点击触发按钮失败，请手动点击页面上的按钮：" + err.Error())
		}
	}
	return nil
}

type readyResult struct {
	Ready bool   `json:"ready"`
	Error string `json:"error"`
}

func (s *Session) waitReady(runCtx, tabCtx context.Context) error {
	deadline := time.Now().Add(25 * time.Second)
	for {
		var rr readyResult
		if err := chromedp.Run(tabCtx, chromedp.Evaluate(s.opt.ReadyScript, &rr)); err == nil {
			if strings.TrimSpace(rr.Error) != "" {
				return fmt.Errorf("页面准备失败: %s", rr.Error)
			}
			if rr.Ready {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("页面准备超时（组件未就绪）")
		}
		select {
		case <-runCtx.Done():
			return errStopped
		case <-s.stopCh:
			return errStopped
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// clickSelector 用真实 CDP 鼠标事件点元素中心（与 captcha.Mint 点击 #capbtn 同口径）。
func clickSelector(tabCtx context.Context, selector string) error {
	selJSON, _ := json.Marshal(selector)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return null;
		const r = el.getBoundingClientRect();
		if (!r || r.width <= 0 || r.height <= 0) return null;
		return {x: r.x + r.width / 2, y: r.y + r.height / 2};
	})()`, selJSON)
	var pt *struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(expr, &pt)); err != nil {
		return err
	}
	if pt == nil {
		return fmt.Errorf("未找到元素 %s", selector)
	}
	return chromedp.Run(tabCtx,
		input.DispatchMouseEvent(input.MouseMoved, pt.X, pt.Y),
		input.DispatchMouseEvent(input.MousePressed, pt.X, pt.Y).
			WithButton(input.Left).WithButtons(1).WithClickCount(1),
		input.DispatchMouseEvent(input.MouseReleased, pt.X, pt.Y).
			WithButton(input.Left).WithButtons(0).WithClickCount(1),
	)
}

type pollResult struct {
	Done   bool            `json:"done"`
	Error  string          `json:"error"`
	Notice string          `json:"notice"`
	Data   json.RawMessage `json:"data"`
}

func (s *Session) loop(runCtx, tabCtx context.Context) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var lastPoll time.Time
	var lastNotice string
	const pollEvery = 400 * time.Millisecond

	for {
		select {
		case <-runCtx.Done():
			return errStopped
		case <-s.stopCh:
			return errStopped
		case <-ticker.C:
		}

		s.drainAcks(tabCtx)
		if stopped, err := s.drainCommands(runCtx, tabCtx); stopped {
			if errors.Is(err, errStopCommand) {
				return errStopCommand
			}
			return errStopped
		} else if err != nil {
			s.notice("操作失败：" + err.Error())
		}

		// 断线宽限：90 秒没人看就关掉浏览器，避免留下孤儿进程。
		if s.detachExpired() {
			return nil
		}

		if s.opt.PollScript == "" || time.Since(lastPoll) < pollEvery {
			continue
		}
		lastPoll = time.Now()
		var res pollResult
		if err := chromedp.Run(tabCtx, chromedp.Evaluate(s.opt.PollScript, &res)); err != nil {
			if runCtx.Err() != nil {
				return errStopped
			}
			continue
		}
		// 阶段提示（例如「滑块已弹出」「验证未完成，请重新弹出」）：只在变化时推给
		// 前端，避免 400ms 轮询刷屏；页面报错优先显示。
		notice := strings.TrimSpace(res.Notice)
		if res.Error != "" {
			notice = "页面提示：" + res.Error
		}
		if notice != lastNotice {
			lastNotice = notice
			if notice != "" {
				s.notice(notice)
			}
		}
		if !res.Done || s.opt.OnDone == nil {
			continue
		}
		// 回调（prepare→submit）要走一两秒网络请求，先给前端一个明确反馈，
		// 让用户知道滑块已经过了、正在提交。
		s.notice("验证通过，正在提交领取…")
		payload, retry := s.opt.OnDone(runCtx, res.Data)
		ev := map[string]any{"type": "result"}
		for k, v := range payload {
			ev[k] = v
		}
		s.emit(ev)
		if !retry {
			// 结束会话：finish 排入的 closed 事件在 result 之后，写协程按序发出。
			return nil
		}
		if !sleepCtx(runCtx, 400*time.Millisecond) {
			return errStopped
		}
		if err := s.navigateAndPrepare(runCtx, tabCtx); err != nil {
			return err
		}
		s.notice("验证页面已重新加载，请重新拖动滑块")
		lastPoll = time.Now()
		lastNotice = ""
	}
}

func (s *Session) drainAcks(tabCtx context.Context) {
	for i := 0; i < 64; i++ {
		select {
		case id := <-s.acks:
			if err := chromedp.Run(tabCtx, page.ScreencastFrameAck(id)); err != nil {
				return
			}
		default:
			return
		}
	}
}

func (s *Session) drainCommands(runCtx, tabCtx context.Context) (stopped bool, err error) {
	for i := 0; i < 64; i++ {
		select {
		case cmd := <-s.cmds:
			if err := s.applyCommand(runCtx, tabCtx, cmd); err != nil {
				if errors.Is(err, errStopCommand) {
					return true, err
				}
				if errors.Is(err, errStopped) || runCtx.Err() != nil {
					return true, errStopped
				}
				return false, err
			}
		default:
			return false, nil
		}
	}
	return false, nil
}

func (s *Session) applyCommand(runCtx, tabCtx context.Context, c InputCommand) error {
	switch c.T {
	case "mouse":
		typ, ok := mouseType(c.Type)
		if !ok {
			return fmt.Errorf("不支持的鼠标事件: %s", c.Type)
		}
		action := input.DispatchMouseEvent(typ, c.X, c.Y).
			WithButton(mouseButton(c.Button)).
			WithButtons(int64(c.Buttons)).
			WithClickCount(int64(c.ClickCount))
		if c.Modifiers != 0 {
			action = action.WithModifiers(input.Modifier(c.Modifiers))
		}
		return s.wrapCmdErr(runCtx, chromedp.Run(tabCtx, action))
	case "wheel":
		return s.wrapCmdErr(runCtx, chromedp.Run(tabCtx,
			input.DispatchMouseEvent(input.MouseWheel, c.X, c.Y).
				WithDeltaX(c.DeltaX).WithDeltaY(c.DeltaY).
				WithModifiers(input.Modifier(c.Modifiers))))
	case "text":
		if c.Text == "" {
			return nil
		}
		return s.wrapCmdErr(runCtx, chromedp.Run(tabCtx, input.InsertText(c.Text)))
	case "key":
		typ, ok := keyType(c.Type)
		if !ok {
			return fmt.Errorf("不支持的键盘事件: %s", c.Type)
		}
		action := input.DispatchKeyEvent(typ).
			WithKey(c.Key).WithCode(c.Code).
			WithWindowsVirtualKeyCode(int64(c.KeyCode)).
			WithNativeVirtualKeyCode(int64(c.KeyCode))
		if c.Modifiers != 0 {
			action = action.WithModifiers(input.Modifier(c.Modifiers))
		}
		return s.wrapCmdErr(runCtx, chromedp.Run(tabCtx, action))
	case "reload":
		if err := s.wrapCmdErr(runCtx, chromedp.Run(tabCtx, chromedp.Reload())); err != nil {
			return err
		}
		return s.afterLoad(runCtx, tabCtx)
	case "click":
		// 前端「弹出验证码」按钮：用真实鼠标事件点页面配置的触发按钮（#capbtn）。
		if s.opt.ClickSelector == "" {
			return nil
		}
		return s.wrapCmdErr(runCtx, clickSelector(tabCtx, s.opt.ClickSelector))
	case "back":
		return s.wrapCmdErr(runCtx, chromedp.Run(tabCtx, chromedp.Evaluate(`history.back(); true`, nil)))
	case "stop":
		return errStopCommand
	default:
		return nil
	}
}

func (s *Session) wrapCmdErr(runCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	return s.wrapCtxErr(runCtx, err)
}

// wrapCtxErr 把「上下文被取消/停止」统一成 errStopped，避免把主动关闭误报成 error。
func (s *Session) wrapCtxErr(runCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if runCtx.Err() != nil {
		return errStopped
	}
	select {
	case <-s.stopCh:
		return errStopped
	default:
	}
	return err
}

func mouseType(raw string) (input.MouseType, bool) {
	switch raw {
	case "mouseMoved":
		return input.MouseMoved, true
	case "mousePressed":
		return input.MousePressed, true
	case "mouseReleased":
		return input.MouseReleased, true
	default:
		return "", false
	}
}

func mouseButton(raw string) input.MouseButton {
	switch raw {
	case "left":
		return input.Left
	case "right":
		return input.Right
	case "middle":
		return input.Middle
	case "back":
		return input.Back
	case "forward":
		return input.Forward
	default:
		return input.None
	}
}

func keyType(raw string) (input.KeyType, bool) {
	switch raw {
	case "keyDown":
		return input.KeyDown, true
	case "keyUp":
		return input.KeyUp, true
	case "rawKeyDown":
		return input.KeyRawDown, true
	case "char":
		return input.KeyChar, true
	default:
		return "", false
	}
}

func (s *Session) onScreencastFrame(f *page.EventScreencastFrame) {
	if f == nil {
		return
	}
	// ack 交给驱动循环发：在这个回调里调 CDP 会死锁。
	select {
	case s.acks <- f.SessionID:
	default:
		// 队列满时丢最旧的 ack：宁可让 Chrome 等一帧，也不能卡住事件分发。
		select {
		case <-s.acks:
		default:
		}
		select {
		case s.acks <- f.SessionID:
		default:
		}
	}
	raw, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil || len(raw) == 0 {
		return
	}
	s.setFrame(raw)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
