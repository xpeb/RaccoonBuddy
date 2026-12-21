// manual.go 每日 300 的「人工过安全验证」闭环。
//
// 自动无头浏览器过滑块遇到风控升级（滑块不弹 / 轨迹不被接受 / 上游判
// captcha_invalid）时，不再硬扛也不直接判死：tryDailyClaim 把账号记进
// manualNeed（面板账号行给「手动验证」按钮），用户点开面板内嵌浏览器，
// 在实时画面里亲手拖一次滑块；验证通过后浏览器侧把 captchaVerifyParam
// 交给本文件 ManualDailyClaim 完成 prepare → submit。
//
// 并发纪律：
//   - 全局只有一个验证码浏览器（mintSlot，容量 1）：手动会话整个生命周期
//     都占着它，自动铸造见 manualBusy 直接跳过本轮，不排队干等；
//   - **手动优先于自动**：自动铸造可能在「节流等待 + 最多 3 轮重试」里长时间占着
//     闸门（实测部署后启动即跑 pointsAutoAll，118 个号连续要票，用户点「过验证」
//     直接撞「验证码浏览器正忙」）。BeginManualClaim 会置 manualBusy、取消在途的
//     自动铸造（cancelAutoMint），再限时等闸门释放，而不是立刻报忙；
//   - 同一账号同时只能有一个领取动作（beginClaim）；
//   - 会话关闭时通过 ManualClaimLease.Release 归还闸门，并按最小间隔推迟
//     下一次自动铸造（同一出口短时间连续要票会触发验证码风控）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/upstream"
)

type manualNeedEntry struct {
	day  string
	note string
}

func todayKeyCST() string {
	return time.Now().In(shanghai()).Format("2006-01-02")
}

// noteManualClaim 记下某账号今天自动领取遇到安全验证、需要人工完成。
func (s *Scheduler) noteManualClaim(uid, note string) {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if s.manualNeed == nil {
		s.manualNeed = map[string]manualNeedEntry{}
	}
	s.manualNeed[uid] = manualNeedEntry{day: todayKeyCST(), note: note}
}

// clearManualClaim 清掉待手动标记（领取成功 / 已到账 / 手动完成时）。
func (s *Scheduler) clearManualClaim(uid string) {
	s.autoMu.Lock()
	delete(s.manualNeed, uid)
	s.autoMu.Unlock()
}

// ManualClaimPending 返回今天需要人工过安全验证的账号及原因（uid → note）。
// 供面板 overview 下发，账号行据此显示「需手动 / 手动验证」入口。
func (s *Scheduler) ManualClaimPending() map[string]string {
	today := todayKeyCST()
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	out := map[string]string{}
	for uid, e := range s.manualNeed {
		if e.day == today {
			out[uid] = e.note
		}
	}
	return out
}

// ManualClaimLease 是手动过验证会话占用的资源租约：全局验证码浏览器闸门 +
// 单账号领取锁。由内嵌浏览器会话的 OnClose 回调 Release（幂等）。
type ManualClaimLease struct {
	s    *Scheduler
	a    *auth.Auth
	uid  string
	once sync.Once
}

// UID 返回租约对应的账号 uid。
func (l *ManualClaimLease) UID() string { return l.uid }

// Account 返回租约对应的账号。
func (l *ManualClaimLease) Account() *auth.Auth { return l.a }

