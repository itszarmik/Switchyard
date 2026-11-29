package openai

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"switchyard/internal/providers"
	"switchyard/internal/schema"
)

func responsesRequest(t *testing.T, body string) *providers.ResponsesRequest {
	t.Helper()
	r, err := schema.DecodeResponsesRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return &providers.ResponsesRequest{Responses: r, UpstreamModel: "up", Header: http.Header{"X-Allowed": {"1"}}}
}

// TestResponsesJSON checks the native Responses call: POST
// {base_url}/responses, the body forwarded byte for byte but for model and
// store, the answer returned as is, and usage read from Responses'
// input_tokens and output_tokens.
func TestResponsesJSON(t *testing.T) {
	const answer = `{"id":"resp_1","object":"response","output":[],"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":3},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":4},"total_tokens":19}}`
	var path string
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = io.WriteString(w, answer)
	})
	a := newAdapter(t, testProvider(u.URL+"/v1"))
	resp, err := a.Responses(ctxWithTimeout(t), responsesRequest(t, `{"model":"m", "input":[{"type":"reasoning","encrypted_content":"x"}],"store":true,"big":12345678901234567890}`))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/responses" || string(resp.Body) != answer {
		t.Errorf("path %s, body %s", path, resp.Body)
	}
	if want := `{"model":"up","input":[{"type":"reasoning","encrypted_content":"x"}],"store":false,"big":12345678901234567890}`; u.lastBody() != want {
		t.Errorf("body\n got %s\nwant %s", u.lastBody(), want)
	}
	if got := u.lastHeader(); got.Get("X-Allowed") != "1" || got.Get("Authorization") != "Bearer "+providerKey || got.Get("Accept") != "application/json" {
		t.Errorf("headers %v", got)
	}
	us := resp.Usage
	if us == nil || us.PromptTokens != 12 || us.CompletionTokens != 7 || us.PromptTokensDetails.CachedTokens != 2 ||
		us.PromptTokensDetails.CacheWriteTokens != 3 || us.CompletionTokensDetails.ReasoningTokens != 4 {
		t.Errorf("usage %+v", us)
	}
}

