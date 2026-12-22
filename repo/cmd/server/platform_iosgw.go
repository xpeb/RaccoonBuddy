//go:build iosgw

package main

import (
	"encoding/json"
	"os"
)

// iOS 版统一网关固定监听 127.0.0.1:7890（WorkBuddy 在根路径，Raccoon挂在 /xhx/）。
const iosMainListen = "127.0.0.1:7890"

// platformAfterConfigLoad 在 iOS 上把统一网关监听地址强制改为 7890，
// 并把配置文件里的 listen 同步改写（旧版默认是 7863/7861，升级后沿用旧值会与 App 不一致）。
func platformAfterConfigLoad(cfg *Config, configPath string) {
	cfg.Listen = iosMainListen
	if configPath == "" {
		return
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return
	}
	if m["listen"] == iosMainListen {
		return
	}
	m["listen"] = iosMainListen
	if out, err := json.MarshalIndent(m, "", "  "); err == nil {
		_ = os.WriteFile(configPath, out, 0o600)
	}
}
