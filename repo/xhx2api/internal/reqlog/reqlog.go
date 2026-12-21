// Package reqlog 记录请求指标与脱敏归档。
//
// 两层：
//
//   - 内存环形缓冲（最近 N 条）：面板「最近请求」直接读；
//   - JSONL 归档（按日文件）：排障时能回看一周前的请求，按总量上限自动清理。
//
// 错误分布与最近请求是归档的聚合视图，启动时由归档重放重建（重启不丢）：
// 归档是每条请求发生时同步落盘的事实源，不再单独写一份会与归档漂移的快照。
//
// 记录的内容**不含请求正文**：正文里有用户的代码与对话，落盘等于把隐私写进
// 运维目录。只留元数据（模型、账号、状态、耗时、token、来源）足够定位问题。
package reqlog

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Event 是一条请求元数据。
type Event struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Protocol   string    `json:"protocol,omitempty"`
	Model      string    `json:"model,omitempty"`
	UID        string    `json:"uid,omitempty"`
	Account    string    `json:"account,omitempty"`
	Status     int       `json:"status"`
	ErrorKind  string    `json:"error_kind,omitempty"`
	Error      string    `json:"error,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	TTFBMS     int64     `json:"ttfb_ms,omitempty"`
	Prompt     int64     `json:"prompt_tokens,omitempty"`
	Completion int64     `json:"completion_tokens,omitempty"`
	Total      int64     `json:"total_tokens,omitempty"`
	// CacheHitTokens / CacheMissTokens 是上游回报的前缀缓存命中/未命中 token。
	// 两者皆 0 表示这次没有缓存维度观测（非 chat 路径、或上游没给），不参与命中率分母。
	CacheHitTokens  int64 `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens int64 `json:"cache_miss_tokens,omitempty"`
	// UsageMissing 表示上游没回 usage：token 全 0 **不等于**零消耗。
	// 面板要显示「?」而不是 0，否则这些记录会把 tokens 总量与均值一起拉低，
	// 看起来像「用了很多次但几乎没花 token」。
	UsageMissing bool   `json:"usage_missing,omitempty"`
	Stream       bool   `json:"stream,omitempty"`
	Attempts     int    `json:"attempts,omitempty"`
	Rotations    int    `json:"rotations,omitempty"`
	ClientIP     string `json:"client_ip,omitempty"`
	// EgressIP 是这次请求的出站 IP（与 ClientIP 配对成「入口 → 出口」）。
	//
	// 本机多 IP 出口时是账号绑定的公网 IP，代理出口是缓存到的实测出口；
	// 直连或出口未启用时留空——不确定就不写，面板显示「?」而不是编地址。
	// 记在事件里而不是事后按 uid 反查：账号换绑/配置热改后历史记录就对不上了。
	EgressIP  string `json:"egress_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	// C2PASigner 是生图响应里 C2PA 清单的签名者（如 "OpenAI Media Service"）。
	//
	// 同一个模型名在上游可能落到不同厂商的后端——`raccoon-image-gen` 是
	// LiteLLM 的 model group，实测同一分钟内就能在 Azure OpenAI 与 OpenAI
	// 官方之间切换。不记这一列，就只能靠事后扫图猜分布；空串表示这次
	// 响应没有任何溯源凭证，"未知"与"没有"必须分开看（沿用 UsageMissing 的教训）。
	C2PASigner string `json:"c2pa_signer,omitempty"`
	// RequestBytes 是入站请求体字节数；EstimatedInputTokens 是网关按字符粗估的
	// 输入 token 数（与上下文超限预检同一口径）。正文不落盘，只留这两个数用于
	// 识别巨请求、排障与校准预检阈值。
	RequestBytes         int64 `json:"request_bytes,omitempty"`
	EstimatedInputTokens int64 `json:"estimated_input_tokens,omitempty"`
}

// ModelMetric 是按模型聚合。
type ModelMetric struct {
	Requests int64 `json:"requests"`
	Failures int64 `json:"failures"`
	Prompt   int64 `json:"prompt_tokens"`
	Complete int64 `json:"completion_tokens"`
	Total    int64 `json:"total_tokens"`
	SumMS    int64 `json:"sum_ms"`
	// 前缀缓存命中 / 未命中 token 与命中率（口径同 Metrics）。
	CacheHitTokens  int64   `json:"cache_hit_tokens"`
	CacheMissTokens int64   `json:"cache_miss_tokens"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
}

