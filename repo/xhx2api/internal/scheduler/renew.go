// renew.go IAM 票（无 refresh_token）的临期自动续期。
//
// 背景：短信/密码登录拿到的都是 IAM 票（30 天、无 refresh_token），
// 现有保活只处理带 refresh_token 的号，这类票到期即失效——账号突然 401，
// 连败三次被池自动禁用。唯一的续命路径是密码重登（LoginWithPassword）；
// 而接码号一开始没设密码，所以续期时还要先「自动设密」：
//
//  1. 用当前仍有效的票 PUT /account/password/set（先落盘新密码再调上游，
//     设密成功后旧票立即失效，密码没存住账号就永久失联）；
//  2. 立刻用新密码 LoginWithPassword 换新票；
//  3. 新票与新密码一并落盘（auths/<uid>.json 0600），此后每轮续期都走
//     「已有密码 → 直接密码重登」。
//
// 判定完全交给到期时间（expires_at）：提前 TokenRenewDays 天（默认 3 天）
// 触发，保活按小时跑，窗口远大于间隔；未临期的号一个请求都不打。
package scheduler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

const (
	// defaultTokenRenewDays 默认提前 3 天续期：足够覆盖周末/偶发失败重试，
	// 又不会让每个号一启动就被换票。
	defaultTokenRenewDays = 3
	// maxTokenRenewDays 上限严格小于 30 天票期：设成 30 会让新票刚换回来
	// 下一小时又被判临期，变成每小时一次的重登风暴。
	maxTokenRenewDays = 29
	// 失败退避：凭据类错误（密码不对/账号停用）一天内不重试，避免每小时
	// 拿错误密码去撞上游；网络/上游抖动 1 小时后再试。
	renewRetryCredentialErr = 24 * time.Hour
	renewRetryTransientErr  = time.Hour
)

