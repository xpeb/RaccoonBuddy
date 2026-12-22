package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	xhxgw "github.com/rsfree/xhx2api/gateway"
)

// xhxListen 统一网关默认监听地址（iOS 固定 127.0.0.1:7890）。
// Raccoon handler 由 unifiedRouter 挂载在 /xhx/ 前缀下（不再单独监听端口）。
const xhxListen = "127.0.0.1:7890"

// xhxBasePath Raccoon网关在统一网关下的路径前缀。
const xhxBasePath = "/xhx"

// xhxMounted 保存 xhx2api gateway.Run 挂载进来的 HTTP handler。
var xhxMounted atomic.Value // http.Handler
var xhxMountedCh = make(chan struct{})
var xhxMountOnce sync.Once

func init() {
	xhxgw.SetMountHandler(func(h http.Handler) {
		xhxMounted.Store(h)
		xhxMountOnce.Do(func() { close(xhxMountedCh) })
	})
}

// startXhxGateway 在主网关进程内拉起Raccoon网关。
//
// 配置在 ./xhx/config.json（首次由推荐配置生成后改写关键项），账号在 ./xhx/auths/，
// 池状态/目录缓存/图片在 ./xhx/data/；鉴权沿用主网关 api_key（/v1 用 Bearer，面板用 ?key=）。
// 启动失败只打警告，不影响主网关。
func startXhxGateway(ctx context.Context, apiKey, listen string) {
	for _, d := range []string{"xhx/auths", "xhx/data"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Printf("WARN: [xhx] 创建数据目录失败（Raccoon网关未启动）：%v", err)
			return
		}
	}
	cfgPath := filepath.Join("xhx", "config.json")
	if err := syncXhxConfig(cfgPath, apiKey, listen); err != nil {
		log.Printf("WARN: [xhx] 写入配置失败（Raccoon网关未启动）：%v", err)
		return
	}
	go func() {
		if err := xhxgw.Run(ctx, cfgPath); err != nil {
			log.Printf("WARN: [xhx] Raccoon网关不可用：%v", err)
			// 启动失败时不再让主网关空等挂载超时。
			xhxMountOnce.Do(func() { close(xhxMountedCh) })
		}
	}()
	// 等 handler 挂载完成再让主网关开始监听，避免首轮请求落到 /xhx 时 503。
	select {
	case <-xhxMountedCh:
		log.Printf("[xhx] Raccoon网关已挂载到 /xhx")
	case <-time.After(5 * time.Second):
		log.Printf("WARN: [xhx] Raccoon网关挂载超时，稍后自动生效")
	}
}

// syncXhxConfig 首次用推荐配置生成 ./xhx/config.json 并改写监听/账号目录等路径；
// 之后每次启动只把 api_key 同步成主网关当前的值。
func syncXhxConfig(path, apiKey, listen string) error {
	fresh := false
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		fresh = true
	}
	// 旧版Raccoon网关（haoxinyu1/xiaohuanxiong2api）也用 ./xhx/config.json，schema 完全不同；
	// 没有 auth_dir 字段的一律按旧配置/损坏处理，重建推荐配置，避免升级后新网关起不来。
	if !fresh {
		if raw, err := os.ReadFile(path); err != nil {
			fresh = true
		} else {
			var m map[string]any
			if json.Unmarshal(raw, &m) != nil || m == nil {
				fresh = true
			} else if _, ok := m["auth_dir"]; !ok {
				fresh = true
			}
		}
	}
	if fresh {
		// 清掉旧版遗留的账号/目录缓存，避免被新版误读。
		for _, f := range []string{"xhx/data/accounts.json", "xhx/data/model_catalog.json", "xhx/data/checkin.json"} {
			_ = os.Remove(f)
		}
		if _, werr := xhxgw.WriteDefault(path); werr != nil {
			return werr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
		if cfg == nil {
			cfg = map[string]any{}
		}
		if listen == "" {
			listen = xhxListen
		}
		cfg["listen"] = listen
		cfg["auth_dir"] = "./xhx/auths"
		cfg["state_file"] = "./xhx/data/state.json"
		up, ok := cfg["upstream"].(map[string]any)
		if !ok {
			up = map[string]any{}
			cfg["upstream"] = up
		}
		up["catalog_cache_file"] = "./xhx/data/model_catalog.json"
		cfg["api_key"] = apiKey
		setXhxCallbackBase(cfg, listen)
		return writeXhxConfig(path, cfg)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg == nil {
		return err
	}
	cfg["api_key"] = apiKey
	// 统一网关固定使用主网关的监听地址；面板改过 listen 也强制拉回。
	if listen == "" {
		listen = xhxListen
	}
	cfg["listen"] = listen
	setXhxCallbackBase(cfg, listen)
	return writeXhxConfig(path, cfg)
}

// setXhxCallbackBase 把浏览器授权回调基址固定为统一网关根地址。
// Raccoon网关校验回调路径必须是 /auth/callback（上游授权页也只认这个形状），
// 所以不能用 /xhx 前缀；统一网关把根路径 /auth/callback 直接交给Raccoon handler。
func setXhxCallbackBase(cfg map[string]any, listen string) {
	login, ok := cfg["login"].(map[string]any)
	if !ok {
		login = map[string]any{}
		cfg["login"] = login
	}
	login["callback_base"] = callbackBaseForListen(listen)
}

// callbackBaseForListen 由监听地址推导根回调基址；监听在通配地址时按 127.0.0.1 拼。
func callbackBaseForListen(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return "http://" + xhxListen
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func writeXhxConfig(path string, cfg map[string]any) error {
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

// xhxHandler 返回已挂载的Raccoon handler（尚未挂载时返回 nil）。
func xhxHandler() http.Handler {
	if v := xhxMounted.Load(); v != nil {
		if h, ok := v.(http.Handler); ok {
			return h
		}
	}
	return nil
}
