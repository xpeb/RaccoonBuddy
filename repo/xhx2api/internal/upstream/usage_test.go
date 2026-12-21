package upstream

import "testing"

// TestUsageCacheTokens 守上游前缀缓存字段的统一口径。
//
// 上游会同时写多个别名，且兼容别名常被填 0（真实命中在别的键里）：必须取
// 最大值而不是「第一个存在的键」；字段显式为 0 时又是可观测的整段未命中。
func TestUsageCacheTokens(t *testing.T) {
	cases := []struct {
		name       string
		usage      map[string]any
		wantHit    int64
		wantMiss   int64
		wantObserv bool
	}{
		{"prompt_tokens_details.cached_tokens",
			map[string]any{"prompt_tokens": float64(2025), "prompt_tokens_details": map[string]any{"cached_tokens": float64(1792)}},
			1792, 233, true},
		{"兼容别名 cached_tokens=0 不能盖住 prompt_cache_hit_tokens",
			map[string]any{"prompt_tokens": float64(2025), "prompt_cache_hit_tokens": float64(1792), "cached_tokens": float64(0)},
			1792, 233, true},
		{"cache_read_input_tokens",
			map[string]any{"prompt_tokens": float64(2000), "cache_read_input_tokens": float64(1500)},
			1500, 500, true},
		{"顶层 cached_tokens",
			map[string]any{"prompt_tokens": float64(500), "cached_tokens": float64(120)},
			120, 380, true},
		{"input_tokens_details.cached_tokens",
			map[string]any{"input_tokens": float64(400), "input_tokens_details": map[string]any{"cached_tokens": float64(100)}},
			100, 300, true},
		{"显式 0 是可观测的整段未命中",
			map[string]any{"prompt_tokens": float64(84), "prompt_tokens_details": map[string]any{"cached_tokens": float64(0)}},
			0, 84, true},
		{"只报 miss 时按 prompt-miss 反推命中",
			map[string]any{"prompt_tokens": float64(1000), "prompt_cache_miss_tokens": float64(400)},
			600, 400, true},
		{"hit 与 miss 都显式给出",
			map[string]any{"prompt_tokens": float64(1000), "prompt_cache_hit_tokens": float64(700), "prompt_cache_miss_tokens": float64(300)},
			700, 300, true},
		{"no cache dimension",
			map[string]any{"prompt_tokens": float64(100), "completion_tokens": float64(5)},
			0, 0, false},
		{"nil usage",
			nil, 0, 0, false},
	}
	for _, tc := range cases {
		hit, miss, ok := UsageCacheTokens(tc.usage)
		if hit != tc.wantHit || miss != tc.wantMiss || ok != tc.wantObserv {
			t.Errorf("%s: got (%d,%d,%v), want (%d,%d,%v)", tc.name, hit, miss, ok, tc.wantHit, tc.wantMiss, tc.wantObserv)
		}
	}
}

func TestUsageCacheWriteTokens(t *testing.T) {
	if got := UsageCacheWriteTokens(map[string]any{"cache_creation_input_tokens": float64(50)}); got != 50 {
		t.Errorf("cache_creation_input_tokens: got %d", got)
	}
	if got := UsageCacheWriteTokens(map[string]any{"prompt_cache_write_tokens": float64(70)}); got != 70 {
		t.Errorf("prompt_cache_write_tokens 兜底: got %d", got)
	}
	if got := UsageCacheWriteTokens(map[string]any{"prompt_tokens": float64(1)}); got != 0 {
		t.Errorf("无写入字段应为 0，got %d", got)
	}
}