// RenewOutcome 是单账号自动续期的结果。
type RenewOutcome struct {
	UID       string `json:"uid"`
	Nickname  string `json:"nickname"`
	Status    string `json:"status"` // renewed / renewed_password_set / skipped / failed
	Message   string `json:"message"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// renewWindow 是「提前多久续期」窗口。
func (s *Scheduler) renewWindow() time.Duration {
	days := s.Config().TokenRenewDays
	if days <= 0 {
		days = defaultTokenRenewDays
	}
	if days > maxTokenRenewDays {
		days = maxTokenRenewDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (s *Scheduler) beginRenew(uid string) bool {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	if s.renewBusy == nil {
		s.renewBusy = map[string]bool{}
	}
	if s.renewBusy[uid] {
		return false
	}
	s.renewBusy[uid] = true
	return true
}

func (s *Scheduler) endRenew(uid string) {
	s.renewMu.Lock()
	delete(s.renewBusy, uid)
	s.renewMu.Unlock()
}

func (s *Scheduler) renewBlocked(uid string, now time.Time) bool {
	s.renewMu.Lock()
	defer s.renewMu.Unlock()
	until, ok := s.renewNext[uid]
	return ok && now.Before(until)
}

func (s *Scheduler) noteRenewFailure(uid string, err error, now time.Time) {
	wait := renewRetryTransientErr
	if errors.Is(err, upstream.ErrPasswordRejected) || errors.Is(err, upstream.ErrAccountDisabled) {
		wait = renewRetryCredentialErr
	}
	s.renewMu.Lock()
	if s.renewNext == nil {
		s.renewNext = map[string]time.Time{}
	}
	s.renewNext[uid] = now.Add(wait)
	s.renewMu.Unlock()
}

func (s *Scheduler) clearRenewBackoff(uid string) {
	s.renewMu.Lock()
	delete(s.renewNext, uid)
	s.renewMu.Unlock()
}

// RenewAccountToken 对单个账号做一次临期检查 + 续期。
//
// 只处理无 refresh_token 的 IAM 票；未临期/无到期信息返回 skipped（不发请求）。
// 账号必须已有手机号：
//   - 有密码 → 直接密码重登；
//   - 无密码且票未过期 → 先落盘随机新密码、调上游设密、立刻密码重登；
//   - 无密码且票已过期 → 无法设密（设密要有效票），返回 failed 提示需重新登录。
func (s *Scheduler) RenewAccountToken(ctx context.Context, a *auth.Auth) RenewOutcome {
	if a == nil {
		return RenewOutcome{Status: "skipped", Message: "账号为空"}
	}
	snap := a.Snapshot()
	out := RenewOutcome{UID: a.UID, Nickname: snap.Nickname}
	if strings.TrimSpace(snap.RefreshToken) != "" {
		out.Status = "skipped"
		out.Message = "有 refresh_token，走刷新续期通道"
		return out
	}
	if snap.ExpiresAt <= 0 {
		out.Status = "skipped"
		out.Message = "无 token 到期时间"
		return out
	}
	now := time.Now()
	if now.Add(s.renewWindow()).UnixMilli() < snap.ExpiresAt {
		out.Status = "skipped"
		out.Message = "未临期（到期 " + formatExpiry(snap.ExpiresAt) + "）"
		return out
	}
	if !s.beginRenew(a.UID) {
		out.Status = "skipped"
		out.Message = "续期进行中"
		return out
	}
	defer s.endRenew(a.UID)
	if s.renewBlocked(a.UID, now) {
		out.Status = "skipped"
		out.Message = "上次续期失败，退避中"
		return out
	}
	nation, local, ok := auth.CredentialLoginParts(snap.Phone, snap.Nation)
	if !ok {
		out.Status = "failed"
		out.Message = "无手机号，无法密码重登自动续期"
		return out
	}

	if strings.TrimSpace(snap.Password) != "" {
		exp, err := s.reloginWithPassword(ctx, a, nation, local, snap.Password)
		if err != nil {
			s.noteRenewFailure(a.UID, err, now)
			out.Status = "failed"
			out.Message = "密码重登失败: " + err.Error()
			return out
		}
		s.clearRenewBackoff(a.UID)
		out.Status = "renewed"
		out.ExpiresAt = exp
		out.Message = "密码重登续期成功"
		return out
	}

	if snap.ExpiresAt <= now.UnixMilli() {
		out.Status = "failed"
		out.Message = "无密码且 token 已过期，无法自动设密续期；需重新登录或验证码登录"
		return out
	}
	pwd, gerr := generateLoginPassword()
	if gerr != nil {
		out.Status = "failed"
		out.Message = "生成随机密码失败: " + gerr.Error()
		return out
	}
	// 与面板「设密码」同一纪律：先把密码落盘再调上游。设密成功后旧票立即失效，
	// 密码若只存在内存里而上游已改掉，这个号就永久失联。
	prevPwd, prevSetAt := snap.Password, snap.PasswordSetAt
	setAt := now.Format(time.RFC3339)
	a.SetLoginPassword(pwd, setAt)
	if serr := a.SaveAtomic(); serr != nil {
		a.SetLoginPassword(prevPwd, prevSetAt)
		out.Status = "failed"
		out.Message = "新密码落盘失败: " + serr.Error()
		return out
	}
	if serr := s.up.SetPassword(ctx, a, pwd); serr != nil {
		a.SetLoginPassword(prevPwd, prevSetAt)
		_ = a.SaveAtomic()
		s.noteRenewFailure(a.UID, serr, now)
		out.Status = "failed"
		out.Message = "自动设密失败: " + serr.Error()
		return out
	}
	exp, lerr := s.reloginWithPassword(ctx, a, nation, local, pwd)
	if lerr != nil {
		// 密码已在上游生效且已落盘：不丢凭据，下一轮直接走「已有密码」分支重试。
		s.pool.Update(a.UID, func(st *pool.State) {
			st.LastError = "已自动设密，但密码重登失败: " + lerr.Error()
		})
		s.noteRenewFailure(a.UID, lerr, now)
		out.Status = "failed"
		out.Message = "已自动设密但重登失败（密码已落盘，稍后自动重试）: " + lerr.Error()
		return out
	}
	s.clearRenewBackoff(a.UID)
	out.Status = "renewed_password_set"
	out.ExpiresAt = exp
	out.Message = "无密码，已自动设密并密码重登续期"
	return out
}

// reloginWithPassword 用密码登录换新票并原地更新账号（保留手机号/密码/快照）。
//
// 不替换整个 Auth 对象：请求路径持有的是同一个 *auth.Auth 指针，原地改票
// 才能让在途/后续请求立刻看到新票；uid 不一致时拒绝，避免把 A 的票写进 B。
func (s *Scheduler) reloginWithPassword(ctx context.Context, a *auth.Auth, nation, local, password string) (int64, error) {
	fresh, err := s.up.LoginWithPassword(ctx, nation, local, password)
	if err != nil {
		return 0, err
	}
	if fresh == nil || fresh.UID == "" {
		return 0, errors.New("密码登录未返回 uid")
	}
	if fresh.UID != a.UID {
		return 0, fmt.Errorf("密码登录返回的 uid=%s 与账号 %s 不一致，已放弃替换", fresh.UID, a.UID)
	}
	exp := fresh.ExpiresAtValue()
	if exp <= 0 {
		exp = auth.JWTExpiry(fresh.AccessToken)
	}
	freshSnap := fresh.Snapshot()
	a.SetTokens(fresh.AccessToken, fresh.RefreshToken, exp)
	a.Apply(func(d *auth.Data) {
		if exp > 0 {
			d.ExpiresAt = exp
		}
		if name := freshSnap.Nickname; name != "" && d.Nickname == "" {
			d.Nickname = name
		}
		if freshSnap.DeviceBound != "" {
			d.DeviceBound = freshSnap.DeviceBound
		}
		if freshSnap.DeviceCheckedAt != "" {
			d.DeviceCheckedAt = freshSnap.DeviceCheckedAt
		}
	})
	if perr := a.SaveAtomic(); perr != nil {
		return exp, fmt.Errorf("续期成功但落盘失败: %w", perr)
	}
	s.pool.NoteTokenRenewed(a.UID)
	return exp, nil
}

func formatExpiry(ms int64) string {
	if ms <= 0 {
		return "未知"
	}
	return time.UnixMilli(ms).In(shanghai()).Format("2006-01-02 15:04")
}

// generateLoginPassword 生成 20 位随机密码：小写/大写/数字/特殊字符四类齐全，
// 避开发音易混字符与引号/反斜杠（写 JSON、日志、命令行都不出岔子）。
func generateLoginPassword() (string, error) {
	const (
		lower   = "abcdefghijkmnopqrstuvwxyz"
		upper   = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		digit   = "23456789"
		special = "!@#%^*-_=+"
		all     = lower + upper + digit + special
		length  = 20
	)
	buf := make([]byte, 0, length)
	for _, set := range []string{lower, upper, digit, special} {
		ch, err := randomChar(set)
		if err != nil {
			return "", err
		}
		buf = append(buf, ch)
	}
	for len(buf) < length {
		ch, err := randomChar(all)
		if err != nil {
			return "", err
		}
		buf = append(buf, ch)
	}
	for i := len(buf) - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", err
		}
		j := int(n.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf), nil
}

func randomChar(set string) (byte, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
	if err != nil {
		return 0, err
	}
	return set[n.Int64()], nil
}