// TestResponsesErrors checks that a Responses call fails as a chat call
// does: by status, with the upstream's envelope for the 4xx that pass
// through.
func TestResponsesErrors(t *testing.T) {
	status := http.StatusBadRequest
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"bad","type":"invalid_request_error","param":"input","code":"invalid_value"}}`)
	})
	a := newAdapter(t, testProvider(u.URL+"/v1"))
	_, err := a.Responses(ctxWithTimeout(t), responsesRequest(t, `{"model":"m","input":"Hi"}`))
	if pe := wantKind(t, err, providers.KindClientError); !strings.Contains(string(pe.Body), `"param":"input"`) {
		t.Errorf("body %s", pe.Body)
	}
	status = http.StatusTooManyRequests
	_, err = a.ResponsesStream(ctxWithTimeout(t), responsesRequest(t, `{"model":"m","input":"Hi","stream":true}`))
	_ = wantKind(t, err, providers.KindRateLimited)
}

// TestResponsesCacheControl checks that cache_control markers are removed
// from a native body, unless the provider forwards them; a body without
// markers is untouched (TestResponsesJSON).
func TestResponsesCacheControl(t *testing.T) {
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	// Every place a Responses body can carry a marker.
	all := `{"model":"m","instructions":[{"role":"developer","content":"d","cache_control":{"type":"ephemeral"}}],"input":[{"role":"user","content":"s","cache_control":{"type":"ephemeral"}},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"r","cache_control":{"type":"ephemeral"}}]}]}`
	a0 := newAdapter(t, testProvider(u.URL+"/v1"))
	if _, err := a0.Responses(ctxWithTimeout(t), responsesRequest(t, all)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(u.lastBody(), "cache_control") || !strings.Contains(u.lastBody(), `"text":"r"`) {
		t.Errorf("markers left: %s", u.lastBody())
	}
	body := `{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"x","cache_control":{"type":"ephemeral"}}]}],"tools":[{"type":"function","name":"f","cache_control":{"type":"ephemeral"}}]}`
	a := newAdapter(t, testProvider(u.URL+"/v1"))
	if _, err := a.Responses(ctxWithTimeout(t), responsesRequest(t, body)); err != nil {
		t.Fatal(err)
	}
	if want := `{"model":"up","input":[{"content":[{"text":"x","type":"input_text"}],"role":"user"}],"tools":[{"name":"f","type":"function"}],"store":false}`; u.lastBody() != want {
		t.Errorf("body\n got %s\nwant %s", u.lastBody(), want)
	}
	p := testProvider(u.URL + "/v1")
	p.ForwardCacheControl = true
	a = newAdapter(t, p)
	if _, err := a.Responses(ctxWithTimeout(t), responsesRequest(t, body)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u.lastBody(), "cache_control") {
		t.Errorf("forward_cache_control: body %s", u.lastBody())
	}
}

// TestResponsesStream checks the named-event stream: events are returned
// with their names and data byte for byte, the terminal event ends the
// stream and carries the usage, an event without an event: line is named
// by its type, and the failures: an error event, and the body ending
// before a terminal event.
func TestResponsesStream(t *testing.T) {
	const completed = `{"type":"response.completed","sequence_number":3,"response":{"id":"r","status":"completed","usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`
	tests := []struct {
		name      string
		body      string
		wantNames []string
		wantKind  providers.Kind // "" for a clean end
		wantUsage int64
	}{
		{
			name: "complete",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n" +
				": keep-alive\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"a\"}\n\n" +
				"data: {\"type\":\"response.output_text.done\",\"sequence_number\":2,\"text\":\"a\"}\n\n" +
				"event: response.completed\ndata: " + completed + "\n\n" +
				"event: response.ignored\ndata: {}\n\n",
			wantNames: []string{"response.created", "response.output_text.delta", "response.output_text.done", "response.completed"},
			wantUsage: 7,
		},
		{
			name:      "incomplete is terminal",
			body:      "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":0,\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
			wantNames: []string{"response.incomplete"},
			wantUsage: 2,
		},
		{
			name:      "error event",
			body:      "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\nevent: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"boom\",\"sequence_number\":1}\n\n",
			wantNames: []string{"response.created"},
			wantKind:  providers.KindServerError,
		},
		{
			name:      "failed is terminal, and a billed failure",
			body:      "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"status\":\"failed\",\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n",
			wantNames: []string{"response.failed"},
			wantKind:  providers.KindServerError,
			wantUsage: 5,
		},
		{
			name:      "[DONE] before a terminal event",
			body:      "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\ndata: [DONE]\n\n",
			wantNames: []string{"response.created"},
			wantKind:  providers.KindServerError,
		},
		{
			name:      "cut short",
			body:      "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n",
			wantNames: []string{"response.created"},
			wantKind:  providers.KindServerError,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses" || r.Header.Get("Accept") != "text/event-stream" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			})
			a := newAdapter(t, testProvider(u.URL+"/v1"))
			s, err := a.ResponsesStream(ctxWithTimeout(t), responsesRequest(t, `{"model":"m","input":"Hi","stream":true}`))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			var got []string
			var datas []string
			for {
				c, err := s.Next()
				if err != nil {
					if tc.wantKind == "" && !errors.Is(err, io.EOF) {
						t.Errorf("end: %v", err)
					}
					if tc.wantKind != "" {
						pe := wantKind(t, err, tc.wantKind)
						if tc.wantUsage > 0 && (!pe.Billed || pe.BilledUsage == nil || pe.BilledUsage.TotalTokens != tc.wantUsage) {
							t.Errorf("failure %+v", pe)
						}
					}
					break
				}
				got = append(got, c.Event)
				datas = append(datas, string(c.Raw))
			}
			if strings.Join(got, ",") != strings.Join(tc.wantNames, ",") {
				t.Errorf("events %v, want %v", got, tc.wantNames)
			}
			if tc.wantUsage > 0 && (s.Usage() == nil || s.Usage().TotalTokens != tc.wantUsage) {
				t.Errorf("usage %+v", s.Usage())
			}
			if tc.name == "error event" {
				_, err := s.Next()
				if pe := wantKind(t, err, providers.KindServerError); string(pe.Event) != `{"type":"error","code":"server_error","message":"boom","sequence_number":1}` {
					t.Errorf("event %s", pe.Event)
				}
			}
			if tc.name == "complete" && datas[len(datas)-1] != completed {
				t.Errorf("terminal data %s", datas[len(datas)-1])
			}
			if want := `{"model":"up","input":"Hi","stream":true,"store":false}`; u.lastBody() != want {
				t.Errorf("body %s", u.lastBody())
			}
		})
	}
}

// TestResponsesShortCallIDs checks that call ids longer than OpenAI
// accepts, such as the gemini adapter's, are shortened in function_call
// and function_call_output items, consistently, and that short ones are
// left alone.
func TestResponsesShortCallIDs(t *testing.T) {
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	a := newAdapter(t, testProvider(u.URL+"/v1"))
	long := "gm1_" + strings.Repeat("A", 300)
	body := `{"model":"m","input":[{"type":"function_call","call_id":"` + long + `","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"` + long + `","output":"x"},{"type":"function_call_output","call_id":"call_short","output":"y"}]}`
	if _, err := a.Responses(ctxWithTimeout(t), responsesRequest(t, body)); err != nil {
		t.Fatal(err)
	}
	short := ShortToolCallID(long)
	got := u.lastBody()
	if strings.Contains(got, long) || strings.Count(got, `"call_id":"`+short+`"`) != 2 || !strings.Contains(got, `"call_id":"call_short"`) {
		t.Errorf("body %s", got)
	}
}
