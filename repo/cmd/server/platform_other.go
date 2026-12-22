//go:build !iosgw

package main

// platformAfterConfigLoad 非 iOS 构建不做端口改写（沿用配置文件里的 listen）。
func platformAfterConfigLoad(_ *Config, _ string) {}
