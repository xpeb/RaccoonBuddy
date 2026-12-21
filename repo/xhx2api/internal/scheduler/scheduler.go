// Package scheduler 跑账号的周期任务：每日签到、token 保活、余额刷新。
//
// 几条来自上游实测的结论，直接决定了这里的判定口径：
//
//  1. **每日 +300 由上游按天发放，但发放时点不固定**——2026-11-02 抓到的实际时刻
//     有 00:00 / 00:21 / 00:55 / 09:25 / 13:30 / 14:36，并不是「服务端 00:00 定时
//     任务」。也不存在「调接口就发分」的客户端开关：grant 接口恒回 granted:false，
//     调完 bills 里一条不涨（11 个号 × 5 种身份头组合全实测过），是纯幂等空操作。
//     所以「签到成功」只能以 bills 流水里当天有 daily_grant 为准，不看返回码。
//  2. **新号当天没有 daily_grant 是正常的**：发放要等次日首批。
//     报「签到失败」是谎报，要单独识别成「待发放」。
//  3. **有的号压根没有每日积分资格**，根因是上游没给它绑「可信设备」
//     （user_info.trusted_device.bound=false，reason=session_without_bound_device）。
//     2026-11-02 实测：11 个号里 9 个 unbound 的全部从来没过 daily_grant，
//     2 个 bound 的天天都有 300。这种号再怎么领也不会有，不该记成失败。
//     裸 token / 手机号导入的号都落在 unbound，得去官方客户端登录一次才可能绑上。
//  4. **保活只续期，不做任何业务动作**。上游对非官方客户端的识别有一部分来自
//     行为模式，保活越「像人」越好——只续 token 是最小足迹。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/captcha"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// mintCaptchaParam 是验证码铸造入口（生产走无头浏览器，测试可替换成桩）。
var mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
	return captcha.Mint(ctx, captcha.Options{
		ChromePath: browserPath,
		SceneID:    upstream.DailyClaimSceneID,
		Prefix:     upstream.DailyClaimPrefix,
		Timeout:    90 * time.Second,
	})
}

// SetMintCaptchaProvider 替换验证码铸造入口（宿主 App 用系统 WebView 人工过验证）。
func SetMintCaptchaProvider(fn func(ctx context.Context, browserPath string) (string, error)) {
	if fn != nil {
		mintCaptchaParam = fn
	}
}

// errManualCaptchaBusy 表示验证码浏览器正被手动过验证会话占用（或手动请求正在
// 抢占闸门）：自动铸造不排队干等（一次手动操作可能几分钟），本轮直接跳过、
// 稍后自动重试。
var errManualCaptchaBusy = errors.New("验证码浏览器正被手动验证会话占用")

// ErrManualSessionBusy 表示已经有另一个手动验证会话占着验证码浏览器。
var ErrManualSessionBusy = errors.New("另一个手动验证会话正在进行中，请先关闭它后再试")

// mintCaptchaPaced 在全局节流闸门下铸造验证码：同一时刻只有一个浏览器实例，
// 且两次铸造之间至少间隔 DailyClaimMinInterval 秒。
//
// 为什么要节流：同一出口 IP 短时间连续向阿里云验证码 2.0 要票（批量导入 /
// 批量补领会一窝蜂开浏览器），风控会让 SDK 不再弹滑块或判票据无效；全局串行
// + 间隔把整轮领取摊平到后台，也不让多个 Chrome 同时抢网关的 CPU / 内存。
//
// 手动优先：用户在面板点了「手动过验证」时，BeginManualClaim 会把 manualBusy
// 置位并取消正在跑的自动铸造（mintCancel），本函数在排队/拿到闸门后都要复查
// manualBusy——自动任务立刻让路返回 errManualCaptchaBusy，不跟用户抢浏览器。
//
// 失败也推进 lastMint：验证码侧异常时靠间隔自然退避，而不是空转重试打得更密。
func (s *Scheduler) mintCaptchaPaced(ctx context.Context) (string, error) {
	// 拿闸门：拿不到就每 50ms 复查（手动优先）并响应 ctx 取消，不无限阻塞在
	// channel send 上（否则 manualBusy 置位后已排队的自动任务会抢走刚释放的闸门）。
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	acquired := false
	for !acquired {
		if s.manualBusy.Load() {
			return "", errManualCaptchaBusy
		}
		select {
		case s.mintSlot <- struct{}{}:
			acquired = true
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
	defer func() { <-s.mintSlot }()
	// 拿到后再复议一次：手动请求可能恰好在上面的 select 落点前刚刚置位。
	if s.manualBusy.Load() {
		return "", errManualCaptchaBusy
	}

	// 铸造期间可被手动请求取消：BeginManualClaim 调 cancelAutoMint 让在途的
	// 自动浏览器立刻退出（用户动作优先于后台任务）。
	mintCtx, cancel := context.WithCancel(ctx)
	s.setMintCancel(cancel)
	defer func() {
		s.setMintCancel(nil)
		cancel()
	}()

	cfg := s.Config()
	if interval := time.Duration(cfg.DailyClaimMinInterval) * time.Second; interval > 0 && !s.lastMint.IsZero() {
		if wait := interval - time.Since(s.lastMint); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-mintCtx.Done():
				timer.Stop()
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return "", errManualCaptchaBusy
			case <-timer.C:
			}
		}
	}
	param, err := mintCaptchaParam(mintCtx, cfg.BrowserPath)
	s.lastMint = time.Now()
	if err != nil && mintCtx.Err() != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errManualCaptchaBusy
	}
	return param, err
}

// setMintCancel 登记/清理当前自动铸造的取消函数（供手动请求抢占）。
func (s *Scheduler) setMintCancel(cancel context.CancelFunc) {
	s.mintCancelMu.Lock()
	s.mintCancel = cancel
	s.mintCancelMu.Unlock()
}

