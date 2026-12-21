// bodyfix.go 出站请求体的「安全修正」。
//
// max_tokens 原样透传：不抬下限、不自动加额、不改造上游响应语义。客户端给
// 多少就是多少，输出 token 与请求里的 max_tokens 对得上——这是「对齐官网
// 调用方式」的硬要求（2026-12-16）。
//
// 仍然保留的修正只有两类：
//  1. 删掉上游不认的字段（title / temperature）；title 改走 Header。
//  2. 上游 400 报出参数约束时按报文修 body 重试（max_tokens 收进区间、采样
//     参数改成允许值或删字段），不换号不罚号。
//
// 边界：非数字不动、非法 JSON 原样返回（上游客户端自己会报错，网关不该多
// 一层改动）。
package server

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// smallBudgetThreshold 是「额度过小导致空流」的判据阈值（不再用于改写请求）。
// 低于它且上游一帧都不吐时，按预算不足处理、不罚号不换号。
const smallBudgetThreshold = 2048

// stripTurnTitle 把请求体里的 title 字段删掉。
//
// 网关会把它转成 X-RACCOON-Title 头（用于积分流水对账），但**不能留在 body 里**：
// 真号实测 raccoon-8c4485 对未声明字段是严格校验的，多一个 title 直接
// HTTP 500 "Unexpected keyword argument 'title'"（sn-* 系列反而会忽略）。
// 删掉字段不改变语义，只让上游看到它认识的形状。
func stripTurnTitle(body []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if _, ok := obj["title"]; !ok {
		return body
	}
	delete(obj, "title")
	raw, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return raw
}

// stripTemperature 摘掉出站请求里的 temperature。
//
// 为什么（2026-11-02 线上实测）：上游对思考型模型（sn-kimi-k3）只接受
// temperature=1，客户端带 0.7 这类默认值会被直接 HTTP 400
// "invalid temperature: only 1 is allowed for this model"。当天 28 条失败里
// 16 条是这个，而且下游把 400 当可重试，3 分钟连打 16 次、给 5 个号各记了
// 一次失败。温度对思考型模型本来不生效，与其维护「哪些模型只认 1」的名单
// （上游上新模型就会漏），不如一律不外发，让上游用自己的默认值。
//
// 代价：支持温度的普通模型（raccoon-*）也会退回上游默认温度。要恢复按模型
// 区分时，把这里改成按 body 里的 model 前缀判断即可。
func stripTemperature(body []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if _, ok := obj["temperature"]; !ok {
		return body
	}
	delete(obj, "temperature")
	raw, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return raw
}

// maxTokensRangeRe 从上游的参数校验报错里取「允许的输出额度区间」。
//
// 同一件事上游有两种文案，都得认（2026-11-02 线上实测）：
//
//	英文：Range of max_tokens should be [1, 131072]
//	中文：max_tokens参数非法：限制数值范围[1,131072]
//
// 区间按模型/版本会变（目录里的 max_output_tokens 是 100000，与校验上限
// 并不一致），硬编码会在上游改限后失效，所以按报错原文取。
var maxTokensRangeRe = regexp.MustCompile(`max_tokens[^\[\]]{0,40}\[\s*(\d+)\s*,\s*(\d+)\s*\]`)

// maxTokensRangeFromError 返回报错里的额度区间；不是这条报错就返回 0, 0。
func maxTokensRangeFromError(msg string) (lo, hi int) {
	m := maxTokensRangeRe.FindStringSubmatch(strings.ToLower(msg))
	if len(m) != 3 {
		return 0, 0
	}
	lo, err1 := strconv.Atoi(m[1])
	hi, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || hi <= 0 {
		return 0, 0
	}
	return lo, hi
}