// ErrorModelCount 是某条错误模板涉及的模型分布。
type ErrorModelCount struct {
	Model string `json:"model"`
	Count int64  `json:"count"`
}

// ErrorBucket 是按「错误类型 + 归一化错误模板」聚合的高频错误。
//
// Template 把 request id / uuid / 长随机串替换成占位符，便于同一类报错合并；
// Sample 保留最近一条原始错误文案（面板可复制原文），LastRequestID 指向
// 请求记录，方便从聚合直接跳回具体请求定位。
type ErrorBucket struct {
	Kind          string            `json:"kind"`
	Template      string            `json:"template"`
	Count         int64             `json:"count"`
	FirstSeen     time.Time         `json:"first_seen"`
	LastSeen      time.Time         `json:"last_seen"`
	Models        []ErrorModelCount `json:"models,omitempty"`
	Sample        string            `json:"sample,omitempty"`
	LastRequestID string            `json:"last_request_id,omitempty"`
}

// ErrorSnapshot 是错误分布看板的完整快照。
type ErrorSnapshot struct {
	TotalFailures int64            `json:"total_failures"`
	Distinct      int              `json:"distinct"`
	ByKind        map[string]int64 `json:"by_kind"`
	ByStatus      map[int]int64    `json:"by_status"`
	Top           []ErrorBucket    `json:"top"`
}

// 错误聚合上限：模板来自上游原文，异常情况下可能每条都不同；限制分组数与
// 模板长度，保证面板 payload 与内存都可控。超出上限的新模板归入一个汇总桶。
const (
	maxErrorGroups        = 200
	maxErrorTemplateRunes = 300
	errorOverflowTemplate = "（其他错误模板未细分）"
)

type errorBucket struct {
	kind          string
	template      string
	count         int64
	first, last   time.Time
	models        map[string]int64
	sample        string
	lastRequestID string
}