// cancelAutoMint 取消正在进行的自动验证码铸造（没有在跑则无操作）。
func (s *Scheduler) cancelAutoMint() {
	s.mintCancelMu.Lock()
	cancel := s.mintCancel
	s.mintCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Config 是调度参数（面板可热改）。
type Config struct {
	CheckinHours     []int
	KeepaliveHours   []int
	CheckinEnabled   bool
	KeepaliveEnabled bool
	// BalanceRefreshEnabled 控制余额刷新循环。
	//
	// 单独一个开关而不是「把周期设 0」：0 在 normalize 里要兜底成默认 5
	// （配置缺省时就是 0），两个语义挤在一个字段上必然打架。
	BalanceRefreshEnabled bool
	// BalanceRefreshMinutes 余额刷新周期（分钟），<=0 时回落到 5。
	BalanceRefreshMinutes int
	// IncludeDisabled 让保号类任务对已禁用账号也执行。
	// 语义：面板「禁用」= 不参与选号，不等于「停止保号」——被禁用的号仍然需要
	// 签到与续期，否则解禁时额度已清零、token 已过期。
	IncludeDisabled bool
	// NewAccountGraceDays 新号静默期（天）：进池 N 天内的号只做保号动作。
	NewAccountGraceDays int
	// Concurrency 单轮任务并发账号数（默认 2，避免同一出口瞬间打多个账号）。
	Concurrency int
	// DailyClaimEnabled 开启「每日 300 积分自动领取」（上游 2026-12-09 起改为
	// 手动领取，网关用无头浏览器过阿里云滑块自动代领；关掉后签到退化回旧的
	// 流水观测口径，只观测不到账）。
	DailyClaimEnabled bool
	// BrowserPath 无头浏览器路径（空 = 自动查找 chromium / chrome）。
	BrowserPath string
	// DailyClaimMinInterval 两次浏览器铸造验证码之间的最小间隔（秒）。
	// 同一出口 IP 短时间连续铸造会触发阿里云验证码风控（滑块不弹 / 票据判无效），
	// 所以全局串行且留间隔；0 = 不等待（测试 / 关闭节流）。
	DailyClaimMinInterval int
	// WinterCheckinEnabled 开启「冬季打卡挑战自动跑」（当天案例 + 登记 turn + 结算）。
	WinterCheckinEnabled bool
	// WinterCheckinHours 打卡检查小时（默认 9 / 15 两档，失败了下午还能补一次）。
	WinterCheckinHours []int
	// TokenRenewEnabled 开启 IAM 票（无 refresh_token）临期自动续期：
	// 密码重登换新票；没密码的号先用当前有效票自动设密并落盘。
	TokenRenewEnabled bool
	// TokenRenewDays 提前多少天续期（<=0 用默认 3 天，最大 29 天）。
	TokenRenewDays int
}

// Scheduler 是周期任务执行器。
type Scheduler struct {
	pool *pool.Pool
	up   *upstream.Client

	mu  sync.RWMutex
	cfg Config

	// lastRun 记录每个 job 最近一次执行的「日期+小时」键，避免同一小时重复跑。
	runMu   sync.Mutex
	lastRun map[string]string

	// autoMu 保护后台自动领取的进程内进度：新人两笔一次性奖励是否已结算、
	// 当天每日 300 是否已领取/失败次数，以及同账号领取动作互斥（签到与每小时
	// 自动补领可能碰头，不能同时为同一个号开两次浏览器）。
	autoMu         sync.Mutex
	welcomeSettled map[string]bool
	dailyProgress  map[string]*dailyClaimProgress
	claimBusy      map[string]bool

	// mintSlot 是验证码铸造的全局单飞 + 节流闸门（容量 1）。用 channel 而不是
	// mutex：排队等待时能响应 ctx 取消，关停/超时不会卡死在 Lock 上。
	// lastMint 只由持有 mintSlot 的一方读写。
	mintSlot chan struct{}
	lastMint time.Time
	// mintCancelMu 保护 mintCancel：当前自动铸造（含节流等待）的取消函数。
	// 手动过验证请求进来时先取消它，让自动浏览器尽快让出闸门。
	mintCancelMu sync.Mutex
	mintCancel   context.CancelFunc
	// manualBusy 标记内嵌浏览器手动过验证会话占用（或正在抢占）mintSlot（自动
	// 铸造据此快速跳过，不干等）；manualNeed 是今天自动领取遇到验证码失败、
	// 待手动过验证的账号 → 原因（autoMu 保护）。
	manualBusy atomic.Bool
	manualNeed map[string]manualNeedEntry

	// 最近一次执行结果（面板展示）。
	resultMu sync.RWMutex
	results  map[string]JobResult

	// renewMu 保护临期续期的进程内状态：单号互斥与失败退避（避免同一账号
	// 被并发重登，或拿着错误密码每小时撞一次上游）。
	renewMu   sync.Mutex
	renewBusy map[string]bool
	renewNext map[string]time.Time
}

// JobResult 是一次任务执行的汇总。
type JobResult struct {
	Job       string    `json:"job"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	OK        int       `json:"ok"`
	Failed    int       `json:"failed"`
	Skipped   int       `json:"skipped"`
	// Manual 是 failed 的子集：本次失败属于「遇到安全验证、需在面板内嵌浏览器
	// 手动完成」，面板据此提示用户过验证（结果仍计入 Failed，直至真正领到）。
	Manual  int      `json:"manual,omitempty"`
	Details []string `json:"details,omitempty"`
}

// New 建调度器。
func New(p *pool.Pool, up *upstream.Client, cfg Config) *Scheduler {
	cfg = normalize(cfg)
	return &Scheduler{
		pool: p, up: up, cfg: cfg,
		lastRun:        map[string]string{},
		welcomeSettled: map[string]bool{},
		dailyProgress:  map[string]*dailyClaimProgress{},
		claimBusy:      map[string]bool{},
		manualNeed:     map[string]manualNeedEntry{},
		mintSlot:       make(chan struct{}, 1),
		results:        map[string]JobResult{},
		renewBusy:      map[string]bool{},
		renewNext:      map[string]time.Time{},
	}
}

func normalize(cfg Config) Config {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = allDayHours()
	}
	if cfg.BalanceRefreshMinutes <= 0 {
		cfg.BalanceRefreshMinutes = 5
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 2
	}
	if len(cfg.WinterCheckinHours) == 0 {
		cfg.WinterCheckinHours = []int{9, 15}
	}
	if cfg.TokenRenewDays <= 0 {
		cfg.TokenRenewDays = defaultTokenRenewDays
	}
	if cfg.TokenRenewDays > maxTokenRenewDays {
		cfg.TokenRenewDays = maxTokenRenewDays
	}
	if cfg.DailyClaimMinInterval < 0 {
		cfg.DailyClaimMinInterval = 0
	}
	return cfg
}

// Configure 热更新参数。
func (s *Scheduler) Configure(fn func(*Config)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.cfg)
	s.cfg = normalize(s.cfg)
}

// Config 返回当前参数。
func (s *Scheduler) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Run 起主循环（每分钟检查一次时点）。
func (s *Scheduler) Run(ctx context.Context) {
	s.runDueJobs(ctx, time.Now())
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.runDueJobs(ctx, now)
		}
	}
}

// StartBalanceRefresh 起独立的余额刷新循环（分钟级，不受「小时」约束）。
func (s *Scheduler) StartBalanceRefresh(ctx context.Context) {
	// 启动后先等 20 秒：让服务先开始接流量，避免启动瞬间打一堆上游请求。
	select {
	case <-ctx.Done():
		return
	case <-time.After(20 * time.Second):
	}
	s.RefreshBalances(ctx)
	for {
		cfg := s.Config()
		// 关闭（或周期非法）时不退出循环，而是挂起一分钟再看：
		// 面板改开关要能热生效，退出 goroutine 就再也起不来了。
		if !cfg.BalanceRefreshEnabled {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
				continue
			}
		}
		interval := time.Duration(cfg.BalanceRefreshMinutes) * time.Minute
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
			s.RefreshBalances(ctx)
		}
	}
}

// allDayHours 返回 0-23 全部小时（保活的默认检查范围）。
func allDayHours() []int {
	hours := make([]int, 24)
	for i := range hours {
		hours[i] = i
	}
	return hours
}

// runDueJobs 检查当前时点该跑哪些任务。
func (s *Scheduler) runDueJobs(ctx context.Context, now time.Time) {
	cfg := s.Config()
	hourKey := now.In(shanghai()).Format("2006-01-02T15")
	hour := now.In(shanghai()).Hour()

	checkinDue := cfg.CheckinEnabled && containsInt(cfg.CheckinHours, hour)
	if checkinDue && s.markIfNew("checkin", hourKey) {
		go s.checkinAll(ctx)
	}
	// 每小时自动补领积分（新人两笔一次性奖励 + 每日 300）：签到只在配置的小时跑
	// 一次，浏览器过滑块失败一次就丢掉当天 300 / 3000，必须跨时段自动重试。
	// 签到时段交给 checkinAll（它内部也会领），避开同一小时重复开浏览器。
	if (cfg.DailyClaimEnabled || cfg.CheckinEnabled) && !checkinDue && s.markIfNew("points", hourKey) {
		go s.pointsAutoAll(ctx)
	}
	if cfg.KeepaliveEnabled && containsInt(cfg.KeepaliveHours, hour) && s.markIfNew("keepalive", hourKey) {
		go s.keepaliveAll(ctx)
	}
	if cfg.WinterCheckinEnabled && containsInt(cfg.WinterCheckinHours, hour) && s.markIfNew("winter", hourKey) {
		go s.winterAll(ctx)
	}
}

// markIfNew 同一次「小时键」只允许跑一次；返回 true 表示本次应当执行。
func (s *Scheduler) markIfNew(job, key string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.lastRun[job] == key {
		return false
	}
	s.lastRun[job] = key
	return true
}

// ---------------------------------------------------------------------------
// 每日签到

// CheckinOutcome 是单账号签到结果。
type CheckinOutcome struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Status   string `json:"status"` // ok / already / pending / unbound / ineligible / failed
	Credits  int64  `json:"credits"`
	Message  string `json:"message"`
	// DeviceBound 是上游可信设备绑定态：bound / unbound / ""（没取到）。
	DeviceBound string `json:"device_bound,omitempty"`
}

// CheckinAccount 对单个账号执行签到。
//
// 返回的 Status：
//
//	already    今天已有 daily_grant（最理想，不用做任何事）
//	ok         本次 claim 后确认到账
//	pending    上游今天还没发（新号 / 未到发放时点 / 设备状态没取到）
//	unbound    没绑可信设备 ⇒ 上游不会发每日积分，去官方客户端登录一次才可能绑上
//	ineligible 绑了设备却从未发过每日积分（极少见，保留兜底）
//	manual     自动过验证失败 / 验证码被上游拒，需在面板内嵌浏览器里手动过验证
//	failed     真的失败了（网络 / 凭证问题）
func (s *Scheduler) CheckinAccount(ctx context.Context, a *auth.Auth) CheckinOutcome {
	out := CheckinOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname}
	checked, credits, err := s.up.CheckinStatus(ctx, a)
	if err != nil {
		out.Status = "failed"
		out.Message = err.Error()
		return out
	}
	out.Credits = credits
	s.pool.NoteCredits(a.UID, credits)
	if checked {
		out.Status = "already"
		out.Message = "今日每日积分已到账"
		s.clearManualClaim(a.UID)
		_ = a.SaveAtomic()
		return out
	}
	// 新版（2026-12-09 起上游改为手动领取）：先走 daily-claim 自动代领。
	// 老上游没有 daily_point_claim 字段时返回 ok=false，继续走下面的旧口径。
	if s.Config().DailyClaimEnabled && s.beginClaim(a.UID) {
		oc, done := s.tryDailyClaim(ctx, a)
		s.endClaim(a.UID)
		if done {
			if oc.Credits == 0 {
				oc.Credits = out.Credits
			}
			if oc.Nickname == "" {
				oc.Nickname = out.Nickname
			}
			return oc
		}
	}
	// 未到账：先补一次登录领取（幂等），再以流水复核。
	granted, claimErr := s.up.CheckinClaim(ctx, a)
	today, ever, billErr := s.up.DailyGrant(ctx, a)
	if billErr == nil && today {
		// 流水确认到账就记「今天已签」：granted=false 只说明本次领取是空操作，
		// 不影响「今日已发放」这个事实（漏记会让面板一直显示未签）。
		a.MarkCheckedIn()
		out.Status = "ok"
		if granted {
			out.Message = "本次领取成功，流水已确认到账"
		} else {
			out.Message = "上游今日已发放（本次领取为幂等空操作）"
		}
		_ = a.SaveAtomic()
		return out
	}
	if claimErr != nil && billErr != nil {
		out.Status = "failed"
		out.Message = fmt.Sprintf("领取失败：%v；流水查询也失败：%v", claimErr, billErr)
		return out
	}
	// 注册时间与设备绑定态一起拿（一次 user_info，带落盘缓存）。
	prof, known := s.profile(ctx, a)
	out.DeviceBound = prof.state()
	// 今天注册的号：bills 里必然一条 daily_grant 都没有，那是还没到发放时点。
	// 这条必须排在「从来没有」前面——否则刚注册几小时的号会被报成无资格
	// （实测踩过：手机号新号 17:07 注册、17:15 报「历史上从未获得」）。
	if reg := prof.createdAt; !reg.IsZero() &&
		reg.In(shanghai()).Format("2006-01-02") == time.Now().In(shanghai()).Format("2006-01-02") {
		out.Status = "pending"
		out.Message = "账号今天注册，每日积分次日首批发放"
		return out
	}
	if billErr == nil && !ever {
		if !known {
			// 设备态没取到就不能下「无资格」的结论：那是猜的。待定比谎报好。
			out.Status = "pending"
			out.Message = "历史上没有发放记录，且可信设备状态未取到，稍后重试"
			return out
		}
		if prof.DeviceState == "unbound" {
			// 实测根因：没绑可信设备上游就不发每日积分，claim 再多轮也不会到账。
			// 这不是失败，也不是「上游未开通」，得让用户看到真正该做的事。
			out.Status = "unbound"
			out.Message = "账号未绑定可信设备，上游不会发放每日积分；需在官方客户端登录一次完成设备绑定"
			return out
		}
		// 刚绑上设备的号要给它一个宽限期。
		//
		// 这条 ineligible 是在「绑定只能靠用户去官方客户端、代码侧补不了」的
		// 前提下写的：那时 bound=true 却从没发过分，基本就是上游真不给。
		// 自从补绑接口打通（/devices_current_bind），情况变了 —— 我们刚把号
		// 绑上，流水里当然一条 daily_grant 都没有。此时判 ineligible 等于
		// 「绑好了也永远不再检查」，白白把这批号废掉。
		// 绑定时刻未知（老凭证没有 device_bound_at）。
		//
		// 我们自己的补绑一定会写这个字段，所以「未知」= 绑定发生在系统之外
		// （用户在官方客户端绑的，或早于该字段引入）。这种情况沿用原判断：
		// 老号 + 从未发分 = 上游确实不给，判 ineligible。
		// 但必须留一条出路——万一用户刚在客户端绑过，点一次「补绑设备」
		// 就能把时刻补上，之后就进入宽限期正常参与签到。
		since, sinceKnown := boundRecently(a.DeviceBoundAt, time.Now())
		if sinceKnown && since < deviceBindGrace {
			out.Status = "pending"
			out.Message = fmt.Sprintf("刚补绑可信设备 %s，等上游首次发放（每日积分发放时点不固定）",
				since.Round(time.Minute))
			return out
		}
		out.Status = "ineligible"
		if sinceKnown {
			out.Message = "该账号已绑设备但历史上从未获得每日积分，无需签到"
		} else {
			out.Message = "该账号已绑设备但历史无发放记录（绑定时刻未知）；若刚在客户端绑过，" +
				"点「补绑设备」同步状态后即可参与签到"
		}
		return out
	}
	out.Status = "pending"
	out.Message = "上游今日尚未发放，稍后再试"
	return out
}

// tryDailyClaim 走新版「每日 300 手动领取」的网关自动代领：setting_info → 无头浏览器
// 过阿里云滑块验证码 → prepare → daily-claim（立即提交）。
//
// 顺序必须是「先取票、再申请 claim_token、马上提交」：claim_token 有时效，而
// 浏览器铸造验证码要排队（全局串行 + 间隔），先 prepare 再等浏览器会让 token
// 在排队期间过期（2026-12-16 线上实测 claim_token_invalid）。
//
// 返回 done=true 表示已经得出结论（成功或失败），调用方直接采用；
// done=false 表示上游没有这套接口 / 没开启，调用方退回旧的流水+设备判定口径。
func (s *Scheduler) tryDailyClaim(ctx context.Context, a *auth.Auth) (CheckinOutcome, bool) {
	out := CheckinOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname}
	state, err := s.up.DailyClaimState(ctx, a)
	if err != nil {
		// 老上游没有这个接口/字段（404 / 缺字段）——不是失败，交回旧逻辑；
		// 网络/服务错误则如实报失败，别拿旧口径（可能误判 ineligible）顶包。
		if errors.Is(err, upstream.ErrDailyClaimUnsupported) {
			return out, false
		}
		var ue *upstream.Error
		if errors.As(err, &ue) && (ue.Status == http.StatusNotFound || ue.Kind == upstream.ErrNotFound) {
			return out, false
		}
		out.Status = "failed"
		out.Message = "查询每日领取状态失败：" + err.Error()
		return out, true
	}
	if !state.Enabled {
		return out, false
	}
	if state.Status == "claimed" {
		a.MarkCheckedIn()
		_ = a.SaveAtomic()
		s.clearManualClaim(a.UID)
		out.Status = "ok"
		out.Message = "今日每日积分已领取（claim 状态 claimed）"
		out.Credits = s.refreshCredits(ctx, a)
		return out, true
	}
	if state.Status != "claimable" {
		return out, false
	}

	// claimable：过验证码 → prepare → 立刻提交。票据被拒或 token 过期时换一套重试一次。
	const maxAttempts = 2
	var lastErr error
	var lastPoints int64
	mintFailed := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		param, cerr := s.mintCaptchaPaced(ctx)
		if cerr != nil {
			if errors.Is(cerr, errManualCaptchaBusy) {
				out.Status = "pending"
				out.Message = "验证码正由手动验证会话完成中，稍后自动重试"
				return out, true
			}
			mintFailed = true
			lastErr = fmt.Errorf("验证码失败：%w", cerr)
			break
		}
		token, points, perr := s.up.DailyClaimPrepare(ctx, a)
		if perr != nil {
			lastErr = fmt.Errorf("申请领取失败：%w", perr)
			break
		}
		lastPoints = points
		status, serr := s.up.DailyClaimSubmit(ctx, a, token, param)
		if serr == nil && (status == "claimed" || status == "success" || status == "ok") {
			a.MarkCheckedIn()
			_ = a.SaveAtomic()
			s.clearManualClaim(a.UID)
			if lastPoints <= 0 {
				lastPoints = state.Points
			}
			out.Status = "ok"
			out.Message = fmt.Sprintf("每日积分自动领取成功（+%d 分）", lastPoints)
			out.Credits = s.refreshCredits(ctx, a)
			return out, true
		}
		if serr != nil {
			lastErr = serr
			if upstream.IsRetryableDailyClaimError(serr) && attempt < maxAttempts {
				continue
			}
			break
		}
		lastErr = fmt.Errorf("领取返回未知状态 %q", status)
		break
	}
	// 自动过验证失败（浏览器侧异常）或上游判票据无效：这不是普通失败，而是
	// 「需要人手动过安全验证」——记下待手动标记，面板给该账号显示「手动验证」
	// 入口（内嵌浏览器里拖一次滑块，成功后由 ManualDailyClaim 提交）。
	if (mintFailed && manualCaptchaError(lastErr)) || upstream.IsCaptchaInvalid(lastErr) {
		note := "自动过验证失败，需手动完成安全验证"
		if lastErr != nil {
			note = "自动过验证失败：" + lastErr.Error()
		}
		if !mintFailed {
			note = "上游判定验证码票据无效（captcha_invalid），需手动完成安全验证"
		}
		s.noteManualClaim(a.UID, note)
		out.Status = "manual"
		if lastErr != nil {
			out.Message = "每日积分自动领取遇到安全验证，需在内嵌浏览器中手动完成：" + lastErr.Error()
		} else {
			out.Message = "每日积分自动领取遇到安全验证，需在内嵌浏览器中手动完成"
		}
		return out, true
	}
	out.Status = "failed"
	if lastErr != nil {
		out.Message = "每日积分自动领取失败：" + lastErr.Error()
	} else {
		out.Message = "每日积分自动领取失败：未知错误"
	}
	return out, true
}

// manualCaptchaError 判断验证码失败是否属于「人看着页面也许能过」的类型。
// 找不到浏览器是配置错误，手动会话同样开不起来，不标成需手动。
func manualCaptchaError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return !strings.Contains(msg, "找不到 Chrome") && !strings.Contains(msg, "浏览器路径不存在")
}

// refreshCredits 领取后回读余额（失败返回 0，调用方保留旧值）。
func (s *Scheduler) refreshCredits(ctx context.Context, a *auth.Auth) int64 {
	usage, err := s.up.UserEntUsageDetail(ctx, a)
	if err != nil {
		return 0
	}
	s.pool.NoteCredits(a.UID, usage.Remain)
	return usage.Remain
}

// ---------------------------------------------------------------------------
// 自动领取积分（新人一次性奖励 + 每日 300）

// maxDailyClaimFailures 是单账号每日 300 自动领取的当天失败上限。
//
// 每小时一轮，最多试 6 次（覆盖白天到夜间），避免验证码服务异常时整天空转
// 无头浏览器；成功一次后当天不再请求上游（内存里记 done）。
const maxDailyClaimFailures = 6

// dailyClaimProgress 是账号当日每日 300 的进程内进度。
type dailyClaimProgress struct {
	day      string
	done     bool
	failures int
}

// beginClaim 占用某账号的领取动作名额；同一账号同时只允许一个领取流程
// （签到与每小时补领可能在同一时段碰头，不能同时开两个无头浏览器）。
func (s *Scheduler) beginClaim(uid string) bool {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if s.claimBusy == nil {
		s.claimBusy = map[string]bool{}
	}
	if s.claimBusy[uid] {
		return false
	}
	s.claimBusy[uid] = true
	return true
}

func (s *Scheduler) endClaim(uid string) {
	s.autoMu.Lock()
	delete(s.claimBusy, uid)
	s.autoMu.Unlock()
}

// endpointUnsupported 把「上游没有这个接口」（404）当成已结算：
// 老上游没有移动端奖励接口时不该每周每小时都重试并刷错误日志。
func endpointUnsupported(err error) error {
	if err == nil {
		return nil
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && (ue.Status == http.StatusNotFound || ue.Kind == upstream.ErrNotFound) {
		return nil
	}
	return err
}

// ensureWelcomeGrants 自动领取新人两笔一次性奖励（桌面端 + 移动端，各 3000，幂等）。
//
// 只在本次进程内两笔请求都确认成功（含「已领过」的 granted=false）后才记
// settled；任一请求报错就留给下一轮重试——实测桌面端 grant 首次会回 HTTP 500，
// 重试一次即成功，不能因为一次抖动把 3000 分弄丢。
func (s *Scheduler) ensureWelcomeGrants(ctx context.Context, a *auth.Auth) (desktop, mobile bool, err error) {
	if a == nil || a.UID == "" {
		return false, false, nil
	}
	s.autoMu.Lock()
	settled := s.welcomeSettled[a.UID]
	s.autoMu.Unlock()
	if settled {
		return false, false, nil
	}
	if !s.beginClaim(a.UID) {
		return false, false, nil
	}
	defer s.endClaim(a.UID)

	desktop, derr := s.up.CheckinClaim(ctx, a)
	mobile, merr := s.up.ClaimMobileGrant(ctx, a)
	derr = endpointUnsupported(derr)
	merr = endpointUnsupported(merr)
	if derr == nil && merr == nil {
		s.autoMu.Lock()
		if s.welcomeSettled == nil {
			s.welcomeSettled = map[string]bool{}
		}
		s.welcomeSettled[a.UID] = true
		s.autoMu.Unlock()
	}
	if desktop || mobile {
		gained := int64(0)
		if desktop {
			gained += 3000
		}
		if mobile {
			gained += 3000
		}
		s.refreshCredits(ctx, a)
		_ = a.SaveAtomic()
		log.Printf("[scheduler] 新人一次性奖励 %s +%d 分（桌面端=%v 移动端=%v）", a.UID, gained, desktop, mobile)
	}
	switch {
	case derr != nil && merr != nil:
		return desktop, mobile, fmt.Errorf("桌面端: %v；移动端: %v", derr, merr)
	case derr != nil:
		return desktop, mobile, fmt.Errorf("桌面端: %w", derr)
	case merr != nil:
		return desktop, mobile, fmt.Errorf("移动端: %w", merr)
	}
	return desktop, mobile, nil
}

// ensureDailyClaimToday 自动领取该账号当日的每日 300（无头浏览器过滑块）。
//
// 返回 done=true 表示本轮有明确结论（成功或失败）；done=false 表示上游没有
// 这套接口 / 未启用 / 状态未知，交给调用方按跳过处理（下轮再查，不记失败）。
func (s *Scheduler) ensureDailyClaimToday(ctx context.Context, a *auth.Auth) (CheckinOutcome, bool) {
	if a == nil || a.UID == "" || !s.Config().DailyClaimEnabled {
		return CheckinOutcome{}, false
	}
	day := time.Now().In(shanghai()).Format("2006-01-02")
	s.autoMu.Lock()
	st := s.dailyProgress[a.UID]
	if st != nil && st.day == day && (st.done || st.failures >= maxDailyClaimFailures) {
		s.autoMu.Unlock()
		return CheckinOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname, Status: "skipped"}, false
	}
	s.autoMu.Unlock()
	if !s.beginClaim(a.UID) {
		return CheckinOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname, Status: "skipped"}, false
	}
	defer s.endClaim(a.UID)

	out, done := s.tryDailyClaim(ctx, a)
	if !done {
		return out, false
	}
	if out.Status == "pending" {
		// 手动验证会话占用验证码浏览器时的临时状态：不算失败次数，下轮重试。
		return out, true
	}
	if out.Status == "ok" {
		s.autoMu.Lock()
		if s.dailyProgress == nil {
			s.dailyProgress = map[string]*dailyClaimProgress{}
		}
		s.dailyProgress[a.UID] = &dailyClaimProgress{day: day, done: true}
		s.autoMu.Unlock()
		s.pool.NoteCheckedIn(a.UID, time.Now())
		return out, true
	}
	s.autoMu.Lock()
	st = s.dailyProgress[a.UID]
	if st == nil || st.day != day {
		st = &dailyClaimProgress{day: day}
		s.dailyProgress[a.UID] = st
	}
	st.failures++
	s.autoMu.Unlock()
	return out, true
}

// ClaimDailyFor 立即尝试一次该账号的每日 300 自动领取（新号入池 / 面板按需调用）。
func (s *Scheduler) ClaimDailyFor(ctx context.Context, a *auth.Auth) CheckinOutcome {
	if a == nil {
		return CheckinOutcome{Status: "skipped"}
	}
	out, _ := s.ensureDailyClaimToday(ctx, a)
	if out.UID == "" {
		out = CheckinOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname, Status: "skipped"}
	}
	return out
}

// pointsAutoAll 自动领取所有可自动化的积分：新人两笔一次性奖励（幂等）与
// 每日 300（无头浏览器过滑块）。
//
// 签到时段之外每小时跑一次：签到只在配置小时跑一次，浏览器过滑块失败一次
// 就会丢掉当天 300 / 3000，必须跨时段自动重试。本轮失败的账号下一小时还会
// 再来（每日 300 有 maxDailyClaimFailures 上限）。
func (s *Scheduler) pointsAutoAll(ctx context.Context) JobResult {
	started := time.Now()
	result := JobResult{Job: "points", StartedAt: started}
	uids := s.pool.UIDs()
	cfg := s.Config()
	workers := cfg.Concurrency
	if workers <= 0 {
		workers = 1
	}
	// 每日领取的验证码铸造是全局串行 + 带最小间隔的（mintCaptchaPaced），排在
	// 队列后面的账号要把整轮排队时间算进单号预算，否则会被固定的 4 分钟超时误杀，
	// 还平白消耗当天的失败次数。预算只是上限，每个具体步骤各自还有超时。
	itemBudget := 4 * time.Minute
	if cfg.DailyClaimEnabled {
		itemBudget += time.Duration(len(uids)) * (time.Duration(cfg.DailyClaimMinInterval)*time.Second + 2*time.Minute)
	}
	run := make(chan string, len(uids))
	for _, uid := range uids {
		run <- uid
	}
	close(run)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for uid := range run {
				if ctx.Err() != nil {
					return
				}
				entry, ok := s.pool.Get(uid)
				if !ok {
					continue
				}
				if entry.Disabled && !cfg.IncludeDisabled {
					mu.Lock()
					result.Skipped++
					mu.Unlock()
					continue
				}
				a := s.pool.AuthByUID(uid)
				if a == nil {
					continue
				}
				itemCtx, cancel := context.WithTimeout(ctx, itemBudget)
				desktop, mobile, werr := s.ensureWelcomeGrants(itemCtx, a)
				out, dailyDone := s.ensureDailyClaimToday(itemCtx, a)
				cancel()

				gained := desktop || mobile
				dailyOK := dailyDone && out.Status == "ok"
				dailyManual := dailyDone && out.Status == "manual"
				dailyPending := dailyDone && out.Status == "pending"
				var errs, notes []string
				if werr != nil {
					errs = append(errs, "一次性奖励: "+werr.Error())
				}
				if dailyDone && out.Status != "ok" && !dailyPending {
					errs = append(errs, "每日 300: "+orDefaultText(out.Message, out.Status))
				}
				if dailyPending {
					notes = append(notes, "每日 300: "+orDefaultText(out.Message, out.Status))
				}

				mu.Lock()
				switch {
				case len(errs) > 0:
					result.Failed++
					if dailyManual {
						result.Manual++
					}
				case gained || dailyOK:
					result.OK++
				default:
					result.Skipped++
				}
				var parts []string
				if gained {
					parts = append(parts, "新人一次性奖励到账")
				}
				if dailyOK {
					parts = append(parts, out.Message)
				}
				parts = append(parts, notes...)
				parts = append(parts, errs...)
				if len(parts) > 0 {
					who := a.Snapshot().Nickname
					if who == "" {
						who = uid
					}
					result.Details = append(result.Details,
						fmt.Sprintf("%s(%s): %s", who, uid, strings.Join(parts, "；")))
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	result.EndedAt = time.Now()
	s.recordResult(result)
	if result.OK > 0 || result.Failed > 0 {
		log.Printf("[scheduler] 自动领积分完成：成功 %d / 跳过 %d / 失败 %d（%s）",
			result.OK, result.Skipped, result.Failed, result.EndedAt.Sub(result.StartedAt).Round(time.Second))
	}
	return result
}

// orDefaultText 返回 s，空串时返回兜底文案。
func orDefaultText(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// deviceBindGrace 是「刚绑上设备」的宽限期。
//
// 每日 +300 的发放时点不固定（实测出现 00:00 / 00:21 / 09:25 / 13:30 等），
// 所以绑完当天没看到流水是正常的，不能马上判死。3 天足够覆盖周末式的延迟，
// 又不至于让真无资格的号一直占用签到请求。
const deviceBindGrace = 72 * time.Hour

// boundRecently 报告设备绑定距今多久。未记录绑定时刻时 ok=false：
// 那是「不知道」，不该被当成「很久以前」而立刻判 ineligible。
func boundRecently(boundAt string, now time.Time) (time.Duration, bool) {
	if strings.TrimSpace(boundAt) == "" {
		return 0, false
	}
	at, err := time.Parse(time.RFC3339, boundAt)
	if err != nil {
		return 0, false
	}
	return now.Sub(at), true
}

// deviceProfile 是账号上游资料的本地视图（含「这份资料新不新」）。
type deviceProfile struct {
	createdAt   time.Time
	DeviceBound bool
	DeviceState string
}

// state 归一成 bound / unbound / ""（未知），供面板直接展示。
func (p deviceProfile) state() string { return p.DeviceState }

// deviceCacheTTL 是设备绑定态的复用时长。
//
// 绑不绑设备是低频变化（用户去官方客户端登录一次才会变），但签到是每天跑的，
// 不缓存就等于每天给每个号多打一次 user_info。12 小时：一天最多两次。
const deviceCacheTTL = 12 * time.Hour

// profile 取账号的上游资料，带落盘缓存。
//
// 返回的 known=false 表示「确实不知道设备态」（查询失败且没有可用缓存），
// 调用方据此走「待定」而不是「无资格」——把网络抖动说成账号无资格是谎报。
func (s *Scheduler) profile(ctx context.Context, a *auth.Auth) (prof deviceProfile, known bool) {
	snap := a.Snapshot()
	prof.createdAt = a.RegisterTime()
	prof.DeviceBound = snap.DeviceBound == "bound"
	prof.DeviceState = snap.DeviceBound

	cached := snap.DeviceBound != "" && snap.DeviceCheckedAt != ""
	if cached {
		if at, err := time.Parse(time.RFC3339, snap.DeviceCheckedAt); err == nil {
			cached = time.Since(at) < deviceCacheTTL
		} else {
			cached = false
		}
	}
	if cached && !prof.createdAt.IsZero() {
		return prof, true
	}

	remote, err := s.up.UserProfile(ctx, a)
	if err != nil {
		// 查询失败：有旧缓存就继续用旧的（但 known 仍为 true，因为知道的是事实），
		// 没缓存就承认不知道。
		return prof, snap.DeviceBound != ""
	}
	if !remote.CreatedAt.IsZero() {
		prof.createdAt = remote.CreatedAt
	}
	prof.DeviceBound = remote.DeviceBound
	prof.DeviceState = remote.DeviceState
	if prof.DeviceState == "" {
		prof.DeviceState = map[bool]string{true: "bound", false: "unbound"}[remote.DeviceBound]
	}
	a.Apply(func(d *auth.Data) {
		if !remote.CreatedAt.IsZero() {
			d.RegisterAt = remote.CreatedAt.Format(time.RFC3339)
		}
		d.DeviceBound = prof.DeviceState
		d.DeviceCheckedAt = time.Now().Format(time.RFC3339)
		// 会员权益与设备态同一次 user_info 带回来（付费号 / 普号区分）。
		d.Paid = remote.Paid
		d.PaidUntil = remote.PaidUntil
		d.PlanCheckedAt = time.Now().Format(time.RFC3339)
	})
	_ = a.SaveAtomic()
	return prof, true
}

// checkinAll 对全池账号跑一轮签到。
func (s *Scheduler) checkinAll(ctx context.Context) JobResult {
	started := time.Now()
	result := JobResult{Job: "checkin", StartedAt: started}
	uids := s.pool.UIDs()
	cfg := s.Config()
	run := make(chan string, len(uids))
	for _, uid := range uids {
		run <- uid
	}
	close(run)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for uid := range run {
				if ctx.Err() != nil {
					return
				}
				entry, ok := s.pool.Get(uid)
				if !ok {
					continue
				}
				if entry.Disabled && !cfg.IncludeDisabled {
					mu.Lock()
					result.Skipped++
					mu.Unlock()
					continue
				}
				a := s.pool.AuthByUID(uid)
				if a == nil {
					continue
				}
				outcome := s.CheckinAccount(ctx, a)
				mu.Lock()
				switch outcome.Status {
				case "ok", "already":
					result.OK++
					s.pool.NoteCheckedIn(uid, time.Now())
				case "pending", "ineligible", "unbound":
					// unbound 归这里而不是 default：没绑设备是账号状态，不是本次
					// 执行的失败。算进 failed 会让面板每天都有一条红字，
					// 反而把真正的网络/凭证错误淹掉。
					result.Skipped++
				default:
					result.Failed++
					if outcome.Status == "manual" {
						// manual 仍计入 Failed（今天确实没领到），单独计数供面板
						// 提示「有 N 个号需手动过验证」。
						result.Manual++
					}
				}
				result.Details = append(result.Details,
					fmt.Sprintf("%s(%s): %s — %s", displayName(outcome), uid, outcome.Status, outcome.Message))
				mu.Unlock()
				// 顺手补齐新人两笔一次性奖励：失败不记失败（下轮自动重试），
				// 已在后台结算过的号是内存里的空操作。
				if _, _, werr := s.ensureWelcomeGrants(ctx, a); werr != nil {
					log.Printf("[scheduler] 新人一次性奖励 %s: %v", a.UID, werr)
				}
			}
		}()
	}
	wg.Wait()
	result.EndedAt = time.Now()
	s.recordResult(result)
	log.Printf("[scheduler] 签到完成：成功 %d / 跳过 %d / 失败 %d（%s）",
		result.OK, result.Skipped, result.Failed, result.EndedAt.Sub(result.StartedAt).Round(time.Second))
	return result
}

// CheckinAll 供面板手动触发。
func (s *Scheduler) CheckinAll(ctx context.Context) JobResult { return s.checkinAll(ctx) }

// CheckinOne 供面板手动触发单号签到。
func (s *Scheduler) CheckinOne(ctx context.Context, uid string) (CheckinOutcome, error) {
	a := s.pool.AuthByUID(uid)
	if a == nil {
		return CheckinOutcome{}, fmt.Errorf("账号 %s 不存在", uid)
	}
	out := s.CheckinAccount(ctx, a)
	if out.Status == "ok" || out.Status == "already" {
		s.pool.NoteCheckedIn(uid, time.Now())
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 冬季打卡挑战（2026-winter）

// WinterOutcome 是单账号冬季打卡结果。
type WinterOutcome struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Status   string `json:"status"` // ok / already / skipped / pending / failed
	Message  string `json:"message"`
	Date     string `json:"date,omitempty"`
	CaseName string `json:"case_name,omitempty"`
}

// WinterAccount 对单个账号执行当日冬季打卡。
func (s *Scheduler) WinterAccount(ctx context.Context, a *auth.Auth) WinterOutcome {
	out := WinterOutcome{UID: a.UID, Nickname: a.Snapshot().Nickname}
	res := s.up.RunWinterCheckin(ctx, a)
	out.Status = res.Status
	out.Message = res.Message
	out.Date = res.Date
	out.CaseName = res.CaseName
	return out
}

// winterAll 对全池账号跑一轮冬季打卡。
func (s *Scheduler) winterAll(ctx context.Context) JobResult {
	started := time.Now()
	result := JobResult{Job: "winter", StartedAt: started}
	uids := s.pool.UIDs()
	cfg := s.Config()
	run := make(chan string, len(uids))
	for _, uid := range uids {
		run <- uid
	}
	close(run)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for uid := range run {
				if ctx.Err() != nil {
					return
				}
				entry, ok := s.pool.Get(uid)
				if !ok {
					continue
				}
				if entry.Disabled && !cfg.IncludeDisabled {
					mu.Lock()
					result.Skipped++
					mu.Unlock()
					continue
				}
				a := s.pool.AuthByUID(uid)
				if a == nil {
					continue
				}
				// 冬季打卡要跑一次 agent 对话（可能几十秒），单号设上限避免卡住整轮。
				itemCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
				outcome := s.WinterAccount(itemCtx, a)
				cancel()
				mu.Lock()
				switch outcome.Status {
				case "ok", "already":
					result.OK++
				case "skipped", "pending":
					result.Skipped++
				default:
					result.Failed++
				}
				who := outcome.Nickname
				if who == "" {
					who = uid
				}
				result.Details = append(result.Details,
					fmt.Sprintf("%s(%s): %s — %s", who, uid, outcome.Status, outcome.Message))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	result.EndedAt = time.Now()
	s.recordResult(result)
	if result.OK > 0 || result.Failed > 0 || result.Skipped > 0 {
		log.Printf("[scheduler] 冬季打卡完成：成功 %d / 跳过 %d / 失败 %d（%s）",
			result.OK, result.Skipped, result.Failed, result.EndedAt.Sub(result.StartedAt).Round(time.Second))
	}
	return result
}

// WinterCheckinAll 供面板手动触发。
func (s *Scheduler) WinterCheckinAll(ctx context.Context) JobResult { return s.winterAll(ctx) }

// WinterCheckinOne 供面板手动触发单号冬季打卡。
func (s *Scheduler) WinterCheckinOne(ctx context.Context, uid string) (WinterOutcome, error) {
	a := s.pool.AuthByUID(uid)
	if a == nil {
		return WinterOutcome{}, fmt.Errorf("账号 %s 不存在", uid)
	}
	return s.WinterAccount(ctx, a), nil
}

// ---------------------------------------------------------------------------
// 保活

// keepaliveAll 给所有账号做一次「临期就续期」。
//
// 两条续期通道按账号有没有 refresh_token 分流：
//   - 有 refresh_token：走原有 RefreshTokenIfNeeded（桌面端授权号）；
//   - 无 refresh_token（短信/密码登录的 IAM 票）：走 RenewAccountToken，
//     临期时密码重登换新票，没密码的先自动设密并落盘。
func (s *Scheduler) keepaliveAll(ctx context.Context) JobResult {
	started := time.Now()
	result := JobResult{Job: "keepalive", StartedAt: started}
	cfg := s.Config()
	passwordRenewed, passwordSet := 0, 0
	for _, uid := range s.pool.UIDs() {
		if ctx.Err() != nil {
			break
		}
		entry, ok := s.pool.Get(uid)
		if !ok {
			continue
		}
		// 自动禁用（登录态连续失效）的号即使没开 IncludeDisabled 也要尝试续期：
		// 续期成功正是它唯一的自动恢复路径；人工禁用仍按原规则跳过。
		allowAutoDisabled := cfg.TokenRenewEnabled && entry.AutoDisabled
		if entry.Disabled && !cfg.IncludeDisabled && !allowAutoDisabled {
			result.Skipped++
			continue
		}
		a := s.pool.AuthByUID(uid)
		if a == nil {
			result.Skipped++
			continue
		}
		if !a.CanRefresh() {
			if !cfg.TokenRenewEnabled {
				result.Skipped++
				continue
			}
			oc := s.RenewAccountToken(ctx, a)
			switch oc.Status {
			case "renewed", "renewed_password_set":
				result.OK++
				passwordRenewed++
				if oc.Status == "renewed_password_set" {
					passwordSet++
				}
				who := orDefaultText(oc.Nickname, uid)
				result.Details = append(result.Details,
					fmt.Sprintf("%s(%s): %s（新到期 %s）", who, uid, oc.Message, formatExpiry(oc.ExpiresAt)))
				log.Printf("[scheduler] 账号 %s(%s) %s，新到期 %s", who, uid, oc.Message, formatExpiry(oc.ExpiresAt))
			case "failed":
				result.Failed++
				who := orDefaultText(oc.Nickname, uid)
				result.Details = append(result.Details,
					fmt.Sprintf("%s(%s): %s", who, uid, oc.Message))
				log.Printf("[scheduler] 账号 %s(%s) 临期续期失败：%s", who, uid, oc.Message)
			default:
				result.Skipped++
			}
			continue
		}
		// 窗口 6h，而调度按小时检查（见 runDueJobs）：窗口必须大于间隔，
		// 否则 token 会在两次检查之间过期。旧配置一天只查一次，等于 75% 漏判。
		refreshed, err := s.up.RefreshTokenIfNeeded(ctx, a, 6*time.Hour)
		if err != nil {
			result.Failed++
			result.Details = append(result.Details, fmt.Sprintf("%s: %v", uid, err))
			s.pool.Update(uid, func(st *pool.State) { st.LastError = "保活续期失败: " + err.Error() })
			continue
		}
		if refreshed {
			result.OK++
		} else {
			result.Skipped++
		}
	}
	result.EndedAt = time.Now()
	s.recordResult(result)
	if result.OK > 0 || result.Failed > 0 {
		log.Printf("[scheduler] 保活完成：续期 %d（密码重登 %d，其中自动设密 %d）/ 跳过 %d / 失败 %d",
			result.OK, passwordRenewed, passwordSet, result.Skipped, result.Failed)
	}
	return result
}

// KeepaliveAll 供面板手动触发。
func (s *Scheduler) KeepaliveAll(ctx context.Context) JobResult { return s.keepaliveAll(ctx) }

// ---------------------------------------------------------------------------
// 余额刷新

// RefreshBalances 刷新全池积分，并在「余额恢复」时解冻额度冷却。
func (s *Scheduler) RefreshBalances(ctx context.Context) JobResult {
	started := time.Now()
	result := JobResult{Job: "balance", StartedAt: started}
	cfg := s.Config()
	for _, uid := range s.pool.UIDs() {
		if ctx.Err() != nil {
			break
		}
		entry, ok := s.pool.Get(uid)
		if !ok {
			continue
		}
		if entry.Disabled && !cfg.IncludeDisabled {
			result.Skipped++
			continue
		}
		a := s.pool.AuthByUID(uid)
		if a == nil {
			continue
		}
		usage, err := s.up.UserEntUsageDetail(ctx, a)
		if err != nil {
			result.Failed++
			result.Details = append(result.Details, fmt.Sprintf("%s: %v", uid, err))
			continue
		}
		result.OK++
		s.pool.NoteCredits(uid, usage.Remain)
		s.pool.Update(uid, func(st *pool.State) {
			st.CreditAt = time.Now().Format(time.RFC3339)
		})
		_ = a.SaveAtomic()
		// 额度冷却 + 余额相对冷却时确实增加 → 自动解冻（不动人工禁用/暂停）。
		//
		// 不能看 usage.Remain > 0：plan_limit 的成因是「本次请求预估消耗 > 余额」，
		// 被冷却的号余额往往仍是正数（几十分的残值）。按 >0 解冻会让它们在每次
		// 重启/余额刷新时被放出来，撞同一个 1000007 再冷却 12h（2026-12-15 线上
		// 21:35 重启后 7 个号集体被放出来，6 秒~15 分钟后再次全灭）。只有余额
		// 高于冷却时的基线（每日 300 到账、邀请奖励等）才代表真的恢复可用。
		if entry.CooldownKind == "plan_limit" && entry.CooldownUntil > time.Now().Unix() && !entry.Disabled && !entry.Paused {
			base := entry.PlanBaseline
			if base <= 0 && entry.Credits > 0 {
				// 老状态没有基线：把已知余额记为基线并落盘（不能拿 NoteCredits 之后
				// 的值当基线，否则每日 300 到账后会被当成「没增长」永远不解冻）。
				base = entry.Credits
				s.pool.Update(uid, func(st *pool.State) {
					if st.PlanBaseline <= 0 {
						st.PlanBaseline = base
					}
				})
			}
			if base <= 0 {
				// 连基线都不知道（从未刷过余额）：先记基线，不解冻，等下一次增长。
				if usage.Remain > 0 {
					s.pool.Update(uid, func(st *pool.State) {
						if st.PlanBaseline <= 0 {
							st.PlanBaseline = usage.Remain
						}
					})
				}
			} else if usage.Remain > base && s.pool.RevivePlanLimit(uid) {
				log.Printf("[scheduler] %s 余额从 %d 增至 %d，已解除额度冷却", uid, base, usage.Remain)
			}
		}
	}
	result.EndedAt = time.Now()
	if result.Failed > 0 {
		log.Printf("[scheduler] 余额刷新：成功 %d / 失败 %d", result.OK, result.Failed)
	}
	s.recordResult(result)
	return result
}

// RefreshOne 刷新单号余额（面板调用）。
func (s *Scheduler) RefreshOne(ctx context.Context, uid string) (upstream.EntUsage, error) {
	a := s.pool.AuthByUID(uid)
	if a == nil {
		return upstream.EntUsage{}, fmt.Errorf("账号 %s 不存在", uid)
	}
	usage, err := s.up.UserEntUsageDetailWithExpiry(ctx, a)
	if err != nil {
		return usage, err
	}
	s.pool.NoteCredits(uid, usage.Remain)
	s.pool.Update(uid, func(st *pool.State) { st.CreditAt = time.Now().Format(time.RFC3339) })
	_ = a.SaveAtomic()
	return usage, nil
}

// ---------------------------------------------------------------------------
// 结果记录

func (s *Scheduler) recordResult(result JobResult) {
	s.resultMu.Lock()
	defer s.resultMu.Unlock()
	if s.results == nil {
		s.results = map[string]JobResult{}
	}
	s.results[result.Job] = result
}

// Results 返回最近结果。
func (s *Scheduler) Results() map[string]JobResult {
	s.resultMu.RLock()
	defer s.resultMu.RUnlock()
	out := make(map[string]JobResult, len(s.results))
	for k, v := range s.results {
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------------------
// 辅助

func shanghai() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func containsInt(list []int, v int) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func displayName(o CheckinOutcome) string {
	if o.Nickname != "" {
		return o.Nickname
	}
	return o.UID
}
