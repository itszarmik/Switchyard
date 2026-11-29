package schema

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// The golden tests of the Responses → chat translation: one row per row
// of the mapping tables in DESIGN §5.1. Each body is a Responses request
// without its model (added as "m"), and want the chat request the shim
// sends, as encoded.
func TestResponsesChatRequestGolden(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		// Input items and content parts.
		{"input string", `"input":"Hi <there> & you"`,
			`{"model":"m","messages":[{"role":"user","content":"Hi <there> & you"}]}`},
		{"instructions string", `"instructions":"Be brief.","input":"Hi"`,
			`{"model":"m","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"Hi"}]}`},
		{"instructions as items", `"instructions":[{"role":"developer","content":"Rules."}],"input":"Hi"`,
			`{"model":"m","messages":[{"role":"developer","content":"Rules."},{"role":"user","content":"Hi"}]}`},
		{"easy message without type", `"input":[{"role":"user","content":"Hi"}]`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}]}`},
		{"system and developer roles", `"input":[{"type":"message","role":"system","content":"S"},{"type":"message","role":"developer","content":"D"},{"role":"user","content":"U"}]`,
			`{"model":"m","messages":[{"role":"system","content":"S"},{"role":"developer","content":"D"},{"role":"user","content":"U"}]}`},
		{"input_text and input_image parts", `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is this?"},{"type":"input_image","image_url":"https://example.com/a.png","detail":"high"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]`,
			`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"high"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`},
		{"cache_control kept on parts", `"input":[{"role":"user","content":[{"type":"input_text","text":"Long","cache_control":{"type":"ephemeral"}}]}]`,
			`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"Long","cache_control":{"type":"ephemeral"}}]}]}`},
		{"assistant output_text replayed", `"input":[{"role":"user","content":"Hi"},{"type":"message","id":"msg_1","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Hello","annotations":[],"logprobs":[]}]},{"role":"user","content":"Again"}]`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":[{"type":"text","text":"Hello"}]},{"role":"user","content":"Again"}]}`},
		{"assistant refusal replayed", `"input":[{"role":"user","content":"Hi"},{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"No."}]},{"role":"user","content":"Please"}]`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":[{"type":"refusal","refusal":"No."}]},{"role":"user","content":"Please"}]}`},
		{"function calls merge into one assistant turn", `"input":[{"role":"user","content":"Weather?"},{"type":"function_call","id":"fc_1","call_id":"call_a","name":"get","arguments":"{\"c\":1}","status":"completed"},{"type":"function_call","call_id":"call_b","name":"get","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":"sunny"},{"type":"function_call_output","call_id":"call_b","output":"rain"}]`,
			`{"model":"m","messages":[{"role":"user","content":"Weather?"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"get","arguments":"{\"c\":1}"}},{"id":"call_b","type":"function","function":{"name":"get","arguments":"{}"}}]},{"role":"tool","content":"sunny","tool_call_id":"call_a"},{"role":"tool","content":"rain","tool_call_id":"call_b"}]}`},
		{"function call joins the assistant text before it", `"input":[{"role":"user","content":"Q"},{"role":"assistant","content":"Let me check."},{"type":"function_call","call_id":"gm1_abc","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"gm1_abc","output":[{"type":"input_text","text":"part one, "},{"type":"input_text","text":"part two"}]}]`,
			`{"model":"m","messages":[{"role":"user","content":"Q"},{"role":"assistant","content":"Let me check.","tool_calls":[{"id":"gm1_abc","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","content":"part one, part two","tool_call_id":"gm1_abc"}]}`},
		{"item-level cache_control on a message", `"input":[{"role":"user","content":"Long","cache_control":{"type":"ephemeral"}}]`,
			`{"model":"m","messages":[{"role":"user","content":"Long","cache_control":{"type":"ephemeral"}}]}`},
		{"cache_control on function_call_output parts", `"input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"a"},{"type":"input_text","text":"b","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}}]`,
			`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","content":[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}],"tool_call_id":"c","cache_control":{"type":"ephemeral"}}]}`},
		{"reasoning items dropped", `"input":[{"role":"user","content":"Q"},{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"}]`,
			`{"model":"m","messages":[{"role":"user","content":"Q"},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`},

		// Tools and tool_choice.
		{"function tools", `"input":"Hi","tools":[{"type":"function","name":"get","description":"Get it.","parameters":{"type":"object"},"strict":true,"cache_control":{"type":"ephemeral"}},{"type":"function","name":"bare","defer_loading":false}]`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"get","description":"Get it.","parameters":{"type":"object"},"strict":true},"cache_control":{"type":"ephemeral"}},{"type":"function","function":{"name":"bare"}}]}`},
		{"tool_choice string", `"input":"Hi","tool_choice":"required"`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"tool_choice":"required"}`},
		{"tool_choice function", `"input":"Hi","tool_choice":{"type":"function","name":"get"}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"tool_choice":{"type":"function","function":{"name":"get"}}}`},
		{"parallel_tool_calls", `"input":"Hi","parallel_tool_calls":false`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"parallel_tool_calls":false}`},

		// text.format and verbosity.
		{"text format text", `"input":"Hi","text":{"format":{"type":"text"}}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}]}`},
		{"json_object", `"input":"Hi","text":{"format":{"type":"json_object"}}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"response_format":{"type":"json_object"}}`},
		{"json_schema", `"input":"Hi","text":{"format":{"type":"json_schema","name":"answer","description":"An answer.","schema":{"type":"object"},"strict":true},"verbosity":"low"}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"verbosity":"low","response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"},"strict":true,"description":"An answer."}}}`},

		// Reasoning.
		{"reasoning effort, summary dropped", `"input":"Hi","reasoning":{"effort":"high","summary":"auto"}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"high"}`},

		// Limits, sampling, logprobs and identity.
		{"limits and sampling", `"input":"Hi","max_output_tokens":64,"temperature":0.2,"top_p":0.9`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"max_completion_tokens":64,"temperature":0.2,"top_p":0.9}`},
		{"top_logprobs", `"input":"Hi","top_logprobs":3`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"top_logprobs":3,"logprobs":true}`},
		{"include output_text logprobs", `"input":"Hi","include":["message.output_text.logprobs","reasoning.encrypted_content"]`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"logprobs":true}`},
		{"identity and service fields", `"input":"Hi","metadata":{"k":"v"},"user":"u1","safety_identifier":"s1","prompt_cache_key":"p1","prompt_cache_retention":"24h","service_tier":"flex"`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"metadata":{"k":"v"},"user":"u1","safety_identifier":"s1","prompt_cache_key":"p1","prompt_cache_retention":"24h","service_tier":"flex"}`},
		{"stream asks for usage", `"input":"Hi","stream":true,"stream_options":{"include_obfuscation":false}`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}],"stream":true,"stream_options":{"include_usage":true}}`},
		{"accepted and dropped", `"input":"Hi","store":true,"truncation":"disabled","background":false,"prompt_cache_options":{"mode":"implicit"},"context_management":[{"type":"compaction","compact_threshold":2000}],"max_tool_calls":3,"unknown_field":1`,
			`{"model":"m","messages":[{"role":"user","content":"Hi"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := DecodeResponsesRequest([]byte(`{"model":"m",` + tc.body + `}`))
			if err != nil {
				t.Fatal(err)
			}
			if e := r.StatelessError(); e != nil {
				t.Fatalf("StatelessError = %v", e)
			}
			chat, shim, err := r.ChatRequest()
			if err != nil || shim != nil {
				t.Fatalf("ChatRequest: shim %v, err %v", shim, err)
			}
			if got := string(chat.obj.encode()); got != tc.want {
				t.Errorf("chat request\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

// The shim refusals: the request still translates (for routing), but the
// shim must not serve it.
func TestResponsesShimError(t *testing.T) {
	tests := []struct {
		name, body, param string
	}{
		{"web_search tool", `"input":"Hi","tools":[{"type":"web_search"}]`, "tools"},
		{"custom tool", `"input":"Hi","tools":[{"type":"function","name":"f"},{"type":"custom","name":"g"}]`, "tools"},
		{"mcp tool", `"input":"Hi","tools":[{"type":"mcp","server_label":"x"}]`, "tools"},
		{"namespace tool", `"input":"Hi","tools":[{"type":"namespace","name":"ns","tools":[]}]`, "tools"},
		{"tool_choice allowed_tools", `"input":"Hi","tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}`, "tool_choice"},
		{"tool_choice built-in", `"input":"Hi","tool_choice":{"type":"file_search"}`, "tool_choice"},
		{"input_file part", `"input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1"}]}]`, "input"},
		{"file_id image", `"input":[{"role":"user","content":[{"type":"input_image","file_id":"file_1"}]}]`, "input"},
		{"unknown part", `"input":[{"role":"user","content":[{"type":"input_audio"}]}]`, "input"},
		{"built-in tool call item", `"input":[{"role":"user","content":"Hi"},{"type":"web_search_call","id":"ws_1","status":"completed"}]`, "input"},
		{"image in function_call_output", `"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://x"}]}]`, "input"},
		{"truncation auto", `"input":"Hi","truncation":"auto"`, "truncation"},
		{"other include", `"input":"Hi","include":["file_search_call.results"]`, "include"},
		{"unknown text format", `"input":"Hi","text":{"format":{"type":"grammar"}}`, "text"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := DecodeResponsesRequest([]byte(`{"model":"m",` + tc.body + `}`))
			if err != nil {
				t.Fatal(err)
			}
			chat, shim, err := r.ChatRequest()
			if err != nil {
				t.Fatalf("ChatRequest err %v", err)
			}
			if chat == nil || shim == nil || shim.Param != tc.param || shim.Code != CodeUnsupportedParameter {
				t.Fatalf("chat %v, shim %+v; want param %s", chat != nil, shim, tc.param)
			}
			if !strings.Contains(shim.Message, "chat completions shim") {
				t.Errorf("message %q", shim.Message)
			}
		})
	}
	t.Run("refused parts are skipped in the routing translation", func(t *testing.T) {
		r, _ := DecodeResponsesRequest([]byte(`{"model":"m","input":"Hi","tools":[{"type":"web_search"},{"type":"function","name":"f"}],"tool_choice":{"type":"allowed_tools"}}`))
		chat, _, _ := r.ChatRequest()
		want := `{"model":"m","messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`
		if got := string(chat.obj.encode()); got != want {
			t.Errorf("chat %s", got)
		}
	})
	t.Run("messages never echo client text", func(t *testing.T) {
		r, _ := DecodeResponsesRequest([]byte(`{"model":"m","input":"Hi","tools":[{"type":"secret token here"}]}`))
		_, shim, _ := r.ChatRequest()
		if shim == nil || strings.Contains(shim.Message, "secret") || !strings.Contains(shim.Message, `"unknown"`) {
			t.Errorf("shim %+v", shim)
		}
	})
}

