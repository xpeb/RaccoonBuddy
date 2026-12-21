//go:build iosgw

// Package redisstore 在 iOS 构建下不引入 go-redis：统一降级为纯内存 Noop。
package redisstore

import (
	"strings"
	"time"
)

// Store 与桌面版保持一致的最小接口。
type Store interface {
	SetBind(key, uid string, ttl time.Duration)
	DelBind(key string)
	LoadBinds() map[string]string
	SaveState(data []byte)
	LoadState() ([]byte, bool)
	Close() error
}

// New 在 iOS 上恒返回 Noop（Upstash 镜像仅桌面/服务器使用）。
func New(url, token string) Store { return Noop{} }

func normalizeURL(url, token string) string {
	url = strings.TrimSpace(url)
	if strings.HasPrefix(url, "redis://") || strings.HasPrefix(url, "rediss://") {
		return url
	}
	return "rediss://default:" + token + "@" + strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://")
}

// Noop 是纯内存空实现。
type Noop struct{}

func (Noop) SetBind(string, string, time.Duration) {}
func (Noop) DelBind(string)                        {}
func (Noop) LoadBinds() map[string]string          { return nil }
func (Noop) SaveState([]byte)                      {}
func (Noop) LoadState() ([]byte, bool)             { return nil, false }
func (Noop) Close() error                          { return nil }
