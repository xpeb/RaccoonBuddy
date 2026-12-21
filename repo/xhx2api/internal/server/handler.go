// Package server 暴露 OpenAI / Anthropic 兼容的 HTTP 接口，内部驱动 pool 选号 +
// upstream 转发。
//
// 三条入站协议共用同一条链路（选号 → 续期 → 转发 → 记账 → 换号重试）：
//
//	POST /v1/chat/completions   OpenAI Chat Completions（原生）
//	POST /v1/messages           Anthropic Messages（Claude Code 的入口）
//	POST /v1/responses          OpenAI Responses（Codex 的入口）
//
// 协议桥只做「翻译形状」，不参与选号与重试；所以三个入口的账号轮转、冷却、
// 用量口径完全一致，不会出现「用 Claude Code 时账号策略不一样」这种怪事。
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/livecfg"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/prompt"
	"github.com/rsfree/xhx2api/internal/reqlog"
	"github.com/rsfree/xhx2api/internal/session"
	"github.com/rsfree/xhx2api/internal/upstream"
	"github.com/rsfree/xhx2api/internal/usage"
)

// Config 是 handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string // 空 = 不鉴权；Live 同时给出时 Live 优先
	MaxRotate int    // 单请求最多换号次数
	// Session 会话粘性路由器（nil = 关闭）。
	Session *session.Router
	// StickyByPrefix 让「没有显式会话 id」的请求也按消息前缀粘性路由。
	//
	// 默认关闭：同一个用户的编码代理每轮 system 都一样，前缀指纹恒定，
	// 打开后会把该用户的全部流量钉死在一个号上（多号池退化成单号）。
	// 需要「同前缀尽量同号」以降低风控特征时再打开。
	StickyByPrefix bool
	// Live 热配置（api_key / 黑名单 / 提示词模式）。
	Live *livecfg.Holder
	// Usage 逐请求用量记录（nil = 不记录）。
	Usage *usage.Recorder
	// RequestLog 请求指标与归档（nil = 不记录）。
	RequestLog *reqlog.Recorder
	// Panel 管理面板（nil = 不挂载）。
	Panel http.Handler
	// DefaultModel 请求未给 model 时使用。
	DefaultModel string
	// Aliases 客户端通用模型名 → 上游 id（如 gpt-4o → raccoon-chat-ml-5-5）。
	Aliases map[string]string
	// PromptMode / PromptText 提示词策略。
	PromptMode string
	PromptText string
	// RefreshSkew token 提前刷新窗口。
	RefreshSkew time.Duration
	// Version 版本号（/status 展示）。
	Version string
	// PrefillHeartbeat 是上游首包前向客户端发 SSE 注释心跳的间隔（0 = 关闭）。
	//
	// 经 new-api 等中转时，思考型模型几十秒的 prefill 期间链路没有任何字节，
	// 中间层会按空闲超时把流掐断；心跳让连接持续有数据。只对客户端流式生效，
	// 协议桥（/v1/messages、/v1/responses）不启用。
	PrefillHeartbeat time.Duration
	// MaxBodyBytes 入站请求体上限（默认 32MiB）。
	MaxBodyBytes int64
	// ExcludeUpstreamHidden 让 /v1/models 只列「上游 visible=true」的模型。
	//
	// 默认 false（= 全列）。用「排除」而不是「包含」是为了让零值就是正确行为：
	// 布尔字段在构造函数里分不清「没设」和「显式 false」，一旦用「包含」，
	// 任何不经 config 的构造（测试、嵌入式使用）都会静默把模型过滤掉。
	ExcludeUpstreamHidden bool
	// QueueWait 是所有账号在途满时的最长等待（0 = 不等待，直接软回退）。
	//
	// 上游单账号并发实测：≤10 全成功，12 起 429 limiter_request_error。
	// 等几百毫秒拿到刚归还的名额，比打过去换 60 秒冷却便宜。
	QueueWait time.Duration
	// DisableImages 关掉 /v1/images/generations（零值 = 开启）。
	// 用「禁用」而不是「启用」，理由同 ExcludeUpstreamHidden：零值要是正确行为。
	DisableImages bool
	// 这里没有「上游图片模型」：上游一条生图通道只有一个模型组，model 被忽略，
	// 生图能力只由 /v1/images/* 这个端点决定（客户端的 model 仅用于日志归因）。
	// ImageReturnURL 表示 url 能力是否可用（配置里 return_url 默认开）。
	// 关掉时显式要 response_format=url 会 400，默认形态回落 b64_json。
	ImageReturnURL bool
	// ImageDefaultFormat 是客户端没传 response_format 时的默认形态：
	// "url"（默认）/ "b64_json" / "both"。空值按 "url" 处理。
	ImageDefaultFormat string
	// ImagePublicBase 是写进 url 的对外基址（空 = 按请求 Host 推导）。
	ImagePublicBase string
	// ImageDir 是图片落盘目录（空 = 不落盘，也就不产生 url）。
	ImageDir string
	// ImageMaxTotalMB 是落盘目录的总量上限（0 = 不限制）。
	// 超限后按 mtime 删最旧的，免得默认开 url 之后把磁盘写满。
	ImageMaxTotalMB int
	// ImageUploader 非 nil 时图片优先传对象存储，url 用存储地址；
	// 上传失败自动回落本地落盘（ImageDir 有值时）。
	ImageUploader ImageUploader
	// ImageTimeout 单张生图的超时（0 = 5 分钟）。
	//
	// 实测 20-200s，比对话慢一个数量级；给 5 分钟是为了覆盖高分辨率档位。
	ImageTimeout time.Duration
	// DisableImageURLInput 关掉 image/mask 的 http(s) URL 载体（零值 = 允许）。
	//
	// 用「禁用」而不是「启用」，理由同 ExcludeUpstreamHidden：零值要是正确行为。
	// 注意它关的是**载体**，不是 SSRF 守卫——守卫没有开关，任何 URL 都要过。
	DisableImageURLInput bool
	// ImageGenerationsAcceptsImage 让 /v1/images/generations 也收 image（零值 = 不收）。
	//
	// 零值必须是「不收」：OpenAI 的 generations 参数表里没有 image，图生图是
	// /v1/images/edits 的职责。零值=true 会让默认行为偏离它声称兼容的契约。
	// 打开它是为了老的「把图塞给 generations」用法，此时网关按「有图转 edits」处理。
	ImageGenerationsAcceptsImage bool
	// ImageURLFetchTimeout 是一批 URL 垫图下载的总预算（0 = 30s）。
	//
	// 不是单张：16 张并行、每张都可能卡满单张超时，没有总预算时请求会被
	// 拖到调用方先放弃。
	ImageURLFetchTimeout time.Duration
	// ImageURLFetchAllowHosts 是图源域名白名单（空 = 不限，只过 IP 守卫）。
	//
	// IP 守卫挡的是「内网」，白名单挡的是「公网上的谁」：企业环境里往往只想
	// 允许自家对象存储，这一条是唯一能表达它的地方。
	ImageURLFetchAllowHosts []string
	// imageFetchTransport 只给同包测试注入（httptest 监听 127.0.0.1，会被
	// IP 守卫拦掉，需要一条能连本机的通道验证下载逻辑）。
	//
	// 未导出 = 配置与外部包都触达不到；生产永远 nil，走 images_fetch.go 的守卫。
	imageFetchTransport http.RoundTripper
}

// Handler 是网关主 handler。
type Handler struct {
	cfg Config
	mux *http.ServeMux
	// v2 预算日志节流：透支/拒绝在高压下每秒几十次，全打会把日志盘打满，
	// 也会把真正的错误淹掉。
	v2LogMu sync.Mutex
	v2LogAt time.Time
}

// logV2Budget 按间隔打 v2 预算相关日志（默认 30s 一条）。
func (h *Handler) logV2Budget(format string, args ...any) {
	h.v2LogMu.Lock()
	defer h.v2LogMu.Unlock()
	if !h.v2LogAt.IsZero() && time.Since(h.v2LogAt) < 30*time.Second {
		return
	}
	h.v2LogAt = time.Now()
	log.Printf(format, args...)
}

// estimateTokens 粗估一次请求的 token 量（v2 预算预扣用）。
//
// 只在拿到上游 usage 之前用：按约 4 字节/token 估，之后按实际用量回补差额。
// 宁高不低——高估只是让该号早几分钟退出选号，低估会让预算形同虚设。
func estimateTokens(body []byte) int64 {
	n := int64(len(body)) / 4
	if n < 1 {
		n = 1
	}
	return n
}

// NewHandler 装配路由。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	// 默认 6h：与调度器保活同口径。旧的 10 分钟窗口对 30 天寿命的票
	// 等于永不触发，而请求路径是 token 失效前的最后兜底。
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 6 * time.Hour
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 32 << 20
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = upstream.DefaultModel
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/messages", h.withAnthropicAuth(h.messages))
	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.withAnthropicAuth(h.countTokens))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responses))
	h.mux.HandleFunc("POST /v1/images/generations", h.withAuth(h.imageGenerations))
	h.mux.HandleFunc("POST /v1/images/edits", h.withAuth(h.imageEdits))
	// 落盘图片的读取入口：故意不鉴权，见 imageFile 的注释。
	h.mux.HandleFunc("GET /v1/images/{name}", h.imageFile)
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	if cfg.Panel != nil {
		// /panel 不带斜杠时 ServeMux 自动 301 到 /panel/。
		h.mux.Handle("/panel/", cfg.Panel)
		// 浏览器环回授权的回调不在 /panel 前缀下（上游 authorize 页只会把
		// code 打到 http://127.0.0.1:<port>/auth/callback），必须在这里转交。
		h.mux.Handle("/auth/callback", cfg.Panel)
	}
	return h
}

