// Package pool 管理账号池：选号、在途上限、冷却、熔断、降权与状态持久化。
//
// 设计立场（与上游风控对齐）：
//
//   - **宁可漏判，不可误伤**。把参数错误判成额度不足，会让一个还能用的号白关
//     12 小时；把限流判成登录失效，连败几次就把号自动禁用了。所以「罚号」只在
//     证据明确时发生（见 upstream.Classify 的收窄判据）。
//   - **冷却不是禁用**。冷却只影响选号，账号仍然签到、续期、刷新余额；只有
//     人工禁用（Disabled）才真正退出池子。
//   - **状态要落盘**。重启后如果冷却/熔断状态全丢，一批刚被打满的号会立刻
//     重新投入使用，等于把风控窗口白送给上游。
package pool

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// ErrNoAccount 池里没有可用账号（全部冷却/禁用/不可用）。
var ErrNoAccount = errors.New("没有可用账号")

// ErrInsufficientCredits 池里有可用账号，但它们的已知余额都不足以支付本次请求。
//
// 与 ErrNoAccount 分开：这是「号都在，但都付不起」。调用方应按额度不足直接
// 返回 429，不能退回不限余额去试——已知付不起的号打上游必回 1000007，
// 除了让本次请求失败，还会把本来还能接小额请求的残值号逐个冷却掉。
var ErrInsufficientCredits = errors.New("账号余额不足以支付本次请求")

// ErrNoCapacity 池里有账号，但全部达到了在途上限。
//
// 与 ErrNoAccount 分开是因为处置完全不同：前者要等（几百毫秒后就有位置），
// 后者等也没用（号在冷却/被禁用）。实测上游单账号并发超过 10-12 会回
// 429 limiter_request_error，所以宁可在这里排队，也别把请求打进上游换一个
// 60 秒冷却回来。
var ErrNoCapacity = errors.New("所有账号都在途已满")

// Strategy 是选号策略。
type Strategy string

const (
	// StrategyRoundRobin 在可用账号间轮转（默认）：均匀摊平额度消耗。
	StrategyRoundRobin Strategy = "round_robin"
	// StrategyPriority 按 priority 升序（数值越小越优先），同优先级内轮转。
	StrategyPriority Strategy = "priority"
	// StrategyWeighted 按权重随机：闲置越久权重越高（见 idle_weight_per_hour），
	// 冷却恢复的号会被优先补偿。
	StrategyWeighted Strategy = "weighted_random"
	// StrategyLeastInflight 优先选在途最少的号：慢请求场景下吞吐最好。
	StrategyLeastInflight Strategy = "least_inflight"
)

// ParseStrategy 校验策略名。
func ParseStrategy(raw string) (Strategy, error) {
	switch Strategy(strings.ToLower(strings.TrimSpace(raw))) {
	case "", StrategyRoundRobin:
		return StrategyRoundRobin, nil
	case StrategyPriority:
		return StrategyPriority, nil
	case StrategyWeighted, "weighted", "random":
		return StrategyWeighted, nil
	case StrategyLeastInflight, "least":
		return StrategyLeastInflight, nil
	}
	return StrategyRoundRobin, fmt.Errorf("未知选号策略 %q（可选 round_robin/priority/weighted_random/least_inflight）", raw)
}

// Config 是池的运行参数（main 从 config 注入，面板可热改一部分）。
type Config struct {
	Strategy Strategy
	// MaxInFlight 是单账号 v1（非流式）在途软上限；<=0 取默认 10。
	// 与 v2 分开计数（V1InFlight / V2InFlight 各算各的槽，互不挤占）：
	// v1 非流式不是 200109 风控面，且大部分流量是 v1（2026-12-17 用户决定，
	// 单号设为 10）；流式（v2）的并发上限见 V2MaxInFlight。
	MaxInFlight   int
	BreakerThresh int           // 连续失败达到该值触发熔断
	BreakerCool   time.Duration // 熔断初始冷却
	BreakerMax    time.Duration // 熔断冷却封顶（连续熔断指数放大）
	DegradeThresh int           // 连续失败达到该值开始降权
	DegradeCool   time.Duration // 降权持续时长
	SoftRateBase  time.Duration // 429 软冷却基数
	SoftRateMax   time.Duration // 软冷却封顶
	PlanCool      time.Duration // 额度不足冷却（0 = 到次日 04:00）
	IdleWeightPer time.Duration // 每闲置多久权重 +1
	IdleWeightMax float64       // 权重上限
	// V2TokensPerMin 是单账号 v2（流式）token 预算（每分钟）；0 = 关闭。
	//
	// 依据：200109 账号级风控锁与单号 v2 吞吐强相关（2026-12-16 线上实测，
	// 详见 budget.go）。预算只影响选号，不罚号、不冷却。
	V2TokensPerMin int64
	// V2BudgetReject 决定「全池预算都耗尽」时怎么办：
	// true = 直接拒绝（对外 429，让调用方退避）；false = 软回退，选剩余预算
	// 最多的号继续服务（宁慢不拒，但预算就压不住了）。
	V2BudgetReject bool
	// V2MaxInFlight 单账号 v2（流式）并发上限；<=0 取默认 2。
	//
	// 只在 v2 面生效，与 v1 的 MaxInFlight 分开计数（V1InFlight/V2InFlight 各占
	// 各的槽）：200109 看的是调用模式，「多会话同时打一个号」本身就是特征之一
	// （官方客户端是一个用户一段对话）。默认 2 是在不排长队的前提下尽量压低
	// 同号并发；要最严可设 1。
	V2MaxInFlight int
	StateFile     string
}

// Entry 是对外（面板）的账号视图。
type Entry struct {
	UID           string `json:"uid"`
	Nickname      string `json:"nickname"`
	Disabled      bool   `json:"disabled"`
	Paused        bool   `json:"paused"`
	CooldownUntil int64  `json:"cooldown_until"` // unix 秒；0 = 不在冷却
	CooldownKind  string `json:"cooldown_kind,omitempty"`
	CooldownNote  string `json:"cooldown_note,omitempty"`
	BreakerUntil  int64  `json:"breaker_until"`
	DegradeUntil  int64  `json:"degrade_until"`
	FailCount     int    `json:"fail_count"`
	InFlight      int    `json:"in_flight"`
	V1InFlight    int    `json:"v1_in_flight,omitempty"`
	V2InFlight    int    `json:"v2_in_flight,omitempty"`
	Credits       int64  `json:"credits"`
	CreditAt      string `json:"credit_at,omitempty"`
	CheckedIn     string `json:"checked_in"`
	LastError     string `json:"last_error,omitempty"`
	LastUsed      int64  `json:"last_used"`
	LastSuccess   int64  `json:"last_success"`
	Total         int64  `json:"total"`
	Success       int64  `json:"success"`
	Fail          int64  `json:"fail"`
	AvgLatencyMS  int64  `json:"avg_latency_ms"`
	// DailyRequests / DailyTokens 是当天该号成功服务的请求数与 token（流式
	// 调度三级排序的后两级；跨天自动归零）。
	DailyRequests int64   `json:"daily_requests,omitempty"`
	DailyTokens   int64   `json:"daily_tokens,omitempty"`
	SessionDead   int     `json:"session_dead"`
	Weight        float64 `json:"weight"`
	ExpiresAt     int64   `json:"expires_at"`
	ImportedAt    string  `json:"imported_at,omitempty"`
	FilePath      string  `json:"file,omitempty"`
	HasRefresh    bool    `json:"has_refresh"`
	// DeviceBound 是上游可信设备绑定态：bound / unbound / ""（还没查过）。
	// 只有 bound 的号才会拿到每日积分，是「签到一直没分」的唯一解释。
	DeviceBound string `json:"device_bound,omitempty"`
	// HasPassword / HasPhone 告诉面板这个号能不能走密码重登自动续期。
	// Phone 是账号手机号（面板用来替代重名率高、没有区分度的昵称做识别与搜索；
	// 密码仍只暴露布尔，不回显）。
	HasPassword bool   `json:"has_password"`
	HasPhone    bool   `json:"has_phone"`
	Phone       string `json:"phone,omitempty"`
	// Paid / PaidUntil 是会员权益快照：面板按它区分「付费 / 普号」并支持筛选。
	Paid         bool   `json:"paid"`
	PaidUntil    string `json:"paid_until,omitempty"`
	AutoDisabled bool   `json:"auto_disabled,omitempty"`
	Realm        string `json:"realm"`
}