// clampMaxTokens 把输出额度收进上游报错给出的 [lo, hi]。
//
// 只在 kind=client 的拒绝路径上按报文修一次：客户端填了超出区间或非法的值
// 时，收进合法范围，不放大（下限就是报文里的 lo，不再抬到 2048）。负数/0
// 收到 lo（通常 1），不发明比客户端要求更大的额度。
//
// changed=false 表示这条 body 里没有可修的字段，调用方不该重试（否则会拿
// 同一份 body 再吃一次同样的 400）。
func clampMaxTokens(body []byte, lo, hi int) (out []byte, changed bool) {
	if hi <= 0 && lo <= 0 {
		return body, false
	}
	floor := lo
	if floor <= 0 {
		floor = 1
	}
	if hi > 0 && floor > hi {
		floor = hi
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		v, ok := obj[key].(float64)
		if !ok {
			continue
		}
		switch {
		case hi > 0 && v > float64(hi):
			obj[key] = float64(hi)
			changed = true
		case v < float64(floor):
			obj[key] = float64(floor)
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return raw, true
}

// samplingParamValueRe 从上游 400 文案里取采样参数的允许值。
//
// 只认白名单里的三个数值型采样参数（top_p / presence_penalty /
// frequency_penalty）：错误文案里出现的其它字段要么有专门处理（max_tokens），
// 要么网关不该猜一个值塞回去。
//
// 2026-12-15/16 线上原文（sn-kimi-k3-1-pro）：
//
//	`top_p` only 0.95 is allowed for this model Request id: ...
//	top_p must be 0.95 for this Kimi model
//	Parameter 'top_p' is immutable for kimi_k3 and must be 0.95 (thinking mode). Got 1.0
//	presence_penalty must be 0 for Kimi-K3.1-Pro
//	presence_penalty is fixed to 0 for this model, got 0.3
//	invalid presence_penalty: only 0 is allowed for this model
//	`frequency_penalty` only 0 is allowed for this model Request id: ...
//
// 参数名与约束词之间允许出现数字：上游会把模型名写进句子（kimi_k3、
// kimi-k3.1-pro），只按「不含数字」跨过去会漏掉 immutable 文案（2026-12-16
// 15:42 线上实测）。这里排除句号与分号：一条报错里提到别的参数约束时，
// 不在两句之间乱配；惰性匹配仍停在最近的约束词，约束词后紧跟的才是值
// （0.95 / 0），不会被 `got 0.3` 之类的尾注干扰。
var samplingParamValueRe = regexp.MustCompile(`\b(top_p|presence_penalty|frequency_penalty)\b[^.,;\n]{0,64}?(?:must be|must equal|is fixed to|only)\s+(-?[0-9]+(?:\.[0-9]+)?)`)

// samplingParamUnsupportedRe 认「该字段不被支持」→ 删掉字段、用上游默认。
//
// 2026-12-15 原文：
//
//	Parameter 'top_p'=1.0 is not supported for kimi-k3 model.
//	Parameter 'presence_penalty'=0.2999999999999998 is not supported for kimi-k3 model.
var samplingParamUnsupportedRe = regexp.MustCompile(`\b(top_p|presence_penalty|frequency_penalty)\b[^;]{0,48}?(?:is|are)\s+not\s+supported`)

// samplingConstraintsByModel 是「按模型固定的采样参数」。
//
// 上游对 Kimi-K3 家族要求 top_p 恒为 0.95、presence_penalty / frequency_penalty
// 恒为 0；客户端带 OpenAI 风格默认值（top_p=1、penalty 非 0）会被 400 拒绝。
// 与 fixSamplingParamFromError 的「按报错修」互补：这里在出站前就把已知约束
// 改对，省掉一次 400 往返（经 new-api 中转时，那次 400 还可能被中间层按渠道
// 错误重试放大，日志里全是红字）。
func samplingConstraintsByModel(model string) map[string]float64 {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "kimi-k3"), strings.Contains(m, "kimi_k3"):
		return map[string]float64{
			"top_p":             0.95,
			"presence_penalty":  0,
			"frequency_penalty": 0,
		}
	}
	return nil
}

