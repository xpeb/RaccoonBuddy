// dailyclaim.go 每日 300 积分的领取接口（上游 2026-12-09 / v1.3.0 起改为手动领取）。
//
// 旧口径「上游 0 点自动发、desktop grant 恒空操作」已经过时：现在每日积分
// 由客户端手动领取（网关调度器用无头浏览器自动代领并重试），三步：
//
//	GET  {origin}/api/web/office/v3/setting_info
//	     → data.daily_point_claim {enabled, status: claimable|claimed, points, business_date_timestamp}
//	POST {origin}/api/web/points/v2/daily-claim/prepare   {}
//	     → data.claim_token / points / business_date
//	POST {origin}/api/web/points/v2/daily-claim           {claim_token, captcha_param}
//	     → data.status = claimed（已领过回 HTTP 409 / code 1000204 already_claimed）
//
// 其中 captcha_param 来自阿里云验证码 2.0（SceneId=1pkmy0x3 / prefix=hk1r5l）。
// 无痕验证那一次给回的票据上游一律拒（HTTP 400 / code 1000201 captcha_invalid），
// 必须让 SDK 弹滑块并拖过（见 internal/captcha），第二份票据才有效。
// 领取成功后 bills 里出现 daily_grant +300（7 天有效）。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

const (
	// SettingInfoPath 是首页设置/额度状态接口（含每日领取状态）。
	SettingInfoPath = "/api/web/office/v3/setting_info"
	// DailyClaimPreparePath 申请领取令牌。
	DailyClaimPreparePath = "/api/web/points/v2/daily-claim/prepare"
	// DailyClaimPath 提交验证码票据完成领取。
	DailyClaimPath = "/api/web/points/v2/daily-claim"

	// 每日领取用的阿里云验证码场景（与短信发码同一个 SceneId / prefix）。
	DailyClaimSceneID = "1pkmy0x3"
	DailyClaimPrefix  = "hk1r5l"
)

// ErrDailyClaimUnsupported 表示上游没有「每日领取」这套字段（老版本 setting_info），
// 调用方应退回旧的流水观测口径而不是报失败。
var ErrDailyClaimUnsupported = errors.New("上游未提供每日领取字段")

// DailyClaimState 是 setting_info.daily_point_claim 的视图。
type DailyClaimState struct {
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"` // claimable / claimed
	Points  int64  `json:"points"`
}

// DailyClaimState 查询今日每日积分领取状态。
func (c *Client) DailyClaimState(ctx context.Context, a *auth.Auth) (DailyClaimState, error) {
	data, err := c.webCall(ctx, a, http.MethodGet, c.originBase()+SettingInfoPath, nil, "查询每日领取状态")
	if err != nil {
		return DailyClaimState{}, err
	}
	node, _ := data["daily_point_claim"].(map[string]any)
	if node == nil {
		return DailyClaimState{}, ErrDailyClaimUnsupported
	}
	return DailyClaimState{
		Enabled: boolOf(node["enabled"]),
		Status:  text(node, "status"),
		Points:  mustInt(node["points"]),
	}, nil
}

// DailyClaimPrepare 申请当日领取令牌（可重复申请，每次都会给新 token）。
func (c *Client) DailyClaimPrepare(ctx context.Context, a *auth.Auth) (claimToken string, points int64, err error) {
	data, err := c.webCall(ctx, a, http.MethodPost, c.originBase()+DailyClaimPreparePath, map[string]any{}, "申请每日领取")
	if err != nil {
		return "", 0, err
	}
	claimToken = text(data, "claim_token")
	if claimToken == "" {
		return "", 0, errors.New("daily-claim/prepare 响应缺少 claim_token")
	}
	return claimToken, mustInt(data["points"]), nil
}

// DailyClaimSubmit 提交验证码票据完成领取，返回最终状态（成功为 claimed）。
//
// 已领取（HTTP 409 code 1000204 already_claimed）按成功处理：上游对同一状态
// 给两种表现，调用方只关心「今天 300 到手没有」。
func (c *Client) DailyClaimSubmit(ctx context.Context, a *auth.Auth, claimToken, captchaParam string) (string, error) {
	body := map[string]any{"claim_token": claimToken, "captcha_param": captchaParam}
	data, err := c.webCall(ctx, a, http.MethodPost, c.originBase()+DailyClaimPath, body, "领取每日积分")
	if err != nil {
		if IsAlreadyClaimed(err) {
			return "claimed", nil
		}
		return "", err
	}
	status := text(data, "status")
	if status == "" {
		status = "claimed"
	}
	return status, nil
}