// Counts 是池的汇总计数（/status 与面板总览）。
type Counts struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Cooling   int `json:"cooling"`
	Disabled  int `json:"disabled"`
	InFlight  int `json:"in_flight"`
	Available int `json:"available"`
}

// Pool 是并发安全的账号池。
type Pool struct {
	mu     sync.RWMutex
	cfg    Config
	auths  map[string]*auth.Auth
	order  []string // 稳定顺序（按导入顺序），决定轮转起点
	states map[string]*State
	cursor int

	dirtyMu sync.Mutex
	dirty   bool

	// v2 是单账号 v2 token 预算的令牌桶（不落盘：重启后各号从满桶开始，
	// 预算限制的是持续速率，重启不该让一个号立刻又能打满一分钟）。
	v2           map[string]*v2Bucket
	v2Overdrafts int64
	v2Rejections int64

	// hookMu/onChange 是账号集合变化回调（Add/Remove/SyncToDir 之后、池锁外调用）。
	// 用途：本地多 IP 出口要按最新账号集合分配 IP，不然新号拿不到出口（或落在
	// 已经删除的号占过的槽上）。hookMu 把通知串行化，避免并发变更的回调乱序。
	hookMu   sync.RWMutex
	onChange func([]string)
}

// New 建池。
func New(cfg Config) *Pool {
	cfg = normalizeConfig(cfg)
	return &Pool{
		cfg:    cfg,
		auths:  map[string]*auth.Auth{},
		states: map[string]*State{},
		v2:     map[string]*v2Bucket{},
	}
}

// normalizeConfig 补齐默认值（非正值一律回落，不报错——参数写错不该让服务起不来）。
func normalizeConfig(cfg Config) Config {
	if cfg.Strategy == "" {
		cfg.Strategy = StrategyRoundRobin
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 10
	}
	if cfg.BreakerThresh <= 0 {
		cfg.BreakerThresh = 3
	}
	if cfg.BreakerCool <= 0 {
		cfg.BreakerCool = 10 * time.Minute
	}
	if cfg.BreakerMax <= 0 {
		cfg.BreakerMax = 2 * time.Hour
	}
	if cfg.DegradeThresh <= 0 {
		cfg.DegradeThresh = 5
	}
	if cfg.DegradeCool <= 0 {
		cfg.DegradeCool = 10 * time.Minute
	}
	// 429 的恢复是秒级的（2026-10-30 实测：被判「第 7 级退避、冷却 1.1h」的
	// 账号直接打上游，两个出口 IP 各 2 个请求全部 200）。基数定 15s 让一次
	// 瞬时过载只损失一个回合，封顶 5min 兜住「某个号真的被限」的情况——
	// 原来的 60s 起、2h 封顶会把一次抖动锁成半天的容量黑洞。
	if cfg.SoftRateBase <= 0 {
		cfg.SoftRateBase = 15 * time.Second
	}
	if cfg.SoftRateMax <= 0 {
		cfg.SoftRateMax = 5 * time.Minute
	}
	if cfg.IdleWeightPer <= 0 {
		cfg.IdleWeightPer = 30 * time.Minute
	}
	if cfg.IdleWeightMax <= 0 {
		cfg.IdleWeightMax = 5
	}
	if cfg.V2MaxInFlight <= 0 {
		cfg.V2MaxInFlight = 2
	}
	return cfg
}

// Config 返回当前参数快照。
func (p *Pool) Config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

// Configure 热更新参数（面板保存配置后调用）。
func (p *Pool) Configure(fn func(*Config)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(&p.cfg)
	p.cfg = normalizeConfig(p.cfg)
}

// SetChangeHook 注册账号集合变化回调（形参是变化后的全部 uid 快照）。
//
// 回调在池锁外执行，但被 hookMu 串行化：两次并发变更若以相反顺序到达回调，
// 较旧的 uid 列表后到会把新账号刚拿到的出口绑定抹掉。
func (p *Pool) SetChangeHook(fn func([]string)) {
	p.hookMu.Lock()
	p.onChange = fn
	p.hookMu.Unlock()
}

func (p *Pool) notifyChange() {
	p.hookMu.Lock()
	defer p.hookMu.Unlock()
	if p.onChange == nil {
		return
	}
	p.onChange(p.UIDs())
}

// SyncToDir 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）。
//
// 状态保留是刻意的：用户把账号文件挪走再挪回来，冷却/统计不该重置——
// 否则「摘出去避风头再放回」就成了绕过冷却的后门。
func (p *Pool) SyncToDir(auths []*auth.Auth) (added, removed int) {
	added, removed = p.syncToDir(auths)
	p.notifyChange()
	return added, removed
}

// syncToDir 是 SyncToDir 的实现（池锁内完成；回调由外层在锁外触发）。
func (p *Pool) syncToDir(auths []*auth.Auth) (added, removed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, a := range auths {
		if a == nil || a.UID == "" {
			continue
		}
		seen[a.UID] = true
		if _, exists := p.auths[a.UID]; !exists {
			p.auths[a.UID] = a
			p.order = append(p.order, a.UID)
			added++
			if p.states[a.UID] == nil {
				p.states[a.UID] = newState(a)
			}
		} else {
			// 已存在：保留状态，换用最新的凭证对象（目录重载后 token 可能更新）。
			p.auths[a.UID] = a
			if st := p.states[a.UID]; st != nil {
				st.Nickname = a.Snapshot().Nickname
			}
		}
	}
	for uid := range p.auths {
		if !seen[uid] {
			delete(p.auths, uid)
			removed++
		}
	}
	if removed > 0 {
		kept := p.order[:0]
		for _, uid := range p.order {
			if _, ok := p.auths[uid]; ok {
				kept = append(kept, uid)
			}
		}
		p.order = kept
	}
	p.markDirtyLocked()
	return added, removed
}

// Add 加入一个账号（面板导入成功后调用）。
func (p *Pool) Add(a *auth.Auth) {
	if p.add(a) {
		p.notifyChange()
	}
}

// add 是 Add 的实现；返回账号是否实际进入（或刷新了）池子。
func (p *Pool) add(a *auth.Auth) bool {
	if a == nil || a.UID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.auths[a.UID]; !exists {
		p.order = append(p.order, a.UID)
	}
	p.auths[a.UID] = a
	if p.states[a.UID] == nil {
		p.states[a.UID] = newState(a)
	} else {
		// 重新导入同一个号：清掉「登录态失效」标记（用户显然刚重新登录过），
		// 但保留额度冷却——重新登录不会让上游的额度恢复。
		st := p.states[a.UID]
		st.SessionDead = 0
		st.AutoDisabled = false
		st.Disabled = false
		st.LastError = ""
		if st.CooldownKind == "session_dead" {
			st.CooldownUntil = 0
			st.CooldownKind = ""
		}
	}
	p.markDirtyLocked()
	return true
}

