// credits.go 预估一次请求的积分消耗，供选号阶段做「余额够不够付」过滤。
//
// 为什么需要：上游 1000007（积分余额不足）是「本次请求预估消耗 > 余额」，
// 不是账号没额度。实测余额只剩 15~99 分的账号发「只回复两个字：收到」依然
// 200，但 20k~388k prompt tokens 的请求会被直接拒。没有过滤时，大请求按
// 轮转落到残值号上撞 1000007 → 换号，白耗一次上游往返；严重的会被当成
// 整号 12h 冷却（旧行为）。选号前按预估消耗跳过付不起的号，把残值留给
// 它们付得起的小请求，余额耗尽直到真正 0 分。
//
// 口径（README 实测）：x1 约 0.5 分 / 千 token，每请求最低 2 分。
// 上游的额度校验只看 prompt（不把 max_tokens 计入预估）：实测 15 分余额 +
// max_tokens=100000 的小 prompt 请求仍 200，故这里只估提示词侧 token。
package server

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// creditsPerKTokenX1 是 x1 模型每千 token 的积分消耗（分）。
	creditsPerKTokenX1 = 0.5
	// minRequestCredits 是每请求最低扣费（分）。
	minRequestCredits = 2.0
	// creditNeedSafety 是预估余量：上游实际扣费口径与文本估算都有误差，
	// 宁可让余额富足的号承接大请求，也不要让残值号反复撞 1000007。
	creditNeedSafety = 1.5
	// imageRequestCredits 是生图/改图一次的大致消耗（实测 20 分/张）。
	imageRequestCredits = 20
	// streamBalanceFloor 是上游 v2 流式通道的余额门槛（分）：实测余额
	// 15 / 88 / 99 的号发 9 token prompt 的流式请求也直接 400 code=1000007，
	// 连 x0 限免模型也一样；余额 1239 的号正常。说明流式在发起前有最低余额
	// 预授权门槛（>99，取 100），与本次请求实际消耗无关。流式选号必须先
	// 跨过这道门槛，否则残值号会反复撞 1000007 并挤占换号预算（连打 3 个
	// 残值号后直接 429）。非流式走 v1，不受这道门槛限制。
	streamBalanceFloor = 100
)

// creditMultiplier 解析目录里的倍率串（"x1" / "x0.25" / "x0"）。
// 空或解析失败按 1 处理：未知倍率宁可保守过滤。
func creditMultiplier(credits string) float64 {
	s := strings.TrimSpace(strings.ToLower(credits))
	s = strings.TrimPrefix(s, "x")
	if s == "" {
		return 1
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 1
	}
	return f
}

// estimatePromptTokens 从请求体粗估 prompt tokens。
//
// 不引 tokenizer：ASCII 约 4 字节/token，非 ASCII（中文 UTF-8 3 字节/字）
// 约 3 字节/token。请求体含 JSON 结构、可能含 base64 图片，整体估算偏大
// 只会让残值号少接大请求（还有余额富足的号兜底），比偏小撞 1000007 好。
func estimatePromptTokens(body []byte) int64 {
	var ascii, wide int64
	for len(body) > 0 {
		r, size := utf8.DecodeRune(body)
		if r < utf8.RuneSelf {
			ascii++
		} else {
			wide += int64(size)
		}
		body = body[size:]
	}
	return ascii/4 + wide/3
}

// requestMinCredits 按目录倍率取本次请求的余额下限；目录未加载或模型不在目录
// 时按 x1 保守估计——不能因为查不到倍率就当成 0 放行，否则重启后目录尚未加载
// 的几秒里大请求会按轮转打到残值号上撞 1000007（2026-12-16 部署时实测）。
// 流式请求另有上游 v2 的最低余额门槛（streamBalanceFloor），对所有模型生效。
func requestMinCredits(body []byte, credits string, found, stream bool) int64 {
	if !found {
		credits = "x1"
	}
	need := estimateRequestCredits(body, credits)
	if stream && need < streamBalanceFloor {
		need = streamBalanceFloor
	}
	return need
}

// estimateRequestCredits 返回本次请求需要的余额下限（分；0 = 免费模型不限制）。
//
// 倍率为 x0（限免）时上游不扣分，不做余额过滤。
func estimateRequestCredits(body []byte, credits string) int64 {
	mult := creditMultiplier(credits)
	if mult <= 0 {
		return 0
	}
	tokens := estimatePromptTokens(body)
	cost := float64(tokens) * (creditsPerKTokenX1 / 1000.0) * mult
	if cost < minRequestCredits {
		cost = minRequestCredits
	}
	return int64(math.Ceil(cost * creditNeedSafety))
}