// IsAlreadyClaimed 判断错误是否为「今日已领取」（幂等成功态）。
func IsAlreadyClaimed(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "already_claimed") || strings.Contains(s, "1000204") ||
		strings.Contains(s, "每日积分已领取")
}

// IsCaptchaInvalid 判断错误是否为「验证码票据无效」（换一张新票据可重试）。
func IsCaptchaInvalid(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "captcha_invalid") || strings.Contains(s, "1000201") ||
		strings.Contains(s, "captcha_verify_error")
}

// IsClaimTokenInvalid 判断错误是否为「领取令牌失效」。
//
// claim_token 是 prepare 发的、有时效的一次性令牌；如果拿着它去排队等浏览器
// 铸造验证码，轮到提交时可能已过期（2026-12-16 线上实测 claim_token_invalid）。
// 这类错误重新 prepare 换新 token 再提交即可，不是账号或上游故障。
func IsClaimTokenInvalid(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "claim_token_invalid") || strings.Contains(s, "领取凭证无效") ||
		strings.Contains(s, "领取凭证已过期")
}

// IsRetryableDailyClaimError 判断每日领取失败是否值得换一套票据/令牌重试：
// 验证码票据被拒，或 claim_token 在等待期间过期。
func IsRetryableDailyClaimError(err error) bool {
	return IsCaptchaInvalid(err) || IsClaimTokenInvalid(err)
}

// webCall 发一个 Web JSON 请求并解信封（code / biz_code / data）。
//
// 与 payloadOf 的区别：错误文案里带上 details。上游把真正的原因写在 details
// （如「请先同意活动规则和赛事规则」「今日案例首轮已被占用、已完成或已过期」），
// payloadOf 只取 message 会把最有用的那句话丢掉。
func (c *Client) webCall(ctx context.Context, a *auth.Auth, method, url string, body any, action string) (map[string]any, error) {
	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": taskWebUA,
	}
	if a != nil {
		headers["Authorization"] = "Bearer " + a.JWT()
	}
	resp, err := c.doJSON(ctx, a, method, url, body, headers)
	if err != nil {
		return nil, err
	}
	return decodeWebEnvelope(resp, action)
}

// decodeWebEnvelope 解析 web 接口的统一信封；HTTP 非 2xx 与业务错误码都转成 *Error / *BusinessError。
func decodeWebEnvelope(resp *apiResponse, action string) (map[string]any, error) {
	var env struct {
		Code    int            `json:"code"`
		BizCode string         `json:"biz_code"`
		Message string         `json:"message"`
		Details string         `json:"details"`
		Data    map[string]any `json:"data"`
	}
	decoder := json.NewDecoder(bytes.NewReader(resp.Body))
	decoder.UseNumber()
	parseErr := decoder.Decode(&env)

	describe := func() string {
		if parseErr != nil {
			return rawErrorText(resp.Body)
		}
		msg := strings.TrimSpace(env.Message)
		if details := strings.TrimSpace(env.Details); details != "" {
			if msg == "" {
				msg = details
			} else if !strings.Contains(msg, details) {
				msg = msg + "：" + details
			}
		}
		return msg
	}

	if resp.Status < 200 || resp.Status >= 300 {
		msg := describe()
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.Status)
		}
		return nil, &Error{
			Kind:   Classify(resp.Status, string(resp.Body)),
			Status: resp.Status,
			Msg:    fmt.Sprintf("小浣熊 %s失败（HTTP %d）: %s", action, resp.Status, msg),
		}
	}
	if parseErr != nil {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: fmt.Sprintf("小浣熊 %s未返回有效 JSON 对象", action)}
	}
	if env.Code != 0 {
		return nil, &BusinessError{Code: env.Code, Message: orDefault(describe(), fmt.Sprintf("小浣熊 %s被拒绝（code=%d）", action, env.Code))}
	}
	if env.BizCode != "" && env.BizCode != "success" && env.BizCode != "OK" {
		return nil, &BusinessError{Message: orDefault(describe(), fmt.Sprintf("小浣熊 %s被拒绝（%s）", action, env.BizCode))}
	}
	if env.Data == nil {
		env.Data = map[string]any{}
	}
	return env.Data, nil
}

// 供调用方做「今天东八区日期」的统一口径。
func todayInShanghai() string {
	return time.Now().In(shanghaiTZ).Format("2006-01-02")
}