// Remove 从池里移除账号（不删文件）。
func (p *Pool) Remove(uid string) {
	p.remove(uid)
	p.notifyChange()
}

// remove 是 Remove 的实现（池锁内完成；回调由外层在锁外触发）。
func (p *Pool) remove(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.auths, uid)
	kept := p.order[:0]
	for _, id := range p.order {
		if id != uid {
			kept = append(kept, id)
		}
	}
	p.order = kept
	p.markDirtyLocked()
}

// AuthByUID 取凭证对象。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.auths[uid]
}

// FirstAvailable 取一个「不冷却、不禁用」的账号（不占用在途），用于拉目录/查余额
// 这类一次性动作。没有可用号时返回 nil。
func (p *Pool) FirstAvailable() *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, uid := range p.order {
		if p.availableLocked(uid, now, false) {
			return p.auths[uid]
		}
	}
	return nil
}

// availableLocked 判断账号当前是否可承接新请求（不看在途）。
//
// allowRiskLock 表示本次选号是否允许「风控冷却中（risk_lock）」的号参选。
// 风控锁（risk_lock / 200109）只锁流式：实测 200109 只出现在
// /llm/v2/chat/completions（2026-12-15/16 两天 487 次全部 stream=true），同账号
// 的非流式 chat 走 /llm/v1 照常 200 且不扣积分；把整号踢出选号等于白丢还能用的
// 非流式容量（2026-12-16 用户决定）。所以：
//   - risk_lock 冷却只把号从流式（v2）与生图（同样打 /llm/v2 网关，没有证据
//     表明它像 v1 那样豁免 200109）的候选里摘掉；
//   - 只有「允许风控号」（v1 非流式 chat）的选号放它参选；该号在非流式上也
//     撞过 200109（RiskLockAll）时整号退出；
//   - 其它冷却（plan_limit/soft_rate/gateway/熔断…）不分通道，照旧全挡。
func (p *Pool) availableLocked(uid string, now time.Time, allowRiskLock bool) bool {
	a := p.auths[uid]
	st := p.states[uid]
	if a == nil || st == nil {
		return false
	}
	if st.Disabled || st.Paused {
		return false
	}
	ts := now.Unix()
	if st.BreakerUntil > ts {
		return false
	}
	if st.CooldownUntil > ts {
		if !allowRiskLock || st.CooldownKind != "risk_lock" || st.RiskLockAll {
			return false
		}
	}
	return true
}

// Lease 是一次选号的租约：调用方必须在请求结束时 Release，否则在途计数会泄漏，
// 该账号会在 max_in_flight 次之后永久不可用。
type Lease struct {
	UID     string
	Started time.Time
	pool    *Pool
	once    sync.Once
	// need 是选号时传入的余额下限（预估消耗/流式门槛），Release 时用于把
	// plan_limit 学到的「付不起的门槛」记成 PlanCap；0 表示不限额（x0）。
	need int64
	// v2 表示这次选号走 v2（流式）通道：排除风控冷却号、占 v2 并发槽、
	// 按流式三级排序；释放时也按它归还 V2InFlight。
	v2 bool
	// v2Budget 表示这次选号判定并扣减 v2 token 预算。只有客户端流式请求
	// 才为 true；非流式改走上游流式（nonstream_via_stream）也打 v2 流式面，
	// 但预算只针对流式——不判定、不拒绝、不扣减。
	v2Budget bool
	// overBudget 表示这是「全池 v2 预算耗尽后」的软回退放行。
	overBudget bool
	// served 表示这次租约真实服务完了一次请求（调用方在成功收尾前调
	// NoteUsage 置位）：只有这种才进当天请求数/token 统计。重试前主动
	// ReleaseSuccess 的「假成功」不计，否则一次重试能虚增当天调用数。
	served bool
	// tokens 是本次真实用量（当天统计用，NoteUsage 写入）。
	tokens int64
}

// Auth 返回租约对应的凭证。
func (l *Lease) Auth() *auth.Auth {
	if l == nil || l.pool == nil {
		return nil
	}
	return l.pool.AuthByUID(l.UID)
}

// PickUID 选指定的账号（会话粘性用）。账号不可用时返回 ErrNoAccount，
// 已知余额不足以支付 minCredits 时返回 ErrInsufficientCredits，
// 由调用方决定是回退到普通选号还是换号。
func (p *Pool) PickUID(uid string, minCredits int64) (*Lease, error) {
	return p.pickUID(uid, minCredits, false, false)
}

// PickUIDV2 与 PickUID 相同，但走 v2（流式）面并按 v2 token 预算判定：
// 本分钟预算已用尽时返回 ErrV2Budget（调用方应回退到普通选号，保留粘性
// 映射——号没坏，只是这一分钟不该再往 v2 打流量）。
func (p *Pool) PickUIDV2(uid string, minCredits int64) (*Lease, error) {
	return p.pickUID(uid, minCredits, true, true)
}

// PickUIDV2NoBudget 与 PickUIDV2 相同（排除风控冷却号、占 v2 并发槽、流式
// 三级排序），但不判定 v2 token 预算。用于非流式改走上游流式
// （nonstream_via_stream）：它打的是同一个 v2 流式面，但 v2 预算只针对
// 流式请求，非流式不该被预算拒绝、也不该扣预算把流式挤掉。
func (p *Pool) PickUIDV2NoBudget(uid string, minCredits int64) (*Lease, error) {
	return p.pickUID(uid, minCredits, true, false)
}

func (p *Pool) pickUID(uid string, minCredits int64, v2, budget bool) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	// v1（v2=false）非流式 chat 不受风控冷却限制；v2 流式仍排除风控冷却中的号。
	if !p.availableLocked(uid, now, !v2) {
		return nil, ErrNoAccount
	}
	st := p.states[uid]
	if !p.affordLocked(st, minCredits) {
		return nil, ErrInsufficientCredits
	}
	if budget && p.v2EnabledLocked() && p.v2AvailLocked(uid, now) <= 0 {
		return nil, ErrV2Budget
	}
	// 在途上限按通道分开算：v2 看 V2InFlight（200109 面），v1 看 V1InFlight，
	// 互不占槽。粘性指向的号已排满本通道槽位时交回普通选号（号没坏，只是
	// 这一会儿不该再往它身上叠请求）：返回 ErrNoCapacity 让调用方走对应
	// PickWaitV2 / PickWait 的排队/分流逻辑，而不是把粘性映射删掉。
	if v2 && p.cfg.V2MaxInFlight > 0 && st.V2InFlight >= p.cfg.V2MaxInFlight {
		return nil, ErrNoCapacity
	}
	if !v2 && p.cfg.MaxInFlight > 0 && st.V1InFlight >= p.cfg.MaxInFlight {
		return nil, ErrNoCapacity
	}
	st.InFlight++
	if v2 {
		st.V2InFlight++
	} else {
		st.V1InFlight++
	}
	st.LastUsed = now.Unix()
	return &Lease{UID: uid, Started: now, pool: p, need: minCredits, v2: v2, v2Budget: budget}, nil
}

