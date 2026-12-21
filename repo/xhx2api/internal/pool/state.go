// state.go 账号池运行时状态与持久化。
//
// state.json 存的是「重启后必须记住」的东西：冷却截止、熔断计数、累计用量、
// 最近错误。不存 token（那是 auths/ 的职责）——两套数据分开，账号文件可以
// 单独拷走，状态文件可以单独删掉重置统计。
package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// riskLockNoteIs6hBase 识别本标记上线前由 6h 基数写入的冷却说明：6h 基数只会
// 写出 6.0h / 12.0h（shortDur 格式），旧版 30m 基数写出的是 30m / 1.0h /
// 2.0h / 4.0h / 8.0h（封顶 8h），两组字符串不会撞。仅用于一次性过渡。
func riskLockNoteIs6hBase(note string) bool {
	return strings.Contains(note, "6.0h") || strings.Contains(note, "12.0h")
}

// State 是单账号的运行时状态。字段全部可序列化，InFlight 除外（重启后归零）。
type State struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	// Priority 供 priority 策略使用；数值越小越优先。默认 100。
	Priority int `json:"priority,omitempty"`

	Disabled bool `json:"disabled,omitempty"`
	// AutoDisabled 标记「因登录态连续失效被系统自动禁用」。与人工禁用分开：
	// 自动续期成功后可以只恢复这一种（人工禁用必须由人点「启用」）。
	AutoDisabled bool `json:"auto_disabled,omitempty"`
	Paused       bool `json:"paused,omitempty"`

	// CooldownUntil 是冷却截止（unix 秒）。软冷却/额度冷却/登录失效共用这个字段，
	// 具体原因放在 CooldownKind 里。
	CooldownUntil int64  `json:"cooldown_until,omitempty"`
	CooldownKind  string `json:"cooldown_kind,omitempty"`
	CooldownNote  string `json:"cooldown_note,omitempty"`
	// PlanBaseline 是触发额度冷却时的余额基线。plan_limit 的成因是「本次请求
	// 预估消耗 > 余额」，被冷却账号的余额往往仍是正数；余额刷新只有在余额高于
	// 这个基线（真有新到账）时才允许自动解冻，否则重启/定时刷新会把同一个号
	// 反复放出来撞 1000007、再冷却 12h（2026-12-15 线上实测）。0 = 老状态未记录。
	PlanBaseline int64 `json:"plan_baseline,omitempty"`
	// PlanCap 是上游 1000007 教出来的「实际可支付上限」（分）：在需要 N 分的
	// 请求上被拒（且余额仍有残值）后记为 N-1。短冷却到期后若余额刷新还没
	// 确认增长，需求 >= N 的请求继续跳过它——否则同一个残值号会被反复选中、
	// 反复撞 1000007、反复进 5 分钟冷却。0 = 未记录上限。
	PlanCap int64 `json:"plan_cap,omitempty"`

	// BreakerUntil 是熔断截止（unix 秒）；与 CooldownUntil 分开是因为熔断的
	// 语义是「上游持续异常」，面板要能单独显示「熔断中」而不是「冷却中」。
	BreakerUntil int64 `json:"breaker_until,omitempty"`
	DegradeUntil int64 `json:"degrade_until,omitempty"`

	FailCount     int `json:"fail_count,omitempty"`
	SoftRateLevel int `json:"soft_rate_level,omitempty"`
	RiskLockLevel int `json:"risk_lock_level,omitempty"`
	// RiskLockAll 表示 200109 风控锁在非流式（v1）路径上也命中了。
	// 实测 200109 只出现在 v2 流式（2026-12-15/16 共 13,653 条非流式请求 0 命中），
	// risk_lock 冷却默认只把号从流式（v2）候选里摘掉、v1 非流式照常可用；一旦 v1
	// 也撞上（上游收紧或账号被更严处置），置位后冷却期内整号退出选号。
	RiskLockAll bool `json:"risk_lock_all,omitempty"`
	// RiskBase 标记当前 risk_lock 冷却的退避基数版本（riskBaseVersion）。
	// 2026-12-16 基数从 30m 提到 6h：只有带此标记的记录才是 6h 基数正常写入的，
	// Restore 对它们不再做任何时长补足；空值（升级前的旧状态）才走迁移。
	// 不能靠剩余时长猜新旧——12h 冷却剩 2h 时重启若被当成「旧版短尾巴」补满，
	// 等于凭空多等 10h（线上出现过显示「重启时按 12.0h 冷却补足」的账号）。
	RiskBase    string `json:"risk_base,omitempty"`
	SessionDead int    `json:"session_dead,omitempty"`

	// InFlight 是当前在途请求总数（v1 + v2）；不落盘（进程重启后所有在途都随
	// 旧进程消失）。
	InFlight int `json:"-"`
	// V1InFlight 是当前在途的 v1（非流式）请求数，用于 MaxInFlight 单号在途
	// 上限；与 V2InFlight 分开计数（各占各的槽，互不挤占）；不落盘、重启归零。
	V1InFlight int `json:"-"`
	// V2InFlight 是当前在途的流式（v2）请求数，用于 V2MaxInFlight 单号并发
	// 上限；不落盘、重启归零。
	V2InFlight int `json:"-"`

	Credits     int64  `json:"credits,omitempty"`
	CreditAt    string `json:"credit_at,omitempty"`
	CheckedInAt string `json:"checked_in,omitempty"`

	LastError   string `json:"last_error,omitempty"`
	LastUsed    int64  `json:"last_used,omitempty"`
	LastSuccess int64  `json:"last_success,omitempty"`

	Total        int64 `json:"total,omitempty"`
	Success      int64 `json:"success,omitempty"`
	Fail         int64 `json:"fail,omitempty"`
	AvgLatencyMS int64 `json:"avg_latency_ms,omitempty"`

	// DailyDate 是 DailyRequests / DailyTokens 所属的自然日（本地时区 YYYY-MM-DD）。
	// 跨天在选号/结算/恢复时惰性归零，不需要定时任务。
	DailyDate string `json:"daily_date,omitempty"`
	// DailyRequests / DailyTokens 当天该号成功服务的请求数与 token 总量：
	// 流式（v2）选号的三级排序后两级（在途并发 → 当天请求数 → 当天 token），
	// 用来摊平单号吞吐、压 200109 风控面。
	DailyRequests int64 `json:"daily_requests,omitempty"`
	DailyTokens   int64 `json:"daily_tokens,omitempty"`
}

