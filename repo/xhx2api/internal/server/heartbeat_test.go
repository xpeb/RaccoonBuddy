package server

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNormalizeSamplingParams(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		in      string
		want    string
		changed bool
	}{
		{
			name:    "kimi默认top_p被改成0.95",
			model:   "sn-kimi-k3-1-pro",
			in:      `{"model":"x","top_p":1,"presence_penalty":0.3,"frequency_penalty":0.5}`,
			want:    `{"model":"x","top_p":0.95,"presence_penalty":0,"frequency_penalty":0}`,
			changed: true,
		},
		{
			name:    "kimi已合规不动",
			model:   "sn-kimi-k3-1-pro",
			in:      `{"top_p":0.95,"presence_penalty":0}`,
			want:    `{"top_p":0.95,"presence_penalty":0}`,
			changed: false,
		},
		{
			name:    "kimi缺字段不注入",
			model:   "sn-kimi-k3-1-pro",
			in:      `{"messages":[]}`,
			want:    `{"messages":[]}`,
			changed: false,
		},
		{
			name:    "非kimi模型不动",
			model:   "raccoon-8c4485",
			in:      `{"top_p":1,"presence_penalty":0.3}`,
			want:    `{"top_p":1,"presence_penalty":0.3}`,
			changed: false,
		},
		{
			name:    "kimi_k3下划线写法也认",
			model:   "kimi_k3",
			in:      `{"top_p":0.9}`,
			want:    `{"top_p":0.95}`,
			changed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := normalizeSamplingParams([]byte(tc.in), tc.model)
			if changed != tc.changed {
				t.Fatalf("changed=%v want %v (out=%s)", changed, tc.changed, out)
			}
			if !changed {
				if string(out) != tc.in {
					t.Fatalf("unchanged body mutated: %s", out)
				}
				return
			}
			var got, want any
			if err := json.Unmarshal([]byte(string(out)), &got); err != nil {
				t.Fatalf("out not json: %v", err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatalf("want not json: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("out=%s want %s", out, tc.want)
			}
		})
	}
}

func TestPrefillHeartbeatWritesKeepAlive(t *testing.T) {
	rec := httptest.NewRecorder()
	hb := newPrefillHeartbeat(rec, 30*time.Millisecond)
	hb.Start()
	time.Sleep(120 * time.Millisecond)
	engaged := hb.Stop()
	if !engaged {
		t.Fatal("expected engaged after interval")
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": keep-alive") {
		t.Fatalf("missing keep-alive comment: %q", body)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type=%q", got)
	}
}

func TestPrefillHeartbeatStopBeforeEngage(t *testing.T) {
	rec := httptest.NewRecorder()
	hb := newPrefillHeartbeat(rec, time.Minute) // start delay = 10s，不会触发
	hb.Start()
	hb.Stop()
	if hb.Engaged() {
		t.Fatal("must not engage before start delay")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
}

func TestPrefillHeartbeatDisabledAndBridged(t *testing.T) {
	if newPrefillHeartbeat(httptest.NewRecorder(), 0) != nil {
		t.Fatal("interval 0 must disable")
	}
	if prefillHeartbeatFor(httptest.NewRecorder(), false, time.Second) != nil {
		t.Fatal("non-stream must disable")
	}
	if prefillHeartbeatFor(&messagesWriter{}, true, time.Second) != nil {
		t.Fatal("bridged writer must disable")
	}
}