// Pick 选一个可用账号并占用一个在途名额。
//
// exclude 是本次请求已经失败过的 uid（换号重试时排除，避免在同一个号上打转）。
// minCredits > 0 时跳过已知余额不足的号；若可用账号全被余额过滤排除，
// 返回 ErrInsufficientCredits（不是 ErrNoAccount）。
func (p *Pool) Pick(exclude map[string]bool, minCredits int64) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickLocked(exclude, minCredits, false, false, true, false)
}

// PickV2 与 Pick 相同，但走 v2（流式）面并额外按 v2 token 预算过滤：
// 本分钟已打满的号跳过，溢出到还有预算的号；全池都打满时按 V2BudgetReject
// 决定拒绝还是软回退。
func (p *Pool) PickV2(exclude map[string]bool, minCredits int64) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickLocked(exclude, minCredits, false, true, false, true)
}

// PickWait 与 Pick 相同，但「全部账号在途已满」时最多等 wait 再软回退。
//
// 这段时间不是空转：等的是别的请求结束、把在途名额还回来。
// ctx 取消立刻返回（客户端断开时不要继续占位）。
func (p *Pool) PickWait(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration) (*Lease, error) {
	return p.pickWait(ctx, exclude, minCredits, wait, false, true, false)
}

// PickWaitV2 与 PickWait 相同，但走 v2 预算过滤。
//
// 预算耗尽（ErrV2Budget）不等待：预算按秒回填，等 2 秒只够补几百 token，
// 而一次请求就是几万——等待只会让调用方白等再拿到同一个 429。
func (p *Pool) PickWaitV2(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration) (*Lease, error) {
	return p.pickWait(ctx, exclude, minCredits, wait, true, false, true)
}

// PickWaitV2NoBudget 与 PickWaitV2 相同（v2 流式面、v2 并发上限），但不判定
// v2 token 预算（见 PickUIDV2NoBudget）。
func (p *Pool) PickWaitV2NoBudget(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration) (*Lease, error) {
	return p.pickWait(ctx, exclude, minCredits, wait, true, false, false)
}

// PickWaitSkipRiskLocked 与 PickWait 相同（不占 v2 预算），但风控冷却中的号
// 也不参选：生图虽然也是非流式，但打的是 /llm/v2 网关（与流式同一个 v2 面），
// 没有证据表明它像 v1 非流式 chat 那样豁免 200109，所以不享受放行。
func (p *Pool) PickWaitSkipRiskLocked(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration) (*Lease, error) {
	return p.pickWait(ctx, exclude, minCredits, wait, false, false, false)
}

