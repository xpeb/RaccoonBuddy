// budget.go 单账号 v2（流式）token 预算。
//
// 为什么要给 v2 单独设预算：200109 风控锁（账号级，锁几小时）在线上与
// 「单账号 v2 token 吞吐」强相关——2026-12-16 实测，v2 吞吐前 4 名
// （96k~134k token/分钟）全部被锁，只跑 v1 非流式的 10 个号一个都没锁。
// 账号级锁的代价是整号几小时不可用，远高于把流量摊到别的号上。
//
// 机制是令牌桶（不是固定窗口计数）：固定窗口在交界处会放行两倍流量，而
// 风控看的是滑动意义上的速率；令牌桶按秒线性回填，并允许透支（avail < 0）——
// 一次超大请求把桶打穿后，该号要等回填到 0 以上才重新参选，等于「超额自动退场」。
package pool

import (
	"errors"
	"time"
)

// ErrV2Budget 所有可用账号的本分钟 v2 token 预算都已用尽（且配置为拒绝而非软回退）。
//
// 与 ErrNoAccount 分开：号都在、也没冷却，只是这一分钟不能再往 v2 打流量。
// 调用方应回 429 让客户端退避，而不是换号硬打——那正是风控要看的「异常调用」。
var ErrV2Budget = errors.New("所有账号的 v2 token 预算已用尽")

// v2Bucket 是单账号的 v2 token 令牌桶。avail 允许为负（透支）。
type v2Bucket struct {
	avail float64
	last  time.Time
}

// V2BudgetStats 是预算的运行快照（面板/日志/测试用）。
type V2BudgetStats struct {
	// TokensPerMin 是单账号每分钟的预算；0 = 预算关闭。
	TokensPerMin int64 `json:"tokens_per_min"`
	// Reject 表示全池耗尽时直接拒绝（true）还是软回退（false）。
	Reject bool `json:"reject"`
	// Overdrafts 是软回退放行的次数：全池预算都打满时仍然放行的那部分流量。
	Overdrafts int64 `json:"overdrafts"`
	// Rejections 是因预算耗尽直接拒绝的次数。
	Rejections int64 `json:"rejections"`
}

func (p *Pool) v2EnabledLocked() bool { return p.cfg.V2TokensPerMin > 0 }

// v2AvailLocked 返回账号当前可用的 v2 预算并顺带回填（调用方持锁）。
func (p *Pool) v2AvailLocked(uid string, now time.Time) float64 {
	capacity := float64(p.cfg.V2TokensPerMin)
	b := p.v2[uid]
	if b == nil {
		// 新号（或预算刚打开）从满桶开始：预算限制的是持续速率，不是冷启动。
		b = &v2Bucket{avail: capacity, last: now}
		p.v2[uid] = b
		return b.avail
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.avail += elapsed * capacity / 60
		if b.avail > capacity {
			b.avail = capacity
		}
		b.last = now
	}
	return b.avail
}

// v2ChargeLocked 扣减预算（调用方持锁）。tokens 可以为负：按实际用量回补预扣的差额。
func (p *Pool) v2ChargeLocked(uid string, tokens int64, now time.Time) {
	if !p.v2EnabledLocked() || tokens == 0 {
		return
	}
	avail := p.v2AvailLocked(uid, now)
	p.v2[uid].avail = avail - float64(tokens)
}

// ChargeV2 记一次 v2 消耗。
//
// 两个用法：请求发出后立刻按请求体估算预扣（让并发的选号看得到这次消耗），
// 拿到上游 usage 后再按「实际 - 估算」回补差额。只对客户端流式请求生效
// （l.v2Budget）：v1 非流式不在风控面上；非流式改走上游流式（nonstream_via_stream）
// 虽打 v2 流式面，但 v2 预算只针对流式，扣它只会让非流式主流量把预算打穿、
// 连带把流式请求拒掉。
func (l *Lease) ChargeV2(tokens int64) {
	if l == nil || l.pool == nil || !l.v2Budget || tokens == 0 {
		return
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.pool.v2ChargeLocked(l.UID, tokens, time.Now())
}

// OverBudget 报告这次选号是否是「全池预算耗尽后的软回退」。
func (l *Lease) OverBudget() bool {
	return l != nil && l.overBudget
}

// V2Budget 返回预算配置与计数快照。
func (p *Pool) V2Budget() V2BudgetStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return V2BudgetStats{
		TokensPerMin: p.cfg.V2TokensPerMin,
		Reject:       p.cfg.V2BudgetReject,
		Overdrafts:   p.v2Overdrafts,
		Rejections:   p.v2Rejections,
	}
}

// V2Avail 返回账号当前剩余的 v2 预算（预算关闭时返回 0）。
func (p *Pool) V2Avail(uid string) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.v2EnabledLocked() {
		return 0
	}
	return p.v2AvailLocked(uid, time.Now())
}