// ServeHTTP 统一入口：请求日志埋点 + 分发。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cfg.RequestLog == nil || !h.traced(r) {
		h.mux.ServeHTTP(w, r)
		return
	}
	h.cfg.RequestLog.Begin()
	obs := &responseObserver{ResponseWriter: w}
	trace := &requestTrace{
		id: reqlog.NewRequestID(), start: time.Now(),
		path: r.URL.Path, protocol: protocolOf(r.URL.Path),
	}
	if h.requestLogClientInfo() {
		trace.clientIP = clientIP(r)
		trace.userAgent = r.Header.Get("User-Agent")
	}
	w.Header().Set("X-Request-Id", trace.id)
	r = r.WithContext(context.WithValue(r.Context(), traceKey{}, trace))
	defer func() {
		status := obs.status
		if status == 0 {
			status = http.StatusOK
		}
		ev := trace.event(status)
		ev.Stream = trace.stream
		ev.TTFBMS = trace.ttfbMS
		ev.Attempts = trace.attempts
		ev.Rotations = trace.rotations
		h.cfg.RequestLog.Record(ev)
	}()
	h.mux.ServeHTTP(obs, r)
}

// traced 只对模型调用埋点；/v1/models、/status 这类读接口不进请求账本。
func (h *Handler) traced(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/images/generations", "/v1/images/edits":
		return true
	}
	return false
}

func protocolOf(path string) string {
	switch path {
	case "/v1/chat/completions":
		return "chat"
	case "/v1/messages", "/v1/messages/count_tokens":
		return "messages"
	case "/v1/responses":
		return "responses"
	case "/v1/images/generations", "/v1/images/edits":
		return "images"
	}
	return ""
}

// clientIP 返回请求的入口 IP。
//
// 只有对端是可信反代（回环 / 内网）时才采信转发头：nginx 用
// X-Real-IP $remote_addr 覆盖写入（客户端自填的同名头会被盖掉），优先；
// X-Forwarded-For 是追加链（$proxy_add_x_forwarded_for 把客户端自带的
// 值留在前面），取最后一段才是反代看到的那一跳——原来的实现在取第一段，
// 客户端随手带个 X-Forwarded-For 就能把日志里的入口 IP 改成任意值。
// 头值必须是合法 IP 才采信（不把任意字符串写进请求账本）；直连（对端
// 不是反代）一律用 TCP 对端地址，转发头可以伪造。
func clientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if !trustedProxyIP(peer) {
		return peer
	}
	if ip := headerIP(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if ip := headerIP(parts[i]); ip != "" {
			return ip
		}
	}
	return peer
}

// trustedProxyIP 报告对端地址是否可信反代（本机或私网）。
//
// 生产是 nginx 在本机回环反代（127.0.0.1 / ::1）；内网多机反代也在私网段。
// 公网直连对端出现的转发头不可信。
func trustedProxyIP(addr string) bool {
	ip := net.ParseIP(strings.TrimSpace(addr))
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// headerIP 解析一个转发头里的 IP；空串或非法值返回 ""。
func headerIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return ""
	}
	return ip.String()
}

type traceKey struct{}

// requestTrace 是一个请求的埋点上下文。
type requestTrace struct {
	id         string
	start      time.Time
	path       string
	protocol   string
	model      string
	uid        string
	account    string
	stream     bool
	attempts   int
	rotations  int
	ttfbMS     int64
	errKind    string
	errMsg     string
	prompt     int64
	completion int64
	total      int64
	// cacheHitTokens / cacheMissTokens 是本次上游 usage 回报的前缀缓存命中/
	// 未命中 token（口径见 upstream.UsageCacheTokens）。
	cacheHitTokens  int64
	cacheMissTokens int64
	clientIP        string
	userAgent       string
	// egressIP 是最近一次选号得到的账号绑定的出口 IP（与 clientIP 配成
	// 「入口 → 出口」）；未启用出口或未知时为空。
	egressIP string
	// c2pa 是生图响应的 C2PA 签名者，只有 images 协议会填（见 images_url.go）。
	c2pa string
	// requestBytes / estimatedInput 是入站请求体字节数（原始请求体，协议转换前）
	// 与输入 token 粗估（口径同 context_limit.go）：请求正文不落盘，留这两个数
	// 用于识别巨请求与校准上下文预检的阈值。
	requestBytes   int64
	estimatedInput int64
}

func traceFrom(ctx context.Context) *requestTrace {
	tr, _ := ctx.Value(traceKey{}).(*requestTrace)
	return tr
}

func (t *requestTrace) event(status int) reqlog.Event {
	if t == nil {
		return reqlog.Event{Status: status}
	}
	return reqlog.Event{
		ID: t.id, Time: t.start, Method: http.MethodPost, Path: t.path,
		Protocol: t.protocol, Model: t.model, UID: t.uid, Account: t.account,
		Status: status, ErrorKind: t.errKind, Error: t.errMsg,
		DurationMS: time.Since(t.start).Milliseconds(), TTFBMS: t.ttfbMS,
		Prompt: t.prompt, Completion: t.completion, Total: t.total,
		CacheHitTokens: t.cacheHitTokens, CacheMissTokens: t.cacheMissTokens,
		UsageMissing: t.usageMissing(),
		Stream:       t.stream, Attempts: t.attempts, Rotations: t.rotations,
		ClientIP: t.clientIP, EgressIP: t.egressIP, UserAgent: t.userAgent, C2PASigner: t.c2pa,
		RequestBytes: t.requestBytes, EstimatedInputTokens: t.estimatedInput,
	}
}

// usageMissing 报告这一条有没有拿到上游的用量。
//
// 网关不自己数 token，只读上游回的 usage（见 tokenCounts）。上游不给、或给了
// 全 0 时，三个数都是 0；而任何真实请求的 prompt_tokens 都不可能为 0，所以
// 「全 0」就是「没记上」。这跟「真的没消耗」是两件事——2026-11-03 线上出现过
// 200 / 3m32s / 0 token 的记录，TTFB 与总耗时相等、流里没有 usage，账本记 0。
func (t *requestTrace) usageMissing() bool {
	return t.prompt == 0 && t.completion == 0 && t.total == 0
}

// responseObserver 记录状态码与「是否已写过」。
type responseObserver struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (o *responseObserver) WriteHeader(code int) {
	if o.wrote {
		// 心跳已经写过 200 + SSE 头：后续 WriteHeader 会被 net/http 记
		// "superfluous" 日志，这里直接吞掉（状态只认第一次）。
		return
	}
	o.status = code
	o.wrote = true
	o.ResponseWriter.WriteHeader(code)
}

func (o *responseObserver) Write(p []byte) (int, error) {
	if !o.wrote {
		o.status = http.StatusOK
		o.wrote = true
	}
	return o.ResponseWriter.Write(p)
}

func (o *responseObserver) Flush() {
	if f, ok := o.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ---------------------------------------------------------------------------
// 鉴权

// withAuth 是 OpenAI 侧鉴权（Bearer）。
func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.authOK(r) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

// withAnthropicAuth 兼容 SDK 的 x-api-key 头（官方 SDK 不用 Bearer）。
func (h *Handler) withAnthropicAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			if k := r.Header.Get("x-api-key"); k != "" {
				r.Header.Set("Authorization", "Bearer "+k)
			}
		}
		if !h.authOK(r) {
			writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

// authOK 校验密钥（空 key = 放行，仅本机/私网）。
func (h *Handler) authOK(r *http.Request) bool {
	key := h.apiKey()
	if key == "" {
		return true
	}
	token := bearerOf(r)
	if token == "" {
		return false
	}
	// 常量时间比较，避免逐字节计时侧信道。
	return constantTimeEqual(token, key)
}

// apiKey 当前生效密钥（Live 优先）。
func (h *Handler) apiKey() string {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load().APIKey
	}
	return h.cfg.APIKey
}

func bearerOf(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(raw) > 7 && strings.EqualFold(raw[:7], "bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	return ""
}

// constantTimeEqual 定长比较（长度不同也走完整循环）。
func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

// ---------------------------------------------------------------------------
// 健康检查与状态

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "time": time.Now().Format(time.RFC3339)})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	counts := h.cfg.Pool.Counts()
	payload := map[string]any{
		"version": h.cfg.Version,
		"accounts": map[string]int{
			"total": counts.Total, "healthy": counts.Healthy,
			"cooling": counts.Cooling, "disabled": counts.Disabled,
			"in_flight": counts.InFlight,
		},
		"models":        len(h.cfg.Upstream.Catalog()),
		"catalog_age":   h.cfg.Upstream.CatalogAge().Format(time.RFC3339),
		"uptime_s":      int(time.Since(startedAt).Seconds()),
		"default_model": h.cfg.DefaultModel,
	}
	if h.cfg.Session != nil {
		payload["session_sticky"] = h.cfg.Session.Stats()
	}
	if h.cfg.Usage != nil {
		payload["usage"] = h.cfg.Usage.Snapshot().Lifetime
	}
	if h.cfg.RequestLog != nil {
		payload["requests"] = h.cfg.RequestLog.Metrics()
	}
	writeJSON(w, http.StatusOK, payload)
}

var startedAt = time.Now()

