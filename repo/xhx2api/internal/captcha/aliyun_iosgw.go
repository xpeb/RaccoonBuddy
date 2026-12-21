//go:build iosgw

package captcha

import (
	"context"
	"errors"
	"time"
)

// 阿里云验证码 2.0 场景常量（与网页端一致）。
const (
	DefaultSceneID   = "1pkmy0x3"
	DefaultPrefix    = "hk1r5l"
	DefaultPageURL   = "https://xiaohuanxiong.com/work?lang=zh"
	DefaultScriptURL = "https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js"
)

type Options struct {
	ChromePath string
	SceneID    string
	Prefix     string
	PageURL    string
	ScriptURL  string
	Timeout    time.Duration
	MaxTries   int
}

// Mint 在 iOS 版不可用：由宿主 App 的 WKWebView 完成验证（SetCaptchaProvider 注入）。
func Mint(ctx context.Context, opt Options) (string, error) {
	return "", errors.New("当前版本不支持无头浏览器自动过验证")
}

func FindChrome(explicit string) (string, error) {
	return "", errors.New("当前版本不支持无头浏览器")
}

// Defaults 返回默认验证码场景参数。
func Defaults() (sceneID, prefix, pageURL, scriptURL string) {
	return DefaultSceneID, DefaultPrefix, DefaultPageURL, DefaultScriptURL
}

// ManualHarnessJS 返回人工过验证页面的初始化脚本。
func ManualHarnessJS() string {
	return HarnessScript(DefaultSceneID, DefaultPrefix, DefaultScriptURL)
}