func TestResponsesStatelessError(t *testing.T) {
	tests := []struct {
		name, body, param string
	}{
		{"previous_response_id", `"input":"Hi","previous_response_id":"resp_1"`, "previous_response_id"},
		{"conversation", `"input":"Hi","conversation":{"id":"conv_1"}`, "conversation"},
		{"background", `"input":"Hi","background":true`, "background"},
		{"prompt", `"input":"Hi","prompt":{"id":"pmpt_1"}`, "prompt"},
		{"item_reference", `"input":[{"role":"user","content":"Hi"},{"type":"item_reference","id":"msg_1"}]`, "input"},
		{"item_reference without type, as the SDKs send it", `"input":[{"role":"user","content":"Hi"},{"id":"msg_1"}]`, "input"},
		{"item_reference in instructions", `"input":"Hi","instructions":[{"type":"item_reference","id":"msg_1"}]`, "instructions"},
		{"prompt without input", `"prompt":{"id":"pmpt_1"}`, "prompt"},
		{"conversation without input", `"conversation":"conv_1"`, "conversation"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeResponsesRequest([]byte(`{"model":"m",` + tc.body + `}`))
			var e *RequestError
			if !errors.As(err, &e) || e.Param != tc.param || e.Code != CodeUnsupportedParameter || !strings.Contains(e.Message, "does not store responses") && tc.param != "prompt" {
				t.Fatalf("Decode error = %v, want param %s", err, tc.param)
			}
		})
	}
	for _, body := range []string{
		`{"model":"m","input":"Hi","previous_response_id":null,"conversation":null,"background":false,"prompt":null}`,
	} {
		r, _ := DecodeResponsesRequest([]byte(body))
		if e := r.StatelessError(); e != nil {
			t.Errorf("%s: %v", body, e)
		}
	}
}