func (p *Pool) pickWait(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration, v2, allowRiskLock, budget bool) (*Lease, error) {
	if wait <= 0 {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pickLocked(exclude, minCredits, false, v2, allowRiskLock, budget)
	}
	deadline := time.Now().Add(wait)
	for {
		p.mu.Lock()
		lease, err := p.pickLocked(exclude, minCredits, true, v2, allowRiskLock, budget)
		p.mu.Unlock()
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, ErrNoCapacity) {
			return nil, err
		}
		if time.Now().After(deadline) {
			// 等不到了：按老行为软回退（多排一个），宁可慢也别拒。
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.pickLocked(exclude, minCredits, false, v2, allowRiskLock, budget)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

// pickLocked 是选号的真实实现（调用方持锁）。
//
// requireUnder=true 时，所有账号都在途满会返回 ErrNoCapacity，由 PickWait 决定等不等。
// v2=true 时走 v2 流式面（流式排序、v2 并发上限、V2InFlight 计数）。
// budget=true 时额外按 v2 token 预算过滤候选（见 budget.go）；只有客户端流式
// 请求该为 true，非流式改走上游流式只占 v2 面、不受预算限制。
// allowRiskLock=true 允许风控冷却中（risk_lock）的号参选（仅 v1 非流式 chat）。
func (p *Pool) pickLocked(exclude map[string]bool, minCredits int64, requireUnder bool, v2, allowRiskLock, budget bool) (*Lease, error) {
	now := time.Now()
	candidates := make([]string, 0, len(p.order))
	inflight := map[string]int{}
	skippedCredits := false
	for _, uid := range p.order {
		if exclude != nil && exclude[uid] {
			continue
		}
		if !p.availableLocked(uid, now, allowRiskLock) {
			continue
		}
		st := p.states[uid]
		// 已知余额（刷新过余额，或余额为正）低于本次预估消耗的号先跳过：
		// 大请求不再落到只剩几十分的号上撞 1000007。从没刷过余额的号
		// （Credits=0 且无 CreditAt）视为未知，不因过滤被排除。
		if !p.affordLocked(st, minCredits) {
			skippedCredits = true
			continue
		}
		inflight[uid] = st.InFlight
		candidates = append(candidates, uid)
	}
	if len(candidates) == 0 {
		if skippedCredits {
			return nil, ErrInsufficientCredits
		}
		return nil, ErrNoAccount
	}
	// v2 预算：本分钟已经打满的号退出候选，流量溢出到还有预算的号。
	// 预算只影响选号，不罚号、不冷却——它挡的是「这一分钟别再给风控喂流量」。
	overBudget := false
	if budget && p.v2EnabledLocked() {
		eligible := candidates[:0]
		for _, uid := range candidates {
			if p.v2AvailLocked(uid, now) > 0 {
				eligible = append(eligible, uid)
			}
		}
		switch {
		case len(eligible) > 0:
			candidates = eligible
		case p.cfg.V2BudgetReject:
			p.v2Rejections++
			return nil, ErrV2Budget
		default:
			// 软回退：全池预算都打满了仍然放行，候选保持**全部账号**，由正常
			// 策略在多号间摊开。不能把候选砍成「剩余预算最多的那一个」——
			// 预算打满时溢出流量是持续的，全砸到同一个号上等于自己造出一个
			// 高吞吐靶子，比不设预算还危险（部署后第一版踩过）。
			p.v2Overdrafts++
			overBudget = true
		}
	}
	// 在途上限按通道分开算，互不挤占：
	//   - v2（流式面）：看 V2InFlight 对 V2MaxInFlight。流式是 200109 的命中面，
	//     「多会话同时对同一账号发请求」是已知风控特征（见 V2MaxInFlight 注释）；
	//     全池 v2 槽位都满时 requireUnder 的调用方（PickWaitV2）等 QueueWait，
	//     等不到再软回退（多排一个，不直接拒）。
	//   - v1（非流式面 + 生图）：看 V1InFlight 对 MaxInFlight（默认 10）。
	//     v1 的非流式成功不碰 200109，且大部分流量是 v1，按 10 放开吞吐；
	//     v2 租约不占 v1 的名额，反之亦然。
	if v2 && p.cfg.V2MaxInFlight > 0 {
		v2Under := candidates[:0]
		for _, uid := range candidates {
			if p.states[uid].V2InFlight < p.cfg.V2MaxInFlight {
				v2Under = append(v2Under, uid)
			}
		}
		if len(v2Under) > 0 {
			candidates = v2Under
		} else if requireUnder {
			return nil, ErrNoCapacity
		}
	}
	if !v2 && p.cfg.MaxInFlight > 0 {
		// 这里是**软**上限：全都满了还是挑一个（多排一个总比直接拒好）。
		// 硬性等待在 PickWait 里做。
		under := candidates[:0]
		for _, uid := range candidates {
			if p.states[uid].V1InFlight < p.cfg.MaxInFlight {
				under = append(under, uid)
			}
		}
		if len(under) > 0 {
			candidates = under
		} else if requireUnder {
			return nil, ErrNoCapacity
		}
	}

	var chosen string
	if v2 {
		// 流式（v2）专用三级排序：在途并发最少 → 当天调用次数最少 → 当天
		// token 最少，仍相同则轮转。前两级把流量摊给最闲、当天最省着用的号，
		// 各级都直接对应 200109 风控看到的单号吞吐/频率特征。
		chosen = p.pickStreamBalanced(candidates, inflight, now)
	} else {
		switch p.cfg.Strategy {
		case StrategyPriority:
			chosen = p.pickPriority(candidates)
		case StrategyWeighted:
			chosen = p.pickWeighted(candidates, now)
		case StrategyLeastInflight:
			chosen = p.pickLeastInflight(candidates, inflight)
		default:
			chosen = p.pickRoundRobin(candidates)
		}
	}
	st := p.states[chosen]
	st.InFlight++
	if v2 {
		st.V2InFlight++
	} else {
		st.V1InFlight++
	}
	st.LastUsed = now.Unix()
	return &Lease{UID: chosen, Started: now, pool: p, need: minCredits, v2: v2, v2Budget: budget, overBudget: overBudget}, nil
}

// pickStreamBalanced 流式（v2）选号：按字典序最小
// (在途并发, 当天调用次数, 当天 token 总量)，完全并列时走轮转。
// 调用方持锁；candidates 非空。
func (p *Pool) pickStreamBalanced(candidates []string, inflight map[string]int, now time.Time) string {
	first := candidates[0]
	st0 := p.states[first]
	ensureDayLocked(st0, now)
	best := [3]int64{int64(inflight[first]), st0.DailyRequests, st0.DailyTokens}
	tied := []string{first}
	for _, uid := range candidates[1:] {
		st := p.states[uid]
		ensureDayLocked(st, now)
		cur := [3]int64{int64(inflight[uid]), st.DailyRequests, st.DailyTokens}
		switch {
		case tupleLess(cur, best):
			best = cur
			tied = append(tied[:0], uid)
		case cur == best:
			tied = append(tied, uid)
		}
	}
	if len(tied) == 1 {
		return tied[0]
	}
	return p.pickRoundRobin(tied)
}

// tupleLess 返回 a 是否按字典序严格小于 b。
func tupleLess(a, b [3]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// affordLocked 报告已知余额能否覆盖本次请求下限（调用方持锁）。
//
// 余额未知（Credits=0 且无 CreditAt，从没刷过余额）不因过滤被排除：没有依据
// 判它付不起。PlanCap 是上游 1000007 教给我们的实际上限：若该号在需要 N 分
// 的请求上被拒，说明余额不足以支付 N，在余额刷新确认增长前，后续需求 >= N
// 的请求都跳过它，避免短冷却到期后又撞同一个错误、反复冷却。
func (p *Pool) affordLocked(st *State, minCredits int64) bool {
	if minCredits <= 0 {
		return true
	}
	if st == nil {
		return false
	}
	if st.Credits <= 0 && st.CreditAt == "" {
		return true
	}
	bal := st.Credits
	if st.PlanCap > 0 && st.PlanCap < bal {
		bal = st.PlanCap
	}
	return bal >= minCredits
}

// pickRoundRobin 从游标位置起找第一个候选，保证「每个号轮流用」而不是随机。
func (p *Pool) pickRoundRobin(candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	// 以 order 里的位置做游标扫描；候选是 order 的子集，所以扫一遍一定能命中。
	for i := 0; i < len(p.order); i++ {
		idx := (p.cursor + i) % len(p.order)
		uid := p.order[idx]
		for _, c := range candidates {
			if c == uid {
				p.cursor = (idx + 1) % len(p.order)
				return uid
			}
		}
	}
	return candidates[0]
}

// pickPriority 按 priority（存在 State.Priority）升序，同优先级内轮转。
func (p *Pool) pickPriority(candidates []string) string {
	best := candidates[0]
	for _, uid := range candidates[1:] {
		if p.states[uid].Priority < p.states[best].Priority {
			best = uid
		}
	}
	// 同优先级的多个号之间仍走轮转，避免总是打死第一个。
	same := candidates[:0]
	for _, uid := range candidates {
		if p.states[uid].Priority == p.states[best].Priority {
			same = append(same, uid)
		}
	}
	if len(same) > 1 {
		return p.pickRoundRobin(same)
	}
	return best
}

// pickWeighted 按「闲置补偿」权重随机。
func (p *Pool) pickWeighted(candidates []string, now time.Time) string {
	weights := make([]float64, len(candidates))
	var total float64
	for i, uid := range candidates {
		w := p.weightOf(p.states[uid], now)
		weights[i] = w
		total += w
	}
	if total <= 0 {
		return p.pickRoundRobin(candidates)
	}
	r := rand.Float64() * total
	for i, w := range weights {
		r -= w
		if r <= 0 {
			return candidates[i]
		}
	}
	return candidates[len(candidates)-1]
}

// pickLeastInflight 取在途最少的号（相同则轮转）。
func (p *Pool) pickLeastInflight(candidates []string, inflight map[string]int) string {
	least := inflight[candidates[0]]
	for _, uid := range candidates[1:] {
		if inflight[uid] < least {
			least = inflight[uid]
		}
	}
	tied := candidates[:0]
	for _, uid := range candidates {
		if inflight[uid] == least {
			tied = append(tied, uid)
		}
	}
	return p.pickRoundRobin(tied)
}

// weightOf 计算权重：基础 1.0 + 闲置时长补偿，上限 IdleWeightMax。
// 刚被冷却/熔断过的号闲置最久，权重最高，恢复后优先补偿。
func (p *Pool) weightOf(st *State, now time.Time) float64 {
	w := 1.0
	if st.LastUsed > 0 {
		idle := now.Sub(time.Unix(st.LastUsed, 0))
		if idle > 0 {
			w += float64(idle) / float64(p.cfg.IdleWeightPer)
		}
	} else {
		w += p.cfg.IdleWeightMax // 从未用过的号直接给满权重，尽快试水
	}
	if now.Unix() < st.DegradeUntil {
		w *= 0.2 // 降权期：仍可用，但明显靠后
	}
	if w > p.cfg.IdleWeightMax {
		w = p.cfg.IdleWeightMax
	}
	if w < 0.05 {
		w = 0.05
	}
	return w
}

// Release 结算一次请求。
//
// kind 是错误分类；nil 表示成功。latency 只用于面板统计。
// 这是**唯一**的埋点汇聚处：流式/非流式、成功/失败都走这里，两条口径不会漂移。
func (l *Lease) Release(kind *ErrKind, message string, latency time.Duration) {
	if l == nil || l.pool == nil {
		return
	}
	l.once.Do(func() {
		l.pool.release(l.UID, kind, message, latency, l.Started, l.need, l.v2, l.served, l.tokens)
	})
}

// NoteUsage 标记这次租约真实服务完一次请求，并记下用量（当天调度统计用）。
//
// 必须在成功收尾的 ReleaseSuccess 之前调用；重试循环里那些「先释放再换号/修
// 参数重试」的 ReleaseSuccess 不调它，所以不会被算成当天调用。
func (l *Lease) NoteUsage(tokens int64) {
	if l == nil {
		return
	}
	l.served = true
	if tokens > 0 {
		l.tokens += tokens
	}
}

// ReleaseSuccess 是 Release(nil) 的语义糖。
func (l *Lease) ReleaseSuccess(latency time.Duration) { l.Release(nil, "", latency) }

// ErrKind 是 pool 对 upstream.ErrKind 的最小依赖（避免循环 import）。
//
// upstream 不依赖 pool，pool 也不 import upstream；两者用这个别名在 main 里桥接。
type ErrKind = string

func (p *Pool) release(uid string, kind *ErrKind, message string, latency time.Duration, started time.Time, need int64, stream, served bool, tokens int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return
	}
	if st.InFlight > 0 {
		st.InFlight--
	}
	// 分通道在途计数只统计各自租约（stream=l.v2）：v2 减 V2InFlight、v1 减
	// V1InFlight，与 InFlight 一样在返回错误之前就归还，不能被下面的 early
	// return 漏掉。
	if stream {
		if st.V2InFlight > 0 {
			st.V2InFlight--
		}
	} else if st.V1InFlight > 0 {
		st.V1InFlight--
	}
	now := time.Now()
	// client / none / content_filter / context_length_exceeded 不是账号的问题：
	// 客户端传错参数（400）、请求内容命中敏感词审核、输入超过上下文上限，或无法
	// 归类的错误，只留 last_error 供排障，
	// **整条不进账号统计**——不计 Total/Fail/FailCount、不参与平均延迟、不触发降权。
	// 否则下游一个错参数就能把好号喂到 DegradeThresh，账号页的成功率也失去意义
	// （2026-11-02 线上：16 条 temperature 400 给 5 个号各记了失败，成功率被拖到
	// 21%-35%；2026-12-16 敏感词、上下文超限同理）。
	if kind != nil && (*kind == "client" || *kind == "none" || *kind == "content_filter" || *kind == "context_length_exceeded") {
		st.LastError = message
		p.markDirtyLocked()
		return
	}
	st.Total++
	// 滑动平均延迟（面板看趋势用；首次直接取样本）。
	if latency > 0 {
		ms := latency.Milliseconds()
		if st.AvgLatencyMS == 0 {
			st.AvgLatencyMS = ms
		} else {
			st.AvgLatencyMS = (st.AvgLatencyMS*4 + ms) / 5
		}
	}
	if kind == nil {
		st.Success++
		st.FailCount = 0
		st.SessionDead = 0
		st.LastSuccess = now.Unix()
		if served {
			ensureDayLocked(st, now)
			st.DailyRequests++
			if tokens > 0 {
				st.DailyTokens += tokens
			}
		}
		// 并发在途的另一次成功不能抹掉仍在生效的账号级硬冷却。
		//
		// 2026-12-16 线上实测（uid 8098992）：16:10:38 被 200109 风控锁写 30m 冷却，
		// 而 16:10:13 就在途的同号请求 16:10:49 成功返回，旧逻辑在 ReleaseSuccess
		// 里把 CooldownUntil / RiskLockLevel 一起清零，30 秒后锁定的号又被选中、
		// 撞出第二次 200109，退避等级也永远回到第 1 级（永远只冷却 30m）。
		// plan_limit / plan_low 同理：早于锁定发出的请求成功，不能证明余额已够付
		// 被拒的那一笔。只保留惩罚字段，成功统计照常记。
		hardActive := st.CooldownUntil > now.Unix() &&
			(st.CooldownKind == "risk_lock" || st.CooldownKind == "plan_limit" || st.CooldownKind == "plan_low")
		if !hardActive {
			st.LastError = ""
			st.SoftRateLevel = 0
			st.RiskLockLevel = 0
			st.RiskLockAll = false
			st.RiskBase = ""
			st.CooldownUntil = 0
			st.CooldownKind = ""
			st.CooldownNote = ""
			st.PlanBaseline = 0
		}
		st.BreakerUntil = 0
		st.DegradeUntil = 0
		p.markDirtyLocked()
		return
	}
	st.Fail++
	st.FailCount++
	st.LastError = message
	p.applyPenaltyLocked(st, *kind, now, need, stream)
	p.markDirtyLocked()
}

// applyPenaltyLocked 按错误类别决定惩罚。这里是「不误伤」原则的落点：
// 只有 plan_limit / soft_rate / risk_lock / session_dead(累计) / server(熔断) 会真正影响选号。
// cooldownUntil 把时长换算成 unix 秒的截止时刻。
//
// 向上取整并保证至少 1 秒：State 里存的是秒级时间戳，500ms 的冷却直接取
// Unix() 会得到「现在就到期」，等于没冷却（实测踩过：15s 以下都正常，但测试里
// 用毫秒级值会静默失效）。
func cooldownUntil(now time.Time, d time.Duration) int64 {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return now.Unix() + secs
}

// 账号级风控锁（200109）的冷却：实测约 7 小时自动解除（文案「限制将在几小时后
// 自动解除」），重试还会加深风控。6 小时起指数退避、封顶 12 小时。
//
// 基数必须是 6h 而不是 30m：2026-12-16 线上用 30m 基数时，冷却一到就把号放回
// 选号，而号其实还在上游锁期内，于是 36 个锁号里 24 个被重撞过（20 个升到
// 第 2 级、4 个第 3 级，锁期反而被自己拖到 18:00~19:30）。6h 覆盖锁期的绝大
// 部分，首次命中后不会在锁期内再撞一次。
//
// 锁只暂停流式（v2）：实测 200109 只出现在 v2 流式，同账号走 v1 的非流式照常
// 200 且不扣分，所以冷却期内该号仍可承接非流式请求（见 availableLocked）。
// 非流式路径上的成功不清冷却、其它错误也不覆盖冷却槽（见 release /
// applyPenaltyLocked）：否则短冷却一到就把号提前放回 v2，等于替上游解了锁。
const (
	riskLockBase = 6 * time.Hour
	riskLockMax  = 12 * time.Hour
	// riskBaseVersion 写进 State.RiskBase，标出「该 risk_lock 冷却按 6h 基数写入」。
	// Restore 只对没有这个标记（旧版 30m 基数留下）的记录做补足迁移。
	riskBaseVersion = "6h"
	// legacyRiskLockMax 是旧版 30m 基数下的冷却封顶（8h）：没有 RiskBase 标记
	// 但剩余超过它的记录不可能是旧尾巴，只补标记不补时长。
	legacyRiskLockMax = 8 * time.Hour
)

// 残值额度的处置（2026-12-16 实测余额 15~99 分的账号发「收到」仍 HTTP 200）：
// 余额高于最低单次扣费（2 分）时，plan_limit 只说明本次请求的预估消耗超出
// 余额，不是账号没额度；短冷却让本次换号并等一轮余额刷新，账号仍可承接
// 选号阶段判定为「付得起」的小额请求。低于该阈值才按 12h 额度冷却处理。
const (
	residualCreditFloor = 2
	planResidualCool    = 5 * time.Minute
)

func (p *Pool) applyPenaltyLocked(st *State, kind ErrKind, now time.Time, need int64, stream bool) {
	// keepRisk：风控锁生效期间该号仍在承接非流式（v1）请求。非流式路径上的
	// 其它错误（网关超时 / 排队 / 限流 / 额度 / 登录态 / 熔断）不能把冷却槽
	// 改写成别的类型——那会让短冷却到期后该号被提前放回 v2 流式候选，等于
	// 替上游解除了风控锁。这些分支仍做自己的簿记（PlanCap、SessionDead→
	// Disabled、BreakerUntil），只是不动 CooldownUntil/CooldownKind/CooldownNote。
	keepRisk := st.CooldownKind == "risk_lock" && st.CooldownUntil > now.Unix()
	switch ErrKind(kind) {
	case "plan_limit":
		// 1000007 的真实含义是「本次请求预估消耗 > 余额」，不等于余额耗尽：
		// 实测余额只剩 15~99 分的账号发小额请求依然 200。余额还有残值时只做
		// 短冷却让本次换号（选号阶段会用 minCredits 过滤大请求），
		// 余额低于最低扣费（2 分）或未知时才按旧的 12h 额度冷却。
		if st.Credits > residualCreditFloor {
			st.PlanBaseline = 0
			// 这次被拒说明该号当前连 need 分的请求都付不起：记成 PlanCap
			// （need-1，最低 residualCreditFloor——再低与「未记录」的 0 无
			// 法区分，且所有付费请求的门槛本来就高于它）。后续同等或更大
			// 的请求在余额刷新确认增长前不再选它，避免 5 分钟短冷却到期后
			// 又派同一个请求上去撞 1000007、反复冷却。
			if need > 0 {
				cap := need - 1
				if cap < residualCreditFloor {
					cap = residualCreditFloor
				}
				if st.PlanCap == 0 || cap < st.PlanCap {
					st.PlanCap = cap
				}
			}
			if keepRisk {
				return
			}
			st.CooldownUntil = cooldownUntil(now, planResidualCool)
			st.CooldownKind = "plan_low"
			st.CooldownNote = fmt.Sprintf("余额仅剩 %d，仅够小额请求（短冷却）", st.Credits)
			return
		}
		// 记下冷却时的余额基线：自动解冻只认「余额比它高」，不认「余额 > 0」。
		// 基线至少记 1：余额恰好 0 时基线 0 会让「先记基线、下次才解冻」的
		// 判定永远卡在第一次刷新上（刷新到 300 被当成基线写死）。
		st.PlanBaseline = st.Credits
		if st.PlanBaseline <= 0 {
			st.PlanBaseline = 1
		}
		if keepRisk {
			return
		}
		cool := p.cfg.PlanCool
		if cool <= 0 {
			st.CooldownUntil = NextPlanReset(now).Unix()
			st.CooldownKind = "plan_limit"
			st.CooldownNote = "额度不足（冷却至次日 04:00）"
			return
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "plan_limit"
		st.CooldownNote = "额度不足"
	case "soft_rate":
		if keepRisk {
			return
		}
		// 指数退避：60s → 120s → 240s …，封顶 soft_rate_max。
		st.SoftRateLevel++
		cool := p.cfg.SoftRateBase << minInt(st.SoftRateLevel-1, 10)
		if cool > p.cfg.SoftRateMax || cool <= 0 {
			cool = p.cfg.SoftRateMax
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "soft_rate"
		st.CooldownNote = fmt.Sprintf("限流，冷却 %s（第 %d 级退避）", shortDur(cool), st.SoftRateLevel)
	case "risk_lock":
		// 冷却已过期后重新命中：整号锁标记以本次命中的通道为准；冷却仍在生效
		// （绑定前就在途的流式请求）时命中：保持非流式也一起锁，不降级。
		if st.CooldownUntil <= now.Unix() {
			st.RiskLockAll = !stream
		} else if !stream {
			st.RiskLockAll = true
		}
		st.RiskLockLevel++
		cool := riskLockBase << minInt(st.RiskLockLevel-1, 10)
		if cool > riskLockMax || cool <= 0 {
			cool = riskLockMax
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "risk_lock"
		st.RiskBase = riskBaseVersion
		if st.RiskLockAll {
			st.CooldownNote = fmt.Sprintf("风控锁定（200109，非流式同样被拒），冷却 %s（第 %d 级退避）", shortDur(cool), st.RiskLockLevel)
		} else {
			st.CooldownNote = fmt.Sprintf("风控锁定（200109，仅暂停流式），冷却 %s（第 %d 级退避）", shortDur(cool), st.RiskLockLevel)
		}
	case "session_dead":
		st.SessionDead++
		// 单次 401 可能只是 token 恰好过期（续期还能救）。连续 3 次才认为真失效。
		if st.SessionDead >= 3 {
			st.Disabled = true
			st.AutoDisabled = true
			st.CooldownNote = "登录态连续失效，已自动禁用"
		} else if !keepRisk {
			st.CooldownUntil = cooldownUntil(now, 2*time.Minute)
			st.CooldownKind = "session_dead"
			st.CooldownNote = fmt.Sprintf("登录态失效（第 %d 次），等待续期或重新登录", st.SessionDead)
		}
	case "server":
		if st.FailCount >= p.cfg.BreakerThresh {
			// 连续熔断：每次翻倍，封顶 BreakerMax。
			level := st.FailCount - p.cfg.BreakerThresh
			cool := p.cfg.BreakerCool << minInt(level, 8)
			if cool > p.cfg.BreakerMax || cool <= 0 {
				cool = p.cfg.BreakerMax
			}
			st.BreakerUntil = cooldownUntil(now, cool)
			if !keepRisk {
				st.CooldownKind = "server"
				st.CooldownNote = fmt.Sprintf("连续上游异常，熔断 %s", shortDur(cool))
			}
		}
	case "gateway":
		if keepRisk {
			return
		}
		// 网关超时/502：换号，但不罚号（这是链路问题，不是账号问题）。
		st.CooldownUntil = cooldownUntil(now, 15*time.Second)
		st.CooldownKind = "gateway"
		st.CooldownNote = "上游网关超时，短暂回避"
	case "busy":
		if keepRisk {
			return
		}
		// 排队：换号，不罚号。
		st.CooldownUntil = cooldownUntil(now, 45*time.Second)
		st.CooldownKind = "busy"
		st.CooldownNote = "上游模型排队，短暂回避"
	case "not_found":
		if keepRisk {
			return
		}
		st.CooldownUntil = cooldownUntil(now, time.Minute)
		st.CooldownKind = "not_found"
		st.CooldownNote = "上游 404，短暂回避"
	case "model_missing":
		// 请求点名了不存在/已下线的模型：与账号无关，不冷却也不累计降权。
		return
	default:
		// client / none / reasoning_loop：不罚号，只累计降权观察。
		if st.FailCount >= p.cfg.DegradeThresh {
			st.DegradeUntil = cooldownUntil(now, p.cfg.DegradeCool)
		}
	}
}

// List 返回全部账号视图（按池内顺序）。
func (p *Pool) List() []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]Entry, 0, len(p.order))
	for _, uid := range p.order {
		a := p.auths[uid]
		st := p.states[uid]
		if a == nil || st == nil {
			continue
		}
		snap := a.Snapshot()
		entry := Entry{
			UID: uid, Nickname: firstNonEmpty(snap.Nickname, uid),
			Disabled: st.Disabled, Paused: st.Paused,
			CooldownUntil: st.CooldownUntil, CooldownKind: st.CooldownKind, CooldownNote: st.CooldownNote,
			BreakerUntil: st.BreakerUntil, DegradeUntil: st.DegradeUntil,
			FailCount: st.FailCount, InFlight: st.InFlight,
			V1InFlight: st.V1InFlight, V2InFlight: st.V2InFlight,
			Credits: firstNonZero(st.Credits, snap.Credit), CreditAt: snap.CreditAt,
			CheckedIn: snap.CheckedIn, LastError: st.LastError,
			LastUsed: st.LastUsed, LastSuccess: st.LastSuccess,
			Total: st.Total, Success: st.Success, Fail: st.Fail,
			AvgLatencyMS: st.AvgLatencyMS, SessionDead: st.SessionDead,
			DailyRequests: st.DailyRequests, DailyTokens: st.DailyTokens,
			Weight:    round2(p.weightOf(st, now)),
			ExpiresAt: snap.ExpiresAt, ImportedAt: snap.ImportedAt,
			FilePath: a.FilePath, HasRefresh: snap.RefreshToken != "",
			DeviceBound: snap.DeviceBound,
			HasPassword: snap.Password != "", HasPhone: snap.Phone != "",
			Phone: snap.Phone, Paid: snap.Paid, PaidUntil: snap.PaidUntil,
			AutoDisabled: st.AutoDisabled,
			Realm:        auth.RealmCN,
		}
		out = append(out, entry)
	}
	return out
}

// Counts 汇总池状态。
func (p *Pool) Counts() Counts {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var c Counts
	c.Total = len(p.order)
	for _, uid := range p.order {
		st := p.states[uid]
		if st == nil {
			continue
		}
		c.InFlight += st.InFlight
		if st.Disabled {
			c.Disabled++
			continue
		}
		if st.CooldownUntil > now.Unix() || st.BreakerUntil > now.Unix() || st.Paused {
			c.Cooling++
			continue
		}
		c.Healthy++
	}
	c.Available = c.Healthy
	return c
}

// UIDs 返回池内全部 uid（快照）。
func (p *Pool) UIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, len(p.order))
	copy(out, p.order)
	return out
}

