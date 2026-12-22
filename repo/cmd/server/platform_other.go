//go:build !iosgw

package main

import _ "net/http/pprof" // WB2API_PPROF 打开时提供 /debug/pprof（iOS 构建不引入 pprof）

// platformAfterConfigLoad 非 iOS 构建不做端口改写（沿用配置文件里的 listen）。
func platformAfterConfigLoad(_ *Config, _ string) {}
