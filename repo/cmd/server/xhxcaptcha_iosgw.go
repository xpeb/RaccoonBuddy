//go:build iosgw

package main

import xhxgw "github.com/rsfree/xhx2api/gateway"

// iOS 沙盒无法启动无头 Chrome：注册 App 辅助过验证码的实现（由 WKWebView 完成滑块）。
func init() {
	xhxgw.SetCaptchaProvider(appCaptchaMint)
}