// SetDisabled 人工禁用/解禁（禁用 = 完全退出选号，但保号任务仍会执行）。
func (p *Pool) SetDisabled(uid string, disabled bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Disabled = disabled
	st.AutoDisabled = false // 人工显式设置过禁用状态，不再算自动禁用
	if !disabled {
		st.CooldownUntil = 0
		st.CooldownKind = ""
		st.CooldownNote = ""
		st.RiskLockAll = false
		st.RiskBase = ""
		st.PlanBaseline = 0
		st.PlanCap = 0
		st.BreakerUntil = 0
		st.SessionDead = 0
		st.LastError = ""
	}
	p.markDirtyLocked()
	return true
}

// NoteTokenRenewed 在账号通过密码重登成功换票后清掉「登录态失效」痕迹。
//
// 只清登录态相关的计数/冷却与系统自动禁用：
//   - 不碰人工禁用（AutoDisabled=false 时不动 Disabled）；
//   - 不碰暂停、熔断、风控锁、额度冷却——那些是别的原因，自动续期不该替人修。
func (p *Pool) NoteTokenRenewed(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return
	}
	if st.CooldownKind == "session_dead" || st.SessionDead > 0 {
		st.SessionDead = 0
		if st.CooldownKind == "session_dead" {
			st.CooldownUntil = 0
			st.CooldownKind = ""
			st.CooldownNote = ""
		}
		st.LastError = ""
	}
	if st.AutoDisabled {
		st.Disabled = false
		st.AutoDisabled = false
		st.CooldownNote = ""
	}
	p.markDirtyLocked()
}