func TestDecodeResponsesRequestErrors(t *testing.T) {
	tests := []struct {
		name, body string
		want       RequestError
	}{
		{"not an object", `[]`, RequestError{Code: CodeInvalidJSON}},
		{"no model", `{"input":"Hi"}`, RequestError{Param: "model", Code: CodeMissingParameter}},
		{"no input", `{"model":"m"}`, RequestError{Param: "input", Code: CodeMissingParameter}},
		{"null input", `{"model":"m","input":null}`, RequestError{Param: "input", Code: CodeMissingParameter}},
		{"numeric input", `{"model":"m","input":5}`, RequestError{Param: "input", Code: CodeInvalidType}},
		{"string stream", `{"model":"m","input":"Hi","stream":"yes"}`, RequestError{Param: "stream", Code: CodeInvalidType}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeResponsesRequest([]byte(tc.body))
			var re *RequestError
			ok := errors.As(err, &re)
			if !ok || re.Param != tc.want.Param || re.Code != tc.want.Code {
				t.Errorf("err = %v, want %+v", err, tc.want)
			}
		})
	}
}

func TestResponsesChatRequestInvalid(t *testing.T) {
	tests := []struct {
		name, body, param string
	}{
		{"empty input and no instructions", `"input":[]`, "input"},
		{"item not an object", `"input":["hi"]`, "input"},
		{"item without type or role", `"input":[{"content":"hi"}]`, "input"},
		{"bad role", `"input":[{"role":"tool","content":"hi"}]`, "input"},
		{"message without content", `"input":[{"role":"user"}]`, "input"},
		{"function_call without name", `"input":[{"type":"function_call","call_id":"c","arguments":"{}"}]`, "input"},
		{"function_call without call_id", `"input":[{"type":"function_call","name":"f","arguments":"{}"}]`, "input"},
		{"function_call_output without output", `"input":[{"type":"function_call_output","call_id":"c"}]`, "input"},
		{"tool without name", `"input":"Hi","tools":[{"type":"function"}]`, "tools"},
		{"tools not an array", `"input":"Hi","tools":{}`, "tools"},
		{"text not an object", `"input":"Hi","text":"plain"`, "text"},
		{"include not strings", `"input":"Hi","include":[1]`, "include"},
		{"instructions a number", `"input":"Hi","instructions":1`, "instructions"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := DecodeResponsesRequest([]byte(`{"model":"m",` + tc.body + `}`))
			if err != nil {
				t.Fatal(err)
			}
			chat, _, err := r.ChatRequest()
			var re *RequestError
			ok := errors.As(err, &re)
			if chat != nil || !ok || re.Param != tc.param {
				t.Errorf("chat %v, err %v; want param %s", chat != nil, err, tc.param)
			}
		})
	}
}