// Metrics 是聚合指标。
type Metrics struct {
	Since       time.Time               `json:"since"`
	Total       int64                   `json:"total"`
	Success     int64                   `json:"success"`
	Failure     int64                   `json:"failure"`
	InFlight    int64                   `json:"in_flight"`
	ByStatus    map[int]int64           `json:"by_status"`
	ByProtocol  map[string]int64        `json:"by_protocol"`
	ByModel     map[string]*ModelMetric `json:"by_model"`
	LatencyP50  int64                   `json:"latency_p50_ms"`
	LatencyP95  int64                   `json:"latency_p95_ms"`
	LatencyAvg  int64                   `json:"latency_avg_ms"`
	RPM         float64                 `json:"rpm"`
	TokensTotal int64                   `json:"tokens_total"`
	// Cache 是前缀缓存命中 token 累计与命中率（hit/(hit+miss)，百分比 1 位）。
	CacheHitTokens  int64   `json:"cache_hit_tokens"`
	CacheMissTokens int64   `json:"cache_miss_tokens"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
	// Unmetered 是「上游没回 usage」的条数：这些请求的 token 记 0，但不代表
	// 没消耗。看 Token 总量时必须连同这个数一起看，否则「没记上」会被读成「省」。
	Unmetered int64 `json:"unmetered"`
}

// Config 是归档参数。
type Config struct {
	RingSize      int    // 内存环形缓冲条数，<=0 回落 500
	ArchiveDir    string // 空 = 不归档
	RetentionDays int    // 归档保留天数，<=0 回落 7
	MaxMB         int    // 归档总上限（MiB），<=0 回落 100
	ClientInfo    bool   // 是否记录来源 IP/UA
}

// Recorder 是并发安全的记录器。
type Recorder struct {
	cfg Config

	mu                        sync.Mutex
	ring                      []Event
	next                      int
	filled                    bool
	metrics                   Metrics
	errorTotal                int64
	errorKinds                map[string]int64
	errorStatus               map[int]int64
	errorGroups               map[string]*errorBucket
	latency                   [512]int64
	latencyNext, latencyCount int
	inFlight                  int64
	dayLock                   sync.Mutex
	dayFile                   string
	dayHandle                 *os.File
	writeMu                   sync.Mutex
}

// New 建记录器。
func New(cfg Config) *Recorder {
	if cfg.RingSize <= 0 {
		cfg.RingSize = 500
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = 7
	}
	if cfg.MaxMB <= 0 {
		cfg.MaxMB = 100
	}
	r := &Recorder{
		cfg:         cfg,
		ring:        make([]Event, cfg.RingSize),
		metrics:     Metrics{Since: time.Now(), ByStatus: map[int]int64{}, ByProtocol: map[string]int64{}, ByModel: map[string]*ModelMetric{}},
		errorKinds:  map[string]int64{},
		errorStatus: map[int]int64{},
		errorGroups: map[string]*errorBucket{},
	}
	if cfg.ArchiveDir != "" {
		r.restoreFromArchive()
	}
	return r
}

// Begin 标记一个请求进入处理（在途 +1）。
func (r *Recorder) Begin() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.inFlight++
	r.mu.Unlock()
}

// Record 记一条并归档。
func (r *Recorder) Record(ev Event) {
	if r == nil {
		return
	}
	if ev.ID == "" {
		ev.ID = NewRequestID()
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	r.mu.Lock()
	if r.inFlight > 0 {
		r.inFlight--
	}
	r.metrics.Total++
	r.metrics.InFlight = r.inFlight
	if ev.Status >= 400 || ev.ErrorKind != "" {
		r.metrics.Failure++
	} else {
		r.metrics.Success++
	}
	r.metrics.ByStatus[ev.Status]++
	if ev.Protocol != "" {
		r.metrics.ByProtocol[ev.Protocol]++
	}
	if ev.Model != "" {
		mm := r.metrics.ByModel[ev.Model]
		if mm == nil {
			mm = &ModelMetric{}
			r.metrics.ByModel[ev.Model] = mm
		}
		mm.Requests++
		if ev.Status >= 400 || ev.ErrorKind != "" {
			mm.Failures++
		}
		mm.Prompt += ev.Prompt
		mm.Complete += ev.Completion
		mm.Total += ev.Total
		mm.SumMS += ev.DurationMS
		mm.CacheHitTokens += ev.CacheHitTokens
		mm.CacheMissTokens += ev.CacheMissTokens
	}
	r.metrics.TokensTotal += ev.Total
	r.metrics.CacheHitTokens += ev.CacheHitTokens
	r.metrics.CacheMissTokens += ev.CacheMissTokens
	if ev.UsageMissing {
		r.metrics.Unmetered++
	}
	if ev.Status >= 400 || ev.ErrorKind != "" {
		r.recordErrorLocked(ev)
	}
	if ev.DurationMS > 0 {
		r.latency[r.latencyNext] = ev.DurationMS
		r.latencyNext = (r.latencyNext + 1) % len(r.latency)
		if r.latencyCount < len(r.latency) {
			r.latencyCount++
		}
	}
	r.putRingLocked(ev)
	r.mu.Unlock()
	r.archive(ev)
}

// putRingLocked 把事件放进环形缓冲（调用方已持 r.mu；实时记录与归档重放共用）。
func (r *Recorder) putRingLocked(ev Event) {
	r.ring[r.next] = ev
	r.next = (r.next + 1) % len(r.ring)
	if r.next == 0 {
		r.filled = true
	}
}

// Recent 返回最近 n 条（新的在前）。
func (r *Recorder) Recent(n int) []Event {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	size := r.next
	if r.filled {
		size = len(r.ring)
	}
	if n <= 0 || n > size {
		n = size
	}
	out := make([]Event, 0, n)
	// 从最新往回取。
	for i := 0; i < n; i++ {
		idx := (r.next - 1 - i + len(r.ring)*2) % len(r.ring)
		if !r.filled && idx >= size {
			break
		}
		out = append(out, r.ring[idx])
	}
	return out
}

// Metrics 返回指标快照。
func (r *Recorder) Metrics() Metrics {
	if r == nil {
		return Metrics{}
	}
	r.mu.Lock()
	var samples [512]int64
	n := copy(samples[:], r.latency[:r.latencyCount])
	out := r.metrics
	out.InFlight = r.inFlight
	out.ByStatus = copyMapInt(r.metrics.ByStatus)
	out.ByProtocol = copyMapStr(r.metrics.ByProtocol)
	out.ByModel = make(map[string]*ModelMetric, len(r.metrics.ByModel))
	for k, v := range r.metrics.ByModel {
		cp := *v
		cp.CacheHitRate = cacheRate(cp.CacheHitTokens, cp.CacheMissTokens)
		out.ByModel[k] = &cp
	}
	r.mu.Unlock()
	if n > 0 {
		sorted := samples[:n]
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		var sum int64
		for _, v := range sorted {
			sum += v
		}
		out.LatencyAvg = sum / int64(n)
		out.LatencyP50 = sorted[n/2]
		out.LatencyP95 = sorted[int(float64(n)*0.95)]
	}
	if elapsed := time.Since(out.Since); elapsed > 0 {
		out.RPM = float64(out.Total) / elapsed.Minutes()
	}
	if den := out.CacheHitTokens + out.CacheMissTokens; den > 0 {
		out.CacheHitRate = math.Round(float64(out.CacheHitTokens)/float64(den)*1000) / 10
	}
	return out
}

// Reset 清零指标（不清归档）。
//
// 同时写入重置时间标记：错误分布与最近请求重启时会从归档重放，没有这个标记
// 已重置的错误会在下次重启后又冒出来。
func (r *Recorder) Reset() {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	r.metrics = Metrics{Since: time.Now(), ByStatus: map[int]int64{}, ByProtocol: map[string]int64{}, ByModel: map[string]*ModelMetric{}}
	r.errorTotal = 0
	r.errorKinds = map[string]int64{}
	r.errorStatus = map[int]int64{}
	r.errorGroups = map[string]*errorBucket{}
	r.latencyNext, r.latencyCount = 0, 0
	r.ring = make([]Event, r.cfg.RingSize)
	r.next, r.filled = 0, false
	r.mu.Unlock()
	r.writeResetMarker(now)
}

// ErrorStats 返回错误分布快照（按失败次数降序取前 top 条，top<=0 = 全部）。
//
// 口径：保留期归档内的失败（重启后由归档重放恢复，Reset 之前的失败不算）。
// 总失败数用独立的 errorTotal 而不是 metrics.Failure——后者只统计本次进程，
// 重启后从归档恢复的错误分布不能被它拉回 0。
func (r *Recorder) ErrorStats(top int) ErrorSnapshot {
	out := ErrorSnapshot{
		ByKind:   map[string]int64{},
		ByStatus: map[int]int64{},
		Top:      []ErrorBucket{},
	}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out.TotalFailures = r.errorTotal
	out.Distinct = len(r.errorGroups)
	out.ByKind = copyMapStr(r.errorKinds)
	out.ByStatus = copyMapInt(r.errorStatus)
	out.Top = make([]ErrorBucket, 0, len(r.errorGroups))
	for _, b := range r.errorGroups {
		models := make([]ErrorModelCount, 0, len(b.models))
		for name, n := range b.models {
			models = append(models, ErrorModelCount{Model: name, Count: n})
		}
		sort.Slice(models, func(i, j int) bool {
			if models[i].Count != models[j].Count {
				return models[i].Count > models[j].Count
			}
			return models[i].Model < models[j].Model
		})
		out.Top = append(out.Top, ErrorBucket{
			Kind: b.kind, Template: b.template, Count: b.count,
			FirstSeen: b.first, LastSeen: b.last, Models: models,
			Sample: b.sample, LastRequestID: b.lastRequestID,
		})
	}
	sort.Slice(out.Top, func(i, j int) bool {
		if out.Top[i].Count != out.Top[j].Count {
			return out.Top[i].Count > out.Top[j].Count
		}
		if !out.Top[i].LastSeen.Equal(out.Top[j].LastSeen) {
			return out.Top[i].LastSeen.After(out.Top[j].LastSeen)
		}
		if out.Top[i].Kind != out.Top[j].Kind {
			return out.Top[i].Kind < out.Top[j].Kind
		}
		return out.Top[i].Template < out.Top[j].Template
	})
	if top > 0 && len(out.Top) > top {
		out.Top = out.Top[:top]
	}
	return out
}

// recordErrorLocked 把一次失败请求计进错误分布（调用方已持 r.mu）。
func (r *Recorder) recordErrorLocked(ev Event) {
	r.errorTotal++
	kind := strings.TrimSpace(ev.ErrorKind)
	if kind == "" {
		if ev.Status > 0 {
			kind = fmt.Sprintf("http_%d", ev.Status)
		} else {
			kind = "error"
		}
	}
	tmpl := normalizeErrorText(ev.Error)
	if tmpl == "" {
		if ev.Status > 0 {
			tmpl = fmt.Sprintf("HTTP %d（无错误文案）", ev.Status)
		} else {
			tmpl = "（无错误文案）"
		}
	}
	if r.errorKinds == nil {
		r.errorKinds = map[string]int64{}
	}
	if r.errorStatus == nil {
		r.errorStatus = map[int]int64{}
	}
	if r.errorGroups == nil {
		r.errorGroups = map[string]*errorBucket{}
	}
	r.errorKinds[kind]++
	if ev.Status > 0 {
		r.errorStatus[ev.Status]++
	}
	key := kind + "\x00" + tmpl
	b := r.errorGroups[key]
	if b == nil {
		if len(r.errorGroups) >= maxErrorGroups {
			key = kind + "\x00" + errorOverflowTemplate
			tmpl = errorOverflowTemplate
			b = r.errorGroups[key]
		}
		if b == nil {
			b = &errorBucket{kind: kind, template: tmpl, first: ev.Time, models: map[string]int64{}}
			r.errorGroups[key] = b
		}
	}
	b.count++
	if b.first.IsZero() || ev.Time.Before(b.first) {
		b.first = ev.Time
	}
	if b.last.IsZero() || ev.Time.After(b.last) {
		b.last = ev.Time
	}
	if ev.Model != "" {
		b.models[ev.Model]++
	}
	// Sample 保留完整原文：面板可复制去检索/提 issue；请求明细里也还能查到。
	b.sample = ev.Error
	if ev.ID != "" {
		b.lastRequestID = ev.ID
	}
}

var (
	reErrorUUID = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	// 只抹掉明确的随机 ID 前缀；raccoon-* 是模型名，绝不能当 ID 抹掉。
	reErrorPrefixedID = regexp.MustCompile(`(?i)\b(chatcmpl|resp|msg)-[0-9a-z]{4,}\b`)
	reErrorLongDigits = regexp.MustCompile(`\b\d{8,}\b`)
	reErrorLongToken  = regexp.MustCompile(`\b[0-9A-Za-z]{16,}\b`)
)

// normalizeErrorText 把错误原文归一成聚合模板。
//
// 只抹掉随机标识（uuid、request id、长数字时间戳、长随机串），保留模型名、
// 错误码、参数区间、中文文案等定位信息；连续空白压成单空格，按 rune 截断，
// 避免上游原文过长把面板 payload 撑爆。
func normalizeErrorText(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	s = reErrorUUID.ReplaceAllString(s, "<id>")
	s = reErrorPrefixedID.ReplaceAllString(s, "$1-<id>")
	s = reErrorLongDigits.ReplaceAllString(s, "<id>")
	s = reErrorLongToken.ReplaceAllString(s, "<id>")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxErrorTemplateRunes {
		s = string(runes[:maxErrorTemplateRunes]) + "…"
	}
	return s
}

// cacheRate 返回缓存命中率（百分比保留 1 位）；没有观测数据时为 0。
func cacheRate(hit, miss int64) float64 {
	den := hit + miss
	if den <= 0 {
		return 0
	}
	return math.Round(float64(hit)/float64(den)*1000) / 10
}

// ---------------------------------------------------------------------------
// 归档

// archive 把事件追加到当天的 JSONL。
//
// 失败静默：归档是辅助能力，写不进去（磁盘满/只读挂载）不该影响请求本身。
func (r *Recorder) archive(ev Event) {
	if r == nil || r.cfg.ArchiveDir == "" {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	day := ev.Time.Format("2006-01-02")
	if r.dayFile != day {
		if r.dayHandle != nil {
			_ = r.dayHandle.Close()
			r.dayHandle = nil
		}
		if err := os.MkdirAll(r.cfg.ArchiveDir, 0o700); err != nil {
			return
		}
		path := filepath.Join(r.cfg.ArchiveDir, fmt.Sprintf("requests-%s.jsonl", day))
		f, ferr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if ferr != nil {
			return
		}
		r.dayHandle, r.dayFile = f, day
		r.pruneLocked()
	}
	if r.dayHandle != nil {
		_, _ = r.dayHandle.Write(append(raw, '\n'))
	}
}

// pruneLocked 清理过期与超量归档（调用方已持 writeMu）。
func (r *Recorder) pruneLocked() {
	entries, err := os.ReadDir(r.cfg.ArchiveDir)
	if err != nil {
		return
	}
	type fileInfo struct {
		path string
		mod  time.Time
		size int64
	}
	files := make([]fileInfo, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "requests-") {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil {
			continue
		}
		files = append(files, fileInfo{filepath.Join(r.cfg.ArchiveDir, entry.Name()), info.ModTime(), info.Size()})
		total += info.Size()
	}
	cutoff := time.Now().Add(-time.Duration(r.cfg.RetentionDays) * 24 * time.Hour)
	for _, f := range files {
		if f.mod.Before(cutoff) {
			if err := os.Remove(f.path); err == nil {
				total -= f.size
			}
		}
	}
	maxBytes := int64(r.cfg.MaxMB) << 20
	if total <= maxBytes {
		return
	}
	// 超量：从最旧的开始删。
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
}

// ---------------------------------------------------------------------------
// 重启恢复（归档重放）

const errorResetFile = "error-reset.json"

type errorResetState struct {
	ResetAt time.Time `json:"reset_at"`
}

// restoreFromArchive 启动时从归档重放，重建错误分布与最近请求。
//
// 归档是每条事件发生时同步落盘的事实源，错误分布只是它的聚合视图。重放而不是
// 定期写聚合快照：快照会有写窗口（进程被 kill 就丢最后一段），且 sample 保留
// 完整上游原文，每次写整份文件在错误风暴时会放大磁盘 IO。模板归一化与分组
// 上限复用 recordErrorLocked，重启前后的口径保持一致。
func (r *Recorder) restoreFromArchive() {
	r.writeMu.Lock()
	r.pruneLocked()
	r.writeMu.Unlock()

	resetAt := readResetMarker(r.cfg.ArchiveDir)
	entries, err := os.ReadDir(r.cfg.ArchiveDir)
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "requests-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	var restored, failures int
	r.mu.Lock()
	for _, name := range names {
		f, ferr := os.Open(filepath.Join(r.cfg.ArchiveDir, name))
		if ferr != nil {
			continue
		}
		br := bufio.NewReaderSize(f, 256*1024)
		for {
			line, rerr := br.ReadBytes('\n')
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var ev Event
				// 坏行（半截写入 / 旧格式）跳过：一行解析失败不该让整份历史丢失。
				if json.Unmarshal(line, &ev) == nil && (resetAt.IsZero() || ev.Time.After(resetAt)) {
					if ev.Status >= 400 || ev.ErrorKind != "" {
						r.recordErrorLocked(ev)
						failures++
					}
					r.putRingLocked(ev)
					restored++
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = f.Close()
	}
	distinct := len(r.errorGroups)
	r.mu.Unlock()
	if restored > 0 {
		log.Printf("已从请求归档恢复：重放 %d 条事件（失败 %d 条 · %d 个错误模板）", restored, failures, distinct)
	}
}

func readResetMarker(dir string) time.Time {
	raw, err := os.ReadFile(filepath.Join(dir, errorResetFile))
	if err != nil {
		return time.Time{}
	}
	var st errorResetState
	if json.Unmarshal(raw, &st) != nil {
		return time.Time{}
	}
	return st.ResetAt
}

// writeResetMarker 记录重置时刻（原子写：.tmp → rename）。
//
// 用 reset 时刻而不是删归档：归档同时是请求记录的事实源，重置面板统计不该把
// 排障用的历史一起删掉。
func (r *Recorder) writeResetMarker(at time.Time) {
	if r == nil || r.cfg.ArchiveDir == "" {
		return
	}
	raw, err := json.Marshal(errorResetState{ResetAt: at})
	if err != nil {
		return
	}
	if err := os.MkdirAll(r.cfg.ArchiveDir, 0o700); err != nil {
		log.Printf("WARN: 写入错误统计重置标记失败: %v", err)
		return
	}
	tmp := filepath.Join(r.cfg.ArchiveDir, errorResetFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: 写入错误统计重置标记失败: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(r.cfg.ArchiveDir, errorResetFile)); err != nil {
		log.Printf("WARN: 写入错误统计重置标记失败: %v", err)
	}
}

// Close 关闭归档文件句柄。
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.dayHandle != nil {
		_ = r.dayHandle.Close()
		r.dayHandle = nil
	}
}

// ---------------------------------------------------------------------------
// 辅助

// NewRequestID 生成 req_<12 hex>。
func NewRequestID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req_%d", time.Now().UnixNano()%1e12)
	}
	return "req_" + hex.EncodeToString(b[:])
}

func copyMapInt(in map[int]int64) map[int]int64 {
	out := make(map[int]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyMapStr(in map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ClientInfo 报告是否记录来源（配置开关）。
func (r *Recorder) ClientInfo() bool {
	if r == nil {
		return false
	}
	return r.cfg.ClientInfo
}
