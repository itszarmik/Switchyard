package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"switchyard/internal/providers"
	"switchyard/internal/schema"
)

// counted is a providers.Request.Breakpoints callback that records what
// it is told.
type counted map[string]int

func (c counted) add(source string, n int) { c[source] += n }

// TestCacheControlPassthrough checks that every client cache_control
// marker reaches the Messages body on the block or tool it belongs to,
// byte for byte (with or without ttl), and that automatic markers are
// never added next to them.
func TestCacheControlPassthrough(t *testing.T) {
	const cc = `{"type":"ephemeral"}`
	const hour = `{"type":"ephemeral","ttl":"1h"}`
	tests := []struct {
		name  string
		body  string
		caps  []schema.Capability
		want  string
		count int
	}{
		{
			name: "text part, with and without ttl",
			body: `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a","cache_control":` + hour + `},{"type":"text","text":"b","cache_control":` + cc + `}]}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[{"role":"user","content":[
				{"type":"text","text":"a","cache_control":` + hour + `},{"type":"text","text":"b","cache_control":` + cc + `}]}]}`,
			count: 2,
		},
		{
			name: "image part",
			body: `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png"},"cache_control":` + cc + `}]}]}`,
			caps: []schema.Capability{schema.CapVision},
			want: `{"model":"claude-test","max_tokens":4096,"messages":[{"role":"user","content":[
				{"type":"image","source":{"type":"url","url":"https://x.test/a.png"},"cache_control":` + cc + `}]}]}`,
			count: 1,
		},
		{
			name: "system parts and a system message",
			body: `{"model":"m","messages":[
				{"role":"system","content":[{"type":"text","text":"s1","cache_control":` + hour + `},{"type":"text","text":"s2"}]},
				{"role":"developer","content":"d","cache_control":` + cc + `},
				{"role":"user","content":"hi"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[
				{"type":"text","text":"s1","cache_control":` + hour + `},{"type":"text","text":"s2"},{"type":"text","text":"d","cache_control":` + cc + `}],
				"messages":[` + userHi + `]}`,
			count: 2,
		},
		{
			name: "tool definitions, on the tool and on its function",
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[
				{"type":"function","function":{"name":"f","parameters":{"type":"object"}},"cache_control":` + cc + `},
				{"type":"function","function":{"name":"g","parameters":{"type":"object"},"cache_control":` + hour + `}}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[` + userHi + `],"tools":[
				{"name":"f","input_schema":{"type":"object"},"cache_control":` + cc + `},
				{"name":"g","input_schema":{"type":"object"},"cache_control":` + hour + `}],"tool_choice":{"type":"auto"}}`,
			count: 2,
		},
		{
			name: "tool results: on the message and on a content part",
			body: `{"model":"m","messages":[
				{"role":"user","content":"hi"},
				{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c2","type":"function","function":{"name":"f","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"r1","cache_control":` + cc + `},
				{"role":"tool","tool_call_id":"c2","content":[{"type":"text","text":"r2","cache_control":` + hour + `}]}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[` + userHi + `,
				{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}},{"type":"tool_use","id":"c2","name":"f","input":{}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"c1","content":"r1","cache_control":` + cc + `},
					{"type":"tool_result","tool_use_id":"c2","content":[{"type":"text","text":"r2"}],"cache_control":` + hour + `}]}]}`,
			count: 2,
		},
		{
			name: "a message-level marker goes on the message's last block",
			body: `{"model":"m","messages":[
				{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"cache_control":` + cc + `},
				{"role":"assistant","content":"x","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}],"cache_control":` + cc + `},
				{"role":"tool","tool_call_id":"c1","content":"r"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[
				{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":` + cc + `}]},
				{"role":"assistant","content":[{"type":"text","text":"x"},{"type":"tool_use","id":"c1","name":"f","input":{},"cache_control":` + cc + `}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"r"}]}]}`,
			count: 2,
		},
		{
			name: "null and absent markers are none, and auto then applies",
			body: `{"model":"m","messages":[{"role":"system","content":"s","cache_control":null},{"role":"user","content":[{"type":"text","text":"hi","cache_control":null}]}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[{"type":"text","text":"s","cache_control":` + cc + `}],
				"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":` + cc + `}]}]}`,
		},
		{
			name: "more than four are forwarded for Anthropic to refuse",
			body: `{"model":"m","messages":[{"role":"user","content":[` + strings.Repeat(`{"type":"text","text":"x","cache_control":`+cc+`},`, 4) +
				`{"type":"text","text":"y","cache_control":` + cc + `}]}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[{"role":"user","content":[` + strings.Repeat(`{"type":"text","text":"x","cache_control":`+cc+`},`, 4) +
				`{"type":"text","text":"y","cache_control":` + cc + `}]}]}`,
			count: 5,
		},
	}
	a := newAdapter(t, testProvider("http://upstream.test"))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := request(t, tt.body, tt.caps...)
			got := counted{}
			req.Breakpoints = got.add
			req.PromptCache = providers.PromptCache{Auto: true}
			body, err := a.translate(req, false)
			if err != nil {
				t.Fatalf("translate: %v", err)
			}
			if diff := jsonDiff(t, []byte(tt.want), body); diff != "" {
				t.Errorf("Messages body (-want +got):\n%s\ngot %s", diff, body)
			}
			want := counted{}
			if tt.count > 0 {
				want[providers.BreakpointsClient] = tt.count
			} else {
				want[providers.BreakpointsAuto] = 2
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("breakpoints reported (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAutomaticBreakpoints checks breakpoints: auto on requests without
// markers of their own: the prefix marker after the last tool and system
// block, the conversation marker on the last block, never more than two,
// one lifetime for both.
func TestAutomaticBreakpoints(t *testing.T) {
	const cc = `{"type":"ephemeral"}`
	const hour = `{"type":"ephemeral","ttl":"1h"}`
	tool := `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}},{"type":"function","function":{"name":"g","parameters":{"type":"object"}}}]`
	tests := []struct {
		name  string
		body  string
		hour  bool
		want  string
		count int
	}{
		{
			name: "system and conversation",
			body: `{"model":"m","messages":[{"role":"system","content":"s1"},{"role":"system","content":"s2"},{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"user","content":[{"type":"text","text":"x"},{"type":"text","text":"y"}]}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[{"type":"text","text":"s1"},{"type":"text","text":"s2","cache_control":` + cc + `}],"messages":[
				{"role":"user","content":[{"type":"text","text":"q"}]},{"role":"assistant","content":[{"type":"text","text":"a"}]},
				{"role":"user","content":[{"type":"text","text":"x"},{"type":"text","text":"y","cache_control":` + cc + `}]}]}`,
			count: 2,
		},
		{
			name: "tools without system: the prefix marker on the last tool, 1h",
			body: `{"model":"m",` + tool + `,"messages":[{"role":"user","content":"q"}]}`,
			hour: true,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":` + hour + `}]}],
				"tools":[{"name":"f","input_schema":{"type":"object"}},{"name":"g","input_schema":{"type":"object"},"cache_control":` + hour + `}],"tool_choice":{"type":"auto"}}`,
			count: 2,
		},
		{
			name: "tools and system: one prefix marker, on the system",
			body: `{"model":"m",` + tool + `,"messages":[{"role":"system","content":"s"},{"role":"user","content":"q"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[{"type":"text","text":"s","cache_control":` + cc + `}],
				"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":` + cc + `}]}],
				"tools":[{"name":"f","input_schema":{"type":"object"}},{"name":"g","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto"}}`,
			count: 2,
		},
		{
			name: "json_object: the prefix marker stays before the instruction",
			body: `{"model":"m","response_format":{"type":"json_object"},"messages":[{"role":"system","content":"s"},{"role":"user","content":"q"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[{"type":"text","text":"s","cache_control":` + cc + `},{"type":"text","text":"` + JSONObjectInstruction + `"}],
				"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":` + cc + `}]}]}`,
			count: 2,
		},
		{
			name: "json_object without system or tools: only the conversation marker",
			body: `{"model":"m","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"q"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"system":[{"type":"text","text":"` + JSONObjectInstruction + `"}],
				"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":` + cc + `}]}]}`,
			count: 1,
		},
		{
			name: "a trailing tool result takes the conversation marker",
			body: `{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"r"}]}`,
			want: `{"model":"claude-test","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"q"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"r","cache_control":` + cc + `}]}]}`,
			count: 1,
		},
	}
	a := newAdapter(t, testProvider("http://upstream.test"))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := request(t, tt.body, schema.CapJSONMode)
			got := counted{}
			req.Breakpoints = got.add
			req.PromptCache = providers.PromptCache{Auto: true, TTL1h: tt.hour}
			body, err := a.translate(req, false)
			if err != nil {
				t.Fatalf("translate: %v", err)
			}
			if diff := jsonDiff(t, []byte(tt.want), body); diff != "" {
				t.Errorf("Messages body (-want +got):\n%s\ngot %s", diff, body)
			}
			if got[providers.BreakpointsAuto] != tt.count || len(got) != 1 {
				t.Errorf("breakpoints reported = %v, want %d auto", got, tt.count)
			}
			if n := strings.Count(string(body), `"cache_control"`); n != tt.count || n > 4 {
				t.Errorf("%d markers in the body, want %d", n, tt.count)
			}
			if tt.hour && strings.Contains(string(body), `"cache_control":{"type":"ephemeral"}`) {
				t.Error("a 5-minute marker next to 1-hour ones")
			}
		})
	}

	t.Run("off places none", func(t *testing.T) {
		req := request(t, `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"q"}]}`)
		got := counted{}
		req.Breakpoints = got.add
		body, err := a.translate(req, false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "cache_control") || len(got) != 0 {
			t.Errorf("body %s, reported %v", body, got)
		}
	})
}

