// winter.go 冬季 21 天打卡挑战（2026-winter）的接口与自动跑流程。
//
// 客户端（1.3.2）的打卡链路是桌面端 local-agent 的本地活动流程：
//
//	GET  {community}/api/web/community/v1/activities/2026-winter/checkin/calendar
//	GET  {origin}/api/web/office/v3/activity_cases?activity_code=2026-winter&date=YYYY-MM-DD
//	GET  {community}/api/web/community/v1/winter/consent      → data.accepted
//	POST {community}/api/web/community/v1/winter/consent      {"accepted":true}
//	POST {origin}/api/web/office/v3/activity_cases/local_turns            {activity_code,session_id,turn_id}
//	POST v2 chat/completions（桌面 local-agent 形状，头带 X-RACCOON-Session-ID / Turn-ID = 登记的 session/turn）
//	POST {origin}/api/web/office/v3/activity_cases/local_turns/complete   {activity_code,session_id,turn_id}
//	     → data.checkin {status: first_success|pending, receipt_id, checkin_date}
//
// 几个 2026-12-15 实测硬结论：
//   - 活动规则必须先同意（winter/consent），否则 local_turns 返回「请先同意活动规则和赛事规则」。
//   - turn_id 是桌面端生成的确定性 UUIDv5：uuid5(NAMESPACE_URL,
//     `["desktop-activity-first-turn","<session>","2026-winter"]`)（抓包核验过）。
//   - register 成功即占掉当日「首轮」15 分钟（04:32:39 register → 04:47:45 才重新可注册），
//     这期间任何 register/complete 都回 400「今日案例首轮已被占用、已完成或已过期」。
//   - 用网页工作台 agent 会话（/office/v3/agent/sessions）跑案例再 complete 认不出来
//     （那条路的消息没有 activityTurn 标记）；活动只认桌面 local-agent 的 turn 关联：
//     v2 chat 带 X-RACCOON-Session-ID/Turn-ID，「首轮免积分」也靠它。
//   - 因此自动跑 = 生成 session UUID → 算确定性 turn_id → register → 带关联头打一次
//     v2 chat 跑案例 prompt → complete（pending 重试）。
package upstream

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// WinterActivityCode 是当前冬季打卡活动代号。
const WinterActivityCode = "2026-winter"

const (
	winterCasesPath     = "/api/web/office/v3/activity_cases"
	winterLocalTurnsPth = "/api/web/office/v3/activity_cases/local_turns"
	winterCalendarFmt   = "/api/web/community/v1/activities/%s/checkin/calendar"
	winterConsentPath   = "/api/web/community/v1/winter/consent"
)

// communityBase 从主站基址派生社区域名（活动日历 / 规则同意在社区服务上）。
func (c *Client) communityBase() string {
	c.hostMu.RLock()
	override := c.community
	c.hostMu.RUnlock()
	if override != "" {
		return override
	}
	origin := strings.TrimRight(c.originBase(), "/")
	if i := strings.Index(origin, "://"); i >= 0 {
		rest := origin[i+3:]
		if strings.HasPrefix(rest, "community.") {
			return origin
		}
		return origin[:i+3] + "community." + rest
	}
	if origin != "" {
		return "https://community." + origin
	}
	return "https://community.xiaohuanxiong.com"
}

// WinterState 是活动日历里「今天」的状态。
type WinterState struct {
	ActivityStatus string `json:"activity_status"` // active / 其他
	Today          string `json:"today"`           // 东八区日期 YYYY-MM-DD
	TodayStatus    string `json:"today_status"`    // checked_auto / checked_makeup / today / missed / future
}

// Checked 表示今天已经打过卡（自动或补签）。
func (s WinterState) Checked() bool {
	return s.TodayStatus == "checked_auto" || s.TodayStatus == "checked_makeup" || s.TodayStatus == "checked"
}

