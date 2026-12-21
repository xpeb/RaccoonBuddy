// usage.go 是上游 usage 的前缀缓存字段解析（全仓唯一口径）。
//
// 上游（及其 LiteLLM/SenseNova 后端）会用多个别名同时汇报「缓存命中」，
// 且兼容别名常被写成 0；真正命中可能在任意一个里。网关账本、面板用量页
// 与 /v1/messages、/v1/responses 的出站转换都必须走这里——各自写一份
// 迟早会出现「面板记到命中、客户端却拿到 0」的漂移（workbuddy2api 实测踩过）。
package upstream

// cacheHitPaths 是「缓存命中 token」的候选字段，按优先级取最大值：
// 兼容别名会填 0，不能一看到非空就采信；也不能只看第一个键。
var cacheHitPaths = []struct {
	section string
	key     string
}{
	{"prompt_tokens_details", "cached_tokens"},
	{"", "prompt_cache_hit_tokens"},
	{"", "cache_read_input_tokens"},
	{"", "cached_tokens"},
	{"input_tokens_details", "cached_tokens"},
}

// UsageCacheTokens 返回 usage 里的前缀缓存命中 / 未命中 token，以及上游是否
// 汇报过缓存维度（ok=false 表示 usage 里根本没有缓存相关字段，不能把这次
// 请求当成「命中 0%」）。
//
// 口径：
//   - 命中取全部别名里最大的数值（包含显式写出的 0：字段存在但为 0 就是
//     「可观测的整段未命中」）；
//   - 未命中优先用上游显式的 prompt_cache_miss_tokens，缺失时按
//     prompt_tokens - 命中 推导；
//   - 只报了 miss 没报 hit（兼容别名全 0）时按 prompt - miss 反推命中。
func UsageCacheTokens(usage map[string]any) (hit, miss int64, ok bool) {
	if usage == nil {
		return 0, 0, false
	}
	seenHit := false
	for _, path := range cacheHitPaths {
		n, present := usageFieldInt(usage, path.section, path.key)
		if !present || n < 0 {
			continue
		}
		seenHit = true
		if n > hit {
			hit = n
		}
	}
	explicitMiss, seenMiss := usageFieldInt(usage, "", "prompt_cache_miss_tokens")
	if seenMiss && explicitMiss < 0 {
		seenMiss = false
	}
	if !seenHit && !seenMiss {
		return 0, 0, false
	}
	prompt, hasPrompt := usagePromptTokens(usage)
	if seenMiss {
		miss = explicitMiss
		// 有的上游把兼容别名全写 0，只在 miss 里给真实值：命中是它的补集。
		if hit == 0 && hasPrompt && prompt > miss {
			hit = prompt - miss
		}
	} else if hasPrompt && prompt >= hit {
		miss = prompt - hit
	}
	return hit, miss, true
}

// UsageCacheWriteTokens 返回写入前缀缓存的 token 数（Anthropic 的
// cache_creation_input_tokens，按写入价计费）。上游两个别名都出现过，取先非零者。
func UsageCacheWriteTokens(usage map[string]any) int64 {
	if usage == nil {
		return 0
	}
	for _, key := range []string{"cache_creation_input_tokens", "prompt_cache_write_tokens"} {
		if n, ok := usageFieldInt(usage, "", key); ok && n > 0 {
			return n
		}
	}
	return 0
}

// usagePromptTokens 取输入 token 总数（兼容 prompt_tokens / input_tokens）。
func usagePromptTokens(usage map[string]any) (int64, bool) {
	for _, key := range []string{"prompt_tokens", "input_tokens"} {
		if n, ok := usageFieldInt(usage, "", key); ok && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// usageFieldInt 读取 usage 顶层或嵌套 section 的整数字段。
func usageFieldInt(usage map[string]any, section, key string) (int64, bool) {
	scope := usage
	if section != "" {
		inner, ok := usage[section].(map[string]any)
		if !ok {
			return 0, false
		}
		scope = inner
	}
	value, exists := scope[key]
	if !exists {
		return 0, false
	}
	return asInt64(value)
}
