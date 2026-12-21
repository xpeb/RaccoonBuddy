package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// TestStripTemperature 守「temperature 一律不外发」。
//
// 上游对 sn-kimi-k3 只接受 temperature=1，客户端带 0.7 直接 400；网关不做
// 逐模型白名单，统一摘掉（2026-11-02 线上 57% 的失败来自这一条）。
func TestStripTemperature(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool // 输出里是否还带 temperature
	}{
		{"0.7 摘掉", `{"model":"sn-kimi-k3","temperature":0.7}`, false},
		{"0 也摘掉（不判断值）", `{"temperature":0}`, false},
		{"1 也摘掉（统一形状）", `{"temperature":1}`, false},
		{"没给就不动", `{"model":"m"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := stripTemperature([]byte(tc.in))
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("输出不是 JSON: %s", out)
			}
			if _, ok := got["temperature"]; ok != tc.want {
				t.Fatalf("temperature 还在: %s", out)
			}
		})
	}
	// 其他字段不能丢：摘 temperature 不能把 messages/model 一起弄没。
	in := `{"model":"m","temperature":0.7,"stream":true,"messages":[{"role":"user","content":"你好"}]}`
	out := stripTemperature([]byte(in))
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "m" || got["stream"] != true {
		t.Fatalf("其他字段被改坏: %s", out)
	}
	if msgs, ok := got["messages"].([]any); !ok || len(msgs) != 1 {
		t.Fatalf("messages 丢了: %s", out)
	}
	// 非法 JSON 原样返回，网关不该多一层改动。
	if bad := "not json"; string(stripTemperature([]byte(bad))) != bad {
		t.Fatal("非法 JSON 被改动了")
	}
}

// TestMaxTokensRangeFromError 用的是线上原样报错（含前缀与 request_id）。
func TestMaxTokensRangeFromError(t *testing.T) {
	cases := []struct {
		msg    string
		lo, hi int
	}{
		{"upstream client (http 400): Range of max_tokens should be [1, 131072] (type: invalid_request_error) (request_id: chatcmpl-5f568a)", 1, 131072},
		{"upstream client (http 400): max_tokens参数非法：限制数值范围[1,131072] (type: ) (request_id: chatcmpl-789910005bb5)", 1, 131072},
		{"Range of max_tokens should be [1, 8192]", 1, 8192},
		{"range of max_tokens should be [ 2 , 4096 ]", 2, 4096},
		{"invalid temperature: only 1 is allowed for this model", 0, 0},
		{"", 0, 0},
	}
	for _, tc := range cases {
		lo, hi := maxTokensRangeFromError(tc.msg)
		if lo != tc.lo || hi != tc.hi {
			t.Fatalf("%q → [%d, %d], want [%d, %d]", tc.msg, lo, hi, tc.lo, tc.hi)
		}
	}
}

// TestClampMaxTokens 守「两端都收、区间内不动，且不放大」。
//
// 负数/0 是非法额度：按报错区间收到下限（lo=1），不再补到 2048；任何情况
// 都不发明比客户端要求更大的额度。
func TestClampMaxTokens(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		lo, hi  int
		want    string
		changed bool
	}{
		{"超上限收到上限", `{"max_tokens":200000}`, 1, 131072, "131072", true},
		{"负数收到下限", `{"max_tokens":-1}`, 1, 131072, "1", true},
		{"0 也收到下限", `{"max_tokens":0}`, 1, 131072, "1", true},
		{"等于上限不动", `{"max_tokens":131072}`, 1, 131072, "131072", false},
		{"区间内不动", `{"max_tokens":4096}`, 1, 131072, "4096", false},
		{"没字段不动", `{"messages":[]}`, 1, 131072, "0", false},
		{"max_output_tokens 也收", `{"max_output_tokens":200000}`, 1, 131072, "131072", true},
		{"上限比下限小时贴上限", `{"max_tokens":5000}`, 1, 1024, "1024", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := clampMaxTokens([]byte(tc.in), tc.lo, tc.hi)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("输出不是 JSON: %s", out)
			}
			var v float64
			for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
				if f, ok := obj[k].(float64); ok {
					v = f
				}
			}
			if fmt.Sprint(v) != tc.want {
				t.Fatalf("%s → %v, want %s", tc.in, v, tc.want)
			}
		})
	}
}

func TestPrepareChatBodyMatchesSequentialTransforms(t *testing.T) {
	messages := `[{"role":"system","content":"old"},{"role":"user","content":"` + strings.Repeat("long context ", 8192) + `"}]`
	for _, tc := range []struct {
		name, body, model string
		opts              prompt.Options
		unchanged         bool
	}{
		{"all fixes", `{"model":"alias","title":"bill","temperature":0.7,"max_tokens":16,"max_completion_tokens":0,"max_output_tokens":8,"raccoon_thinking_level":"  ","messages":` + messages + `}`, "upstream", prompt.Options{}, false},
		{"non-numbers", " { \"model\" : \"m\", \"max_tokens\": null, \"max_completion_tokens\": \"16\", \"max_output_tokens\": false, \"raccoon_thinking_level\": \"off\" }\n", "m", prompt.Options{}, true},
		{"custom prompt", `{"model":"alias","messages":` + messages + `,"tools":[{"type":"function"}]}`, "m", prompt.Options{Mode: " CUSTOM ", Text: "replacement"}, false},
		{"custom removes system", `{"model":"m","messages":[{"role":"system","content":"old"}]}`, "m", prompt.Options{Mode: "custom"}, false},
		{"custom leaves null messages", `{"model":"m","messages":null,"input":"fallback"}`, "m", prompt.Options{Mode: "custom", Text: "replacement"}, true},
		{"duplicate fields", `{"model":"m","stream":true,"stream":null,"raccoon_thinking_level":"level_1"}`, "m", prompt.Options{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			_, payload, repeated, err := decodeChatBody(body)
			if err != nil {
				t.Fatal(err)
			}
			got, err := prepareChatBody(body, payload, repeated, tc.model, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := prompt.Apply(body, tc.opts)
			want, err = rewriteModel(want, tc.model)
			if err != nil {
				t.Fatal(err)
			}
			want = stripTemperature(stripTurnTitle(want))
			var gotJSON, wantJSON any
			if json.Unmarshal(got, &gotJSON) != nil || json.Unmarshal(want, &wantJSON) != nil || !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Fatal("combined body differs from sequential transforms")
			}
			// max_tokens 必须原样保留：不抬下限、不改写。
			for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
				if string(payload[key]) != string(wantMapValue(want, key)) {
					t.Fatalf("%s 被改写: got %s want %s", key, payload[key], wantMapValue(want, key))
				}
			}
			if tc.unchanged && string(got) != tc.body {
				t.Fatal("unchanged body was rewritten")
			}
			if tc.name == "all fixes" && string(payload["messages"]) != messages {
				t.Fatal("messages were rebuilt")
			}
		})
	}
}

// wantMapValue 取 JSON 对象里某个字段的原始字节（用于断言 max_tokens 未变）。
func wantMapValue(raw []byte, key string) json.RawMessage {
	var obj map[string]json.RawMessage
	_ = json.Unmarshal(raw, &obj)
	return obj[key]
}

func TestDecodeChatBodyMatchesProbe(t *testing.T) {
	for _, body := range []string{
		`{"stream":true,"STREAM":null,"Model":" a ","title":"bill","tools":[{}]}`,
		`{"model":42,"model":"m","stream":"bad"}`, `{"title":[]}`, `{"stream":"true"}`,
		`{"model":"m",}`, `{"model":}`, `[]`, `null`, `{}` + "\u00a0",
	} {
		want, wantErr := parseChatProbe([]byte(body))
		got, _, _, err := decodeChatBody([]byte(body))
		if got != want || fmt.Sprint(err) != fmt.Sprint(wantErr) {
			t.Errorf("%q: got %+v / %v, want %+v / %v", body, got, err, want, wantErr)
		}
	}
}

func TestPrepareChatBodyPreservesLargeInteger(t *testing.T) {
	body := []byte(`{"model":"alias","max_tokens":1,"messages":[{"role":"user","content":9007199254740993}]}`)
	_, payload, repeated, err := decodeChatBody(body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := prepareChatBody(body, payload, repeated, "m", prompt.Options{})
	if err != nil || !strings.Contains(string(got), "9007199254740993") {
		t.Fatalf("large integer lost: %s, %v", got, err)
	}
}

// TestFixSamplingParamFromError 覆盖 2026-12-15/16 线上 sn-kimi-k3-1-pro 的
// top_p / presence_penalty / frequency_penalty 400 文案（含外层 JSON 包装）。
func TestFixSamplingParamFromError(t *testing.T) {
	notSupported := `upstream client (http 400): {"error":{"code":"400","message":"Parameter 'top_p'=1.0 is not supported for kimi-k3 model.","param":null,"type":"invalid_request_error"}}`
	onlyAllowed := "upstream client (http 400): {\"error\":{\"code\":\"400\",\"message\":\"`top_p` only 0.95 is allowed for this model Request id: 02179733478739745323167f444566161ccbd236f48bec5c37018\"}}"
	topPMustBe := `upstream client (http 400): {"error":{"code":"400","message":"top_p must be 0.95 for this Kimi model   (type: invalid_request_error) (request_id: chatcmpl-4c01bab1b4c54c30b4dde5331d7213e9)","param":null,"type":"invalid_request_error"}}`
	topPMustBeTrace := `upstream client (http 400): {"error":{"message":"msg: top_p must be 0.95 for kimi-k3.1-pro trace_id: ed2f2c91cf77edad5dd5d3d54846a490 (type: invalid_request_error)"}}`
	presenceFixed := `upstream client (http 400): {"error":{"code":"400","message":"presence_penalty is fixed to 0 for this model, got 0.3  x-request-id: 20261216131024-ee961744-b419-412c-8639-53f68638c78a (type: invalid_request_error)"}}`
	presenceMustBe := `upstream client (http 400): {"error":{"code":"400","message":"presence_penalty must be 0 for Kimi-K3.1-Pro (type: invalid_request_error) (request_id: chatcmpl-5aa9a902bd734ba2953add72dc66fa9a)"}}`
	presenceOnly := `upstream client (http 400): {"error":{"code":"400","message":"invalid presence_penalty: only 0 is allowed for this model (type: invalid_request_error)"}}`
	presenceUnsupported := `upstream client (http 400): {"error":{"code":"400","message":"Parameter 'presence_penalty'=0.2999999999999998 is not supported for kimi-k3 model.","param":null,"type":"invalid_request_error"}}`
	frequencyOnly := "upstream client (http 400): {\"error\":{\"code\":\"400\",\"message\":\"`frequency_penalty` only 0 is allowed for this model Request id: 02179733478739745323167f444566161ccbd236f48bec5c37018 (type: BadRequest)\"}}"
	// 2026-12-16 15:42 线上原文：模型名带数字（kimi_k3），且约束写成
	// immutable ... and must be 0.95 (thinking mode)。
	topPImmutable := `upstream client (http 400): {"error":{"code":"400","message":"请求参数有误：Parameter 'top_p' is immutable for kimi_k3 and must be 0.95 (thinking mode). Got 1.0。请按提示修改后重试。 (code: invalid_request, request id: 2026121607422693235084926248298tHk5fkIZ)  (type: invalid_request_error) (request_id: chatcmpl-e461d887d2b8414cafb0874e47b81d41)","param":null,"type":"invalid_request_error"},"raccoon_request_id":"18f1ac183565200a-0f0a2663-a992-40db-bde4-5403de3ba9ad"}`

	cases := []struct {
		name, body, msg, want string
		changed               bool
	}{
		{"top_p 不支持则删掉", `{"model":"m","top_p":1.0,"messages":[]}`, notSupported, `{"messages":[],"model":"m"}`, true},
		{"top_p 只允许 0.95 则改成 0.95", `{"model":"m","top_p":0.8,"messages":[]}`, onlyAllowed, `{"messages":[],"model":"m","top_p":0.95}`, true},
		{"top_p must be 0.95", `{"model":"m","top_p":0.8,"messages":[]}`, topPMustBe, `{"messages":[],"model":"m","top_p":0.95}`, true},
		{"top_p must be 0.95（trace_id 前缀）", `{"model":"m","top_p":0.8}`, topPMustBeTrace, `{"model":"m","top_p":0.95}`, true},
		{"top_p must equal 0.95", `{"model":"m","top_p":0.8}`, `upstream client (http 400): {"error":{"message":"top_p must equal 0.95 for the selected model (type: invalid_request_error)"}}`, `{"model":"m","top_p":0.95}`, true},
		{"top_p immutable（模型名含数字）", `{"model":"sn-kimi-k3-1-pro","top_p":1.0,"messages":[]}`, topPImmutable, `{"model":"sn-kimi-k3-1-pro","top_p":0.95,"messages":[]}`, true},
		{"top_p immutable 已是 0.95 不重试", `{"model":"m","top_p":0.95}`, topPImmutable, ``, false},
		{"top_p immutable 且未传 top_p 不重试", `{"model":"m","messages":[]}`, topPImmutable, ``, false},
		{"presence_penalty fixed to 0", `{"model":"m","presence_penalty":0.3,"messages":[]}`, presenceFixed, `{"messages":[],"model":"m","presence_penalty":0}`, true},
		{"presence_penalty must be 0", `{"model":"m","presence_penalty":0.3}`, presenceMustBe, `{"model":"m","presence_penalty":0}`, true},
		{"presence_penalty only 0 is allowed", `{"model":"m","presence_penalty":0.3}`, presenceOnly, `{"model":"m","presence_penalty":0}`, true},
		{"presence_penalty 不支持则删掉", `{"model":"m","presence_penalty":0.3,"messages":[]}`, presenceUnsupported, `{"messages":[],"model":"m"}`, true},
		{"frequency_penalty only 0 is allowed", `{"model":"m","frequency_penalty":0.3,"messages":[]}`, frequencyOnly, `{"messages":[],"model":"m","frequency_penalty":0}`, true},
		{"已是允许值不重试", `{"model":"m","top_p":0.95}`, onlyAllowed, ``, false},
		{"presence_penalty 已是 0 不重试", `{"model":"m","presence_penalty":0}`, presenceFixed, ``, false},
		{"body 没有 top_p 不重试", `{"model":"m","messages":[]}`, notSupported, ``, false},
		{"body 没有 presence_penalty 不重试", `{"model":"m","messages":[]}`, presenceMustBe, ``, false},
		{"无关报错不动", `{"model":"m","top_p":1.0}`, `{"error":{"message":"missing model field"}}`, ``, false},
		{"top_p 非数字不动", `{"model":"m","top_p":"1.0"}`, onlyAllowed, ``, false},
		{"白名单之外的参数不动", `{"model":"m","stop":["x"]}`, `stop sequences are not supported for this model`, ``, false},
		{"非法 body 不动", `not json`, notSupported, ``, false},
		{"大小写不敏感", `{"top_p":1}`, `Parameter 'TOP_P'=1.0 is not supported`, `{}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := fixSamplingParamFromError([]byte(tc.body), tc.msg)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v（输出 %s）", changed, tc.changed, out)
			}
			if !changed {
				if string(out) != tc.body {
					t.Fatalf("未改动时应原样返回，got %s", out)
				}
				return
			}
			if !jsonEqual(out, []byte(tc.want)) {
				t.Fatalf("输出 = %s, want 等价于 %s", out, tc.want)
			}
		})
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// TestNormalizeToolParameters 守「无参工具缺省/null/空串 parameters 补标准空 schema，
// 已带 schema 的不动」。
func TestNormalizeToolParameters(t *testing.T) {
	body := `{"tools":[{"type":"function","function":{"name":"now","description":"get time"}},` +
		`{"type":"function","function":{"name":"nullp","parameters":null}},` +
		`{"type":"function","function":{"name":"blank","parameters":"  "}},` +
		`{"type":"function","function":{"name":"emptyobj","parameters":{}}},` +
		`{"type":"function","function":{"name":"keep","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}},` +
		`{"type":"function","function":{"name":"noop"}}]}`
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	if !normalizeToolParameters(payload) {
		t.Fatal("应发生规整")
	}
	var tools []struct {
		Function struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(payload["tools"], &tools); err != nil {
		t.Fatalf("规整后的 tools 不是合法 JSON: %s", payload["tools"])
	}
	for _, i := range []int{0, 1, 2, 5} {
		if got := tools[i].Function.Parameters; !reflect.DeepEqual(got, map[string]any{"type": "object", "properties": map[string]any{}}) {
			t.Fatalf("%s 的 parameters = %v，want 空对象 schema", tools[i].Function.Name, got)
		}
	}
	if len(tools[3].Function.Parameters) != 0 {
		t.Fatalf("parameters:{} 已被上游接受，不该被改：%v", tools[3].Function.Parameters)
	}
	props, _ := tools[4].Function.Parameters["properties"].(map[string]any)
	if _, ok := props["city"]; !ok {
		t.Fatalf("已有 schema 被改坏: %s", payload["tools"])
	}
	// 幂等：二次规整不再改动。
	before, _ := json.Marshal(payload["tools"])
	if normalizeToolParameters(payload) {
		t.Fatal("二次规整不应再改动")
	}
	after, _ := json.Marshal(payload["tools"])
	if string(before) != string(after) {
		t.Fatal("规整结果不稳定")
	}
}

// TestFixToolCallHistory 覆盖 2026-12-16 线上 sn-minimax-m4（MiniMax 2013）
// 工具调用历史校验的各类报错：id 对不上 / 为空 / 重复 / 顺序不对 / 夹层 /
// 漏结果 / 多结果 / 孤立 tool 消息。
//
// 修复不碰 arguments 与 user/assistant 正文；缺结果的调用补明确 missing 占位，
// 孤立 tool 消息丢弃，修完必须幂等（二次输入不再改动）。
func TestFixToolCallHistory(t *testing.T) {
	const (
		msgInvalid   = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call id is invalid (2013)\n\nLiteLLM: model group 'sn-minimax-m4' failed with the error above"}}`
		msgEmpty     = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call id is empty (2013)"}}`
		msgNotFound  = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool result's tool id(abc123) not found (2013)"}}`
		msgDuplicate = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, duplicate tool_call id: c1 (2013)"}}`
		msgUnrelated = `upstream client (http 400): {"error":{"message":"Parameter 'top_p'=1.0 is not supported for kimi-k3 model."}}`
	)
	cases := []struct {
		name, body, msg, want string
		changed               bool
	}{
		{
			"id 对不上：tool 消息改成调用方 id",
			`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abd","content":"ok"}]}`,
			msgInvalid,
			`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc","content":"ok"}]}`,
			true,
		},
		{
			"tool_call_id 为空：补成调用方 id",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"","content":"ok"}]}`,
			msgInvalid,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc","content":"ok"}]}`,
			true,
		},
		{
			"tool 消息缺 tool_call_id 字段：补上",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","content":"ok"}]}`,
			msgEmpty,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc","content":"ok"}]}`,
			true,
		},
		{
			"assistant 缺 id：沿用同位置 tool 消息的 id",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc123","content":"ok"}]}`,
			msgNotFound,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"abc123","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"abc123","content":"ok"}]}`,
			true,
		},
		{
			"同一消息里 id 重复：后一个换占位 id，结果跟着改",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"a","arguments":"{}"}},{"id":"c1","type":"function","function":{"name":"b","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"1"},{"role":"tool","tool_call_id":"c1","content":"2"}]}`,
			msgDuplicate,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"a","arguments":"{}"}},{"id":"call_xhx_1","type":"function","function":{"name":"b","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"1"},{"role":"tool","tool_call_id":"call_xhx_1","content":"2"}]}`,
			true,
		},
		{
			"两个 id 对得上但结果顺序反了：按调用顺序重排",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"b","content":"B"},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			true,
		},
		{
			"两侧 id 完全对不上但数量相等：按顺序对齐",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"x","content":"X"},{"role":"tool","tool_call_id":"y","content":"Y"}]}`,
			msgInvalid,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"X"},{"role":"tool","tool_call_id":"b","content":"Y"}]}`,
			true,
		},
		{
			"2 个调用只有 1 个异常 id 结果：结果丢弃、两个调用补占位",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"x","content":"X"}]}`,
			msgInvalid,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"` + missingToolResultContent + `"},{"role":"tool","tool_call_id":"b","content":"` + missingToolResultContent + `"}]}`,
			true,
		},
		{
			"1 个调用 2 个结果：多出来的丢弃",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			msgNotFound,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			true,
		},
		{
			"没有回结果的 tool_call：补 missing 占位结果",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"user","content":"next"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"` + missingToolResultContent + `"},{"role":"user","content":"next"}]}`,
			true,
		},
		{
			"夹着 assistant 文本：把 tool 拉回调用后面",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"assistant","content":"ok"}]}`,
			true,
		},
		{
			"夹着 user 消息：把 tool 拉回调用后面",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"user","content":"wait"},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"user","content":"wait"}]}`,
			true,
		},
		{
			"并行结果被 user 隔开：拉回并按调用顺序排",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"user","content":"mid"},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"tool","tool_call_id":"b","content":"B"},{"role":"user","content":"mid"}]}`,
			true,
		},
		{
			"两个 assistant 各自调用：第一个的结果从后面拉回",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"assistant","content":null,"tool_calls":[{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"assistant","content":null,"tool_calls":[{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			true,
		},
		{
			"孤立 tool 在调用前：丢弃",
			`{"messages":[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"a","content":"orphan"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			msgNotFound,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			true,
		},
		{
			"尾随孤立 tool：丢弃",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"assistant","content":"done"},{"role":"user","content":"next"},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			msgNotFound,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"assistant","content":"done"},{"role":"user","content":"next"}]}`,
			true,
		},
		{
			"中间夹空 assistant（空 tool_calls）：tool 拉回，空 assistant 留在后面",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"assistant","content":"","tool_calls":[]},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"assistant","content":"","tool_calls":[]}]}`,
			true,
		},
		{
			"中间夹 system：tool 拉回调用后面",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"system","content":"sys"},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"system","content":"sys"}]}`,
			true,
		},
		{
			"tool_call_id 是数字：数量相等按顺序配并改成字符串",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":5,"content":"A"}]}`,
			`invalid params, tool call id is invalid (2013)`,
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"}]}`,
			true,
		},
		{
			"多轮正常历史不动",
			`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"user","content":"next"},{"role":"assistant","content":null,"tool_calls":[{"id":"b","type":"function","function":{"name":"fb","arguments":"{}"}}]},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			`invalid params, tool call result does not follow tool call (2013)`,
			``,
			false,
		},
		{
			"无关报错不动",
			`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"fa","arguments":"{}"}}]},{"role":"tool","tool_call_id":"b","content":"B"}]}`,
			msgUnrelated,
			``,
			false,
		},
		{
			"非法 body 不动",
			`not json`,
			msgInvalid,
			``,
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := fixToolCallHistory([]byte(tc.body), tc.msg)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v（输出 %s）", changed, tc.changed, out)
			}
			if !changed {
				if string(out) != tc.body {
					t.Fatalf("未改动时应原样返回，got %s", out)
				}
				return
			}
			if !jsonEqual(out, []byte(tc.want)) {
				t.Fatalf("输出 = %s, want 等价于 %s", out, tc.want)
			}
			// 幂等：修过的 body 再进一次应当不再改动，避免修不干净反复重试。
			if again, changed2 := fixToolCallHistory(out, tc.msg); changed2 {
				t.Fatalf("修复结果应当幂等，二次输入仍改动：%s", again)
			}
		})
	}
}

// TestFixReasoningParamFromError 覆盖 2026-12-16 线上 sn-minimax-m4 强制思考：
// reasoning_effort=none / thinking.type=disabled 被上游 2013 拒绝。
func TestFixReasoningParamFromError(t *testing.T) {
	const (
		msgNone     = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, model \"MiniMax-M4\" requires adaptive thinking; reasoning effort none is not allowed (2013)"}}`
		msgDisabled = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, model \"MiniMax-M4\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`
		msgOther    = `upstream client (http 400): {"error":{"message":"litellm.BadRequestError: OpenAIException - invalid params, tool call id is invalid (2013)"}}`
	)
	cases := []struct {
		name, body, msg, want string
		changed               bool
	}{
		{"reasoning_effort=none 删掉", `{"model":"m","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`, msgNone,
			`{"model":"m","messages":[{"role":"user","content":"hi"}]}`, true},
		{"reasoning_effort 大小写不敏感", `{"reasoning_effort":" NONE "}`, msgNone, `{}`, true},
		{"thinking.type=disabled 删掉", `{"model":"m","thinking":{"type":"disabled"},"messages":[]}`, msgDisabled,
			`{"model":"m","messages":[]}`, true},
		{"thinking.type=Disabled 大小写不敏感", `{"thinking":{"type":"Disabled"}}`, msgDisabled, `{}`, true},
		{"两个都带一起修", `{"reasoning_effort":"none","thinking":{"type":"disabled"}}`, msgNone, `{}`, true},
		{"low 是合法档位不动", `{"reasoning_effort":"low"}`, msgNone, ``, false},
		{"max 是合法档位不动", `{"reasoning_effort":"max"}`, msgNone, ``, false},
		{"thinking adaptive 不动", `{"thinking":{"type":"adaptive"}}`, msgDisabled, ``, false},
		{"thinking enabled 不动", `{"thinking":{"type":"enabled"}}`, msgDisabled, ``, false},
		{"没有该字段不重试", `{"model":"m","messages":[]}`, msgNone, ``, false},
		{"无关报错不动", `{"reasoning_effort":"none"}`, msgOther, ``, false},
		{"非法 body 不动", `not json`, msgNone, ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := fixReasoningParamFromError([]byte(tc.body), tc.msg)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v（输出 %s）", changed, tc.changed, out)
			}
			if !changed {
				if string(out) != tc.body {
					t.Fatalf("未改动时应原样返回，got %s", out)
				}
				return
			}
			if !jsonEqual(out, []byte(tc.want)) {
				t.Fatalf("输出 = %s, want 等价于 %s", out, tc.want)
			}
			if again, changed2 := fixReasoningParamFromError(out, tc.msg); changed2 {
				t.Fatalf("修复结果应当幂等，二次输入仍改动：%s", again)
			}
		})
	}
}
