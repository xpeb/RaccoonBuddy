package gateway

import (
	"context"
	"net/http"

	"github.com/rsfree/xhx2api/internal/captcha"
	"github.com/rsfree/xhx2api/internal/scheduler"
)

// SetCaptchaProvider 注入自定义验证码铸造器。
//
// 默认实现启动无头 Chrome 自动拖滑块；iOS 等无法运行 Chrome 的宿主可换成
// 自己的实现（例如 App 用 WKWebView 让用户亲手拖一次滑块），返回
// captchaVerifyParam（JSON 字符串）。
func SetCaptchaProvider(fn func(ctx context.Context, browserPath string) (string, error)) {
	scheduler.SetMintCaptchaProvider(fn)
}

// CaptchaPageURL 返回默认验证码页面地址（官方工作台）。
func CaptchaPageURL() string {
	_, _, pageURL, _ := captcha.Defaults()
	return pageURL
}

// ManualCaptchaScript 返回人工验证页面的初始化脚本（注入到官方工作台页面后执行）。
func ManualCaptchaScript() string {
	return captcha.ManualHarnessJS()
}

// mountHandler 非空时 Run 不监听独立端口，而是把 HTTP handler 交给宿主挂载
// （RaccoonBuddy 将Raccoon网关挂到统一网关的 /xhx/ 前缀下，共用 7890 端口）。
var mountHandler func(http.Handler)

// SetMountHandler 注册宿主挂载回调；必须在 Run 之前调用。
func SetMountHandler(fn func(http.Handler)) {
	mountHandler = fn
}