// dailyDateOf 返回 now 本地时区的自然日键。
func dailyDateOf(now time.Time) string { return now.Format("2006-01-02") }

// ensureDayLocked 跨天时把当天计数清零（调用方持锁）。
func ensureDayLocked(st *State, now time.Time) {
	today := dailyDateOf(now)
	if st.DailyDate != today {
		st.DailyDate = today
		st.DailyRequests = 0
		st.DailyTokens = 0
	}
}

// snapshot 是 state.json 的顶层形状。
type snapshot struct {
	SavedAt time.Time `json:"saved_at"`
	Pool    []*State  `json:"pool"`
}

// Restore 从 state_file 恢复状态。
//
// 恢复规则：
//   - 已不存在的账号直接丢弃（auths/ 里删掉的号不该在状态文件里阴魂不散）；
//   - 冷却时刻已过期的清掉（重启时顺手做过期清理，省一轮定时任务）；
//   - 熔断/降权同理。
func (p *Pool) Restore(path string) (int, error) {
	if path == "" {
		return 0, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	p.mu.Lock()
	defer p.mu.Unlock()
	restored := 0
	for _, st := range snap.Pool {
		if st == nil || st.UID == "" {
			continue
		}
		if _, ok := p.auths[st.UID]; !ok {
			continue
		}
		if st.CooldownUntil <= now {
			st.CooldownUntil, st.CooldownKind, st.CooldownNote, st.PlanBaseline = 0, "", "", 0
			st.RiskLockAll = false
			st.RiskBase = ""
		}
		// RiskLockAll / RiskBase 只对风控冷却有意义：冷却已过期或被别的类型
		// 取代后不能残留，否则旧状态里的标记会跟着账号一直带到下一次无关请求。
		if st.CooldownKind != "risk_lock" {
			st.RiskLockAll = false
			st.RiskBase = ""
		}
		// 升级迁移：旧版本按 30m 基数算的 risk_lock 冷却（封顶 8h）剩余时长
		// 远短于实测约 7h 的锁期，启动时补足到该等级应有的冷却，否则重启后
		// 十几分钟又把仍在上游锁期的号放回 v2 重撞、等级再升。
		//
		// 判新旧只认 RiskBase 标记，不再按剩余时长猜：剩余不足 3h 的「12h 冷却
		// 快到期」曾被误判成旧尾巴，重启时被重新补满 12h（2026-12-16 线上显示
		// 「重启时按 12.0h 冷却补足」）。标记上线前的存量用 note 里的基数
		// （6h 基数只写 6.0h / 12.0h）或剩余超过旧版 8h 封顶来识别，只补标记
		// 不动到期时间。
		if st.CooldownKind == "risk_lock" && st.CooldownUntil > now {
			remaining := time.Duration(st.CooldownUntil-now) * time.Second
			switch {
			case st.RiskBase == riskBaseVersion:
				// 6h 基数写入的冷却：原样保留剩余时长。
			case st.RiskBase == "" && (riskLockNoteIs6hBase(st.CooldownNote) || remaining > legacyRiskLockMax):
				st.RiskBase = riskBaseVersion
			default:
				want := riskLockBase
				if st.RiskLockLevel > 1 {
					want = riskLockMax
				}
				if target := now + int64(want/time.Second); target > st.CooldownUntil {
					st.CooldownUntil = target
					st.CooldownNote = fmt.Sprintf("风控锁定（200109），重启时按 %s 冷却补足", shortDur(want))
				}
				st.RiskBase = riskBaseVersion
			}
		}
		if st.BreakerUntil <= now {
			st.BreakerUntil = 0
		}
		if st.DegradeUntil <= now {
			st.DegradeUntil = 0
		}
		st.InFlight = 0
		st.V1InFlight = 0
		st.V2InFlight = 0
		if st.Priority <= 0 {
			st.Priority = 100
		}
		if st.DailyDate != dailyDateOf(time.Now()) {
			st.DailyDate = ""
			st.DailyRequests = 0
			st.DailyTokens = 0
		}
		p.states[st.UID] = st
		// 账号文件里的积分/签到是更权威的落点（用户可能手工改过）。
		if a := p.auths[st.UID]; a != nil {
			snapAuth := a.Snapshot()
			if snapAuth.Credit > 0 {
				// 账号文件里的余额若比状态文件新且更高（已到账），清掉
				// plan_limit 学到的上限；同值或更低保留，避免重启即遗忘。
				if snapAuth.Credit > st.Credits && st.PlanCap > 0 {
					st.PlanCap = 0
				}
				st.Credits = snapAuth.Credit
			}
			if snapAuth.CheckedIn != "" {
				st.CheckedInAt = snapAuth.CheckedIn
			}
		}
		// 旧版对残值余额也锁 12h plan_limit：现在残值号改由短冷却 + 选号过滤
		// 处理，重启时把「仍有可用残值」的旧额度冷却直接放出来（2026-12-16）。
		if st.CooldownKind == "plan_limit" && st.CooldownUntil > now && st.Credits > residualCreditFloor {
			st.CooldownUntil, st.CooldownKind, st.CooldownNote, st.PlanBaseline = 0, "", "", 0
		}
		// 老状态没有 PlanBaseline：把已知余额当作基线落盘，避免升级后第一次
		// 余额刷新把「余额 > 0」的冷却号全部误放出来（同上）。必须放在积分覆盖之后。
		if st.CooldownKind == "plan_limit" && st.CooldownUntil > now && st.PlanBaseline <= 0 {
			st.PlanBaseline = st.Credits
			if st.PlanBaseline <= 0 {
				st.PlanBaseline = 1
			}
		}
		restored++
	}
	p.dirtyMu.Lock()
	p.dirty = false
	p.dirtyMu.Unlock()
	return restored, nil
}

// markDirtyLocked 标记状态有变化（调用方必须已持锁）。
func (p *Pool) markDirtyLocked() {
	p.dirtyMu.Lock()
	p.dirty = true
	p.dirtyMu.Unlock()
}

// takeDirty 取走 dirty 标记。
func (p *Pool) takeDirty() bool {
	p.dirtyMu.Lock()
	defer p.dirtyMu.Unlock()
	was := p.dirty
	p.dirty = false
	return was
}

// flushMu 串行化落盘：退出信号与周期 flusher 可能同时调 Flush，两个写
// 同一个 `state.json.tmp` 会互相覆盖，后一个 rename 失败还会留下残留文件。
var flushMu sync.Mutex

// Flush 立即把状态写盘（原子替换）。
//
// 返回写盘错误但**不清理** dirty 标记的语义是刻意的：下一次 Flush 会重试，
// 调用方（定时器）不需要自己维护重试逻辑。
func (p *Pool) Flush() error {
	flushMu.Lock()
	defer flushMu.Unlock()
	path := p.Config().StateFile
	if path == "" {
		p.takeDirty()
		return nil
	}
	p.mu.RLock()
	snap := snapshot{SavedAt: time.Now(), Pool: make([]*State, 0, len(p.order))}
	for _, uid := range p.order {
		st := p.states[uid]
		if st == nil {
			continue
		}
		cp := *st
		cp.InFlight = 0
		snap.Pool = append(snap.Pool, &cp)
	}
	p.mu.RUnlock()
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	p.takeDirty()
	return nil
}

// StartFlusher 起一个周期落盘的后台任务（脏才写）。
//
// ctx 取消时**不**在这里做最后一次 Flush：停机流程（main）已经统一落盘一次，
// 两处同时写会撞同一个临时文件，且后台协程可能写到一半进程就退出了，
// 留下 0 字节的 state.json.tmp。
func (p *Pool) StartFlusher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if p.takeDirtyPeek() {
					_ = p.Flush()
				}
			}
		}
	}()
}

// takeDirtyPeek 只在脏时置回并返回 true（不消费标记，交给 Flush）。
func (p *Pool) takeDirtyPeek() bool {
	p.dirtyMu.Lock()
	defer p.dirtyMu.Unlock()
	return p.dirty
}

// SetPriority 设置账号优先级（面板可调）。
func (p *Pool) SetPriority(uid string, priority int) bool {
	if priority <= 0 {
		priority = 100
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Priority = priority
	p.markDirtyLocked()
	return true
}

// Update 在持锁状态下修改状态（面板/调度器用，避免直接暴露 State 指针）。
func (p *Pool) Update(uid string, fn func(*State)) bool {
	if fn == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	fn(st)
	p.markDirtyLocked()
	return true
}

// Get 返回状态副本。
func (p *Pool) Get(uid string) (State, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := p.states[uid]
	if st == nil {
		return State{}, false
	}
	cp := *st
	return cp, true
}