// WinterCheckinState 查询冬季活动日历，取今天的状态。
func (c *Client) WinterCheckinState(ctx context.Context, a *auth.Auth) (WinterState, error) {
	today := todayInShanghai()
	endpoint := c.communityBase() + fmt.Sprintf(winterCalendarFmt, WinterActivityCode)
	data, err := c.webCall(ctx, a, http.MethodGet, endpoint, nil, "查询打卡日历")
	if err != nil {
		return WinterState{}, err
	}
	st := WinterState{ActivityStatus: text(data, "activity_status"), Today: today}
	cycles, _ := data["cycles"].([]any)
	for _, rawCycle := range cycles {
		cycle, _ := rawCycle.(map[string]any)
		days, _ := cycle["days"].([]any)
		for _, rawDay := range days {
			day, _ := rawDay.(map[string]any)
			if text(day, "date") == today {
				st.TodayStatus = text(day, "status")
				return st, nil
			}
		}
	}
	return st, nil
}

// WinterEnsureConsent 确保账号已同意活动规则（未同意时帮它点同意）。
func (c *Client) WinterEnsureConsent(ctx context.Context, a *auth.Auth) (bool, error) {
	endpoint := c.communityBase() + winterConsentPath
	data, err := c.webCall(ctx, a, http.MethodGet, endpoint, nil, "查询活动规则同意状态")
	if err != nil {
		return false, err
	}
	if boolOf(data["accepted"]) {
		return true, nil
	}
	data, err = c.webCall(ctx, a, http.MethodPost, endpoint, map[string]any{"accepted": true}, "同意活动规则")
	if err != nil {
		return false, err
	}
	if !boolOf(data["accepted"]) {
		return false, errors.New("同意活动规则未生效（accepted=false）")
	}
	return true, nil
}

// WinterCase 是当天打卡案例。
type WinterCase struct {
	Date      string   `json:"date"`
	ExampleID string   `json:"example_id"`
	Name      string   `json:"name"`
	Desc      string   `json:"desc"`
	Prompt    string   `json:"prompt"`
	Files     []string `json:"files,omitempty"`
	Available bool     `json:"available"`
}

// WinterCase 查询指定日期的打卡案例。
func (c *Client) WinterCase(ctx context.Context, a *auth.Auth, date string) (WinterCase, error) {
	q := url.Values{}
	q.Set("activity_code", WinterActivityCode)
	q.Set("date", date)
	data, err := c.webCall(ctx, a, http.MethodGet, c.originBase()+winterCasesPath+"?"+q.Encode(), nil, "查询打卡案例")
	if err != nil {
		return WinterCase{}, err
	}
	cases, _ := data["cases"].([]any)
	for _, raw := range cases {
		item, _ := raw.(map[string]any)
		if text(item, "date") != date {
			continue
		}
		out := WinterCase{
			Date:      text(item, "date"),
			ExampleID: text(item, "example_id"),
			Name:      text(item, "name"),
			Desc:      text(item, "desc"),
			Prompt:    strings.TrimSpace(text(item, "prompt")),
			Available: boolOf(item["available"]),
		}
		if files, ok := item["files"].([]any); ok {
			for _, f := range files {
				if s, ok := f.(string); ok && strings.TrimSpace(s) != "" {
					out.Files = append(out.Files, s)
				}
			}
		}
		return out, nil
	}
	return WinterCase{}, fmt.Errorf("活动 %s 在 %s 没有打卡案例", WinterActivityCode, date)
}