// SetPaused 人工暂停（临时摘流量：仍在池里，签到/续期照常）。
func (p *Pool) SetPaused(uid string, paused bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Paused = paused
	p.markDirtyLocked()
	return true
}

// Revive 解冻：清掉所有冷却/熔断/降权/失效计数。
func (p *Pool) Revive(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Disabled = false
	st.AutoDisabled = false
	st.Paused = false
	st.CooldownUntil = 0
	st.CooldownKind = ""
	st.CooldownNote = ""
	st.PlanBaseline = 0
	st.PlanCap = 0
	st.BreakerUntil = 0
	st.DegradeUntil = 0
	st.FailCount = 0
	st.SessionDead = 0
	st.RiskLockLevel = 0
	st.RiskLockAll = false
	st.RiskBase = ""
	st.LastError = ""
	p.markDirtyLocked()
	return true
}

// RevivePlanLimit 在余额相对冷却基线确实增加后解除额度冷却。
//
// 与人工 Revive 不同：只清额度冷却自身（以及由它累计的失败计数/错误文案），
// 不动人工设置的 Disabled/Paused、熔断、登录态与风控计数——余额刷新是后台
// 任务，不该替人「修」别的状态。
func (p *Pool) RevivePlanLimit(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil || st.CooldownKind != "plan_limit" {
		return false
	}
	st.CooldownUntil = 0
	st.CooldownKind = ""
	st.CooldownNote = ""
	st.PlanBaseline = 0
	st.PlanCap = 0
	st.FailCount = 0
	st.LastError = ""
	p.markDirtyLocked()
	return true
}