// TestCacheCreationUsage checks the cache_creation split: 1-hour writes
// are reported as cache_write_1h_tokens, within cache_write_tokens, in a
// Message's usage and in a stream's merged usage.
func TestCacheCreationUsage(t *testing.T) {
	var u anthropicUsage
	if err := json.Unmarshal([]byte(`{"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":1000,"cache_creation_input_tokens":3000,
		"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":2000}}`), &u); err != nil {
		t.Fatal(err)
	}
	got := u.normalize()
	want := &schema.Usage{PromptTokens: 4050, CompletionTokens: 1, TotalTokens: 4051,
		PromptTokensDetails: &schema.PromptTokensDetails{CachedTokens: 1000, CacheWriteTokens: 3000, CacheWrite1hTokens: 2000}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("normalize (-want +got):\n%s", diff)
	}
	enc, _ := json.Marshal(got)
	if !strings.Contains(string(enc), `"cache_write_1h_tokens":2000`) {
		t.Errorf("usage JSON = %s", enc)
	}

	// A stream: message_start carries the split; a message_delta that
	// repeats it replaces it, one without it keeps it.
	var s anthropicUsage
	s.merge(u)
	var delta anthropicUsage
	_ = json.Unmarshal([]byte(`{"output_tokens":40}`), &delta)
	s.merge(delta)
	if n := s.normalize().PromptTokensDetails.CacheWrite1hTokens; n != 2000 {
		t.Errorf("after a delta without cache_creation: 1h = %d", n)
	}
	_ = json.Unmarshal([]byte(`{"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":3000}}`), &delta)
	s.merge(delta)
	if n := s.normalize().PromptTokensDetails.CacheWrite1hTokens; n != 3000 {
		t.Errorf("after a delta with cache_creation: 1h = %d", n)
	}
	// No 1h writes: the field is omitted on the wire.
	var plain anthropicUsage
	_ = json.Unmarshal([]byte(`{"input_tokens":5,"output_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}`), &plain)
	if enc, _ := json.Marshal(plain.normalize()); strings.Contains(string(enc), "1h") {
		t.Errorf("usage JSON = %s", enc)
	}
}