// ---------------------------------------------------------------------------
// 模型列表

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	stale := time.Since(h.cfg.Upstream.CatalogAge()) > upstream.CatalogTTL
	if force || stale {
		// 目录过期时同步刷新一次再回（失败不影响返回旧目录）：以前是后台刷、
		// 本次仍旧表，客户端拿到旧名单缓存后，上游改名/下线模型还会继续点名旧
		// id（2026-12-15 实测 sn-kimi-k3）。同步刷多花 ~200ms，换来名单即时准确。
		if a := h.cfg.Pool.FirstAvailable(); a != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			if _, err := h.cfg.Upstream.RefreshModels(ctx, a, true); err != nil {
				log.Printf("WARN: [models] 刷新目录失败: %v", err)
			}
			cancel()
		}
	}
	data := make([]map[string]any, 0, 16)
	seen := map[string]bool{}
	seenLower := map[string]bool{}
	for _, mi := range h.cfg.Upstream.Catalog() {
		// 上游的 visible=false 只表示「不在官网模型选择器里」，不代表不可调用：
		// 实测三个 raccoon-* 都被标成 false，而其中一个正是网关的默认模型。
		// 按 visible 过滤会让客户端（靠 /v1/models 发现模型）永远看不到默认模型。
		if (!mi.Visible && h.cfg.ExcludeUpstreamHidden) || h.hidden(mi.ID) || seen[mi.ID] {
			continue
		}
		seen[mi.ID] = true
		seenLower[strings.ToLower(mi.ID)] = true
		entry := map[string]any{
			"id": mi.ID, "object": "model", "created": 0, "owned_by": "raccoon",
			"name": mi.Name, "context_length": mi.ContextWindow,
			"max_output_tokens": mi.MaxOutput,
			"capabilities": map[string]any{
				"vision": mi.VL, "reasoning": mi.Reasoning, "tools": true, "stream": true,
			},
		}
		if mi.Credits != "" {
			entry["credits"] = mi.Credits
		}
		if mi.BillingStatus != "" {
			entry["billing_status"] = mi.BillingStatus
			entry["free_note"] = mi.FreeNote
			entry["base_credits"] = mi.BaseCredits
		}
		// 上游没在目录里列出、但实际可调用：客户端应当知道这一点，
		// 否则「为什么默认模型不在列表里」永远说不清。
		if !mi.Visible {
			entry["unlisted"] = true
		}
		data = append(data, entry)
	}
	// 模型重定向 / 别名也列出来：客户端靠 /v1/models 发现模型，别名不进列表就只能
	// 手填；上游 id 带 sn- 前缀（非标准名）时，下拉里只看到 sn-* 更没法用。
	// alias_of 指回上游 id，能力与上下文从目标目录项继承。
	//
	// 目录已经真实加载时，目标不在目录里的别名不再列出：上游下线模型后遗留的
	// 死重定向（如 sn-kimi-k3 下线后仍指向它的 kimi-k3）会让客户端选中必失败的
	// 模型（2026-12-15 实测 404 → 502）。目录还没拉到时（兜底单条）照旧列。
	hasCatalog := !h.cfg.Upstream.CatalogAge().IsZero()
	if table := h.aliasTable(); len(table) > 0 {
		names := make([]string, 0, len(table))
		for name := range table {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			target := table[name]
			lower := strings.ToLower(name)
			if seen[name] || seenLower[lower] || h.hidden(name) || h.hidden(target) ||
				upstream.IsImageModel(name, h.imageAliases()) {
				continue
			}
			if hasCatalog {
				if _, ok := h.cfg.Upstream.ResolveModel(target); !ok {
					continue
				}
			}
			seen[name] = true
			seenLower[lower] = true
			entry := map[string]any{
				"id": name, "object": "model", "created": 0, "owned_by": "raccoon",
				"alias_of": target, "note": "模型重定向：请求名映射到上游 " + target,
				"capabilities": map[string]any{"tools": true, "stream": true},
			}
			if mi, ok := h.cfg.Upstream.ResolveModel(target); ok {
				entry["name"] = mi.Name
				entry["context_length"] = mi.ContextWindow
				entry["max_output_tokens"] = mi.MaxOutput
				entry["capabilities"] = map[string]any{
					"vision": mi.VL, "reasoning": mi.Reasoning, "tools": true, "stream": true,
				}
				if mi.Credits != "" {
					entry["credits"] = mi.Credits
				}
				if mi.BillingStatus != "" {
					entry["billing_status"] = mi.BillingStatus
					entry["free_note"] = mi.FreeNote
					entry["base_credits"] = mi.BaseCredits
				}
			} else {
				entry["name"] = target
			}
			data = append(data, entry)
		}
	}
	// 生图模型是网关合成的：上游目录里不列图片模型（model_catalog 只有对话），
	// 但客户端需要有个名字可填，否则根本发现不了这条能力。
	//
	// 另外把 gpt-image-* / dall-e-* 这些客户端硬编码的名字也列出来（默认开着）。
	// 它们不是真的换模型——实测上游 /images/gen 完全忽略 model 字段——只是让
	// 「默认填 gpt-image-1 的客户端」不必手工改配置就能选中。别在描述里假装
	// 是 OpenAI 的模型：alias_of 指回合成 id，note 说明实际走的通道。
	if !h.cfg.DisableImages {
		for i, id := range upstream.ImageModelIDs(h.imageAliases()) {
			if h.hidden(id) {
				continue
			}
			entry := map[string]any{
				"id": id, "object": "model", "created": 0, "owned_by": "raccoon",
				"name": "文生图 / 图生图（OpenAI Images 兼容）",
				"capabilities": map[string]any{
					"image": true, "edit": true, "chat": false, "stream": false,
				},
			}
			if i > 0 {
				entry["alias_of"] = upstream.ImageModelID
				entry["note"] = "别名：上游只有一条生图通道，model 字段不参与路由（size/quality 才生效）"
			}
			data = append(data, entry)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// hidden 判断模型是否被配置隐藏。
func (h *Handler) hidden(model string) bool {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load().Hidden(model)
	}
	return false
}

// ---------------------------------------------------------------------------
// chat 主链路

// chatRequest 是从入站体里抽出来的调度所需字段（其余原样透传）。
type chatRequest struct {
	Model  string
	Stream bool
	// TurnTitle 用于积分对账（上游把它写进账单）。
	TurnTitle string
	// HasTools 表示请求带了工具定义（tools 或旧版 functions 非空）。
	// task 兜底通道没有 tools 协议，带工具的请求不能降级过去——
	// 否则客户端收到 200 纯文本、永远等不到 tool_calls，误以为模型拒绝调工具。
	HasTools bool
}

// parseChatRequest 轻量解析（不重建 body，避免改变上游看到的字节）。
func parseChatRequest(body []byte) (chatRequest, error) {
	req, _, _, err := decodeChatBody(body)
	return req, err
}

// decodeChatBody separates the small, ordered metadata probe from the opaque fields.
func decodeChatBody(body []byte) (chatRequest, map[string]json.RawMessage, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err == nil && token == json.Delim('{') {
		payload := make(map[string]json.RawMessage)
		var metadata bytes.Buffer
		metadata.WriteByte('{')
		repeated := false
		count := 0
		valid := true
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				valid = false
				break
			}
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				valid = false
				break
			}
			name := key.(string)
			if _, exists := payload[name]; exists {
				repeated = true
			}
			payload[name] = raw
			switch strings.ToLower(strings.ReplaceAll(name, "ſ", "s")) {
			case "model", "stream", "title", "tools", "functions":
				if count > 0 {
					metadata.WriteByte(',')
				}
				count++
				encoded, _ := json.Marshal(name)
				metadata.Write(encoded)
				metadata.WriteByte(':')
				if strings.EqualFold(name, "tools") || strings.EqualFold(name, "functions") {
					if hasNonEmptyJSONArray(raw) {
						metadata.WriteString("[0]")
					} else {
						metadata.WriteString("null")
					}
				} else {
					metadata.Write(raw)
				}
			}
		}
		if token, err := dec.Token(); valid && err == nil && token == json.Delim('}') &&
			len(bytes.Trim(body[dec.InputOffset():], " \t\r\n")) == 0 {
			metadata.WriteByte('}')
			req, err := parseChatProbe(metadata.Bytes())
			return req, payload, repeated, err
		}
	}
	// Keep the original syntax and top-level type error text.
	req, err := parseChatProbe(body)
	return req, make(map[string]json.RawMessage), true, err
}