// NoteCredits 更新已知积分（余额刷新/拒绝报文里拿到的值）。
//
// 只有余额相对旧快照确实增加（到账/充值）才清除 plan_limit 学到的 PlanCap；
// 同值刷新必须保留——否则每 5 分钟一次的余额刷新会把同一个付不起的号重新
// 放出来，冷却到期再撞 1000007，形成「多次冷却 + 多次失败」的循环。
func (p *Pool) NoteCredits(uid string, credits int64) {
	if credits < 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.states[uid]; st != nil {
		if credits > st.Credits && st.PlanCap > 0 {
			st.PlanCap = 0
		}
		st.Credits = credits
		p.markDirtyLocked()
	}
}

// NoteRegistered 记录「上游确认该号今天有每日发放」等外部事实。
func (p *Pool) NoteCheckedIn(uid string, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.states[uid]; st != nil {
		st.CheckedInAt = at.Format("2006-01-02")
		p.markDirtyLocked()
	}
}

// AvailableUIDs 返回当前可承接请求的 uid 列表（按池内顺序）。
func (p *Pool) AvailableUIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]string, 0, len(p.order))
	for _, uid := range p.order {
		// 按「完整可用」口径列：风控冷却中的号只对 v1 非流式可用，不算全可用。
		if p.availableLocked(uid, now, false) {
			out = append(out, uid)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 辅助

func newState(a *auth.Auth) *State {
	snap := a.Snapshot()
	return &State{
		UID: snap.UID, Nickname: snap.Nickname,
		Credits: snap.Credit, CreditAt: snap.CreditAt, CheckedInAt: snap.CheckedIn,
		Priority: 100,
	}
}

// NextPlanReset 返回下一个额度重置时刻（次日 04:00，东八区）。
//
// 为什么是 04:00 而不是 00:00：上游每日积分在 00:00 发放，但账单/限流状态
// 在零点前后仍有几分钟的抖动窗口。把解冻推迟到 04:00，避免刚过零点就
// 拿一个还没恢复额度的号去撞墙（撞一次就是再关 12 小时）。
func NextPlanReset(now time.Time) time.Time {
	loc := shanghai()
	local := now.In(loc)
	reset := time.Date(local.Year(), local.Month(), local.Day(), 4, 0, 0, 0, loc)
	if !reset.After(local) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset
}

func shanghai() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func shortDur(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%.1fh", d.Hours())
	}
	if d >= time.Minute {
		return fmt.Sprintf("%.0fm", d.Minutes())
	}
	return fmt.Sprintf("%.0fs", d.Seconds())
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(values ...int64) int64 {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// hashUID 把 uid 稳定映射到 [0,n)，供分片/分组用（egress、A/B）。
func hashUID(uid string, n int) int {
	if n <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return int(h.Sum32() % uint32(n))
}

// SortedUIDs 返回排序后的 uid（面板稳定展示）。
func (p *Pool) SortedUIDs() []string {
	uids := p.UIDs()
	sort.Strings(uids)
	return uids
}
