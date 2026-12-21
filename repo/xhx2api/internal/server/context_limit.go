// context_limit.go 上下文超限的网关侧快速拒绝。
//
// 上游对超长输入要先做预处理才知道超限：2026-12-16 线上实测 /v1/responses
// 发 sn-deepseek-v4-1-flash-1214 的 400 要等 5.4~154 秒（5~20MB 请求体先传到
// 上游再被逐层校验拒绝），期间还占着账号并发；而超限是请求本身的问题，换哪个
// 号都会被拒，且不同上游后端回的 400 文案各不相同（Input exceeds the context
// limit / Range of input length / ContextWindowExceededError / internal MaaS
// component / Invalid request (request_id)）。目录里给了模型的 context_length
// （该模型标 1,000,000），选号前先估一遍输入就能直接回 400
// context_length_exceeded，文案也统一。
package server

import (
	"encoding/json"
)

// contextLimitPublicMsg 是输入超上下文上限的对外固定文案（三个协议共用）。
// 上游原文（含 1048568 token 这类内部阈值/请求 ID）只进服务端日志与请求明细。
const contextLimitPublicMsg = "请求输入超过模型的上下文上限，请缩短输入或减少对话历史后重试"

// contextLimitExceeded 报告「估算输入 + 请求的输出额度」是否超过目录上下文上限。
//
// 阈值直接用目录的 context_length（不再乘余量）：
//   - 目录值是网关对客户端公开的上下文契约（GET /v1/models 的 context_length），
//     超过它就超出了客户端应遵守的窗口；
//   - 上游真实上限比目录略宽（该模型目录 1,000,000，实测硬上限 1,048,576），
//     所以目录阈值不会把上游能接、且在公开窗口内的请求拒掉——只有 1.0~1.048M
//     这段「超过公开窗口但还没到上游硬上限」的请求可能被提前拒，属于可接受
//     边界（客户端本就该按 1M 窗口裁剪）；
//   - 估值函数对代码/数字类文本偏低估（无分词器，只能按字符估），高估只可能
//     出现在纯英文散文的很小比例，误拒窗口很窄。
//
// 输出额度参与判断：上游（LiteLLM）按「输入 + max_tokens」校验总窗口，输入
// 950k + max_tokens 100k 在目录 1M 窗口下同样应该拒。max_tokens 超过目录
// max_output_tokens 时会被上游区间钳回来（handler 已有 clamp 逻辑），这里
// 先按目录上限钳再相加，避免把「max_tokens 填大了会被钳回去」的请求误判成
// 超限。
func contextLimitExceeded(est, maxOut, contextWindow int64) bool {
	if contextWindow <= 0 {
		return false
	}
	if maxOut < 0 {
		maxOut = 0
	}
	return est+maxOut > contextWindow
}

// estimateChatInputTokens 粗估出站 chat 请求的输入 token 数。
//
// 网关没有上游分词器，只能按字符类别估：字母/空白约 4 字符/token，数字/标点
// 约 2 个/token（代码与 JSON 里的括号引号、数字切得更碎，实测 "tok123 " 这类
// 片段约 3.2 token/词，纯 /4 会低 25%），非 ASCII（中文等）每字符约 0.6 token。
// 只数真正进上下文的文本（messages 的正文 / 工具调用参数、tools 声明），
// **跳过图片内容**：data URI 是字节不是 token，一张 3MB 的图按字节数会被估成
// 75 万 token，把合法的视觉请求误判成超限。
//
// 估值宁可偏低（保守）：偏低只会漏掉快速失败、让上游去判；偏高会把上游
// 能接的请求在网关拒掉。
func estimateChatInputTokens(body []byte) int64 {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		// 理论上不可能：进到这里前 decodeChatBody 已校验过 JSON。
		return int64(len(body)) / 4
	}
	var total float64
	if msgs, ok := root["messages"].([]any); ok {
		for _, raw := range msgs {
			msg, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			total += estimateContentTokens(msg["content"])
			if calls, ok := msg["tool_calls"].([]any); ok {
				for _, rc := range calls {
					call, _ := rc.(map[string]any)
					fn, _ := call["function"].(map[string]any)
					if fn == nil {
						continue
					}
					if name, ok := fn["name"].(string); ok {
						total += countTextTokens(name)
					}
					total += estimateContentTokens(fn["arguments"])
				}
			}
		}
	}
	total += countJSONTextTokens(root["tools"])
	total += countJSONTextTokens(root["functions"])
	return int64(total + 0.5)
}

// estimateContentTokens 数消息正文 / 工具调用参数的 token。
func estimateContentTokens(v any) float64 {
	switch typed := v.(type) {
	case string:
		return countTextTokens(typed)
	case []any:
		var total float64
		for _, raw := range typed {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			pType, _ := part["type"].(string)
			switch pType {
			case "text", "input_text", "output_text", "summary_text":
				if text, ok := part["text"].(string); ok {
					total += countTextTokens(text)
				}
			case "refusal":
				if text, ok := part["refusal"].(string); ok {
					total += countTextTokens(text)
				}
			case "image_url", "input_image":
				// 图片是定量的视觉 token，与 URL/data URI 的字节数无关，忽略。
			default:
				if text, ok := part["text"].(string); ok {
					total += countTextTokens(text)
				}
				if inner, ok := part["content"]; ok {
					total += estimateContentTokens(inner)
				}
			}
		}
		return total
	default:
		return countJSONTextTokens(v)
	}
}

// countTextTokens 按字符类别粗估一段文本的 token 数。
func countTextTokens(s string) float64 {
	var total float64
	for _, r := range s {
		switch {
		case r >= 0x80:
			total += 0.6
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == ' ' || r == '\n' || r == '\t' || r == '\r':
			total += 0.25
		default:
			total += 0.4
		}
	}
	return total
}

// countJSONTextTokens 递归数任意 JSON 值里的字符串 token（tools 声明等）。
func countJSONTextTokens(v any) float64 {
	switch typed := v.(type) {
	case string:
		return countTextTokens(typed)
	case []any:
		var total float64
		for _, item := range typed {
			total += countJSONTextTokens(item)
		}
		return total
	case map[string]any:
		var total float64
		for _, item := range typed {
			total += countJSONTextTokens(item)
		}
		return total
	}
	return 0
}