// BeginManualClaim 为账号的手动过验证会话占住验证码浏览器闸门与单号领取锁。
//
// ctx 控制「等自动铸造让出闸门」的时长（面板传 ~25s；正常取消后 Chrome 在
// 1-3 秒内退出）。流程：
//  1. 拿单号锁（同账号不能并发领取）；
//  2. CAS 抢 manualBusy（已有另一个手动会话则立即返回 ErrManualSessionBusy）；
//  3. 取消在途自动铸造，轮询等 mintSlot 释放（自动铸造在排队/占位检查
//     manualBusy 后会让路）；
//  4. 超时/取消则回滚 manualBusy 与单号锁，返回可读错误。
func (s *Scheduler) BeginManualClaim(ctx context.Context, uid string) (*ManualClaimLease, error) {
	a := s.pool.AuthByUID(uid)
	if a == nil {
		return nil, fmt.Errorf("账号 %s 不存在", uid)
	}
	if !s.beginClaim(uid) {
		return nil, errors.New("该账号已有领取任务在进行中，请稍后再试")
	}
	if !s.manualBusy.CompareAndSwap(false, true) {
		s.endClaim(uid)
		return nil, ErrManualSessionBusy
	}
	// 用户动作优先：让在途的自动铸造（含节流等待中的）立刻退出。
	s.cancelAutoMint()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	acquired := false
	for !acquired {
		select {
		case s.mintSlot <- struct{}{}:
			acquired = true
		case <-ctx.Done():
			s.manualBusy.Store(false)
			s.endClaim(uid)
			return nil, errors.New("自动领取正在收尾，请稍后再试")
		case <-ticker.C:
		}
	}
	return &ManualClaimLease{s: s, a: a, uid: uid}, nil
}

// Release 归还闸门与单号锁；按最小间隔推迟下一次自动铸造。
func (l *ManualClaimLease) Release() {
	if l == nil || l.s == nil {
		return
	}
	l.once.Do(func() {
		l.s.lastMint = time.Now()
		// 先清 manualBusy 再还闸门：刚被唤醒的自动铸造拿到闸门后复议时才不会
		// 误判成「手动会话仍占用」而白白放弃一次机会。
		l.s.manualBusy.Store(false)
		<-l.s.mintSlot
		l.s.endClaim(l.uid)
	})
}

// ManualDailyClaim 用人工过验证拿到的 captchaVerifyParam 完成一次每日 300 领取。
//
// 返回的 retry=true 表示票据/领取令牌被上游拒（captcha_invalid /
// claim_token_invalid），调用方应重新加载验证页让用户再拖一次；
// retry=false 且 Status=ok 表示已到账并更新了账号/池状态。
func (s *Scheduler) ManualDailyClaim(ctx context.Context, lease *ManualClaimLease, captchaParam string) (out CheckinOutcome, retry bool) {
	if lease == nil || lease.a == nil {
		return CheckinOutcome{Status: "failed", Message: "手动领取会话无效"}, false
	}
	a := lease.a
	out = CheckinOutcome{UID: lease.uid, Nickname: a.Snapshot().Nickname}
	param := strings.TrimSpace(captchaParam)
	if param == "" {
		out.Status = "failed"
		out.Message = "没有拿到验证码票据，请重新拖动滑块"
		return out, true
	}
	token, points, err := s.up.DailyClaimPrepare(ctx, a)
	if err != nil {
		out.Status = "failed"
		out.Message = "申请领取失败：" + err.Error()
		return out, false
	}
	status, err := s.up.DailyClaimSubmit(ctx, a, token, param)
	if err != nil {
		if upstream.IsRetryableDailyClaimError(err) {
			out.Status = "failed"
			out.Message = "验证码票据未被上游接受，请重新拖动滑块再试一次（" + err.Error() + "）"
			return out, true
		}
		out.Status = "failed"
		out.Message = "每日积分领取失败：" + err.Error()
		return out, false
	}
	if status != "claimed" && status != "success" && status != "ok" {
		out.Status = "failed"
		out.Message = fmt.Sprintf("领取返回未知状态 %q", status)
		return out, false
	}
	a.MarkCheckedIn()
	_ = a.SaveAtomic()
	if points <= 0 {
		points = 300
	}
	s.autoMu.Lock()
	if s.dailyProgress == nil {
		s.dailyProgress = map[string]*dailyClaimProgress{}
	}
	s.dailyProgress[lease.uid] = &dailyClaimProgress{day: todayKeyCST(), done: true}
	delete(s.manualNeed, lease.uid)
	s.autoMu.Unlock()
	s.pool.NoteCheckedIn(lease.uid, time.Now())
	out.Status = "ok"
	out.Message = fmt.Sprintf("每日积分领取成功（+%d 分）", points)
	out.Credits = s.refreshCredits(ctx, a)
	return out, false
}