// normalizeSamplingParams 在出站前按模型约束修正采样参数，返回是否改动。
//
// 只改「body 里确实带了且值不合法」的字段：客户端没传就不注入，避免把上游
// 的默认采样行为改掉；null/非数字也不动（由上游自己判）。
func normalizeSamplingParams(body []byte, model string) ([]byte, bool) {
	want := samplingConstraintsByModel(model)
	if len(want) == 0 {
		return body, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	changed := false
	for key, w := range want {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var cur float64
		if json.Unmarshal(raw, &cur) != nil || cur == w {
			continue
		}
		obj[key] = json.RawMessage(strconv.FormatFloat(w, 'f', -1, 64))
		changed = true
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// fixSamplingParamFromError 按上游 400 文案修正出站 body 里的采样参数，返回是否改动。
//
// 为什么不在出站前一律摘掉（对比 temperature）：top_p / presence_penalty /
// frequency_penalty 对普通模型仍生效，摘掉会改变非思考模型的采样分布；上游对
// 它们的约束只出现在 400 文案里（2026-12-16 线上实测 sn-kimi-k3-1-pro 要求
// top_p=0.95、presence_penalty=0、frequency_penalty=0，客户端带默认值直接 400，
// 12:00-13:20 共 71 条失败全砸在这上面）。
//
// 与 clampMaxTokens 同策：只在 kind=client 的拒绝路径上修 body、重试，不换号
// 不罚号。body 里没有该字段、已是允许值、或非数字时返回 changed=false，调用方
// 据此不再重试（避免拿同一份 body 反复撞同一条 400）。
func fixSamplingParamFromError(body []byte, msg string) ([]byte, bool) {
	lower := strings.ToLower(msg)
	want := map[string]string{}
	for _, m := range samplingParamValueRe.FindAllStringSubmatch(lower, -1) {
		if _, ok := want[m[1]]; !ok {
			want[m[1]] = m[2]
		}
	}
	del := map[string]bool{}
	for _, m := range samplingParamUnsupportedRe.FindAllStringSubmatch(lower, -1) {
		if _, ok := want[m[1]]; !ok {
			del[m[1]] = true
		}
	}
	if len(want) == 0 && len(del) == 0 {
		return body, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	changed := false
	for key, val := range want {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var cur float64
		w, perr := strconv.ParseFloat(val, 64)
		if json.Unmarshal(raw, &cur) != nil || perr != nil || cur == w {
			continue
		}
		obj[key] = json.RawMessage(val)
		changed = true
	}
	for key := range del {
		if _, ok := obj[key]; ok {
			delete(obj, key)
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// toolCallErrorSignals 是上游判定「工具调用历史不一致」的固定短语。
//
// 2026-12-16 线上实测（sn-minimax-m4 / MiniMax 2013，经 LiteLLM 包装）：
//
//	invalid params, tool call id is invalid (2013)                assistant.tool_calls[].id 与对应 tool.tool_call_id 不一致
//	invalid params, tool call id is empty (2013)                  tool 消息的 tool_call_id 缺失/为空
//	invalid params, tool result's tool id(X) not found (2013)     assistant 的 tool_call 缺 id 或只剩孤立的 tool 消息
//	invalid params, duplicate tool_call id: c1 (2013)             同一 assistant 消息里 tool_calls id 重复
//	invalid params, tool call result does not follow tool call (2013)
//	invalid params, tool call and result not match (2013)
//
// 与采样参数约束同策：只在 kind=client 的 400 拒绝路径上修 body 重试，
// 同号重试、不罚号；其它 400 不归这里管。
var toolCallErrorSignals = []string{
	"tool call id is invalid",
	"tool call id is empty",
	"tool result's tool id",
	"duplicate tool_call id",
	"duplicate tool call id",
	"tool call result does not follow tool call",
	"tool call and result not match",
}

func toolCallRepairSignal(lower string) bool {
	for _, s := range toolCallErrorSignals {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// missingToolResultContent 是给「只有调用、没有结果」的 tool_call 补的占位结果。
//
// 为什么补占位而不是删调用（2026-12-16 线上 sn-minimax-m4 / Go 客户端）：
// MiniMax 要求每个 assistant.tool_calls 后面紧跟且配齐对应的 tool 消息，
// 客户端拼历史时若丢了某个工具结果（超时、截断、并行调用只回一半），整条
// 请求会被 2013 拒掉、会话卡死。占位文案明确告诉模型「结果没传进来」——
// 不是伪造工具返回值，模型能据此说明缺失或重试；删掉调用会把模型自己的
// 决策上下文也抹掉，对多轮工具调用更失真。
const missingToolResultContent = "[tool result missing: the client did not include this tool result in the request history]"

// fixToolCallHistory 按上游 2013 文案规整 messages 里的工具调用历史，返回是否改动。
//
// 为什么（2026-12-16 线上）：sn-minimax-m4 对工具调用历史做严格一致性校验，
// 任何一条不满足「assistant.tool_calls 后紧跟全部对应 tool 消息、中间不夹别的
// 消息、无孤立 tool、id 非空且唯一」都会换来 400「invalid params, ... (2013)」。
// 客户端（尤其是多轮 agent）拼历史的常见瑕疵有四类：
//  1. id 瑕疵：同一 assistant 消息里 tool_calls id 重复/缺失，或与 tool.tool_call_id
//     对不上（duplicate tool_call id / tool call id is invalid / empty / not found）；
//  2. 顺序/夹层：tool 结果被 user/assistant/system 消息隔开，或落在更后面
//     （tool call result does not follow tool call）；
//  3. 数量不齐：某个 tool_call 没回结果，或多了不属于本轮的结果（not match）；
//  4. 孤立 tool 消息：对应 assistant 调用已被历史截断/丢弃（tool id not found）。
//
// 规整规则（尽量保真，只在 2013 拒绝路径上跑，幂等；没有改动返回 changed=false
// 让调用方停止重试）：
//  1. id 修复沿用原策略：assistant 缺/重 id 时优先沿用同位置紧邻 tool 消息的
//     tool_call_id，否则生成确定性的 call_xhx_<n>；紧邻 tool 先按 id 精确配对，
//     剩余且数量相等时按顺序配，配对后把 tool_call_id 改成调用 id；
//  2. 结构对齐：被夹在中间/落在后面的 tool 结果只要 tool_call_id 命中本组尚未
//     配对的调用，就拉回到 assistant 正后方（输出按调用顺序）；夹层消息保留
//     原相对顺序留在后面，不丢用户/助手的正文；
//  3. 兜底补齐：仍没有结果的 tool_call 插入一条明确标注 missing 的占位 tool
//     消息；不属于任何调用的多余/孤立 tool 消息丢弃（已无主，留着只会继续
//     触发 2013）。
func fixToolCallHistory(body []byte, msg string) ([]byte, bool) {
	if !toolCallRepairSignal(strings.ToLower(msg)) {
		return body, false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	var rawMessages []json.RawMessage
	if err := json.Unmarshal(payload["messages"], &rawMessages); err != nil || len(rawMessages) == 0 {
		return body, false
	}

	type repairMsg struct {
		fields map[string]json.RawMessage
		role   string
		ok     bool
	}
	nodes := make([]repairMsg, len(rawMessages))
	for i, raw := range rawMessages {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || fields == nil {
			continue
		}
		var role string
		if json.Unmarshal(fields["role"], &role) != nil {
			continue
		}
		nodes[i] = repairMsg{fields: fields, role: role, ok: true}
	}

	consumed := make([]bool, len(rawMessages))
	out := make([]json.RawMessage, 0, len(rawMessages))
	changed := false
	syntheticSeq := 0

	for i := 0; i < len(rawMessages); i++ {
		if consumed[i] {
			continue
		}
		n := nodes[i]
		if !n.ok {
			out = append(out, rawMessages[i])
			continue
		}
		if n.role == "tool" {
			// 没有 assistant.tool_calls 认领的孤立 tool 消息上游必拒，
			// 已无从判断它属于哪次调用，只能丢弃。
			changed = true
			continue
		}
		if n.role != "assistant" {
			out = append(out, rawMessages[i])
			continue
		}
		var rawCalls []json.RawMessage
		if json.Unmarshal(n.fields["tool_calls"], &rawCalls) != nil || len(rawCalls) == 0 {
			out = append(out, rawMessages[i])
			continue
		}

		callFields := make([]map[string]json.RawMessage, len(rawCalls))
		callIDs := make([]string, len(rawCalls))
		validCalls := 0
		for k, rc := range rawCalls {
			var cf map[string]json.RawMessage
			if json.Unmarshal(rc, &cf) != nil || cf == nil {
				continue
			}
			callFields[k] = cf
			validCalls++
			var id string
			if json.Unmarshal(cf["id"], &id) == nil {
				callIDs[k] = id
			}
		}
		if validCalls == 0 {
			out = append(out, rawMessages[i])
			continue
		}

		// 紧跟 assistant 的连续 tool 消息（跳过已被前面组拉走/认领的节点）。
		var adjIdx []int
		for j := i + 1; j < len(rawMessages); j++ {
			if consumed[j] {
				continue
			}
			if !nodes[j].ok || nodes[j].role != "tool" {
				break
			}
			adjIdx = append(adjIdx, j)
		}
		adjIDs := make([]string, len(adjIdx))
		adjPos := make(map[int]int, len(adjIdx))
		for t, idx := range adjIdx {
			adjPos[idx] = t
			var id string
			if json.Unmarshal(nodes[idx].fields["tool_call_id"], &id) == nil {
				adjIDs[t] = id
			}
		}

		// 1) 修 id：缺失/重复时沿用同位置紧邻 tool 消息的 id，否则生成占位 id。
		reserved := map[string]bool{}
		for _, id := range callIDs {
			if id != "" {
				reserved[id] = true
			}
		}
		used := map[string]bool{}
		callsChanged := false
		for k := range callFields {
			if callFields[k] == nil {
				continue
			}
			id := callIDs[k]
			if id == "" || used[id] {
				if k < len(adjIDs) && adjIDs[k] != "" && !used[adjIDs[k]] {
					id = adjIDs[k]
				} else {
					for {
						syntheticSeq++
						cand := "call_xhx_" + strconv.Itoa(syntheticSeq)
						if !used[cand] && !reserved[cand] {
							id = cand
							break
						}
					}
				}
			}
			if id != callIDs[k] {
				raw, _ := json.Marshal(id)
				callFields[k]["id"] = raw
				callIDs[k] = id
				callsChanged = true
			}
			used[id] = true
		}
		if callsChanged {
			rebuilt := make([]json.RawMessage, len(rawCalls))
			for k, rc := range rawCalls {
				if callFields[k] == nil {
					rebuilt[k] = rc
					continue
				}
				b, err := json.Marshal(callFields[k])
				if err != nil {
					rebuilt[k] = rc
					continue
				}
				rebuilt[k] = b
			}
			if encoded, err := json.Marshal(rebuilt); err == nil {
				n.fields["tool_calls"] = encoded
				if mb, err := json.Marshal(n.fields); err == nil {
					rawMessages[i] = mb
					changed = true
				}
			}
		}

		// 2) 配对：紧邻 tool 先按 id 精确配；再往后找被夹层隔开的同 id tool
		//    拉回来；最后剩余数量相等时按顺序配（沿用原策略，数量不等不猜）。
		assigned := make([]int, len(callFields))
		for k := range assigned {
			assigned[k] = -1
		}
		callHasTool := make([]bool, len(callFields))
		toolUsed := make([]bool, len(adjIdx))
		for t := range adjIdx {
			if adjIDs[t] == "" {
				continue
			}
			for k := range callFields {
				if callFields[k] != nil && !callHasTool[k] && callIDs[k] == adjIDs[t] {
					assigned[k] = adjIdx[t]
					callHasTool[k] = true
					toolUsed[t] = true
					break
				}
			}
		}
		for k := range callFields {
			if callFields[k] == nil || callHasTool[k] || callIDs[k] == "" {
				continue
			}
			for j := i + 1; j < len(rawMessages); j++ {
				if consumed[j] {
					continue
				}
				if _, isAdj := adjPos[j]; isAdj {
					continue
				}
				if !nodes[j].ok || nodes[j].role != "tool" {
					continue
				}
				var id string
				if json.Unmarshal(nodes[j].fields["tool_call_id"], &id) != nil || id != callIDs[k] {
					continue
				}
				assigned[k] = j
				callHasTool[k] = true
				consumed[j] = true
				changed = true // 从夹层后面被拉回本组
				break
			}
		}
		var remTools, remCalls []int
		for t := range adjIdx {
			if !toolUsed[t] {
				remTools = append(remTools, t)
			}
		}
		for k := range callFields {
			if callFields[k] != nil && !callHasTool[k] {
				remCalls = append(remCalls, k)
			}
		}
		if len(remTools) > 0 && len(remTools) == len(remCalls) {
			for n := range remTools {
				assigned[remCalls[n]] = adjIdx[remTools[n]]
				callHasTool[remCalls[n]] = true
				toolUsed[remTools[n]] = true
			}
		}

		// 3) 输出 assistant + 按调用顺序的工具结果；缺结果的补占位，多余的丢弃。
		out = append(out, rawMessages[i])
		lastAdjPos := -1
		for k := range callFields {
			if callFields[k] == nil {
				continue
			}
			if assigned[k] < 0 {
				placeholder, _ := json.Marshal(map[string]string{
					"role": "tool", "tool_call_id": callIDs[k], "content": missingToolResultContent,
				})
				out = append(out, placeholder)
				changed = true
				continue
			}
			toolIdx := assigned[k]
			tf := nodes[toolIdx].fields
			var curID string
			if json.Unmarshal(tf["tool_call_id"], &curID) != nil || curID != callIDs[k] {
				raw, _ := json.Marshal(callIDs[k])
				tf["tool_call_id"] = raw
				if b, err := json.Marshal(tf); err == nil {
					rawMessages[toolIdx] = b
					changed = true
				}
			}
			if t, isAdj := adjPos[toolIdx]; isAdj {
				if t < lastAdjPos {
					changed = true // 结果被按调用顺序重排
				}
				lastAdjPos = t
			}
			out = append(out, rawMessages[toolIdx])
		}
		for t, idx := range adjIdx {
			if !toolUsed[t] {
				changed = true // 多出来的/没配上的紧邻 tool 消息丢弃
			}
			consumed[idx] = true
		}
	}

	if !changed {
		return body, false
	}
	encodedMsgs, err := json.Marshal(out)
	if err != nil {
		return body, false
	}
	payload["messages"] = encodedMsgs
	outBody, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return outBody, true
}

// reasoningErrorSignals 是上游拒绝「关闭思考」的固定短语。
//
// 2026-12-16 线上 sn-minimax-m4（MiniMax 2013，经 LiteLLM 包装）：
//
//	model "MiniMax-M4" requires adaptive thinking; reasoning effort none is not allowed (2013)
//	model "MiniMax-M4" requires adaptive thinking; thinking.type="disabled" (including reasoning.effort=none) is not allowed (2013)
//
// MiniMax-M4 强制思考（文档：thinking 不支持 disabled、effort 不支持 none），
// 省略这些字段时上游按 adaptive / default effort 处理。
var reasoningErrorSignals = []string{
	"requires adaptive thinking",
	"reasoning effort none is not allowed",
	"reasoning.effort=none",
	`thinking.type="disabled"`,
	"thinking.type='disabled'",
}

func reasoningRepairSignal(lower string) bool {
	for _, s := range reasoningErrorSignals {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// fixReasoningParamFromError 按上游 2013 文案去掉「关闭思考」的字段，返回是否改动。
//
// 与采样参数约束同策：只在 kind=client 的拒绝路径上按报错修 body 并重试，
// 不换号不罚号。只修触及报错的两种写法——reasoning_effort=none 时删掉
// reasoning_effort，thinking.type=disabled 时删掉 thinking——让上游用自己的
// 默认（adaptive / 默认 effort）；其它档位（low/max…）与 adaptive/enabled 原样
// 保留，免得误伤支持关闭思考的模型（DeepSeek-Flash 等）。
func fixReasoningParamFromError(body []byte, msg string) ([]byte, bool) {
	if !reasoningRepairSignal(strings.ToLower(msg)) {
		return body, false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	changed := false
	if raw, ok := payload["reasoning_effort"]; ok {
		var effort string
		if json.Unmarshal(raw, &effort) == nil && strings.EqualFold(strings.TrimSpace(effort), "none") {
			delete(payload, "reasoning_effort")
			changed = true
		}
	}
	if raw, ok := payload["thinking"]; ok {
		var thinking map[string]json.RawMessage
		if json.Unmarshal(raw, &thinking) == nil && thinking != nil {
			var typ string
			if json.Unmarshal(thinking["type"], &typ) == nil && strings.EqualFold(strings.TrimSpace(typ), "disabled") {
				delete(payload, "thinking")
				changed = true
			}
		}
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return out, true
}

// outboundMaxTokens 取修正后出站体里的输出额度（三种字段名取最小正数，0 = 未设置）。
//
// 给「空流是不是客户端额度太小造成的」当判据：max_tokens 严格透传后，
// 思考型模型遇到很小的额度会直接吐空流（2026-12-16 线上实测：
// raccoon-090dd3 mt=16/300 零帧返回）。
func outboundMaxTokens(payload map[string]json.RawMessage) int {
	min := 0
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw := payload[key]
		if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
			continue
		}
		var n float64
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			continue
		}
		v := int(n)
		if min == 0 || v < min {
			min = v
		}
	}
	return min
}

// smallOutputBudget 报告客户端给的输出额度是否低于安全阈值（2048）。
// 低于它且上游吐不出任何帧时空流按「预算不足」处理，不当作账号/上游
// 故障去换号、罚号。它只影响故障归类，不改写出站请求。
func smallOutputBudget(payload map[string]json.RawMessage) bool {
	mt := outboundMaxTokens(payload)
	return mt > 0 && mt < smallBudgetThreshold
}

// emptyToolParametersSchema 是「无参工具」的标准 JSON Schema。
const emptyToolParametersSchema = `{"type":"object","properties":{}}`

// normalizeToolParameters 给缺省/null/空串的 tools[].function.parameters 补上
// 空对象 schema，返回是否改动。
//
// 为什么（2026-12-16 线上 sn-minimax-m4）：OpenAI 契约允许无参工具省略
// parameters（等价于空参数表），真实 Go 客户端就这么发；MiniMax 却回 400
// 「invalid params, function parameters is empty (2013)」（parameters=null
// 在流式通道还回更含糊的「invalid params, 400 (2013)」）。补成标准空 schema
// 与「无参数」语义等价，不改变工具定义；已带 parameters（含 {}）的不动。
func normalizeToolParameters(payload map[string]json.RawMessage) bool {
	rawTools, ok := payload["tools"]
	if !ok || len(rawTools) == 0 || rawTools[0] != '[' {
		return false
	}
	var tools []json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return false
	}
	changed := false
	for i, rt := range tools {
		var tool map[string]json.RawMessage
		if json.Unmarshal(rt, &tool) != nil || tool == nil {
			continue
		}
		var fn map[string]json.RawMessage
		if json.Unmarshal(tool["function"], &fn) != nil || fn == nil {
			continue
		}
		raw, present := fn["parameters"]
		needs := !present || strings.TrimSpace(string(raw)) == "null"
		if !needs {
			var s string
			if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) == "" {
				needs = true
			}
		}
		if !needs {
			continue
		}
		fn["parameters"] = json.RawMessage(emptyToolParametersSchema)
		fnRaw, err := json.Marshal(fn)
		if err != nil {
			continue
		}
		tool["function"] = fnRaw
		toolRaw, err := json.Marshal(tool)
		if err != nil {
			continue
		}
		tools[i] = toolRaw
		changed = true
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return false
	}
	payload["tools"] = encoded
	return true
}

// prepareChatBody 在同一份 RawMessage 映射上完成出站修正，保留大型字段的原始字节。
func prepareChatBody(body []byte, payload map[string]json.RawMessage, changed bool, model string, opts prompt.Options) ([]byte, error) {
	var originalModel string
	if json.Unmarshal(payload["model"], &originalModel) != nil || originalModel != model {
		payload["model"], _ = json.Marshal(model)
		changed = true
	}
	if _, ok := payload["title"]; ok {
		delete(payload, "title")
		changed = true
	}
	if _, ok := payload["temperature"]; ok {
		delete(payload, "temperature")
		changed = true
	}
	if normalizeToolParameters(payload) {
		changed = true
	}
	if prompt.Normalize(opts.Mode) == prompt.ModeCustom {
		changed = applyCustomChatPrompt(payload, opts.Text) || changed
	}
	if !changed {
		return body, nil
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body, err
	}
	return out, nil
}

func applyCustomChatPrompt(payload map[string]json.RawMessage, text string) bool {
	raw := payload["messages"]
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var messages []json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return false
	}
	out := make([]json.RawMessage, 0, len(messages)+1)
	if strings.TrimSpace(text) != "" {
		system, _ := json.Marshal(map[string]string{"role": "system", "content": text})
		out = append(out, system)
	}
	for _, msg := range messages {
		if msg[0] == '{' {
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(msg, &fields)
			var role string
			if json.Unmarshal(fields["role"], &role) == nil && role == "system" {
				continue
			}
		}
		out = append(out, msg)
	}
	payload["messages"], _ = json.Marshal(out)
	return true
}