// winterLocalTurnPost 走桌面端 local-agent 的身份头调 local_turns：
// 抓包（1.3.2）里客户端带 X-Client-Page: local-agent、X-Client-Platform: desktop-macos。
// 登记接口本身不带这些头也能过，但既然上游把活动做成桌面端功能，就按官方形状发。
func (c *Client) winterLocalTurnPost(ctx context.Context, a *auth.Auth, endpoint string, body map[string]any, action string) (map[string]any, error) {
	headers := map[string]string{
		"Accept":            "*/*",
		"User-Agent":        "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) raccoon-work/1.3.2 Chrome/146.7680.72 Electron/41.0.1 Safari/537.36",
		"Authorization":     "Bearer " + a.JWT(),
		"X-Client-Name":     "raccoon-work",
		"X-Client-Platform": "desktop-macos",
		"X-Client-Version":  "1.3.2",
		"X-Client-Page":     "local-agent",
		"Origin":            "raccoon-desktop://shell",
	}
	resp, err := c.doJSON(ctx, a, http.MethodPost, c.originBase()+endpoint, body, headers)
	if err != nil {
		return nil, err
	}
	return decodeWebEnvelope(resp, action)
}

// WinterRegisterTurn 登记当天的首轮打卡 turn（必须在发消息之前调用）。
func (c *Client) WinterRegisterTurn(ctx context.Context, a *auth.Auth, sessionID, turnID string) error {
	body := map[string]any{
		"activity_code": WinterActivityCode,
		"session_id":    sessionID,
		"turn_id":       turnID,
	}
	data, err := c.winterLocalTurnPost(ctx, a, winterLocalTurnsPth, body, "登记打卡任务")
	if err != nil {
		return err
	}
	// 客户端会逐字段校验回显（服务器可能 200 返回空对象，不校验会被当成登记成功）。
	if text(data, "activity_code") != WinterActivityCode ||
		text(data, "session_id") != sessionID || text(data, "turn_id") != turnID {
		return fmt.Errorf("登记打卡任务响应不匹配（activity_code=%q session_id=%q turn_id=%q）",
			text(data, "activity_code"), text(data, "session_id"), text(data, "turn_id"))
	}
	return nil
}

// WinterCheckin 是 complete 返回的结算状态。
type WinterCheckin struct {
	Status      string `json:"status"` // first_success / pending / ...
	ReceiptID   string `json:"receipt_id,omitempty"`
	CheckinDate string `json:"checkin_date,omitempty"`
}

// WinterCompleteTurn 在 turn 结束后提交打卡结算。
func (c *Client) WinterCompleteTurn(ctx context.Context, a *auth.Auth, sessionID, turnID string) (WinterCheckin, error) {
	body := map[string]any{
		"activity_code": WinterActivityCode,
		"session_id":    sessionID,
		"turn_id":       turnID,
	}
	data, err := c.winterLocalTurnPost(ctx, a, winterLocalTurnsPth+"/complete", body, "完成打卡")
	if err != nil {
		return WinterCheckin{}, err
	}
	if text(data, "activity_code") != WinterActivityCode ||
		text(data, "session_id") != sessionID || text(data, "turn_id") != turnID {
		return WinterCheckin{}, fmt.Errorf("完成打卡响应不匹配（activity_code=%q session_id=%q turn_id=%q）",
			text(data, "activity_code"), text(data, "session_id"), text(data, "turn_id"))
	}
	node, _ := data["checkin"].(map[string]any)
	if node == nil {
		return WinterCheckin{}, errors.New("complete 响应缺少 checkin 字段")
	}
	return WinterCheckin{
		Status:      text(node, "status"),
		ReceiptID:   text(node, "receipt_id"),
		CheckinDate: text(node, "checkin_date"),
	}, nil
}

