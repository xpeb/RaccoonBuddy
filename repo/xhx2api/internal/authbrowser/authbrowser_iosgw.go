//go:build iosgw

package authbrowser

import (
	"context"
	"errors"
	"time"
)

// iOS 版不包含无头 Chrome 自动授权，仅保留接口占位。
type Options struct {
	ChromePath   string
	AuthorizeURL string
	Token        string
	Origin       string
	MaxTries     int
	Timeout      time.Duration
	Logf         func(format string, args ...any)
}

type Result struct {
	Code        string
	State       string
	CallbackURL string
}

func Run(ctx context.Context, opt Options) (Result, error) {
	return Result{}, errors.New("当前版本不支持无头浏览器自动授权")
}