func parseChatProbe(body []byte) (chatRequest, error) {
	var probe struct {
		Model     string          `json:"model"`
		Stream    bool            `json:"stream"`
		Title     string          `json:"title"`
		Tools     json.RawMessage `json:"tools"`
		Functions json.RawMessage `json:"functions"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return chatRequest{}, err
	}
	return chatRequest{
		Model:     strings.TrimSpace(probe.Model),
		Stream:    probe.Stream,
		TurnTitle: probe.Title,
		HasTools:  hasNonEmptyJSONArray(probe.Tools) || hasNonEmptyJSONArray(probe.Functions),
	}, nil
}

// hasNonEmptyJSONArray 判断原始 JSON 是否为非空数组。
// 用 RawMessage 而不是 []any 直接挂字段：tools 类型写错不该让整个请求
// 在解析阶段就变成网关错误（交给上游按参数错误判更准）。
func hasNonEmptyJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	rest := bytes.TrimSpace(trimmed[1:])
	return len(rest) > 0 && rest[0] != ']'
}

// rewriteModel 只改 model 字段，其余字节原样保留（数字精度、字段顺序都不动）。
func rewriteModel(body []byte, model string) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	payload["model"] = raw
	return json.Marshal(payload)
}

// catalogProbeInterval 是请求路径按需刷新目录的最小间隔：一个不存在的模型名
// 连打时最多每 30 秒核对一次上游目录，其余请求直接按当前目录判定。
const catalogProbeInterval = 30 * time.Second

// resolveModel 把客户端模型名归一到上游 id。
//
// 顺序：空 → 默认；黑名单 → 拒绝；别名表 → 目标；目录精确命中 → 用它；
// 目录不可判定（从未拉到/过期又刷不动）→ 原样透传；目录可用但没命中 →
// 上游 id 风格先在线刷新一次，仍无则 400（不再把必失败的旧模型名放进请求链路
// 换 404/502，也不罚账号）。
func (h *Handler) resolveModel(ctx context.Context, name string) (string, error) {
	// 生图模型不能用于对话：与其让它打到上游换一个看不懂的报错，
	// 不如在这里说清楚该调哪个地址。
	//
	// 别名（gpt-image-2 / dall-e-3 …）同样拦：客户端把图片模型写进聊天
	// 请求是常见误配，放过去只会白扣一次额度。
	if upstream.IsImageModel(name, h.imageAliases()) {
		return "", &modelError{Status: http.StatusBadRequest, Code: "invalid_model",
			Msg: fmt.Sprintf("%s 是生图模型，请调用 POST /v1/images/generations（不支持对话）", strings.TrimSpace(name))}
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = h.defaultModel()
	}
	if h.hidden(name) {
		return "", &modelError{Status: http.StatusForbidden, Code: "model_hidden",
			Msg: fmt.Sprintf("模型 %s 已被网关禁用", name)}
	}
	if target, ok := h.alias(name); ok {
		// 目标在隐藏名单里同样拒绝：否则给隐藏模型配个别名就能绕过黑名单。
		if h.hidden(target) {
			return "", &modelError{Status: http.StatusForbidden, Code: "model_hidden",
				Msg: fmt.Sprintf("模型 %s 已被网关禁用", target)}
		}
		// 重定向目标不按目录校验：显式配置允许指向目录没列的可用 id
		// （历史实测 raccoon-chat-ml-5-5 就不在目录里但可调用）。目标已下线时
		// 上游 404 会被 Classify 归成 model_missing（不罚号、不换号、400），
		// /v1/models 也不会再把这种目录外别名列给客户端。
		return target, nil
	}
	if ok, reason := h.modelAvailable(ctx, name); !ok {
		return "", &modelError{Status: http.StatusBadRequest, Code: "model_not_found", Msg: reason}
	}
	return name, nil
}

// modelAvailable 判断一个上游模型 id 当前是否可用（供直接请求与别名目标共用）。
//
// 目录没拉到时无法判定，放行给上游；目录可用但没命中时：
//   - sn-*/raccoon-* 这类上游 id 先触发一次限流在线刷新（上游可能刚新增），
//     刷新后仍在「新鲜目录」里查不到才拒绝。上游下线/改名模型后旧 id 走这里
//     直接被 400 拦下，不会再打上游 404（以前还会被误判成账号故障罚号）。
//   - 刷新失败且目录已过期：保留旧的放行行为，让上游自己判，避免目录接口
//     故障误杀新模型。
//   - 其他通用名：直接拒绝（避免把 gpt-9-turbo 打上去白扣一次额度）。
func (h *Handler) modelAvailable(ctx context.Context, id string) (bool, string) {
	if _, ok := h.cfg.Upstream.ResolveModel(id); ok {
		return true, ""
	}
	// 兜底目录只有一条：说明从没成功拉到过真目录，此时不校验（上游可能认识这个名字）。
	if len(h.cfg.Upstream.Catalog()) <= 1 {
		return true, ""
	}
	lower := strings.ToLower(id)
	looksUpstream := strings.HasPrefix(lower, "sn-") || strings.HasPrefix(lower, "raccoon-")
	if !looksUpstream {
		return false, fmt.Sprintf("模型 %s 不在小浣熊目录中；可用模型见 GET /v1/models", id)
	}
	if a := h.cfg.Pool.FirstAvailable(); a != nil {
		rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		_, err := h.cfg.Upstream.RefreshModelsThrottled(rctx, a, catalogProbeInterval)
		cancel()
		if err != nil {
			log.Printf("WARN: [models] 在线刷新目录失败: %v", err)
		}
		if _, ok := h.cfg.Upstream.ResolveModel(id); ok {
			return true, ""
		}
	}
	if time.Since(h.cfg.Upstream.CatalogAge()) > upstream.CatalogTTL {
		// 目录过期且刷新失败（或没有可用号）：不在这里误杀，失败交给后续选号。
		return true, ""
	}
	return false, fmt.Sprintf("模型 %s 不在小浣熊目录中（可能已下线或改名）；可用模型见 GET /v1/models", id)
}

// modelError 是模型解析错误（带 HTTP 状态）。
type modelError struct {
	Status int
	Code   string
	Msg    string
}

func (e *modelError) Error() string { return e.Msg }

// aliasTable 取当前生效的模型映射表（aliases 与 models.redirect 已在写入快照时
// 合并）：热配置优先，空表回退启动时注入的静态表。
func (h *Handler) aliasTable() map[string]string {
	if h.cfg.Live != nil {
		if s := h.cfg.Live.Load(); len(s.Aliases) > 0 {
			return s.Aliases
		}
	}
	return h.cfg.Aliases
}

// alias 查别名表：大小写不敏感。
func (h *Handler) alias(name string) (string, bool) {
	return lookupAlias(h.aliasTable(), name)
}

// imageAliases 取当前生效的生图模型别名表（热配置优先）。
//
// 返回的切片已做去重与大写归一，且**不含**合成 id——需要完整列表时用
// upstream.ImageModelIDs（它会自己拼上合成 id）。
func (h *Handler) imageAliases() []string {
	if h.cfg.Live != nil {
		return upstream.EffectiveImageAliases(h.cfg.Live.Load().ImageAliases)
	}
	return upstream.EffectiveImageAliases(nil)
}

// nonstreamViaStream 报告该上游模型是否配置了「非流式改走上游流式并聚合」。
func (h *Handler) nonstreamViaStream(model string) bool {
	if h.cfg.Live == nil {
		return false
	}
	for _, m := range h.cfg.Live.Load().NonstreamViaStream {
		if strings.TrimSpace(m) == model {
			return true
		}
	}
	return false
}

// withStreamTrue 返回一份把 stream 置为 true 的请求体副本（原 body 不动）。
//
// 只用于 nonstream_via_stream：客户端发的是 stream:false/缺省，网关需要让
// 上游按 SSE 逐块返回（否则等响应头就是等整段生成完），客户端侧仍收普通 JSON。
func withStreamTrue(body []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	payload["stream"] = json.RawMessage("true")
	return json.Marshal(payload)
}

// defaultModel 取「请求未给 model」时用的名字：热配置优先。
func (h *Handler) defaultModel() string {
	if h.cfg.Live != nil {
		if v := h.cfg.Live.Load().DefaultModel; v != "" {
			return v
		}
	}
	return h.cfg.DefaultModel
}

func lookupAlias(aliases map[string]string, name string) (string, bool) {
	if len(aliases) == 0 {
		return "", false
	}
	if v, ok := aliases[name]; ok {
		return v, true
	}
	lower := strings.ToLower(name)
	for k, v := range aliases {
		if strings.ToLower(k) == lower {
			return v, true
		}
	}
	return "", false
}

// chatCompletions 是 OpenAI chat 入口，也是另外两个协议入口的共用底座。
func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	tr := traceFrom(r.Context())
	body, err := readBody(r, h.cfg.MaxBodyBytes)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if tr != nil && tr.requestBytes == 0 {
		// 协议桥入口（messages / responses）已在读原始请求体时填过，别用转换后的
		// chat 体大小覆盖。
		tr.requestBytes = int64(len(body))
	}
	req, payload, repeated, err := decodeChatBody(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	if tr != nil {
		tr.model = req.Model
		tr.stream = req.Stream
	}
	model, err := h.resolveModel(r.Context(), req.Model)
	if err != nil {
		var me *modelError
		if errors.As(err, &me) {
			writeOpenAIError(w, me.Status, me.Code, me.Msg)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_model", err.Error())
		return
	}
	if tr != nil {
		tr.model = model
	}
	// clientModel 是客户端眼里的模型名：响应里的 model 字段必须回显它。
	// 上游会把自己的 id 塞进每一帧，客户端不认识 raccoon-*，部分实现还会
	// 按这个字段校验模型是否匹配；记账仍用上游 id，否则别名会把统计拆成十几条。
	clientModel := strings.TrimSpace(req.Model)
	if clientModel == "" {
		clientModel = h.defaultModel()
	}
	body, err = prepareChatBody(body, payload, repeated, model,
		prompt.Options{Mode: h.promptMode(), Text: h.promptText()})
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "rewrite model: "+err.Error())
		return
	}
	body = upstream.PrepareBody(body)
	// 出站前按已知模型约束先修正采样参数（Kimi-K3：top_p=0.95、两个罚则=0）。
	// 客户端带 OpenAI 默认 top_p=1 会被上游 400；按报错修的兜底仍在重试循环里，
	// 这里只是把确定性的约束提前改对，省一次 400 往返（经 new-api 时那次失败
	// 还会被中间层当成渠道错误重试）。
	if fixed, changed := normalizeSamplingParams(body, model); changed {
		body = fixed
		log.Printf("INFO: [chat] model=%s 出站采样参数按模型约束修正（top_p/presence_penalty/frequency_penalty）", model)
	}
	// The old route probe read the normalized object in sorted key order.
	outboundStream := false
	lastStreamKey := ""
	for key, raw := range payload {
		if key > lastStreamKey && strings.EqualFold(key, "stream") && raw[0] != 'n' {
			_ = json.Unmarshal(raw, &outboundStream)
			lastStreamKey = key
		}
	}
	// viaStream：非流式客户端请求，但模型在 nonstream_via_stream 名单里。
	// 上游对非流式要整段生成完才回响应头，长思考输出（32k 约 400s+）会超过
	// header_timeout_seconds 变成 504；改发上游 v2 SSE（stream:true）再在网关
	// 内聚合，首帧几秒到、生成多久都不受等响应头超时约束（见 livecfg 字段注释）。
	// upstreamStream 是「上游实际是否走流式」：出站形态、v2 流式面（风控冷却
	// 排除 / v2 并发槽 / 流式排序）都按它判定。v2 token 预算只针对客户端流式
	// （outboundStream）——viaStream 是非流式请求，不判定也不扣减预算，否则
	// 非流式主流量会把预算打穿、连 429 自己（2026-12-16 23:28 线上实测）。
	viaStream := !outboundStream && h.nonstreamViaStream(model)
	upstreamStream := outboundStream || viaStream
	// 首包前心跳：只给客户端流式；由第一次真正调上游时启动（选号/排队失败
	// 仍保持正常 HTTP 错误语义）。
	hb := prefillHeartbeatFor(w, outboundStream, h.cfg.PrefillHeartbeat)
	defer hb.Stop()
	// 选号时按预估消耗跳过付不起的残值号：把大请求导给余额富足的号，
	// 残值留给小额请求（余额耗尽前继续发挥）。流式另有 v2 最低余额门槛；
	// 目录未加载/模型不在目录时按 x1 保守估计。
	mi, modelKnown := h.cfg.Upstream.ResolveModel(model)
	// 输入（+ 请求的输出额度）超过模型上下文上限：选号前直接 400，不白等上游
	// 5~154 秒的预处理拒绝，也不占账号并发。估算与阈值的取舍见 context_limit.go。
	if modelKnown && mi.ContextWindow > 0 {
		est := estimateChatInputTokens(body)
		if tr != nil {
			tr.estimatedInput = est
		}
		maxOut := int64(outboundMaxTokens(payload))
		if maxOut > 0 && mi.MaxOutput > 0 && maxOut > mi.MaxOutput {
			// 超过目录 max_output_tokens 的填法会被上游区间钳回（见 clampMaxTokens），
			// 先按目录上限钳，别把「本来能钳回去成功」的请求误判成超限。
			maxOut = mi.MaxOutput
		}
		if contextLimitExceeded(est, maxOut, mi.ContextWindow) {
			refErr := &upstream.Error{Kind: upstream.ErrContextLimit, Status: http.StatusBadRequest,
				Msg: fmt.Sprintf("请求输入估算约 %d tokens + 输出额度 %d，超过模型上下文上限 %d，未调用上游快速拒绝", est, maxOut, mi.ContextWindow)}
			kind := upstream.ErrContextLimit.String()
			if tr != nil {
				tr.errKind, tr.errMsg = kind, refErr.Msg
			}
			log.Printf("WARN: [chat] model=%s %s", model, refErr.Msg)
			status, code, msg := errorResponse(refErr, kind, h.cfg.Pool.Counts())
			writeOpenAIError(w, status, code, msg)
			return
		}
	}
	needCredits := requestMinCredits(body, mi.Credits, modelKnown, upstreamStream)
	// max_tokens 严格透传客户端值后，很小的额度会让思考型模型一帧不吐
	// （空流）。空流要按「预算不足」处理，不能当账号/上游故障去换号、罚号
	// （2026-12-16 实测：mt=16 的请求把 3 个无辜账号各打了一次 server 失败，
	// 还触发了熔断）；正常带 finish_reason=length 的空正文响应则原样返回。
	tinyBudget := smallOutputBudget(payload)
	sessionKey, prefix := session.KeyPayload(r.Header.Get, payload)
	if h.cfg.Session != nil && prefix != "" {
		h.cfg.Session.NotePrefix(prefix)
	}
	if sessionKey == "" && prefix != "" && h.cfg.StickyByPrefix {
		sessionKey = prefix
	}

	var lastErr error
	// clamped 表示已经为「max_tokens 超上限」收过一次，避免同一份 body 反复撞。
	clamped := false
	// bodyFixes 记录不消耗换号预算的出站体修正次数。这类修正（额度收进区间、
	// 采样参数按报错改成允许值/删字段）是确定性的、与账号无关：一次请求可能
	// 依次撞上多个约束（Kimi 同时管 top_p / presence_penalty / frequency_penalty），
	// 让它们挤占 MaxRotate 的换号次数会平白少一次容错。上限只是防死循环的保险：
	// 修正函数在「已合规/字段不存在」时都返回 changed=false，天然收敛。
	const maxBodyFixRetries = 6
	bodyFixes := 0
	// truncated 表示已经为「上游截断」换过一次号。
	//
	// 截断本身不额外花钱（那次生成上游已经跑过、照价扣了），但**重试**是一次
	// 新的真实生成，要再付一次。所以只给它一次机会，不能按 MaxRotate 打满：
	// 上游系统性截断时，3 次重试就是 3 倍成本换同一个失败。
	truncatedRetried := false
	excluded := map[string]bool{}
	// taskTried 记录已经尝试过 task 流式兜底的账号（每个账号每次请求只兜一次）。
	taskTried := map[string]bool{}
	// upstreamTried 保证心跳只在真正开始调上游后计时（见上方 hb 注释）。
	upstreamTried := false
	for attempt := 0; attempt < h.cfg.MaxRotate; attempt++ {
		if tr != nil {
			tr.attempts = attempt + 1 + bodyFixes
		}
		lease, perr := h.pickForRequest(r.Context(), sessionKey, excluded, needCredits, upstreamStream, outboundStream)
		if perr != nil {
			// 已经有过上游错误时不要用「没有可用账号」盖掉它：单账号部署下，
			// 第一次 5xx 会把唯一的号排除，第二次 Pick 必然 no_account，
			// 用户看到的就成了误导性的「没有可用账号」（实测踩过）。
			if lastErr == nil {
				lastErr = perr
			}
			if errors.Is(perr, pool.ErrV2Budget) {
				h.logV2Budget("WARN: [chat] model=%s 全池 v2 token 预算已用尽，本次拒绝（预算 %d token/分钟/号）",
					model, h.cfg.Pool.V2Budget().TokensPerMin)
			}
			break
		}
		a := lease.Auth()
		if a == nil {
			lease.ReleaseSuccess(0)
			lastErr = pool.ErrNoAccount
			break
		}
		if tr != nil {
			tr.uid = a.UID
			tr.account = a.Snapshot().Nickname
			tr.egressIP = h.egressIPOf(a.UID)
		}
		// 续期：临期主动刷，避免把 401 打到上游。
		if _, rerr := h.cfg.Upstream.RefreshTokenIfNeeded(r.Context(), a, h.cfg.RefreshSkew); rerr != nil {
			log.Printf("WARN: [refresh] %s: %v", a.UID, rerr)
		}
		// callStart 只量「本次调上游」：选号排队与 token 续期不算——否则 TTFB
		// 会把排队读成「上游慢」，短请求尤其失真。
		sendBody := body
		if viaStream {
			fixed, ferr := withStreamTrue(body)
			if ferr != nil {
				lease.ReleaseSuccess(0)
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+ferr.Error())
				return
			}
			sendBody = fixed
		}
		callStart := time.Now()
		if !upstreamTried {
			upstreamTried = true
			hb.Start()
		}
		stream, status, rawErr, cerr := h.cfg.Upstream.ChatStreamMode(r.Context(), a, sendBody, req.TurnTitle, upstreamStream)
		log.Printf("PROBE chat uid=%s stream=%v cerr=%v latency=%s", a.UID, req.Stream, cerr, time.Since(callStart))
		latency := time.Since(callStart)
		// v2 预算：先按请求体估算预扣（让并发的选号立刻看得到这次消耗），
		// 拿到 usage 后在 serveStream / 非流式聚合收尾里按「实际 - 估算」回补。
		// 只有客户端流式请求（outboundStream）扣：v1 非流式不在风控面上；
		// viaStream 虽打 v2 流式面，但预算只针对流式，不扣也不退。
		estTokens := estimateTokens(sendBody)
		if outboundStream {
			lease.ChargeV2(estTokens)
			if lease.OverBudget() {
				h.logV2Budget("WARN: [chat] uid=%s model=%s 全池 v2 预算已耗尽，软回退放行（本次预估 %d token）",
					a.UID, model, estTokens)
			}
		}
		if cerr != nil {
			// 这次没有真正消耗 v2 容量：退还预扣的预算（否则客户端连发参数错
			// 就能把所有号的 v2 预算白白耗光）。失败分类之后照常按「失败」处理。
			if outboundStream && estTokens > 0 {
				lease.ChargeV2(-estTokens)
			}
			kind := classifyErr(cerr, status, string(rawErr))
			msg := cerr.Error()
			// 流式兜底：v2 流在首字节前失败且属于通道/限流类问题时，改走网页
			// 工作台 agent 的 running-task SSE（另一套服务，v2 通道自身限流/
			// 故障时它仍可用）。200109 账号级风控锁不在此列（见
			// streamTaskFallbackEligible 注释）。task 复用当前账号租约：成功就
			// 按正常流交给 serveStream，租约记成功、不把账号打进 v2 的软冷却——
			// 否则紧接着的非流式 v1 也会被这条冷却挡住。同账号只试一次，失败则
			// 继续原有错误处理。
			//
			// 请求带 tools 时不做兜底：task 通道没有工具协议（tools 定义无法
			// 透传、上游也不会产出客户端可执行的 tool_calls），降级成纯文本会
			// 让客户端拿到 200 却永远等不到工具调用，误以为模型拒绝调工具
			// （2026-12-15 实测：带 get_weather 定义时模型答「环境未提供」）。
			// 宁可暴露真实错误（429/503），让客户端换渠道或稍后重试。
			if req.Stream && !req.HasTools && !taskTried[a.UID] && streamTaskFallbackEligible(kind) {
				taskTried[a.UID] = true
				tstream, tstatus, _, terr := h.cfg.Upstream.TaskStream(r.Context(), a, body, req.TurnTitle)
				if terr == nil {
					log.Printf("INFO: [chat] uid=%s model=%s v2 流式失败（%s），已回退 task SSE", a.UID, model, kind)
					h.serveStream(w, r, tstream, clientModel, model, lease, time.Since(callStart), tr, tinyBudget, 0, hb)
					return
				}
				log.Printf("WARN: [chat] uid=%s model=%s v2 流式失败（%s），task 兜底也失败(http %d): %v", a.UID, model, kind, tstatus, terr)
			}
			// 输出额度超出上游区间：报错里给了 [lo, hi]，收进区间再重试。
			// 只收不发明额度，同号重试、不吃惩罚——这是客户端填大了或填了
			// 负数（当「不限」用），不是账号有问题。
			if kind == "client" && !clamped && bodyFixes < maxBodyFixRetries {
				if lo, hi := maxTokensRangeFromError(msg); hi > 0 {
					if fixed, changed := clampMaxTokens(body, lo, hi); changed {
						clamped = true
						body = fixed
						bodyFixes++
						attempt--
						lease.ReleaseSuccess(latency)
						if tr != nil {
							tr.rotations++
						}
						log.Printf("INFO: [chat] uid=%s model=%s max_tokens 超出 [%d,%d]，收进区间重试", a.UID, model, lo, hi)
						continue
					}
				}
			}
			// 采样参数被上游按模型约束拒绝（top_p / presence_penalty /
			// frequency_penalty）：文案写明了允许值或「不支持」，按报错修 body
			// 重试，不罚号。Kimi 会连续报多个参数，所以允许多次，靠 changed=false
			// 收敛；不消耗换号预算（attempt--），否则修完参数就没机会换号了。
			if kind == "client" && bodyFixes < maxBodyFixRetries {
				if fixed, changed := fixSamplingParamFromError(body, msg); changed {
					body = fixed
					bodyFixes++
					attempt--
					lease.ReleaseSuccess(latency)
					if tr != nil {
						tr.rotations++
					}
					log.Printf("INFO: [chat] uid=%s model=%s 采样参数不被上游接受，按报错修正后重试", a.UID, model)
					continue
				}
			}
			// 强制思考的模型（MiniMax-M4）拒绝关闭思考：reasoning_effort=none
			// 或 thinking.type=disabled 会回 2013。删掉该字段、用上游默认
			// （adaptive），同号重试，不罚号；与采样参数共用 bodyFixes 预算。
			if kind == "client" && bodyFixes < maxBodyFixRetries {
				if fixed, changed := fixReasoningParamFromError(body, msg); changed {
					body = fixed
					bodyFixes++
					attempt--
					lease.ReleaseSuccess(latency)
					if tr != nil {
						tr.rotations++
					}
					log.Printf("INFO: [chat] uid=%s model=%s 思考参数不被上游接受，按报错修正后重试", a.UID, model)
					continue
				}
			}
			// 工具调用历史不一致（MiniMax 2013：id 重复/对不上/缺失）：把
			// assistant.tool_calls[].id 与 tool.tool_call_id 按报错对齐后重试，
			// 同采样参数：不罚号、不消耗换号预算，changed=false 时收敛。
			if kind == "client" && bodyFixes < maxBodyFixRetries {
				if fixed, changed := fixToolCallHistory(body, msg); changed {
					body = fixed
					bodyFixes++
					attempt--
					lease.ReleaseSuccess(latency)
					if tr != nil {
						tr.rotations++
					}
					log.Printf("INFO: [chat] uid=%s model=%s 工具调用历史不一致，按报错规整后重试", a.UID, model)
					continue
				}
			}
			// 登录态失效先试着续期，续上了就**不罚号**：401 往往只是 token 恰好
			// 过期，账号本身完全正常。先罚 2 分钟冷却再去续期，会让这个号在
			// 冷却窗口内不可用（实测踩过：单号部署直接 503）。
			//
			// 会话到顶（续期只能续出残票）时不再重试：那种状态续一万次也回不来，
			// 多打一次只是给上游多一条 401 记录，还拖慢这次请求。
			if kind == "session_dead" && a.CanRefresh() && !a.SessionCappedValue() {
				if rerr := h.cfg.Upstream.RefreshToken(r.Context(), a); rerr == nil {
					lease.ReleaseSuccess(latency)
					lastErr = cerr
					if tr != nil {
						tr.rotations++
					}
					continue
				}
			}
			// 首次 429 不罚号：上游的速率闸是秒级恢复的，罚号会把一次瞬时
			// 过载放大成整池长时间冷却（见 chatRateRetryDelay 注释）。
			// 连续第二次才按普通错误处理——那时换号 + 短冷却才是对的。
			if kind == "soft_rate" && attempt == 0 {
				lease.ReleaseSuccess(latency)
				lastErr = cerr
				if tr != nil {
					tr.rotations++
				}
				log.Printf("INFO: [chat] uid=%s model=%s 429 瞬时过载，%s 后原地重试", a.UID, model, chatRateRetryDelay)
				select {
				case <-time.After(chatRateRetryDelay):
				case <-r.Context().Done():
					if !hb.Engaged() {
						writeOpenAIError(w, http.StatusRequestTimeout, "client_closed", "客户端已断开")
					}
					return
				}
				continue
			}
			lease.Release(&kind, msg, latency)
			lastErr = cerr
			// 明细只进服务端：日志 + 面板请求明细（tr.errMsg）+ 账号 last_error。
			// 客户端只会拿到 errorResponse 里的固定文案。
			if tr != nil {
				tr.errKind, tr.errMsg = kind, msg
			}
			log.Printf("WARN: [chat] uid=%s model=%s attempt=%d kind=%s: %v", a.UID, model, attempt+1, kind, cerr)
			if !shouldRotate(kind) {
				break
			}
			excluded[a.UID] = true
			if h.cfg.Session != nil {
				h.cfg.Session.Forget(sessionKey)
			}
			if tr != nil {
				tr.rotations++
			}
			continue
		}
		// 选号成功：绑定会话。
		if h.cfg.Session != nil {
			h.cfg.Session.Bind(sessionKey, a.UID)
		}
		if req.Stream {
			h.serveStream(w, r, stream, clientModel, model, lease, latency, tr, tinyBudget, estTokens, hb)
			return
		}
		// 非流式：在循环内聚合，让「空流 / 流内错误」也能换号重试——
		// 这两类错误只有读完流才知道，必须留在重试循环里。
		obj, aerr := upstream.Aggregate(stream, clientModel)
		_ = stream.Close()
		if aerr != nil {
			// 聚合失败（空流/流内错误/上游中断）：没有拿到 usage，把预扣的
			// v2 预算原样退还，否则连续失败会把该号预算白白耗光。是否预扣
			// 只由 outboundStream 决定（与发请求前的预扣同一判据；viaStream
			// 不扣预算，这里也不退）。
			if outboundStream && estTokens > 0 {
				lease.ChargeV2(-estTokens)
			}
			// 客户端把 max_tokens 压到安全下限以下后，思考型模型会一个帧都不吐
			// （空流）。这是预算不足不是账号/上游故障：不罚号、不换号，按
			// reasoning_exhausted 回 400 让客户端调大额度。
			if tinyBudget && errors.Is(aerr, upstream.ErrEmptyStream) {
				lease.ReleaseSuccess(time.Since(callStart))
				lastErr = upstream.ErrReasoningExhausted
				if tr != nil {
					tr.errKind, tr.errMsg = "reasoning_exhausted", aerr.Error()
				}
				log.Printf("INFO: [chat] uid=%s model=%s max_tokens=%d 低于安全下限导致空流，不罚号", a.UID, model, outboundMaxTokens(payload))
				break
			}
			kind := classifyErr(aerr, 0, aerr.Error())
			lease.Release(&kind, aerr.Error(), time.Since(callStart))
			lastErr = aerr
			if tr != nil {
				tr.errKind = kind
				tr.errMsg = aerr.Error()
			}
			log.Printf("WARN: [chat] uid=%s model=%s attempt=%d 聚合失败 kind=%s: %v", a.UID, model, attempt+1, kind, aerr)
			if kind == "server" || kind == "gateway" {
				if errors.Is(aerr, upstream.ErrStreamInterrupted) {
					if truncatedRetried {
						break
					}
					truncatedRetried = true
				}
				excluded[a.UID] = true
				if tr != nil {
					tr.rotations++
				}
				continue
			}
			break
		}
		if tr != nil {
			// 非流式没有增量输出：客户端看到「首字」的那一刻就是整段响应到达，
			// 首字耗时如实记成完整响应耗时（流式在 serveStream 里记的是上游
			// 首帧到达的时间）。不记的话面板该列只对流式有数，两种模式没法比。
			tr.ttfbMS = time.Since(callStart).Milliseconds()
		}
		// 思考吃光额度（正文为空、finish=length）原样返回：不自动加额重试，
		// 不把 max_tokens 放大到 8192——输出 token 必须对得上输入 max_tokens。
		promptTokens, completionTokens, total := tokenCounts(obj["usage"])
		cacheHit, cacheMiss := usageCacheCounts(obj["usage"], true)
		// 预扣过 v2 预算的（outboundStream=true 却被解成非流式聚合的边角
		// 情况）按真实 usage 对齐，再记当天用量与成功。常规 viaStream 不扣
		// 预算（v2 预算只针对流式），这里自然跳过。
		if outboundStream && estTokens > 0 && total > 0 {
			lease.ChargeV2(total - estTokens)
		}
		lease.NoteUsage(total)
		lease.ReleaseSuccess(time.Since(callStart))
		if tr != nil {
			tr.prompt, tr.completion, tr.total = promptTokens, completionTokens, total
			tr.cacheHitTokens, tr.cacheMissTokens = cacheHit, cacheMiss
		}
		h.recordUsage(tr, model, false, promptTokens, completionTokens, total, time.Since(started))
		writeJSON(w, http.StatusOK, obj)
		return
	}

	// 全部尝试失败。
	if lastErr == nil {
		lastErr = pool.ErrNoAccount
	}
	kind := classifyErr(lastErr, 0, "")
	if tr != nil {
		tr.errKind = kind
		tr.errMsg = lastErr.Error()
	}
	// 心跳已经把 200 + SSE 头写出去了：只能用流内错误帧收尾，不能再写
	// HTTP 状态码（那会变成追加在 SSE 流后面的 JSON 垃圾）。
	if hb.Stop() {
		writePrefillStreamError(w, lastErr, kind, h.cfg.Pool.Counts())
		return
	}
	status, code, msg := errorResponse(lastErr, kind, h.cfg.Pool.Counts())
	writeOpenAIError(w, status, code, msg)
}

// pickForRequest 选号：优先复用会话已绑定的账号（若仍可用且余额够付）。
//
// minCredits > 0 时跳过已知余额低于预估消耗的号（残值号只接小额请求）。
// 过滤后没有任何付得起的可用号时，直接返回 ErrInsufficientCredits（对外
// 429 insufficient_quota），**不再退回不限余额去试**：拿已知付不起的号打
// 上游必回 1000007，除了本次失败，还会把本来还能接小额请求的残值号逐个
// 冷却掉；换号预算耗尽后客户端拿到的仍是 429，白白多制造几次冷却与失败。
//
// v2=true 表示这次请求会打上游 v2 流式面（排除风控冷却号、占 v2 并发槽、
// 流式三级排序）；budget=true 才额外按单账号 v2 token 预算过滤（见
// pool/budget.go）：本分钟已打满的号退出候选，流量溢出到还有预算的号；
// 全池都打满时按配置拒绝或软回退。预算只针对客户端流式请求（budget =
// outboundStream）；非流式改走上游流式（nonstream_via_stream）只借 v2 面，
// 不判定也不扣减预算。
//
// 全部账号在途满时会最多等 QueueWait（默认 2s）——上游单号并发超过 10-12
// 就回 429，等一个正在返回的请求比撞限流划算。
func (h *Handler) pickForRequest(ctx context.Context, sessionKey string, excluded map[string]bool, minCredits int64, v2, budget bool) (*pool.Lease, error) {
	if h.cfg.Session != nil && sessionKey != "" {
		if uid, ok := h.cfg.Session.Lookup(sessionKey); ok && !excluded[uid] {
			var lease *pool.Lease
			var err error
			switch {
			case v2 && budget:
				lease, err = h.cfg.Pool.PickUIDV2(uid, minCredits)
			case v2:
				lease, err = h.cfg.Pool.PickUIDV2NoBudget(uid, minCredits)
			default:
				lease, err = h.cfg.Pool.PickUID(uid, minCredits)
			}
			if err == nil {
				return lease, nil
			}
			if errors.Is(err, pool.ErrNoAccount) {
				h.cfg.Session.Forget(sessionKey)
			}
			// ErrInsufficientCredits：号还在，只是本次付不起；保留粘性映射
			// （下次小额请求仍可回到它），本次交给普通选号。
			// ErrV2Budget 同理：号没坏，只是这一分钟不该再往 v2 打流量。
		}
	}
	if v2 {
		if budget {
			return h.cfg.Pool.PickWaitV2(ctx, excluded, minCredits, h.cfg.QueueWait)
		}
		return h.cfg.Pool.PickWaitV2NoBudget(ctx, excluded, minCredits, h.cfg.QueueWait)
	}
	return h.cfg.Pool.PickWait(ctx, excluded, minCredits, h.cfg.QueueWait)
}

// serveStream 把上游流写给客户端。
//
// 一旦写出第一个字节就不能换号了：HTTP 状态码已经发给客户端，重试只会让
// 客户端收到两段错乱的内容。所以流内错误统一在流里注入 error 帧 + [DONE] 收尾。
// 首帧错误（HTTP 200 + {"error":…}）已经在 ChatStream 里被 peek 拦下，不会走到这里。
//
// estTokens 是发请求时预扣的 v2 预算估算值（0 = 本次不涉及 v2 预算，如 task
// 兜底）：拿到上游 usage 后按「实际 - 估算」回补，预算才跟真实消耗对齐。
func (h *Handler) serveStream(w http.ResponseWriter, r *http.Request, stream io.ReadCloser,
	clientModel, upstreamModel string, lease *pool.Lease, upstreamLatency time.Duration, tr *requestTrace, tinyBudget bool, estTokens int64, hb *prefillHeartbeat) {
	started := time.Now()
	defer stream.Close()
	if tr != nil {
		tr.ttfbMS = upstreamLatency.Milliseconds()
	}
	// 先停心跳再接管写：engaged=true 表示 200 + SSE 头与注释帧已经写出，
	// 后面任何错误都只能走流内错误帧（不能再回 HTTP 状态码）。
	engaged := hb.Stop()
	obs := &responseObserver{ResponseWriter: w}
	if engaged {
		obs.wrote = true
		obs.status = http.StatusOK
	}
	onErr := func(se *upstream.StreamError) {
		if tr != nil {
			tr.errKind = se.Kind().String()
			tr.errMsg = se.Msg
		}
	}
	tap := &streamWriteTap{ResponseWriter: obs}
	usageMap, err := upstream.StreamWithError(tap, stream, onErr, clientModel)
	if err != nil {
		// 同非流式：额度低于安全下限导致的空流是预算不足，不罚号、不换号，
		// 回 400 reasoning_exhausted 让客户端调大 max_tokens。
		if tinyBudget && errors.Is(err, upstream.ErrEmptyStream) {
			lease.ReleaseSuccess(time.Since(started))
			if tr != nil {
				tr.errKind, tr.errMsg = "reasoning_exhausted", err.Error()
			}
			if !tap.wrote {
				if engaged {
					writePrefillStreamError(w, upstream.ErrReasoningExhausted, "client", h.cfg.Pool.Counts())
				} else {
					status, code, msg := errorResponse(upstream.ErrReasoningExhausted, "client", h.cfg.Pool.Counts())
					writeOpenAIError(w, status, code, msg)
				}
			}
			return
		}
		kind := classifyErr(err, 0, err.Error())
		lease.Release(&kind, err.Error(), time.Since(started))
		if tr != nil {
			tr.errKind = kind
			tr.errMsg = err.Error()
		}
		// 还没写任何字节：可以给客户端一个明确的错误（已经写过就只能截流）。
		if !tap.wrote {
			if engaged {
				writePrefillStreamError(w, err, kind, h.cfg.Pool.Counts())
			} else {
				status, code, msg := errorResponse(err, kind, h.cfg.Pool.Counts())
				writeOpenAIError(w, status, code, msg)
			}
		}
		return
	}
	promptTokens, completionTokens, total := tokenCounts(usageMap)
	cacheHit, cacheMiss := usageCacheCounts(usageMap, true)
	// 预算按真实用量对齐：预扣的是估算值，这里回补差额（total 可能为 0 =
	// 上游没给 usage，那就保留预扣值，宁可高估）。
	if estTokens > 0 && total > 0 {
		lease.ChargeV2(total - estTokens)
	}
	servedTokens := total
	if servedTokens <= 0 {
		servedTokens = estTokens
	}
	lease.NoteUsage(servedTokens)
	lease.ReleaseSuccess(time.Since(started))
	if tr != nil {
		tr.prompt, tr.completion, tr.total = promptTokens, completionTokens, total
		tr.cacheHitTokens, tr.cacheMissTokens = cacheHit, cacheMiss
	}
	h.recordUsage(tr, upstreamModel, true, promptTokens, completionTokens, total, time.Since(started))
}

// recordUsage 写用量（nil 安全）。
func (h *Handler) recordUsage(tr *requestTrace, model string, stream bool,
	promptTokens, completionTokens, total int64, dur time.Duration) {
	if h.cfg.Usage == nil {
		return
	}
	ev := usage.Event{
		Time: time.Now(), Model: model, Stream: stream,
		Prompt: promptTokens, Completion: completionTokens, Total: total,
		DurationMS: dur.Milliseconds(), Status: http.StatusOK,
	}
	if tr != nil {
		ev.UID, ev.Account, ev.Protocol = tr.uid, tr.account, tr.protocol
		ev.TTFBMS = tr.ttfbMS
		ev.Attempts = tr.attempts
		ev.CacheHitTokens, ev.CacheMissTokens = tr.cacheHitTokens, tr.cacheMissTokens
	}
	h.cfg.Usage.Record(ev)
}

// usageCacheCounts 取本次请求的前缀缓存命中 / 未命中 token。
//
// assumeMiss 用于文本对话：上游没回报缓存维度时按「整段未命中」计入分母，
// 否则只报正数命中的上游会把缓存率抬成 100%；图片请求没有前缀缓存语义，
// 传 false 不参与该口径。
func usageCacheCounts(v any, assumeMiss bool) (hit, miss int64) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, 0
	}
	if h, mi, observed := upstream.UsageCacheTokens(m); observed {
		return h, mi
	}
	if !assumeMiss {
		return 0, 0
	}
	for _, key := range []string{"prompt_tokens", "input_tokens"} {
		if n, ok := asInt64Any(m[key]); ok && n > 0 {
			return 0, n
		}
	}
	return 0, 0
}

// tokenCounts 从 usage 里取 token（兼容 prompt_tokens/input_tokens 两套命名）。
func tokenCounts(v any) (prompt, completion, total int64) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, 0, 0
	}
	pick := func(keys ...string) int64 {
		for _, k := range keys {
			if n, ok := asInt64Any(m[k]); ok && n > 0 {
				return n
			}
		}
		return 0
	}
	prompt = pick("prompt_tokens", "input_tokens")
	completion = pick("completion_tokens", "output_tokens")
	total = pick("total_tokens")
	if total == 0 {
		total = prompt + completion
	}
	return
}

func asInt64Any(v any) (int64, bool) {
	switch typed := v.(type) {
	case float64:
		return int64(typed), true
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case json.Number:
		n, err := typed.Int64()
		return n, err == nil
	}
	return 0, false
}

// classifyErr 把任意错误归一成 pool 能理解的类别。
func classifyErr(err error, status int, body string) pool.ErrKind {
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return ue.Kind.String()
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		return se.Kind().String()
	}
	var be *upstream.BusinessError
	if errors.As(err, &be) {
		return upstream.Classify(status, body).String()
	}
	switch {
	case errors.Is(err, upstream.ErrEmptyStream):
		return upstream.ErrServer.String()
	case errors.Is(err, upstream.ErrStreamInterrupted):
		// 截断更像链路/上游契约问题：换号未必有用，按 gateway 短暂回避即可，
		// 不要打进熔断（宁可少罚，不可误伤）。
		return "gateway"
	case errors.Is(err, upstream.ErrReasoningExhausted):
		// 思考吃光额度是 max_tokens 太小，不是账号的问题。
		return "client"
	case errors.Is(err, pool.ErrInsufficientCredits):
		// 池里没有余额够付的可用号：与上游 ErrPlanLimit 同类（对外 429
		// insufficient_quota），只是这次在网关侧就判出来了，没打上游。
		return "plan_limit"
	case errors.Is(err, pool.ErrV2Budget):
		// 全池 v2 token 预算用尽：不是账号故障，也不是上游限流，是网关自己
		// 的流量整形。对外按 429 限流表达，客户端才会退避而不是换 key。
		return "v2_budget"
	case errors.Is(err, pool.ErrNoAccount):
		return "none"
	case errors.Is(err, context.Canceled):
		return "client"
	case errors.Is(err, context.DeadlineExceeded):
		return "gateway"
	}
	if status > 0 {
		return upstream.Classify(status, body).String()
	}
	return "none"
}

// shouldRotate 判断某类错误是否值得换号。
//
// 不换：请求本身被拒（模型名/参数/内容审核）、网关超时（换号也一样超时）、
// 客户端断开。换：额度/限流/登录态/5xx/排队/空流。
// chatRateRetryDelay 是对话遇到 429 后原地重试前的等待。
//
// 429 是上游的瞬时速率闸，不是账号故障：2026-10-30 双出口实测（同一账号
// 从 210.121.44.245 与 117.88.13.53 各发 6 个请求）全部 200，说明
// 「429 之后要等几十分钟」其实是网关自己的指数退避造成的幻觉。
// 罚号的代价远大于等待：一个客户端几秒内连撞几次，就能把全池按级别锁到
// 32 分钟~1.1 小时，此后 75% 的请求变成 503「没有可用账号」。
// 与生图（imageRateRetryDelay）同策：先原地等，别换号别罚号。
const chatRateRetryDelay = 2 * time.Second

// streamTaskFallbackEligible 判断 v2 流式失败后是否值得用 task SSE 兜底。
//
// soft_rate / server / gateway / busy / not_found 是 v2 通道自身的瞬时问题，
// task 走另一套服务仍可能成功；client（参数错）、plan_limit（积分不足）、
// session_dead（登录失效）打 task 只会得到同样的错，还白扣一次积分。
// risk_lock（200109 账号级风控）同样不兜底：它是打在账号流式面上的限制（只暂
// 停该号的流式请求，非流式 v1 不受影响），task 仍是同账号的流式输出通道，切
// 过去等于拿同一账号继续撞；task 每号只有 1 个 running 名额、按时长扣分，开着
// 兜底会让每个流式请求都先撞一次 200109 再切 task（2026-12-15 10:07 线上
// attempt=2 WARN 的来源），还持续给风控喂流量。正确动作是暂停该号流式 + 换号。
func streamTaskFallbackEligible(kind pool.ErrKind) bool {
	switch kind {
	case "soft_rate", "server", "gateway", "busy", "not_found":
		return true
	}
	return false
}

func shouldRotate(kind pool.ErrKind) bool {
	switch kind {
	case "plan_limit", "soft_rate", "risk_lock", "session_dead", "server", "busy", "not_found":
		return true
	}
	return false
}

// errorResponse 把错误映射成面向客户端的 (status, code, message)。
// errorResponse 把错误映射成面向客户端的 (status, code, message)。
//
// 🔴 公开 message 一律是固定文案：上游原文（可能带账号、内部域名、请求 ID、
// 半截报文）只进网关日志与面板的请求明细（requestTrace.errMsg / 账号
// last_error）。不做「替换密钥后回显」——局部替换挡不住其它敏感字段。
func errorResponse(err error, kind pool.ErrKind, counts pool.Counts) (int, string, string) {
	if errors.Is(err, pool.ErrInsufficientCredits) {
		// 选号阶段就判出「所有可用账号余额都不够付本次请求」：与上游
		// ErrPlanLimit 同一对外口径（429 / rate_limit_error / insufficient_quota）。
		return http.StatusTooManyRequests, "insufficient_quota", "上游账号额度不足，请稍后重试"
	}
	if errors.Is(err, pool.ErrV2Budget) {
		// 单账号 v2 token 预算全池用尽（配置为拒绝时）：按限流对外表达，
		// 客户端会退避重试；固定文案，不回显预算细节。
		return http.StatusTooManyRequests, "rate_limit_exceeded", "网关流式通道本分钟额度已用尽，请稍后重试或改用非流式请求"
	}
	if errors.Is(err, pool.ErrNoAccount) {
		if counts.Total == 0 {
			return http.StatusServiceUnavailable, "no_account", "网关没有配置任何账号，请先在面板导入小浣熊账号"
		}
		return http.StatusServiceUnavailable, "no_account",
			fmt.Sprintf("没有可用账号（共 %d 个：%d 冷却中，%d 已禁用），请稍后重试或检查面板", counts.Total, counts.Cooling, counts.Disabled)
	}
	// 截断与思考耗尽有自己的公开语义，先于 *upstream.Error 判：它们不是
	// 「上游回了一个错误」，而是「流本身不完整」，客户端需要能区分。
	if errors.Is(err, upstream.ErrStreamInterrupted) {
		return http.StatusBadGateway, "stream_interrupted",
			"上游流在给出 finish_reason 之前结束，内容可能不完整；请重试"
	}
	if errors.Is(err, upstream.ErrReasoningExhausted) {
		return http.StatusBadRequest, "reasoning_exhausted",
			"思考耗尽输出额度：模型把 max_tokens 全用于思考，正文为空。请提高 max_tokens 后重试"
	}
	if errors.Is(err, upstream.ErrEmptyStream) {
		return http.StatusBadGateway, "empty_stream", "上游没有返回任何内容，请重试"
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		switch ue.Kind {
		case upstream.ErrPlanLimit:
			// 上游 400「积分余额不足」（1000007）说的是网关账号池里号的余额，对外
			// 不能用上游的 400，也不能用 500：按 OpenAI 语义统一成 429
			// insufficient_quota（与 chat-adapter 契约 429/rate_limit_error/
			// insufficient_quota 一致），客户端既能辨出额度类问题也知道稍后重试。
			return http.StatusTooManyRequests, "insufficient_quota", "上游账号额度不足，请稍后重试"
		case upstream.ErrSoftRate:
			return http.StatusTooManyRequests, "rate_limit_exceeded", "请求过于频繁，请稍后重试"
		case upstream.ErrRiskLock:
			return http.StatusTooManyRequests, "rate_limit_exceeded", "上游账号触发风控临时限制，请稍后重试"
		case upstream.ErrSessionDead:
			// 不能回 401：那是「你的 API key 错了」的语义，客户端会去换 key /
			// 重新认证，而真正要动的是网关侧的账号池。503 才会让客户端按
			// 「服务不可用」退避重试。
			return http.StatusServiceUnavailable, "account_session_expired", "上游账号登录态已失效，请重新登录"
		case upstream.ErrGateway:
			return http.StatusGatewayTimeout, "upstream_timeout", "上游响应超时，请稍后重试"
		case upstream.ErrBusy:
			return http.StatusServiceUnavailable, "upstream_busy", "上游繁忙，请稍后重试"
		case upstream.ErrClient:
			// 上游用它自己的 4xx（偶尔是 5xx，见 Classify 的 paramErrorSignal）
			// 表达参数错误；对客户端一律 4xx，否则客户端会按 5xx 语义无限重试。
			// 原文里常有内部字段名/提示，不往客户端回显，看面板的请求明细。
			status := ue.Status
			if status < 400 || status >= 500 {
				status = http.StatusBadRequest
			}
			if status == http.StatusRequestEntityTooLarge {
				// 上游（LiteLLM）对超大请求体回的 413：说「参数不合法」会误导调用方去
				// 改字段，真正该做的是缩短输入（2026-12-16 实测 20MB 请求体回 413
				// Exceeded limit on max bytes to request body : 16777216）。
				return status, "request_too_large", "请求体过大，超过了上游上限，请缩短输入或减少对话历史后重试"
			}
			return status, "upstream_rejected", "上游拒绝了本次请求（参数不合法）"
		case upstream.ErrModelMissing:
			return http.StatusBadRequest, "model_not_found", "请求的模型不存在或已下线；可用模型见 GET /v1/models"
		case upstream.ErrContentFilter:
			// 上游敏感词审核（实测 400 + code=100041 / biz_code=COMMON_SENSITIVE_WORDS）：
			// 请求内容的问题，硬回 400 + content_filter，别让调用方按「参数不合法」
			// 去改 temperature/model。原文（含 biz_code、请求 ID）只进日志与面板明细。
			return http.StatusBadRequest, "content_filter", "请求内容包含敏感词，被上游内容审核拒绝，请修改内容后重试"
		case upstream.ErrContextLimit:
			// 输入超过模型上下文上限：可能是上游报的（含 1048568 tokens 这类内部
			// 阈值与请求 ID），也可能是网关选号前预估后快速拒绝的。对外统一
			// 400 context_length_exceeded，文案点明缩短输入，不回显上游原文。
			return http.StatusBadRequest, "context_length_exceeded", contextLimitPublicMsg
		default:
			return http.StatusBadGateway, "upstream_error", "上游返回错误，请稍后重试"
		}
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		return http.StatusBadGateway, "upstream_error", "上游返回错误，请稍后重试"
	}
	switch kind {
	case "plan_limit":
		// 同 ErrPlanLimit：账号池余额不足对外统一 429 insufficient_quota。
		return http.StatusTooManyRequests, "insufficient_quota", "上游账号额度不足，请稍后重试"
	case "soft_rate":
		return http.StatusTooManyRequests, "rate_limit_exceeded", "请求过于频繁，请稍后重试"
	case "risk_lock":
		return http.StatusTooManyRequests, "rate_limit_exceeded", "上游账号触发风控临时限制，请稍后重试"
	case "v2_budget":
		return http.StatusTooManyRequests, "rate_limit_exceeded", "网关流式通道本分钟额度已用尽，请稍后重试或改用非流式请求"
	case "session_dead":
		return http.StatusServiceUnavailable, "account_session_expired", "上游账号登录态已失效，请重新登录"
	case "gateway":
		return http.StatusGatewayTimeout, "upstream_timeout", "上游响应超时，请稍后重试"
	case "context_length_exceeded":
		return http.StatusBadRequest, "context_length_exceeded", contextLimitPublicMsg
	}
	return http.StatusBadGateway, "proxy_error", "网关转发失败，请稍后重试"
}

// ---------------------------------------------------------------------------
// 辅助

// readBody 读取请求体（带上限）。
func readBody(r *http.Request, limit int64) ([]byte, error) {
	defer r.Body.Close()
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, fmt.Errorf("请求体超过 %d MiB 上限", limit>>20)
	}
	return buf.Bytes(), nil
}

func (h *Handler) promptMode() string {
	if h.cfg.Live != nil {
		if mode := h.cfg.Live.Load().PromptMode; mode != "" {
			return mode
		}
	}
	return h.cfg.PromptMode
}

func (h *Handler) promptText() string {
	if h.cfg.Live != nil {
		if text := h.cfg.Live.Load().PromptText; text != "" {
			return text
		}
	}
	return h.cfg.PromptText
}

// egressIPOf 返回账号当前的出口 IP（只读、不探测）。
//
// 换号时每轮覆盖：最终留下的就是最后选到的那个账号的出口。直连/未启用
// 出口时返回空，不在这里现场探测（请求路径上不花网络时间）。
func (h *Handler) egressIPOf(uid string) string {
	if h.cfg.Upstream == nil || uid == "" {
		return ""
	}
	return h.cfg.Upstream.EgressIPFast(uid)
}

func (h *Handler) requestLogClientInfo() bool {
	if h.cfg.RequestLog == nil {
		return false
	}
	if h.cfg.Live != nil {
		return h.cfg.Live.Load().RecordClientInfo
	}
	return h.cfg.RequestLog.ClientInfo()
}

// writeJSON 写 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeOpenAIError 写 OpenAI 形状的错误。
func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    openAIErrType(status),
			"code":    code,
			"param":   nil,
		},
	})
}

func openAIErrType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// sortedModelIDs 返回排序后的可见模型 id（测试与面板用）。
func (h *Handler) sortedModelIDs() []string {
	out := make([]string, 0, 16)
	for _, mi := range h.cfg.Upstream.Catalog() {
		if (!mi.Visible && h.cfg.ExcludeUpstreamHidden) || h.hidden(mi.ID) {
			continue
		}
		out = append(out, mi.ID)
	}
	sort.Strings(out)
	return out
}