// The native body is the client's, byte for byte, but for model and
// store.
func TestResponsesEncode(t *testing.T) {
	tests := []struct{ body, want string }{
		{`{ "input" : [ {"role":"user","content":"Hi é <b>"} ],"model":"alias", "x":{"a" : 1} }`,
			`{"input":[ {"role":"user","content":"Hi é <b>"} ],"model":"gpt-6-astra","x":{"a" : 1},"store":false}`},
		{`{"model":"m","store":true,"input":"Hi","stream":true}`,
			`{"model":"gpt-6-astra","store":false,"input":"Hi","stream":true}`},
	}
	for _, tc := range tests {
		r, err := DecodeResponsesRequest([]byte(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(r.Encode("gpt-6-astra")); got != tc.want {
			t.Errorf("Encode\n got %s\nwant %s", got, tc.want)
		}
	}
	r, _ := DecodeResponsesRequest([]byte(`{"model":"m","input":"Hi","top_logprobs":2,"include":["reasoning.encrypted_content","message.output_text.logprobs"]}`))
	w, removed := r.Without("logprobs", "top_logprobs")
	if got := string(w.Encode("u")); got != `{"model":"u","input":"Hi","include":["reasoning.encrypted_content"],"store":false}` || !cmp.Equal(removed, []string{"top_logprobs", "include"}) {
		t.Errorf("Without logprobs: %s, removed %v", got, removed)
	}
	r, _ = DecodeResponsesRequest([]byte(`{"model":"m","input":"Hi","include":["message.output_text.logprobs"]}`))
	if w, removed = r.Without("logprobs"); string(w.Encode("u")) != `{"model":"u","input":"Hi","store":false}` || !cmp.Equal(removed, []string{"include"}) {
		t.Errorf("Without logprobs, only include: %s, removed %v", w.Encode("u"), removed)
	}
	if string(r.Encode("u")) != `{"model":"u","input":"Hi","include":["message.output_text.logprobs"],"store":false}` {
		t.Error("Without changed the original")
	}
	r, _ = DecodeResponsesRequest([]byte(`{"model":"m","input":"Hi","temperature":1,"top_p":1}`))
	w, removed = r.Without("temperature", "top_p", "n", "model", "input")
	if got := string(w.Encode("u")); got != `{"model":"u","input":"Hi","store":false}` || !cmp.Equal(removed, []string{"temperature", "top_p"}) {
		t.Errorf("Without: %s, removed %v", got, removed)
	}
}

func TestResponsesUsage(t *testing.T) {
	got := ResponseUsageOf([]byte(`{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":10},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":120}}`))
	want := &Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120,
		PromptTokensDetails:     &PromptTokensDetails{CachedTokens: 40, CacheWriteTokens: 10},
		CompletionTokensDetails: &CompletionTokensDetails{ReasoningTokens: 5}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("usage (-want +got):\n%s", diff)
	}
	if u := ResponsesUsage([]byte(`{"input_tokens":3,"output_tokens":4}`)); u == nil || u.TotalTokens != 7 || u.PromptTokensDetails != nil {
		t.Errorf("minimal usage = %+v", u)
	}
	for _, raw := range []string{``, `null`, `"x"`} {
		if u := ResponsesUsage([]byte(raw)); u != nil {
			t.Errorf("ResponsesUsage(%q) = %+v", raw, u)
		}
	}
}

func TestResponsesInputSize(t *testing.T) {
	enc := strings.Repeat("e", 5000)
	body := `{"model":"m","input":[{"type":"reasoning","encrypted_content":"` + enc + `"},{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_image","file_id":"file_1"},{"type":"input_file","file_data":"` + strings.Repeat("f", 3000) + `"}]},{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://x/a.png"}]}]}`
	r, err := DecodeResponsesRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	size, images, inline := r.InputSize()
	if images != 3 || inline != len("data:image/png;base64,AAAA") || size < 3000 || size > len(body)-5000 {
		t.Errorf("size %d (body %d), images %d, inline %d", size, len(body), images, inline)
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"model":"m","input":"x"}`, true},
		{`{"model":"m","input":"x","messages":[]}`, false},
		{`{"model":"m","messages":[]}`, false},
		{`not json`, false},
	} {
		if got := IsResponsesBody([]byte(tc.body)); got != tc.want {
			t.Errorf("IsResponsesBody(%s) = %v", tc.body, got)
		}
	}
}
