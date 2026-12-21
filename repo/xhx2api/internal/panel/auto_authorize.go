// auto_authorize.go 「浏览器授权」的自动优先通道（吸收 xhx_login.mjs 的授权链路）：
//
//  1. 手机号 + 密码走 IAM 密码登录（免验证码）拿 IAM 票；
//  2. 用这张票作为 xhx_token cookie，无头浏览器打开 DeviceLogin 的官方授权页；
//  3. 自动点「确认授权」，出现阿里云滑块就用人类轨迹拖（internal/captcha，最多 4 次）；
//  4. 捕获授权回调里的 code → 换桌面端票（带 refresh_token）→ 入池。
//
// 失败（滑块过不了 / 页面要求重新登录 / 换票失败）一律返回 manual=true 与同一个
// DeviceLogin 会话的 id/url，前端直接打开内嵌浏览器让用户手动完成——「优先用脚本过，
// 过不了再走人工」；人工授权仍走原有 /auth/callback → pollDevice 入池链路。
package panel

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/authbrowser"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// autoAuthorizeLogin / autoAuthorizeRun 是包级钩子（生产即真实实现，测试可替换）。
var (
	autoAuthorizeLogin = func(ctx context.Context, up *upstream.Client, nation, phone, password string) (*auth.Auth, error) {
		return up.LoginWithPassword(ctx, nation, phone, password)
	}
	autoAuthorizeRun = authbrowser.Run
)

type autoAuthorizePayload struct {
	Phone      string `json:"phone"`
	NationCode string `json:"nation_code"`
	Password   string `json:"password"`
	// UID 可选：手机号/密码留空时，从账号池里取该账号已保存的凭据（设过密码的号）。
	UID string `json:"uid"`
}

// loginDeviceAuto 自动走一遍浏览器授权；失败不报错而是回 manual 让前端转内嵌浏览器。
func (p *Panel) loginDeviceAuto(w http.ResponseWriter, r *http.Request) {
	var payload autoAuthorizePayload
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	phone := strings.TrimSpace(payload.Phone)
	password := payload.Password
	nation := strings.TrimSpace(payload.NationCode)
	uid := strings.TrimSpace(payload.UID)
	if (phone == "" || password == "") && uid != "" {
		account := p.cfg.Pool.AuthByUID(uid)
		if account == nil {
			writeErr(w, http.StatusNotFound, "账号不存在: "+uid)
			return
		}
		snap := account.Snapshot()
		if phone == "" {
			phone = snap.Phone
		}
		if password == "" {
			password = snap.Password
		}
		if nation == "" {
			nation = snap.Nation
		}
		if phone == "" || password == "" {
			writeErr(w, http.StatusBadRequest, "该账号未保存手机号或密码，请填写手机号与密码")
			return
		}
	}
	if phone == "" || password == "" {
		writeErr(w, http.StatusBadRequest, "需要手机号和密码")
		return
	}
	if p.cfg.Upstream == nil {
		writeErr(w, http.StatusServiceUnavailable, "上游客户端未初始化")
		return
	}
	base := p.cfg.CallbackBase
	if base == "" {
		writeErr(w, http.StatusNotImplemented, "未配置回调基址（面板可能监听在非 127.0.0.1）")
		return
	}
	if !p.autoAuthBusy.CompareAndSwap(false, true) {
		writeErr(w, http.StatusConflict, "已有自动授权在进行中，请稍候")
		return
	}
	defer p.autoAuthBusy.Store(false)

	ctx, cancel := context.WithTimeout(r.Context(), 150*time.Second)
	defer cancel()

	// 1) 密码登录（纯 HTTP，免验证码）拿 IAM 票——它同时是网页授权页认的 xhx_token。
	account, err := autoAuthorizeLogin(ctx, p.cfg.Upstream, nation, phone, password)
	if err != nil {
		writeErr(w, passwordStatus(err), "密码登录失败："+err.Error())
		return
	}
	token := ""
	if account != nil {
		token = account.JWT()
	}
	if token == "" {
		writeErr(w, http.StatusBadGateway, "密码登录未返回可用 token")
		return
	}
	loginUID := ""
	nickname := ""
	if account != nil {
		loginUID = account.UID
		nickname = account.Nickname
	}

	// 2) 建 DeviceLogin 会话：同一个授权 URL 既给自动无头浏览器用，也作为失败后
	//    内嵌浏览器人工授权的地址（带 state，回调可直接走 /auth/callback）。
	id, authURL, err := p.logins.StartDevice(p.cfg.Upstream, base, p.cfg.AppName)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_, origin := p.cfg.Upstream.Origins()

	// manualResp：自动失败时把会话留给前端手动完成。
	manualResp := func(reason string) {
		log.Printf("[auto-auth] 自动授权未成功 uid=%s：%s（转内嵌浏览器手动）", loginUID, reason)
		if p.cfg.Logs != nil {
			p.cfg.Logs.Add("自动授权未成功（转内嵌浏览器手动）：" + orDefaultLabel(nickname, loginUID, phone))
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "manual": true, "id": id, "url": authURL, "error": reason,
		})
	}

	// 3) 无头浏览器：设 xhx_token → 打开授权页 → 点确认授权 → 人类轨迹过滑块 → 捕获 code。
	log.Printf("[auto-auth] 开始自动授权 uid=%s", loginUID)
	res, rerr := autoAuthorizeRun(ctx, authbrowser.Options{
		ChromePath:   p.browserPath(),
		AuthorizeURL: authURL,
		Token:        token,
		Origin:       origin,
		MaxTries:     4,
		Timeout:      110 * time.Second,
		Logf: func(format string, args ...any) {
			log.Printf("[auto-auth] "+format, args...)
		},
	})
	if rerr != nil {
		manualResp(rerr.Error())
		return
	}
	code := strings.TrimSpace(res.Code)
	if code == "" {
		manualResp("授权页没有返回授权码")
		return
	}

	// 4) 授权码换桌面端票（带 refresh_token）并入池。
	creds, exErr := p.logins.ExchangeCode(ctx, p.cfg.Upstream, code)
	if exErr != nil {
		manualResp("授权码换票失败：" + exErr.Error())
		return
	}
	// 顺手把手机号/密码留在账号上：这个号以后可用密码自动续期（若上游没给 refresh_token）。
	creds.Phone, creds.Nation = normalizeCredentialPhone(nation, phone)
	creds.Password = password
	creds.PasswordSetAt = time.Now().Format(time.RFC3339)
	if aerr := p.admitQuiet(creds); aerr != nil {
		writeErr(w, http.StatusInternalServerError, "入池失败: "+aerr.Error())
		return
	}
	p.logins.drop(id)
	log.Printf("[auto-auth] 自动授权成功并已入池：%s", accountLogLabel(creds))
	if p.cfg.Logs != nil {
		p.cfg.Logs.Add("自动授权成功：" + accountLogLabel(creds))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": creds.UID, "nickname": creds.Nickname,
		"has_refresh": creds.CanRefresh(), "expires_at": creds.ExpiresAtValue(),
	})
}

func orDefaultLabel(nickname, uid, phone string) string {
	if nickname != "" {
		return nickname
	}
	if uid != "" {
		return uid
	}
	return maskPhone(phone)
}
