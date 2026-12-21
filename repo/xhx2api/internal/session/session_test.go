package session

import (
	"encoding/json"
	"testing"
)

func TestKeyPayloadMatchesKey(t *testing.T) {
	for _, body := range []string{
		`{"prompt_cache_key":" cache ","conversation_id":"conv","session_id":"sess","user":"u","messages":[]}`,
		`{"prompt_cache_key":" ","conversation_id":"conv","session_id":"sess","user":"u"}`,
		`{"session_id":" sess ","user":"u"}`,
		`{"user":" u "}`,
		`{"messages":[null,{"role":"system","content":[{"type":"text","text":"sys"}]},{"role":"user","content":"hello"},{"content":"ignored"}],"input":"fallback"}`,
		`{"messages":[],"input":"fallback"}`,
		`{"messages":null,"input":{"b":2,"a":1}}`,
		`{"messages":{"role":"user"},"input":null}`,
	} {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		for _, headers := range []map[string]string{nil, {"X-Session-Id": " header ", "X-Conversation-Id": "second", "Conversation-Id": "third"}} {
			get := func(name string) string { return headers[name] }
			wantKey, wantPrefix := Key(get, []byte(body))
			key, prefix := KeyPayload(get, payload)
			if key != wantKey || prefix != wantPrefix {
				t.Errorf("%s: got (%q, %q), want (%q, %q)", body, key, prefix, wantKey, wantPrefix)
			}
		}
	}
}
