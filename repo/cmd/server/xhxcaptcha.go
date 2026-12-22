package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	xhxgw "github.com/rsfree/xhx2api/gateway"
)

// App 辅助过验证码（iOS 无法运行 Chrome/Chromium）：
//
// Raccoon「每日 300 积分」领取需要过阿里云验证码 2.0 滑块；默认实现要拉起无头
// Chrome。iOS 沙盒里没有进程，这里把铸造验证码的工作交给 App 的 WKWebView：
//
//   1. 调度器调用注册的 appCaptchaMint → 挂起一个 pending 请求；
//   2. App 每 2 秒轮询 GET /xhx/captcha/pending，发现请求后弹出内置网页：
//      加载官方工作台 → 注入阿里云验证码脚本 → 用户拖一次滑块；
//   3. App 拿到 captchaVerifyParam 后 POST /xhx/captcha/submit，阻塞的领取流程继续。
//
// 所有接口只走主网关回环地址，并要求携带主网关 api_key。

type appCaptchaResult struct {
	param string
	err   error
}

type appCaptchaRequest struct {
	id string
	ch chan appCaptchaResult
}

type appCaptchaBrokerT struct {
	mu  sync.Mutex
	cur *appCaptchaRequest
}

var appCaptchaBroker = &appCaptchaBrokerT{}

func newCaptchaID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "cap-" + time.Now().Format("150405.000")
	}
	return hex.EncodeToString(b[:])
}

// appCaptchaMint 实现 scheduler 的验证码铸造钩子：等 App 完成安全验证。
func appCaptchaMint(ctx context.Context, _ string) (string, error) {
	req := &appCaptchaRequest{id: newCaptchaID(), ch: make(chan appCaptchaResult, 1)}
	appCaptchaBroker.mu.Lock()
	old := appCaptchaBroker.cur
	appCaptchaBroker.cur = req
	appCaptchaBroker.mu.Unlock()
	if old != nil {
		select {
		case old.ch <- appCaptchaResult{err: errors.New("被新的安全验证任务替换")}:
		default:
		}
	}

	const waitLimit = 180 * time.Second
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()
	select {
	case res := <-req.ch:
		if res.err != nil {
			return "", res.err
		}
		param := strings.TrimSpace(res.param)
		if param == "" || !json.Valid([]byte(param)) {
			return "", errors.New("安全验证返回的票据无效")
		}
		return param, nil
	case <-ctx.Done():
		appCaptchaBroker.clear(req)
		return "", ctx.Err()
	case <-timer.C:
		appCaptchaBroker.clear(req)
		return "", errors.New("等待 App 完成安全验证超时")
	}
}

func (b *appCaptchaBrokerT) clear(req *appCaptchaRequest) {
	b.mu.Lock()
	if b.cur == req {
		b.cur = nil
	}
	b.mu.Unlock()
}

func (b *appCaptchaBrokerT) snapshot() *appCaptchaRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cur
}

func (b *appCaptchaBrokerT) submit(id, param string) bool {
	b.mu.Lock()
	req := b.cur
	if req == nil || req.id != id {
		b.mu.Unlock()
		return false
	}
	b.cur = nil
	b.mu.Unlock()
	req.ch <- appCaptchaResult{param: param}
	return true
}

func (b *appCaptchaBrokerT) cancel(id string) bool {
	b.mu.Lock()
	req := b.cur
	if req == nil || req.id != id {
		b.mu.Unlock()
		return false
	}
	b.cur = nil
	b.mu.Unlock()
	req.ch <- appCaptchaResult{err: errors.New("用户取消安全验证")}
	return true
}

func captchaAuthOK(r *http.Request, apiKey string) bool {
	if apiKey == "" {
		return true
	}
	provided := r.URL.Query().Get("key")
	if provided == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			provided = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		}
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(apiKey)) == 1
}

func writeCaptchaJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleAppCaptcha 处理 /xhx/captcha/{pending,submit,cancel}。
func handleAppCaptcha(w http.ResponseWriter, r *http.Request, apiKey string) {
	if !captchaAuthOK(r, apiKey) {
		writeCaptchaJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_api_key"})
		return
	}
	switch r.URL.Path {
	case "/xhx/captcha/pending":
		req := appCaptchaBroker.snapshot()
		if req == nil {
			writeCaptchaJSON(w, http.StatusOK, map[string]any{"pending": false})
			return
		}
		writeCaptchaJSON(w, http.StatusOK, map[string]any{
			"pending":  true,
			"id":       req.id,
			"page_url": xhxgw.CaptchaPageURL(),
			"script":   xhxgw.ManualCaptchaScript(),
		})
	case "/xhx/captcha/submit":
		var body struct {
			ID    string `json:"id"`
			Param string `json:"param"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeCaptchaJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json"})
			return
		}
		if ok := appCaptchaBroker.submit(strings.TrimSpace(body.ID), body.Param); !ok {
			writeCaptchaJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "no_pending"})
			return
		}
		writeCaptchaJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "/xhx/captcha/cancel":
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ok := appCaptchaBroker.cancel(strings.TrimSpace(body.ID))
		writeCaptchaJSON(w, http.StatusOK, map[string]any{"ok": ok})
	default:
		http.NotFound(w, r)
	}
}