// winterFirstTurnID 复刻桌面端的活动首轮 turn_id：
//
//	uuid5(NAMESPACE_URL, `["desktop-activity-first-turn","<session>","<activity>"]`)
//
// （JSON.stringify 生成、无空格；2026-12-15 用抓包会话 6ac51bad 验证：
// 得到 40252fbe-f0ce-54c4-adea-04186e730670，与桌面端 register body 一致。）
func winterFirstTurnID(sessionID, activityCode string) string {
	name := `["desktop-activity-first-turn","` + sessionID + `","` + activityCode + `"]`
	namespace := [16]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	h := sha1.New()
	h.Write(namespace[:])
	h.Write([]byte(name))
	sum := h.Sum(nil)
	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// winterCompleteRetryDelay 是 complete 返回 pending 时的重试间隔（测试可缩短）。
var winterCompleteRetryDelay = 3 * time.Second

// WinterResult 是一次自动打卡的最终结果。
type WinterResult struct {
	Status        string `json:"status"` // ok / already / skipped / pending / failed
	Message       string `json:"message"`
	Date          string `json:"date,omitempty"`
	CaseName      string `json:"case_name,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	CheckinStatus string `json:"checkin_status,omitempty"`
	ReceiptID     string `json:"receipt_id,omitempty"`
}

// RunWinterCheckin 自动完成当天的冬季打卡案例：
// 查日历 → 同意规则 → 取当日案例 → 登记首轮 turn（确定性 UUIDv5）→
// 带 X-RACCOON-Session/Turn-ID 关联头打 v2 chat 跑案例 prompt →
// complete（pending 时重试）→ 返回结算结果。
//
// 任何失败都折叠进 WinterResult.Status=failed，不返回 error——调度器只要结果。
func (c *Client) RunWinterCheckin(ctx context.Context, a *auth.Auth) WinterResult {
	if a == nil {
		return WinterResult{Status: "failed", Message: "缺少账号"}
	}
	st, err := c.WinterCheckinState(ctx, a)
	if err != nil {
		return WinterResult{Status: "failed", Message: "查询打卡日历失败：" + err.Error()}
	}
	base := WinterResult{Date: st.Today}
	if st.ActivityStatus != "active" {
		base.Status = "skipped"
		base.Message = fmt.Sprintf("活动未在进行中（activity_status=%s）", orDefault(st.ActivityStatus, "空"))
		return base
	}
	if st.Checked() {
		base.Status = "already"
		base.Message = fmt.Sprintf("今日已打卡（%s）", st.TodayStatus)
		return base
	}
	if st.TodayStatus != "today" {
		base.Status = "skipped"
		base.Message = fmt.Sprintf("今日无需打卡（状态 %s）", orDefault(st.TodayStatus, "未知"))
		return base
	}
	if _, err := c.WinterEnsureConsent(ctx, a); err != nil {
		base.Status = "failed"
		base.Message = "同意活动规则失败：" + err.Error()
		return base
	}
	wc, err := c.WinterCase(ctx, a, st.Today)
	if err != nil {
		base.Status = "failed"
		base.Message = err.Error()
		return base
	}
	base.CaseName = wc.Name
	if !wc.Available || wc.Prompt == "" {
		base.Status = "skipped"
		base.Message = "今日打卡案例不可用"
		return base
	}

	sessionID := randomUUIDOrEmpty()
	if sessionID == "" {
		base.Status = "failed"
		base.Message = "生成打卡会话 ID 失败"
		return base
	}
	base.SessionID = sessionID
	// turn_id 必须是桌面端那一套确定性 UUIDv5：
	// uuid5(NAMESPACE_URL, `["desktop-activity-first-turn","<session>","2026-winter"]`)。
	// 2026-12-15 抓包实测（桌面端发送打卡消息时 register 的 body 就是它）；
	// 随手写 "1" 能让 register 过，但结算端认不出这个 turn。
	turnID := winterFirstTurnID(sessionID, WinterActivityCode)
	if err := c.WinterRegisterTurn(ctx, a, sessionID, turnID); err != nil {
		base.Status = "failed"
		base.Message = "登记打卡任务失败：" + err.Error()
		return base
	}

	// 打卡 turn 走和桌面端 local-agent 相同的 v2 chat 通道，并带上
	// X-RACCOON-Session-ID / X-RACCOON-Turn-ID 关联头：活动后端据此把这次
	// 调用与刚登记的 turn 对上（「首轮免积分」也依赖它）。不走网页工作台
	// agent 会话——那条路的消息没有 activityTurn 标记，complete 会拒绝。
	input := wc.Prompt
	if len(wc.Files) > 0 {
		input += "\n\n（参考文件地址：\n" + strings.Join(wc.Files, "\n") + "\n）"
	}
	title := orDefault(wc.Name, "今日打卡")
	chatBody, _ := json.Marshal(map[string]any{
		"model":      "raccoon-090dd3",
		"messages":   []any{map[string]any{"role": "user", "content": input}},
		"stream":     false,
		"max_tokens": 4096,
	})
	extraHeaders := map[string]string{
		"X-RACCOON-Session-ID": sessionID,
		"X-RACCOON-Turn-ID":    turnID,
		"X-RACCOON-Title":      title,
		"x-client-name":        "@raccoon/office-desktop",
		"x-client-platform":    "desktop-macos-arm64",
		"x-client-version":     "v1.3.2",
		"x-client-os-version":  "27.2.0",
		"x-client-channel":     "official",
	}
	// 强制走配置基址（v2）+ ChatPath：chatStream 会把非流式切到 v1，而活动关联
	// 只在 v2 通道认 X-RACCOON-Session-ID / Turn-ID。
	stream, _, _, err := c.chatStreamAt(ctx, a, c.llmBase()+ChatPath, chatBody, title, extraHeaders)
	if err != nil {
		base.Status = "failed"
		base.Message = "执行打卡案例失败：" + err.Error()
		return base
	}
	_, copyErr := io.Copy(io.Discard, stream)
	_ = stream.Close()
	if copyErr != nil {
		base.Status = "failed"
		base.Message = "读取打卡案例结果失败：" + copyErr.Error()
		return base
	}

	// complete：上游偶尔回 pending（结算延迟），最多重试 6 次（约 15s）。
	var checkin WinterCheckin
	var lastErr error
	for attempt := 1; attempt <= 6; attempt++ {
		checkin, lastErr = c.WinterCompleteTurn(ctx, a, sessionID, turnID)
		if lastErr == nil && checkin.Status != "" && checkin.Status != "pending" {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if attempt < 6 {
			select {
			case <-ctx.Done():
			case <-time.After(winterCompleteRetryDelay):
			}
		}
	}
	base.CheckinStatus = checkin.Status
	base.ReceiptID = checkin.ReceiptID
	if checkin.Status == "" && lastErr != nil {
		base.Status = "failed"
		base.Message = "提交打卡结算失败：" + lastErr.Error()
		return base
	}
	switch checkin.Status {
	case "first_success", "success", "checked", "checked_auto":
		base.Status = "ok"
		base.Message = "今日打卡成功（首轮已通过）"
		return base
	case "pending":
		base.Status = "pending"
		base.Message = "打卡结果待上游结算（pending）"
		return base
	default:
		if lastErr != nil {
			base.Status = "failed"
			base.Message = fmt.Sprintf("提交打卡结算失败（状态 %s）：%v", orDefault(checkin.Status, "空"), lastErr)
			return base
		}
		base.Status = "failed"
		base.Message = fmt.Sprintf("打卡返回未知状态：%s", checkin.Status)
		return base
	}
}

// drainTaskSSE 读完一次 task 对话的 SSE，直到 [DONE]。
//
// 只需要确认任务正常跑完（正文内容不关心）；流内 status.code 非 0 视为失败，
// 没等到 [DONE] 就 EOF 也视为失败（上游中途断开，不能当成功去 complete）。
func drainTaskSSE(ctx context.Context, body io.ReadCloser) error {
	reader := bufio.NewReaderSize(body, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					return nil
				}
				if data != "" {
					var ev taskEvent
					if json.Unmarshal([]byte(data), &ev) == nil && ev.Status.Code != 0 {
						msg := ev.Status.Message
						if msg == "" {
							msg = fmt.Sprintf("任务通道返回错误 %d", ev.Status.Code)
						}
						return errors.New(msg)
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.New("任务流提前结束（没有收到 [DONE]）")
}
