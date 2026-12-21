package usage

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecorderAggregatesCache(t *testing.T) {
	r := New("")
	day := time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local)
	r.Record(Event{Time: day, UID: "u1", Account: "A", Prompt: 1000, Completion: 10, Total: 1010,
		CacheHitTokens: 800, CacheMissTokens: 200})
	r.Record(Event{Time: day, UID: "u2", Account: "B", Prompt: 500, Completion: 5, Total: 505,
		CacheHitTokens: 0, CacheMissTokens: 500})
	// 没有缓存维度的请求不参与命中率分母。
	r.Record(Event{Time: day, UID: "u2", Account: "B", Prompt: 10, Completion: 1, Total: 11})

	snap := r.Snapshot()
	if snap.Lifetime.CacheHitTokens != 800 || snap.Lifetime.CacheMissTokens != 700 {
		t.Fatalf("lifetime cache = %d/%d", snap.Lifetime.CacheHitTokens, snap.Lifetime.CacheMissTokens)
	}
	if snap.Lifetime.CacheHitRate != 53.3 {
		t.Fatalf("lifetime rate = %v，期望 53.3", snap.Lifetime.CacheHitRate)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("accounts = %d", len(snap.Accounts))
	}
	var u1, u2 AccountStat
	for _, a := range snap.Accounts {
		switch a.UID {
		case "u1":
			u1 = a
		case "u2":
			u2 = a
		}
	}
	if u1.CacheHitRate != 80 || u2.CacheHitRate != 0 {
		t.Fatalf("account rates = u1 %v / u2 %v", u1.CacheHitRate, u2.CacheHitRate)
	}
	if len(snap.Days) != 1 || snap.Days[0].CacheHitTokens != 800 || snap.Days[0].CacheMissTokens != 700 || snap.Days[0].CacheHitRate != 53.3 {
		t.Fatalf("day cache = %+v", snap.Days)
	}
}

func TestRecorderCachePersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	r.Record(Event{UID: "u1", Prompt: 100, Completion: 1, Total: 101, CacheHitTokens: 60, CacheMissTokens: 40})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded := New(path).Snapshot()
	if reloaded.Lifetime.CacheHitTokens != 60 || reloaded.Lifetime.CacheMissTokens != 40 || reloaded.Lifetime.CacheHitRate != 60 {
		t.Fatalf("reloaded lifetime = %+v", reloaded.Lifetime)
	}
}

func TestRecorderAggregatesByModel(t *testing.T) {
	r := New("")
	day := time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	r.Record(Event{Time: day, Model: "m-a", Prompt: 100, Completion: 10, Total: 110, CacheHitTokens: 80, CacheMissTokens: 20})
	r.Record(Event{Time: day, Model: "m-a", Prompt: 100, Completion: 0, Total: 100, CacheMissTokens: 100})
	r.Record(Event{Time: day, Model: "m-b", Prompt: 50, Completion: 5, Total: 55, CacheHitTokens: 50})
	// 没有 model 的事件不进模型维度（老记录/异常路径）。
	r.Record(Event{Time: day, Prompt: 10, Completion: 1, Total: 11})

	snap := r.Snapshot()
	if len(snap.Models) != 2 {
		t.Fatalf("models = %d, want 2: %+v", len(snap.Models), snap.Models)
	}
	if snap.Models[0].Model != "m-a" {
		t.Fatalf("按请求数降序，首个应是 m-a: %+v", snap.Models)
	}
	by := map[string]ModelStat{}
	for _, m := range snap.Models {
		by[m.Model] = m
	}
	a, b := by["m-a"], by["m-b"]
	if a.Requests != 2 || a.Prompt != 200 || a.Completion != 10 || a.Total != 210 {
		t.Fatalf("m-a 用量 = %+v", a)
	}
	if a.CacheHitTokens != 80 || a.CacheMissTokens != 120 || a.CacheHitRate != 40 {
		t.Fatalf("m-a 缓存 = %+v，期望命中率 40", a)
	}
	if b.Requests != 1 || b.Total != 55 || b.CacheHitTokens != 50 || b.CacheMissTokens != 0 || b.CacheHitRate != 100 {
		t.Fatalf("m-b = %+v，期望命中率 100", b)
	}
	if a.LastUsed == "" {
		t.Fatal("m-a 缺 last_used")
	}

	r.Reset()
	if snap := r.Snapshot(); snap.Models == nil || len(snap.Models) != 0 {
		t.Fatalf("Reset 后模型用量没清: %+v", snap.Models)
	}
}

func TestRecorderModelsPersistAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	r.Record(Event{Model: "m-a", Prompt: 100, Completion: 10, Total: 110, CacheHitTokens: 60, CacheMissTokens: 40})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded := New(path).Snapshot()
	if len(reloaded.Models) != 1 {
		t.Fatalf("重启后模型用量丢了: %+v", reloaded.Models)
	}
	m := reloaded.Models[0]
	if m.Model != "m-a" || m.Total != 110 || m.CacheHitTokens != 60 || m.CacheMissTokens != 40 || m.CacheHitRate != 60 {
		t.Fatalf("重启后模型用量 = %+v", m)
	}
}

func TestRecorderLoadsLegacyFileWithoutModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	legacy := `{"saved_at":"2026-12-15T10:00:00+08:00","lifetime":{"requests":1,"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"cache_hit_tokens":0,"cache_miss_tokens":10,"cache_hit_rate":0},"accounts":{},"days":{}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := New(path).Snapshot()
	if snap.Lifetime.Requests != 1 || snap.Lifetime.Total != 12 {
		t.Fatalf("老文件累计没恢复: %+v", snap.Lifetime)
	}
	if snap.Models == nil || len(snap.Models) != 0 {
		t.Fatalf("老文件缺 models 时应返回空列表: %+v", snap.Models)
	}
}
