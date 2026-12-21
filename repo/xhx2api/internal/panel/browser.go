// browser.go 面板内嵌浏览器：手动过安全验证（每日 300）与浏览器授权。
//
// 两个入口共用 internal/remotebrowser 的单会话引擎：
//   - daily_claim：打开上游工作台页并注入人工验证 harness，用户在内嵌画面里
//     亲手拖过阿里云滑块；通过后 OnDone 拿 captchaVerifyParam 走
//     scheduler.ManualDailyClaim 完成 prepare → submit，成功即清待手动标记；
//   - url：把浏览器授权页放进内嵌浏览器（用户可在里面登录、过滑块），授权页
//     回跳 /auth/callback 仍走原有 DeviceLogin 会话，面板 pollDevice 入池。
//
// 会话由 start 接口创建并签发一次性 ticket，前端再连 WS 看画面发输入；
// 同一目标（daily_claim:<uid> / url:<url>）可复用活跃会话重新取 ticket
// （面板刷新后能接回），不同目标返回 409。
package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/captcha"
	"github.com/rsfree/xhx2api/internal/remotebrowser"
)

type browserStartPayload struct {
	Kind  string `json:"kind"` // daily_claim | url
	UID   string `json:"uid"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

// browserSessionResponse 是 start 接口响应形状（app.js 按这些字段连 WS）。
func browserSessionResponse(info *remotebrowser.SessionInfo, ticket string) map[string]any {
	expiresIn := int(time.Until(info.ExpiresAt).Seconds())
	if expiresIn < 0 {
		expiresIn = 0
	}
	return map[string]any{
		"session_id": info.ID,
		"kind":       info.Kind,
		"title":      info.Title,
		"uid":        info.UID,
		"state":      info.State,
		"meta":       info.Meta,
		"expires_in": expiresIn,
		"ws":         "/panel/api/browser/ws?ticket=" + url.QueryEscape(ticket),
	}
}

func (p *Panel) browserStart(w http.ResponseWriter, r *http.Request) {
	var payload browserStartPayload
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch strings.TrimSpace(payload.Kind) {
	case "daily_claim":
		p.browserStartDailyClaim(w, r, strings.TrimSpace(payload.UID))
	case "url":
		p.browserStartURL(w, payload)
	default:
		writeErr(w, http.StatusBadRequest, "不支持的浏览器会话类型")
	}
}

func (p *Panel) browserStop(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		SessionID string `json:"session_id"`
	}
	_ = decodeJSON(r, &payload)
	stopped := p.remote.Stop(strings.TrimSpace(payload.SessionID))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
}

// browserPath 取调度器当前的浏览器路径（配置热改立即生效）。
func (p *Panel) browserPath() string {
	if p.cfg.Scheduler != nil {
		return p.cfg.Scheduler.Config().BrowserPath
	}
	return ""
}

// allowedBrowserURL 限制内嵌浏览器只能打开上游站点页面：面板 api_key 虽是
// 管理员凭据，也不该被当成任意 URL 的服务端浏览器代理。
func (p *Panel) allowedBrowserURL(raw string) bool {
	if p.cfg.Upstream == nil {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	_, origin := p.cfg.Upstream.Origins()
	o, err := url.Parse(origin)
	if err != nil || o.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, o.Host)
}

func (p *Panel) browserBusyMessage(err error) (string, int) {
	if errors.Is(err, remotebrowser.ErrSessionBusy) {
		msg := err.Error()
		if info := p.remote.Active(); info != nil && info.Title != "" {
			msg = fmt.Sprintf("已有内嵌浏览器会话「%s」在进行中，请先完成或关闭它", info.Title)
		}
		return msg, http.StatusConflict
	}
	return err.Error(), http.StatusBadGateway
}

func (p *Panel) browserStartURL(w http.ResponseWriter, payload browserStartPayload) {
	raw := strings.TrimSpace(payload.URL)
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "缺少 url")
		return
	}
	if !p.allowedBrowserURL(raw) {
		writeErr(w, http.StatusBadRequest, "只允许在内嵌浏览器打开上游站点页面")
		return
	}
	key := "url:" + raw
	if info, ticket, ok := p.remote.Reattach(key); ok {
		writeJSON(w, http.StatusOK, browserSessionResponse(info, ticket))
		return
	}
	chromePath, err := captcha.FindChrome(p.browserPath())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	title := strings.TrimSpace(payload.Title)
	if title == "" {
		title = "内嵌浏览器"
	}
	sess, ticket, err := p.remote.Start(remotebrowser.Options{
		Key: key, Kind: "url", Title: title, ChromePath: chromePath, URL: raw,
	})
	if err != nil {
		msg, status := p.browserBusyMessage(err)
		writeErr(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, browserSessionResponse(sess.Info(), ticket))
}

func (p *Panel) browserStartDailyClaim(w http.ResponseWriter, r *http.Request, uid string) {
	if uid == "" {
		writeErr(w, http.StatusBadRequest, "缺少账号 uid")
		return
	}
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "调度器未启用")
		return
	}
	key := "daily_claim:" + uid
	if info, ticket, ok := p.remote.Reattach(key); ok {
		writeJSON(w, http.StatusOK, browserSessionResponse(info, ticket))
		return
	}
	account := p.cfg.Pool.AuthByUID(uid)
	if account == nil {
		writeErr(w, http.StatusNotFound, "账号不存在: "+uid)
		return
	}
	// 先查领取态（尽力而为）：已领过 / 上游没开每日领取就不必开浏览器。
	// 查询失败不拦：网络抖动时用户手动试一次仍是合理路径，真正失败会在提交时报。
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	st, stErr := p.cfg.Upstream.DailyClaimState(ctx, account)
	cancel()
	if stErr == nil {
		if !st.Enabled {
			writeErr(w, http.StatusConflict, "上游当前未开启每日领取")
			return
		}
		if st.Status == "claimed" {
			if p.cfg.Pool != nil {
				p.cfg.Pool.NoteCheckedIn(uid, time.Now())
			}
			writeErr(w, http.StatusConflict, "今日每日积分已领取，无需手动领取")
			return
		}
	}
	chromePath, err := captcha.FindChrome(p.browserPath())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	// 用户点了另一个账号的「过验证」：先停掉上一个账号还开着的内嵌浏览器
	// （单会话引擎只允许一个），它的租约会在 OnClose 里归还，再抢占闸门。
	if info := p.remote.Active(); info != nil && info.Kind == "daily_claim" && info.UID != uid {
		p.remote.Stop(info.ID)
	}
	// 手动优先：调度器会取消正在跑的自动验证码铸造并等闸门释放，最多等 25 秒。
	waitCtx, waitCancel := context.WithTimeout(r.Context(), 25*time.Second)
	lease, err := p.cfg.Scheduler.BeginManualClaim(waitCtx, uid)
	waitCancel()
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	_, origin := p.cfg.Upstream.Origins()
	pageURL := strings.TrimRight(origin, "/") + "/work?lang=zh"
	name := account.Nickname
	if name == "" {
		name = uid
	}
	title := "每日积分 · 手动过验证（" + name + "）"
	onDone := func(opCtx context.Context, data json.RawMessage) (map[string]any, bool) {
		var d struct {
			Param string `json:"param"`
		}
		if jerr := json.Unmarshal(data, &d); jerr != nil || strings.TrimSpace(d.Param) == "" {
			return map[string]any{
				"ok": false, "status": "failed", "uid": uid, "retry": true,
				"message": "没有拿到验证码票据，请重新拖动滑块",
			}, true
		}
		cctx, ccancel := context.WithTimeout(opCtx, 45*time.Second)
		defer ccancel()
		out, retry := p.cfg.Scheduler.ManualDailyClaim(cctx, lease, d.Param)
		switch {
		case out.Status == "ok":
			p.logs.Add("手动过验证领取每日 300 成功：" + uid + " " + out.Message)
			log.Printf("[panel] 手动过验证领取每日 300 %s: %s", uid, out.Message)
		case retry:
			log.Printf("[panel] 手动过验证票据未被接受 %s，等待重试: %s", uid, out.Message)
		default:
			log.Printf("[panel] 手动过验证领取每日 300 %s 失败: %s", uid, out.Message)
		}
		return map[string]any{
			"ok": out.Status == "ok", "status": out.Status, "uid": uid,
			"message": out.Message, "credits": out.Credits, "retry": retry,
		}, retry
	}
	sess, ticket, err := p.remote.Start(remotebrowser.Options{
		Key: key, Kind: "daily_claim", Title: title, UID: uid, ChromePath: chromePath,
		URL:           pageURL,
		SetupScript:   captcha.HarnessScript(captcha.DefaultSceneID, captcha.DefaultPrefix, captcha.DefaultScriptURL),
		ReadyScript:   captcha.HarnessReadyScript(),
		ClickSelector: captcha.HarnessClickSelector,
		PollScript:    captcha.HarnessPollScript(),
		OnDone:        onDone,
		OnClose:       lease.Release,
	})
	if err != nil {
		lease.Release()
		msg, status := p.browserBusyMessage(err)
		writeErr(w, status, msg)
		return
	}
	p.logs.Add("打开内嵌浏览器手动过验证：" + uid)
	writeJSON(w, http.StatusOK, browserSessionResponse(sess.Info(), ticket))
}
