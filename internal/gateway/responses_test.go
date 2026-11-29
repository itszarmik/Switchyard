package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3/responses"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/schema"
)

// respAdapter is a chatAdapter that also serves the Responses API
// natively, as the openai adapter does.
type respAdapter struct {
	chatAdapter
	native    string      // the JSON answer
	events    []namedData // the stream
	nativeErr error       // returned by Responses and ResponsesStream
	chatErr   error       // returned by Chat and ChatStream
	streamEnd error       // what a chat stream returns after its chunks
	nativeEnd error       // what a native stream returns after its events
	// failFirst, when positive, limits nativeErr and chatErr to the first
	// failFirst calls; later calls succeed. failed counts them.
	failFirst, failed int
}

// failing reports whether a call fails now with err, its scripted error.
func (a *respAdapter) failing(err error) bool {
	if err == nil || (a.failFirst > 0 && a.failed >= a.failFirst) {
		return false
	}
	a.failed++
	return true
}

type namedData struct{ name, data string }

func (a *respAdapter) Chat(ctx context.Context, r *providers.Request) (*providers.Response, error) {
	if a.failing(a.chatErr) {
		a.calls = append(a.calls, call{kind: "chat", model: r.UpstreamModel, req: r})
		return nil, a.chatErr
	}
	return a.chatAdapter.Chat(ctx, r)
}

func (a *respAdapter) ChatStream(ctx context.Context, r *providers.Request) (providers.Stream, error) {
	if a.failing(a.chatErr) {
		a.calls = append(a.calls, call{kind: "chat-stream", model: r.UpstreamModel, req: r})
		return nil, a.chatErr
	}
	s, err := a.chatAdapter.ChatStream(ctx, r)
	if err != nil || a.streamEnd == nil {
		return s, err
	}
	return &failingStream{Stream: s, end: a.streamEnd}, nil
}

func (a *respAdapter) Responses(_ context.Context, r *providers.ResponsesRequest) (*providers.Response, error) {
	a.calls = append(a.calls, call{kind: "responses", model: r.UpstreamModel, body: string(r.Responses.Encode(r.UpstreamModel))})
	if a.failing(a.nativeErr) {
		return nil, a.nativeErr
	}
	return &providers.Response{Status: 200, Body: []byte(a.native), UpstreamRequestID: "rid", TTFT: time.Millisecond, Usage: schema.ResponseUsageOf([]byte(a.native))}, nil
}

func (a *respAdapter) ResponsesStream(_ context.Context, r *providers.ResponsesRequest) (providers.Stream, error) {
	a.calls = append(a.calls, call{kind: "responses-stream", model: r.UpstreamModel, body: string(r.Responses.Encode(r.UpstreamModel))})
	if a.failing(a.nativeErr) {
		return nil, a.nativeErr
	}
	return &namedStream{events: a.events, end: a.nativeEnd}, nil
}

// failingStream is a stream that fails with end instead of io.EOF.
type failingStream struct {
	providers.Stream
	end error
}

func (s *failingStream) Next() (*schema.ChatChunk, error) {
	c, err := s.Stream.Next()
	if errors.Is(err, io.EOF) {
		return nil, s.end
	}
	return c, err
}

// namedStream replays named events, as the openai adapter's Responses
// stream returns them.
type namedStream struct {
	events []namedData
	i      int
	end    error
	usage  *schema.Usage
}

func (s *namedStream) Next() (*schema.ChatChunk, error) {
	if s.i >= len(s.events) {
		if s.end != nil {
			return nil, s.end
		}
		return nil, io.EOF
	}
	ev := s.events[s.i]
	s.i++
	if strings.HasPrefix(ev.name, "response.completed") {
		var d struct {
			Response struct{ Usage json.RawMessage }
		}
		_ = json.Unmarshal([]byte(ev.data), &d)
		s.usage = schema.ResponsesUsage(d.Response.Usage)
	}
	return &schema.ChatChunk{Raw: []byte(ev.data), Event: ev.name}, nil
}
func (s *namedStream) Usage() *schema.Usage      { return s.usage }
func (s *namedStream) UpstreamRequestID() string { return "rid-n" }
func (s *namedStream) TTFT() time.Duration       { return time.Millisecond }
func (s *namedStream) Close() error              { return nil }

// respEnv is a gateway over routingConfig plus two models for the
// Responses API: astra, native only (on rich, with capability responses),
// and mix, native on rich and through the shim on claude.
type respEnv struct {
	g           *Gateway
	cheap, rich *respAdapter
	claude      *respAdapter
	sink        *captureSink
	reg         *prometheus.Registry
	logs        *logBuffer
}

func newRespEnv(t *testing.T) *respEnv {
	t.Helper()
	return newRespEnvWith(t, nil)
}

// newRespEnvWith is newRespEnv with the config edited by edit.
func newRespEnvWith(t *testing.T, edit func(*config.Config)) *respEnv {
	t.Helper()
	cfg := routingConfig(false)
	cfg.Models = append(cfg.Models,
		config.Model{ID: "astra", Capabilities: []string{"streaming", "stream_usage", "responses"},
			Deployments: []config.Deployment{{Provider: "rich", UpstreamModel: "astra-up", Pricing: price("1", "1")}}},
		config.Model{ID: "mix", Capabilities: []string{"streaming", "stream_usage", "tools"},
			Deployments: []config.Deployment{
				{Provider: "rich", UpstreamModel: "mix-rich", Pricing: price("1", "1"), Capabilities: []string{"streaming", "stream_usage", "tools", "responses"}},
				{Provider: "claude", UpstreamModel: "mix-claude", Pricing: price("5", "5")},
			}},
		// The shipped GPT-6 entries' capabilities: no tools, responses.
		config.Model{ID: "gpt6", Capabilities: []string{"streaming", "stream_usage", "vision", "json_mode", "json_schema", "responses", "prompt_caching"},
			Deployments: []config.Deployment{
				{Provider: "rich", UpstreamModel: "gpt6-rich", Pricing: price("2", "2")},
				{Provider: "claude", UpstreamModel: "gpt6-claude", Pricing: price("1", "1")},
			}},
	)
	cfg.Tenants = []config.Tenant{{ID: "t1", Keys: []config.APIKey{{ID: "k1"}}}}
	cfg.Routing.Fallback.RetriesPerDeployment = 0
	if edit != nil {
		edit(cfg)
	}
	sink := &captureSink{}
	logs := &logBuffer{}
	reg := prometheus.NewRegistry()
	g, err := New(Options{Config: cfg, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Registry: reg, Ledger: sink})
	if err != nil {
		t.Fatal(err)
	}
	e := &respEnv{g: g, cheap: &respAdapter{chatAdapter: chatAdapter{name: "cheap"}}, rich: &respAdapter{chatAdapter: chatAdapter{name: "rich"}},
		claude: &respAdapter{chatAdapter: chatAdapter{name: "claude"}}, sink: sink, reg: reg, logs: logs}
	g.current().adapters["cheap"], g.current().adapters["rich"], g.current().adapters["claude"] = e.cheap, e.rich, e.claude
	return e
}

// do serves body on endpoint as t1 and returns what the client saw.
func (e *respEnv) do(endpoint, body string) exchangeResult {
	ctx, ann := annotated(e.logs)
	ctx = auth.WithPrincipal(reqctx.WithRequestID(ctx, "req-1"), auth.Principal{TenantID: "t1", KeyID: "k1"})
	x := &recExchange{body: []byte(body)}
	switch endpoint {
	case EndpointResponses:
		e.g.Responses(ctx, x)
	default:
		e.g.ChatCompletions(ctx, x)
	}
	x.res.ann = annotations(ann)
	return x.res
}

// streamEvent is one parsed named event the client received.
type streamEvent struct {
	name string
	data map[string]any
	raw  string
}

func parseEvents(t *testing.T, events []string) []streamEvent {
	t.Helper()
	out := make([]streamEvent, 0, len(events))
	for _, ev := range events {
		name, data, ok := strings.Cut(strings.TrimPrefix(ev, "event: "), "\n")
		if !ok || !strings.HasPrefix(ev, "event: ") {
			t.Fatalf("not a named event: %q", ev)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			t.Fatalf("event %s: %v", name, err)
		}
		if m["type"] != name {
			t.Errorf("event %s has type %v", name, m["type"])
		}
		out = append(out, streamEvent{name: name, data: m, raw: data})
	}
	return out
}

// checkSequence checks the invariants every Responses stream keeps:
// sequence numbers from 0, strictly increasing, output indexes in order
// of first appearance, each item's events naming its id, and one terminal
// event at the end.
func checkSequence(t *testing.T, evs []streamEvent) {
	t.Helper()
	ids := map[float64]string{}
	next := 0.0
	for i, ev := range evs {
		if got := ev.data["sequence_number"]; got != float64(i) {
			t.Errorf("event %d (%s) sequence_number %v", i, ev.name, got)
		}
		idx, hasIdx := ev.data["output_index"].(float64)
		if ev.name == eventItemAdded {
			item := ev.data["item"].(map[string]any)
			if idx != next {
				t.Errorf("item added at output_index %v, want %v", idx, next)
			}
			next++
			ids[idx] = item["id"].(string)
		} else if hasIdx {
			id, _ := ev.data["item_id"].(string)
			if item, ok := ev.data["item"].(map[string]any); ok {
				id = item["id"].(string)
			}
			if ids[idx] == "" || id != ids[idx] {
				t.Errorf("event %s at output_index %v names item %q, want %q", ev.name, idx, id, ids[idx])
			}
		}
		terminal := ev.name == eventCompleted || ev.name == eventIncomplete || ev.name == eventFailed
		if terminal != (i == len(evs)-1) {
			t.Errorf("event %d of %d is %s", i, len(evs), ev.name)
		}
	}
}

func names(evs []streamEvent) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.name
	}
	return out
}

// normalize replaces the generated ids and timestamps of a response
// object, so the JSON and stream paths can be compared.
var generated = regexp.MustCompile(`"(resp|msg|fc)_[0-9a-f]{48}"|"(created_at|completed_at)":[0-9]+`)

func normalize(s string) string {
	return generated.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, `"created_at"`) || strings.HasPrefix(m, `"completed_at"`) {
			k, _, _ := strings.Cut(m, ":")
			return k + ":0"
		}
		return `"` + m[1:strings.Index(m, "_")] + `_X"`
	})
}

// decodeSDK decodes a response object with the official SDK's type.
func decodeSDK(t *testing.T, raw string) *responses.Response {
	t.Helper()
	var r responses.Response
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("SDK decode: %v\n%s", err, raw)
	}
	return &r
}

// accumulate feeds the events to the SDK's accumulator and returns the
// response it reconstructs.
func accumulate(t *testing.T, evs []streamEvent) *responses.Response {
	t.Helper()
	var acc responses.ResponseAccumulator
	for _, ev := range evs {
		var u responses.ResponsesServerEventUnion
		if err := json.Unmarshal([]byte(ev.raw), &u); err != nil {
			t.Fatalf("SDK decode of %s: %v", ev.name, err)
		}
		if err := acc.AddEvent(u); err != nil {
			t.Fatalf("accumulator rejected %s: %v", ev.name, err)
		}
	}
	r, err := acc.ReconstructedResponse()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const (
	toolChat = `{"id":"chatcmpl-t","object":"chat.completion","created":9,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"Checking.","tool_calls":[{"id":"call_a","type":"function","function":{"name":"f","arguments":"{\"y\":1}"}},{"id":"gm1_sig","type":"function","function":{"name":"g","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`
)

var (
	toolChunks = []string{
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"g","arguments":"{\"x\""}}]}}]}`,
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"y\":1}"}}]}}]}`,
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":":2}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"c","created":9,"model":"up","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
	}
	refusalChunks = []string{
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":""}}]}`,
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"refusal":"I can't "}}]}`,
		`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"refusal":"help."},"finish_reason":"stop"}]}`,
		`{"id":"c","created":9,"model":"up","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
	}
)

func TestResponsesShimJSON(t *testing.T) {
	e := newRespEnv(t)
	r := e.do(EndpointResponses, `{"model":"duo","instructions":"Be brief.","input":"Say hi","temperature":0.5,"metadata":{"k":"v"},"store":true}`)
	if r.status != 200 || r.info.Shim != "chat" || r.info.Provider != "cheap" {
		t.Fatalf("status %d, info %+v, err %+v", r.status, r.info, r.err)
	}
	want := `{"id":"resp_X","object":"response","created_at":0,"status":"completed","completed_at":0,"background":false,"error":null,"incomplete_details":null,"instructions":"Be brief.","max_output_tokens":null,"model":"up","output":[{"id":"msg_X","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"hello"}],"role":"assistant"}],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":null,"summary":null},"safety_identifier":null,"prompt_cache_key":null,"service_tier":null,"store":false,"temperature":0.5,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_logprobs":null,"top_p":1,"truncation":"disabled","usage":{"input_tokens":3,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":4},"user":null,"metadata":{"k":"v"}}`
	if got := normalize(r.body); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
	sdk := decodeSDK(t, r.body)
	if sdk.OutputText() != "hello" || sdk.Status != "completed" || sdk.Usage.InputTokens != 3 || sdk.Model != "up" || !strings.Contains(r.body, `"store":false`) {
		t.Errorf("SDK view: %+v", sdk)
	}
	c := e.cheap.calls
	if len(c) != 1 || c[0].kind != "chat" ||
		c[0].body != `{"model":"duo-cheap","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"Say hi"}],"temperature":0.5,"metadata":{"k":"v"}}` {
		t.Errorf("calls %+v", c)
	}
}

func TestResponsesShimJSONToolCallsAndUsage(t *testing.T) {
	e := newRespEnv(t)
	e.cheap.body = toolChat
	r := e.do(EndpointResponses, `{"model":"duo","input":"Weather?","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],"tool_choice":"auto"}`)
	if r.status != 200 {
		t.Fatalf("status %d, err %+v", r.status, r.err)
	}
	sdk := decodeSDK(t, r.body)
	if len(sdk.Output) != 3 || sdk.Output[0].Type != "message" || sdk.Output[1].Type != "function_call" || sdk.Output[2].Type != "function_call" {
		t.Fatalf("output %s", r.body)
	}
	f, g := sdk.Output[1].AsFunctionCall(), sdk.Output[2].AsFunctionCall()
	if f.CallID != "call_a" || f.Name != "f" || f.Arguments != `{"y":1}` || g.CallID != "gm1_sig" || !strings.HasPrefix(f.ID, "fc_") || f.Status != "completed" {
		t.Errorf("calls %+v %+v", f, g)
	}
	u := sdk.Usage
	if u.InputTokens != 10 || u.InputTokensDetails.CachedTokens != 4 || u.OutputTokens != 5 || u.OutputTokensDetails.ReasoningTokens != 2 || u.TotalTokens != 15 {
		t.Errorf("usage %+v", u)
	}
	var tools []map[string]any
	if err := json.Unmarshal([]byte(`[{"type":"function","name":"f","parameters":{"type":"object"}}]`), &tools); err != nil {
		t.Fatal(err)
	}
	if len(sdk.Tools) != 1 || sdk.Tools[0].Name != "f" {
		t.Errorf("tools echo %+v", sdk.Tools)
	}
}

func TestResponsesShimIncomplete(t *testing.T) {
	for _, tc := range []struct{ finish, reason string }{{"length", "max_output_tokens"}, {"content_filter", "content_filter"}} {
		e := newRespEnv(t)
		e.cheap.body = strings.Replace(defaultChat, `"finish_reason":"stop"`, `"finish_reason":"`+tc.finish+`"`, 1)
		r := e.do(EndpointResponses, `{"model":"duo","input":"Hi","max_output_tokens":1}`)
		sdk := decodeSDK(t, r.body)
		if sdk.Status != "incomplete" || sdk.IncompleteDetails.Reason != tc.reason ||
			sdk.Output[0].Status != "incomplete" || sdk.MaxOutputTokens != 1 || sdk.JSON.CompletedAt.Raw() != "null" {
			t.Errorf("%s: %s", tc.finish, r.body)
		}
	}
}

func TestResponsesShimStream(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		e := newRespEnv(t)
		r := e.do(EndpointResponses, `{"model":"duo","input":"Say hi","stream":true}`)
		if r.status != 200 || r.info.Shim != "chat" {
			t.Fatalf("status %d, info %+v, err %+v", r.status, r.info, r.err)
		}
		evs := parseEvents(t, r.events)
		checkSequence(t, evs)
		want := []string{eventCreated, eventInProgress, eventItemAdded, eventPartAdded, eventTextDelta, eventTextDelta,
			eventTextDone, eventPartDone, eventItemDone, eventCompleted}
		if diff := cmp.Diff(want, names(evs)); diff != "" {
			t.Fatalf("events (-want +got):\n%s", diff)
		}
		if evs[4].data["delta"] != "hel" || evs[5].data["delta"] != "lo" || evs[6].data["text"] != "hello" ||
			evs[4].data["content_index"] != 0.0 || evs[4].data["logprobs"] == nil {
			t.Errorf("text events %s / %s / %s", evs[4].raw, evs[5].raw, evs[6].raw)
		}
		created := decodeSDK(t, mustField(t, evs[0].raw, "response"))
		if created.Status != "in_progress" || len(created.Output) != 0 || created.JSON.Usage.Raw() != "null" {
			t.Errorf("response.created %s", evs[0].raw)
		}
		final := mustField(t, evs[len(evs)-1].raw, "response")
		if sdk := decodeSDK(t, final); sdk.OutputText() != "hello" || sdk.Usage.OutputTokens != 2 {
			t.Errorf("final %s", final)
		}
		if got := accumulate(t, evs); got.OutputText() != "hello" || got.Status != "completed" {
			t.Errorf("accumulated %s", got.RawJSON())
		}
		var sent map[string]json.RawMessage
		_ = json.Unmarshal([]byte(e.cheap.calls[0].body), &sent)
		if string(sent["stream_options"]) != `{"include_usage":true}` {
			t.Errorf("chat body %s", e.cheap.calls[0].body)
		}
		for _, ev := range r.events {
			if strings.Contains(ev, "[DONE]") {
				t.Error("a Responses stream sent [DONE]")
			}
		}
	})
	t.Run("parallel tool calls, interleaved", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = toolChunks
		r := e.do(EndpointResponses, `{"model":"duo","input":"Weather?","stream":true,"tools":[{"type":"function","name":"f"},{"type":"function","name":"g"}]}`)
		evs := parseEvents(t, r.events)
		checkSequence(t, evs)
		want := []string{eventCreated, eventInProgress, eventItemAdded, eventItemAdded, eventArgumentsDelta, eventArgumentsDelta, eventArgumentsDelta,
			eventArgumentsDone, eventItemDone, eventArgumentsDone, eventItemDone, eventCompleted}
		if diff := cmp.Diff(want, names(evs)); diff != "" {
			t.Fatalf("events (-want +got):\n%s", diff)
		}
		if evs[4].data["output_index"] != 1.0 || evs[5].data["output_index"] != 0.0 || evs[7].data["arguments"] != `{"y":1}` || evs[9].data["arguments"] != `{"x":2}` {
			t.Errorf("argument events %s %s %s %s", evs[4].raw, evs[5].raw, evs[7].raw, evs[9].raw)
		}
		added := evs[2].data["item"].(map[string]any)
		if added["call_id"] != "call_a" || added["name"] != "f" || added["arguments"] != "" || added["status"] != "in_progress" {
			t.Errorf("item added %s", evs[2].raw)
		}
		got := accumulate(t, evs)
		if len(got.Output) != 2 || got.Output[1].AsFunctionCall().Arguments != `{"x":2}` {
			t.Errorf("accumulated %s", got.RawJSON())
		}
	})
	t.Run("refusal", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = refusalChunks
		r := e.do(EndpointResponses, `{"model":"duo","input":"Bad","stream":true}`)
		evs := parseEvents(t, r.events)
		checkSequence(t, evs)
		want := []string{eventCreated, eventInProgress, eventItemAdded, eventPartAdded, eventRefusalDelta, eventRefusalDelta,
			eventRefusalDone, eventPartDone, eventItemDone, eventCompleted}
		if diff := cmp.Diff(want, names(evs)); diff != "" {
			t.Fatalf("events (-want +got):\n%s", diff)
		}
		final := decodeSDK(t, mustField(t, evs[len(evs)-1].raw, "response"))
		if part := final.Output[0].Content[0]; part.Type != "refusal" || part.Refusal != "I can't help." {
			t.Errorf("final %s", final.RawJSON())
		}
	})
	t.Run("stream and JSON give the same response", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = toolChunks
		e.cheap.body = strings.Replace(strings.Replace(toolChat, `"content":"Checking.",`, `"content":null,`, 1), `"id":"gm1_sig","type":"function","function":{"name":"g","arguments":"{}"}`, `"id":"call_b","type":"function","function":{"name":"g","arguments":"{\"x\":2}"}`, 1)
		e.cheap.body = strings.Replace(e.cheap.body, `,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}`, "", 1)
		req := `"model":"duo","input":"Weather?","tools":[{"type":"function","name":"f"},{"type":"function","name":"g"}]`
		js := e.do(EndpointResponses, `{`+req+`}`)
		st := e.do(EndpointResponses, `{`+req+`,"stream":true}`)
		evs := parseEvents(t, st.events)
		final := mustField(t, evs[len(evs)-1].raw, "response")
		if a, b := normalize(js.body), normalize(final); a != b {
			t.Errorf("JSON and stream differ\n json %s\nstream %s", a, b)
		}
		acc := accumulate(t, evs)
		if a, b := normalize(js.body), normalize(acc.RawJSON()); a != b {
			t.Errorf("JSON and the SDK accumulator differ\n json %s\n  acc %s", a, b)
		}
	})
	t.Run("failure after the commit", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = defaultChunks[:2]
		e.cheap.streamEnd = &providers.Error{Kind: providers.KindTimeout, Message: "upstream stream was idle for 1s (idle timeout)"}
		r := e.do(EndpointResponses, `{"model":"duo","input":"Say hi","stream":true}`)
		evs := parseEvents(t, r.events)
		checkSequence(t, evs)
		last := evs[len(evs)-1]
		if last.name != eventFailed {
			t.Fatalf("events %v", names(evs))
		}
		sdk := decodeSDK(t, mustField(t, last.raw, "response"))
		if sdk.Status != "failed" || sdk.Error.Code != "server_error" || !strings.Contains(sdk.Error.Message, "idle timeout") || len(sdk.Output) != 1 {
			t.Errorf("response.failed %s", last.raw)
		}
		if _, err := (&responses.ResponseAccumulator{}).ReconstructedResponse(); err == nil {
			t.Error("an empty accumulator reconstructed a response")
		}
		if got := accumulate(t, evs); got.Status != "failed" {
			t.Errorf("accumulated status %s", got.Status)
		}
	})
}

func mustField(t *testing.T, raw, key string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return string(m[key])
}

const nativeJSON = `{"id":"resp_up","object":"response","status":"completed","model":"astra-up","output":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":0},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":120}}`

func TestResponsesNative(t *testing.T) {
	t.Run("JSON", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.native = nativeJSON
		body := `{"model":"astra", "input":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"},{"role":"user","content":"Hi"}],"tools":[{"type":"web_search"}],"x_unknown":12345678901234567890}`
		r := e.do(EndpointResponses, body)
		if r.status != 200 || r.info.Shim != "" || r.info.Provider != "rich" || r.body != nativeJSON {
			t.Fatalf("status %d, info %+v, body %s, err %+v", r.status, r.info, r.body, r.err)
		}
		want := `{"model":"astra-up","input":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"},{"role":"user","content":"Hi"}],"tools":[{"type":"web_search"}],"x_unknown":12345678901234567890,"store":false}`
		if c := e.rich.calls; len(c) != 1 || c[0].kind != "responses" || c[0].body != want {
			t.Errorf("calls %+v", c)
		}
		ev := e.sink.only(t)
		// Tokens.Input is the uncached part of the 100 input tokens.
		if ev.Endpoint != EndpointResponses || ev.Tokens.Input != 60 || ev.Tokens.Output != 20 || ev.Tokens.CachedInput != 40 || !ev.UsageKnown {
			t.Errorf("usage event %+v", ev)
		}
	})
	t.Run("stream", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.events = []namedData{
			{"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_up","status":"in_progress"}}`},
			{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":1,"delta":"Hi"}`},
			{"response.completed", `{"type":"response.completed","sequence_number":2,"response":` + nativeJSON + `}`},
		}
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","stream":true}`)
		want := []string{"event: response.created\n" + e.rich.events[0].data, "event: response.output_text.delta\n" + e.rich.events[1].data, "event: response.completed\n" + e.rich.events[2].data}
		if diff := cmp.Diff(want, r.events); diff != "" {
			t.Errorf("events (-want +got):\n%s", diff)
		}
		if ev := e.sink.only(t); ev.Tokens.Input != 60 || ev.Tokens.CachedInput != 40 || ev.Tokens.Output != 20 || !ev.Stream {
			t.Errorf("usage event %+v", ev)
		}
	})
	t.Run("stream failure after the commit", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.events = []namedData{
			{"response.created", `{"type":"response.created","sequence_number":0,"response":{}}`},
			{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":1,"delta":"` + strings.Repeat("x", 400) + `"}`},
		}
		e.rich.nativeEnd = &providers.Error{Kind: providers.KindServerError, Message: "upstream sent an error event"}
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","stream":true}`)
		if len(r.events) != 3 || r.events[2] != `event: error
{"type":"error","sequence_number":2,"code":"upstream_error","message":"The upstream provider failed mid-stream: upstream sent an error event.","param":null}` {
			t.Errorf("events %q", r.events)
		}
		// The usage is unknown; the output estimate counts the deltas sent.
		if ev := e.sink.only(t); !ev.UsageEstimated || ev.Tokens.Output < 50 {
			t.Errorf("usage event %+v", ev)
		}
	})
	t.Run("a forwarded response.failed ends the stream", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.events = []namedData{
			{"response.created", `{"type":"response.created","sequence_number":0,"response":{}}`},
			{"response.failed", `{"type":"response.failed","sequence_number":1,"response":{"status":"failed"}}`},
		}
		e.rich.nativeEnd = &providers.Error{Kind: providers.KindServerError, Message: "upstream response failed (response.failed)"}
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","stream":true}`)
		// The client has the upstream's own failure; nothing follows it.
		if len(r.events) != 2 || !strings.HasPrefix(r.events[1], "event: response.failed\n") {
			t.Errorf("events %q", r.events)
		}
	})
	t.Run("only native can serve built-in tools", func(t *testing.T) {
		e := newRespEnv(t)
		r := e.do(EndpointResponses, `{"model":"duo","input":"Hi","tools":[{"type":"web_search"}]}`)
		if r.status != 400 || r.err.Code != "unsupported_parameter" || r.err.Param != "tools" || r.err.Type != "invalid_request_error" {
			t.Errorf("status %d, err %+v", r.status, r.err)
		}
		if len(e.cheap.calls)+len(e.rich.calls) != 0 {
			t.Error("an upstream was called")
		}
		e.rich.native = nativeJSON
		r = e.do(EndpointResponses, `{"model":"mix","input":"Hi","tools":[{"type":"web_search"}]}`)
		if r.status != 200 || r.info.Provider != "rich" || len(e.claude.calls) != 0 {
			t.Errorf("mix: status %d, info %+v", r.status, r.info)
		}
	})
	t.Run("falls back from native to the shim", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.nativeErr = &providers.Error{Kind: providers.KindServerError, Status: 503, Message: "upstream returned HTTP 503"}
		r := e.do(EndpointResponses, `{"model":"mix","input":"Hi","tools":[{"type":"function","name":"f"}]}`)
		if r.status != 200 || r.info.Provider != "claude" || r.info.Shim != "chat" || r.info.Attempts != 2 {
			t.Fatalf("status %d, info %+v, err %+v", r.status, r.info, r.err)
		}
		if len(e.rich.calls) != 1 || e.rich.calls[0].kind != "responses" || len(e.claude.calls) != 1 || e.claude.calls[0].kind != "chat" {
			t.Errorf("rich %+v, claude %+v", e.rich.calls, e.claude.calls)
		}
		if sdk := decodeSDK(t, r.body); sdk.OutputText() != "hello" {
			t.Errorf("body %s", r.body)
		}
		if ev := e.sink.only(t); ev.Attempts != 2 || ev.FallbackReason != "server_error" || ev.Provider != "claude" {
			t.Errorf("usage event %+v", ev)
		}
	})
}

func TestResponsesRefusals(t *testing.T) {
	for _, tc := range []struct{ name, body, param string }{
		{"previous_response_id", `{"model":"astra","input":"Hi","previous_response_id":"resp_1"}`, "previous_response_id"},
		{"conversation", `{"model":"astra","input":"Hi","conversation":"conv_1"}`, "conversation"},
		{"background", `{"model":"astra","input":"Hi","background":true}`, "background"},
		{"prompt", `{"model":"astra","input":"Hi","prompt":{"id":"pmpt_1"}}`, "prompt"},
		{"item_reference", `{"model":"astra","input":[{"type":"item_reference","id":"msg_1"}]}`, "input"},
		{"no input", `{"model":"astra"}`, "input"},
		{"malformed item", `{"model":"astra","input":[{"type":"function_call","call_id":"c"}]}`, "input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRespEnv(t)
			r := e.do(EndpointResponses, tc.body)
			if r.status != 400 || r.err.Param != tc.param || r.err.Type != "invalid_request_error" {
				t.Errorf("status %d, err %+v", r.status, r.err)
			}
			if len(e.rich.calls) != 0 {
				t.Error("the upstream was called")
			}
			if ev := e.sink.only(t); ev.Endpoint != EndpointResponses || ev.Status != 400 {
				t.Errorf("usage event %+v", ev)
			}
		})
	}
}

// A Responses request costs what the equivalent chat request costs, and
// is accounted, logged and measured under its own endpoint.
func TestResponsesAccounting(t *testing.T) {
	e := newRespEnv(t)
	e.cheap.body = toolChat
	chat := e.do(EndpointChatCompletions, `{"model":"duo","messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"function","function":{"name":"f"}}]}`)
	e.g.affinity.writes.wg.Wait() // the affinity record is written asynchronously
	resp := e.do(EndpointResponses, `{"model":"duo","input":"Weather?","tools":[{"type":"function","name":"f"}]}`)
	if chat.status != 200 || resp.status != 200 {
		t.Fatalf("statuses %d %d", chat.status, resp.status)
	}
	if chat.info.CostUSD == "" || chat.info.CostUSD != resp.info.CostUSD {
		t.Errorf("cost headers: chat %q, responses %q", chat.info.CostUSD, resp.info.CostUSD)
	}
	evs := e.sink.events()
	if len(evs) != 2 || evs[0].Endpoint != EndpointChatCompletions || evs[1].Endpoint != EndpointResponses ||
		evs[0].Cost.String() != evs[1].Cost.String() || evs[0].Tokens != evs[1].Tokens || evs[0].Deployment != evs[1].Deployment {
		t.Errorf("events %+v / %+v", evs[0], evs[1])
	}
	// The chat request cached the prefix (usage reported cached tokens),
	// and the Responses request, the same prefix translated, follows it.
	if evs[1].RouteReason != "prefix_affinity" {
		t.Errorf("route reason %q, want prefix_affinity", evs[1].RouteReason)
	}
	if n := testutil.CollectAndCount(e.g.metrics.overhead, "switchyard_overhead_duration_seconds"); n != 2 {
		t.Errorf("overhead series %d", n)
	}
}

// Routing reads the chat translation: prompt-cache affinity is looked up
// (promptCache), and capabilities apply.
func TestResponsesRouting(t *testing.T) {
	e := newRespEnv(t)
	r := e.do(EndpointResponses, `{"model":"plain","input":"Hi","tools":[{"type":"function","name":"f"}]}`)
	if r.status != 400 || r.err.Code != "no_eligible_model" || !strings.Contains(r.err.Message, "tools") {
		t.Errorf("status %d, err %+v", r.status, r.err)
	}
	r = e.do(EndpointResponses, `{"model":"embed","input":"Hi"}`)
	if r.status != 400 || r.err.Code != "model_not_supported" {
		t.Errorf("embedding model: status %d, err %+v", r.status, r.err)
	}
	r = e.do(EndpointResponses, `{"model":"sonnet","input":"Hi","text":{"format":{"type":"json_schema","name":"a","schema":{"type":"object"}}}}`)
	if r.status != 200 || r.info.Provider != "claude" {
		t.Errorf("json_schema on sonnet: status %d, info %+v", r.status, r.info)
	}
	if rf, _ := e.claude.calls[0].req.Chat.ResponseFormat(); rf.Type != "json_schema" {
		t.Errorf("claude got %+v", e.claude.calls[0].req.Chat)
	}
}

// The Responses capability view: a native deployment has the tool
// capabilities whatever its catalog list says (GPT-6 calls tools only
// through the Responses API); a shim deployment still needs them, and
// chat completions see the catalog list as is.
func TestResponsesCapabilityView(t *testing.T) {
	tools := `"tools":[{"type":"function","name":"f"}],"tool_choice":"required","parallel_tool_calls":true`
	t.Run("native deployment serves function tools", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.native = nativeJSON
		r := e.do(EndpointResponses, `{"model":"gpt6","input":"Hi",`+tools+`}`)
		if r.status != 200 || r.info.Provider != "rich" || r.info.Shim != "" || len(r.info.DroppedParams) != 0 {
			t.Fatalf("status %d, info %+v, err %+v", r.status, r.info, r.err)
		}
		if len(e.claude.calls) != 0 {
			t.Error("the shim deployment was called")
		}
	})
	t.Run("the shim deployment without tools is not planned", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.nativeErr = &providers.Error{Kind: providers.KindServerError, Status: 503, Message: "upstream returned HTTP 503"}
		r := e.do(EndpointResponses, `{"model":"gpt6","input":"Hi",`+tools+`}`)
		if r.status != 502 || r.info.Attempts != 1 || len(e.claude.calls) != 0 {
			t.Errorf("status %d, info %+v, claude calls %d", r.status, r.info, len(e.claude.calls))
		}
	})
	t.Run("chat completions keep the catalog list", func(t *testing.T) {
		e := newRespEnv(t)
		r := e.do(EndpointChatCompletions, `{"model":"gpt6","messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`)
		if r.status != 400 || r.err.Code != "no_eligible_model" {
			t.Errorf("status %d, err %+v", r.status, r.err)
		}
	})
	t.Run("other capabilities stay as the catalog says", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.native = nativeJSON
		// astra lacks json_schema: the view does not widen it.
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","text":{"format":{"type":"json_schema","name":"a","schema":{}}}}`)
		if r.status != 400 || r.err.Code != "no_eligible_model" {
			t.Errorf("status %d, err %+v", r.status, r.err)
		}
	})
}

// Criterion 7: policies, governance rules, budgets and retries apply to
// /v1/responses, on both paths.
func TestResponsesPoliciesBudgetsRetries(t *testing.T) {
	retrying := func(c *config.Config) {
		c.Routing = fastRouting()
		c.Routing.Fallback.RetriesPerDeployment = 1
		c.Routing.Fallback.RetryBudgetMin = 10
		c.Routing.Fallback.RetryBudgetRatio = 1
	}
	unavailable := &providers.Error{Kind: providers.KindServerError, Status: 503, Message: "upstream returned HTTP 503"}
	t.Run("a policy deny moves the request to the shim", func(t *testing.T) {
		e := newRespEnvWith(t, func(c *config.Config) {
			c.Policies = append(c.Policies, config.Policy{ID: "p", Deny: []string{"mix@rich"}})
			c.Tenants[0].Policy = "p"
		})
		r := e.do(EndpointResponses, `{"model":"mix","input":"Hi"}`)
		if r.status != 200 || r.info.Provider != "claude" || r.info.Shim != "chat" || len(e.rich.calls) != 0 {
			t.Errorf("status %d, info %+v", r.status, r.info)
		}
		// Only the denied native deployment could serve a built-in tool.
		r = e.do(EndpointResponses, `{"model":"mix","input":"Hi","tools":[{"type":"web_search"}]}`)
		if r.status != 400 || r.err.Code != "unsupported_parameter" || r.err.Param != "tools" {
			t.Errorf("built-in tool: status %d, err %+v", r.status, r.err)
		}
	})
	t.Run("a governance rule reads the translation", func(t *testing.T) {
		e := newRespEnvWith(t, func(c *config.Config) {
			c.Policies = append(c.Policies, config.Policy{ID: "p", Rules: []config.Rule{{
				Name: "tools-on-claude", Match: config.RuleMatch{HasTools: "true"}, Set: config.PolicyOverride{Deny: []string{"mix@rich"}},
			}}})
			c.Tenants[0].Policy = "p"
		})
		e.rich.native = nativeJSON
		r := e.do(EndpointResponses, `{"model":"mix","input":"Hi","tools":[{"type":"function","name":"f"}]}`)
		if r.status != 200 || r.info.Provider != "claude" {
			t.Errorf("with tools: status %d, info %+v", r.status, r.info)
		}
		if r = e.do(EndpointResponses, `{"model":"mix","input":"Hi"}`); r.status != 200 || r.info.Provider != "rich" {
			t.Errorf("without tools: status %d, info %+v", r.status, r.info)
		}
	})
	t.Run("an exhausted budget answers 429 before any upstream call", func(t *testing.T) {
		e := newRespEnvWith(t, func(c *config.Config) {
			c.Tenants[0].Budgets = []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: mustPrice(t, "0.000001")}}
		})
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi there, a prompt long enough to cost something"}`)
		if r.status != http.StatusTooManyRequests || r.err.Code != "budget_exceeded" || len(e.rich.calls) != 0 {
			t.Errorf("status %d, err %+v", r.status, r.err)
		}
	})
	t.Run("near the limit, the deployment that fits serves", func(t *testing.T) {
		e := newRespEnvWith(t, func(c *config.Config) {
			// Claude is preferred, but its estimate (500 output tokens at
			// 5/M) does not fit the budget; the native one (1/M) does.
			c.Policies = append(c.Policies, config.Policy{ID: "p", Prefer: []string{"mix@claude"}})
			c.Tenants[0].Policy = "p"
			c.Tenants[0].Budgets = []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: mustPrice(t, "0.001")}}
		})
		e.rich.native = nativeJSON
		r := e.do(EndpointResponses, `{"model":"mix","input":"Hi"}`)
		if r.status != 200 || r.info.Provider != "rich" || r.info.Shim != "" {
			t.Errorf("status %d, info %+v, err %+v", r.status, r.info, r.err)
		}
		ev := e.sink.only(t)
		if ev.Cost.String() != "0.00012" || ev.Endpoint != EndpointResponses {
			t.Errorf("ledger %+v", ev)
		}
	})
	t.Run("a native attempt is retried", func(t *testing.T) {
		e := newRespEnvWith(t, retrying)
		e.rich.native, e.rich.nativeErr, e.rich.failFirst = nativeJSON, unavailable, 1
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi"}`)
		if r.status != 200 || r.info.Attempts != 2 || len(e.rich.calls) != 2 || r.body != nativeJSON {
			t.Errorf("status %d, info %+v, calls %d", r.status, r.info, len(e.rich.calls))
		}
	})
	t.Run("a native stream is retried, and starts at sequence 0", func(t *testing.T) {
		e := newRespEnvWith(t, retrying)
		e.rich.nativeErr, e.rich.failFirst = unavailable, 1
		e.rich.events = []namedData{{"response.created", `{"type":"response.created","sequence_number":0,"response":{}}`}, {"response.completed", `{"type":"response.completed","sequence_number":1,"response":` + nativeJSON + `}`}}
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","stream":true}`)
		if r.status != 200 || r.info.Attempts != 2 || len(r.events) != 2 || !strings.Contains(r.events[0], `"sequence_number":0`) {
			t.Errorf("status %d, info %+v, events %q", r.status, r.info, r.events)
		}
	})
	t.Run("a shim attempt is retried, JSON and stream", func(t *testing.T) {
		for _, stream := range []bool{false, true} {
			e := newRespEnvWith(t, retrying)
			e.cheap.chatErr, e.cheap.failFirst = unavailable, 1
			body := `{"model":"duo@cheap","input":"Hi"}`
			if stream {
				body = `{"model":"duo@cheap","input":"Hi","stream":true}`
			}
			r := e.do(EndpointResponses, body)
			if r.status != 200 || r.info.Attempts != 2 || r.info.Shim != "chat" {
				t.Fatalf("stream %v: status %d, info %+v", stream, r.status, r.info)
			}
			if stream {
				evs := parseEvents(t, r.events)
				checkSequence(t, evs)
			} else if decodeSDK(t, r.body).OutputText() != "hello" {
				t.Errorf("body %s", r.body)
			}
		}
	})
}

// The estimate covers what native may send: a 2 MB file is refused by a
// context window it exceeds, while kilobytes of replayed encrypted
// reasoning do not inflate a turn. Image parts need vision on any path.
func TestResponsesEstimate(t *testing.T) {
	e := newRespEnvWith(t, func(c *config.Config) {
		for i := range c.Models {
			if c.Models[i].ID == "astra" {
				c.Models[i].ContextWindow = 100000
			}
		}
	})
	e.rich.native = nativeJSON
	big := strings.Repeat("A", 2<<20)
	r := e.do(EndpointResponses, `{"model":"astra","input":[{"role":"user","content":[{"type":"input_text","text":"Summarize."},{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,`+big+`"}]}]}`)
	// Only native can take input_file, so the 400 is the shim's refusal;
	// what matters is that the native deployment was not called.
	if r.status != 400 || len(e.rich.calls) != 0 {
		t.Errorf("2 MB file: status %d, err %+v, calls %d", r.status, r.err, len(e.rich.calls))
	}
	if r = e.do(EndpointResponses, `{"model":"astra","input":[{"role":"user","content":[{"type":"input_file","filename":"a.txt","file_data":"data:text/plain;base64,QQ=="}]}]}`); r.status != 200 || len(e.rich.calls) != 1 {
		t.Errorf("small file: status %d, err %+v", r.status, r.err)
	}
	r = e.do(EndpointResponses, `{"model":"astra","input":[{"role":"user","content":"Q"},{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"`+strings.Repeat("e", 1<<20)+`"},{"role":"user","content":"Again"}]}`)
	if r.status != 200 {
		t.Errorf("replayed reasoning: status %d, err %+v", r.status, r.err)
	}
	// astra lacks vision: a file_id image (native only) is not planned.
	r = e.do(EndpointResponses, `{"model":"astra","input":[{"role":"user","content":[{"type":"input_image","file_id":"file_1"}]}]}`)
	if r.status != 400 || len(e.rich.calls) != 2 {
		t.Errorf("file_id image: status %d, err %+v, calls %d", r.status, r.err, len(e.rich.calls))
	}
}

// The explain endpoint takes a Responses body and routes it as
// /v1/responses does, with the capability view's note.
func TestResponsesExplain(t *testing.T) {
	e := newRespEnv(t)
	body := `{"model":"gpt6","input":"Weather?","tools":[{"type":"function","name":"f"}]}`
	data, err := e.g.ExplainRequest(context.Background(), "t1", "k1", http.Header{}, []byte(body))
	if err != nil {
		t.Fatalf("explain: %+v", err)
	}
	var exp struct {
		Candidates []struct {
			Deployment string
			Eligible   bool
			ExcludedBy string `json:"excluded_by"`
			Notes      []string
		}
	}
	if jerr := json.Unmarshal(data, &exp); jerr != nil {
		t.Fatal(jerr)
	}
	found := false
	for _, c := range exp.Candidates {
		switch c.Deployment {
		case "gpt6@rich":
			found = c.Eligible && slices.Contains(c.Notes, "capabilities from the native Responses API: tools")
		case "gpt6@claude":
			if c.Eligible || !strings.Contains(c.ExcludedBy, "tools") {
				t.Errorf("gpt6@claude %+v", c)
			}
		}
	}
	if !found {
		t.Errorf("explanation %s", data)
	}
	// The chat equivalent still explains as no_eligible_model.
	_, cerr := e.g.ExplainRequest(context.Background(), "t1", "k1", http.Header{}, []byte(`{"model":"gpt6","messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"function","function":{"name":"f"}}]}`))
	if cerr == nil || cerr.Code != "no_eligible_model" {
		t.Errorf("chat explain: %+v", cerr)
	}
	if _, rerr := e.g.ExplainRequest(context.Background(), "t1", "k1", http.Header{}, []byte(`{"model":"gpt6","input":"Hi","previous_response_id":"resp_1"}`)); rerr == nil || rerr.Param != "previous_response_id" {
		t.Errorf("stateless explain: %+v", rerr)
	}
}

func TestResponsesShimStreamMore(t *testing.T) {
	t.Run("incomplete", func(t *testing.T) {
		for _, tc := range []struct{ finish, reason string }{{"length", "max_output_tokens"}, {"content_filter", "content_filter"}} {
			e := newRespEnv(t)
			e.cheap.chunks = []string{
				`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"}}]}`,
				`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"` + tc.finish + `"}]}`,
				`{"id":"c","created":9,"model":"up","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
			}
			r := e.do(EndpointResponses, `{"model":"duo","input":"Hi","stream":true,"max_output_tokens":2}`)
			evs := parseEvents(t, r.events)
			checkSequence(t, evs)
			if last := evs[len(evs)-1]; last.name != eventIncomplete {
				t.Fatalf("%s: last event %s", tc.finish, last.name)
			}
			acc := accumulate(t, evs)
			if acc.Status != "incomplete" || acc.IncompleteDetails.Reason != tc.reason || acc.Output[0].Status != "incomplete" {
				t.Errorf("%s: %s", tc.finish, acc.RawJSON())
			}
		}
	})
	t.Run("text after a tool call is a new message after it", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = []string{
			`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"role":"assistant","content":"Let me check."}}]}`,
			`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
			`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
			`{"id":"c","created":9,"model":"up","choices":[{"index":0,"delta":{"content":" More."},"finish_reason":"tool_calls"}]}`,
			`{"id":"c","created":9,"model":"up","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		}
		r := e.do(EndpointResponses, `{"model":"duo","input":"Hi","stream":true,"tools":[{"type":"function","name":"f"}]}`)
		evs := parseEvents(t, r.events)
		checkSequence(t, evs)
		acc := accumulate(t, evs)
		if len(acc.Output) != 3 || acc.Output[0].Type != "message" || acc.Output[1].Type != "function_call" || acc.Output[2].Type != "message" ||
			acc.Output[0].Content[0].Text != "Let me check." || acc.Output[2].Content[0].Text != " More." {
			t.Errorf("output %s", acc.RawJSON())
		}
	})
	t.Run("the deltas rebuild the final output", func(t *testing.T) {
		e := newRespEnv(t)
		e.cheap.chunks = toolChunks
		r := e.do(EndpointResponses, `{"model":"duo","input":"Weather?","stream":true,"tools":[{"type":"function","name":"f"},{"type":"function","name":"g"}]}`)
		evs := parseEvents(t, r.events)
		built := map[string]string{}
		for _, ev := range evs {
			if ev.name == eventTextDelta || ev.name == eventArgumentsDelta {
				built[ev.data["item_id"].(string)] += ev.data["delta"].(string)
			}
		}
		final := decodeSDK(t, mustField(t, evs[len(evs)-1].raw, "response"))
		for _, it := range final.Output {
			want := it.Arguments.OfString
			if it.Type == "message" {
				want = it.Content[0].Text
			}
			if built[it.ID] != want {
				t.Errorf("item %s: deltas %q, final %q", it.ID, built[it.ID], want)
			}
		}
		if len(built) != 2 {
			t.Errorf("deltas for %d items", len(built))
		}
	})
}

func TestResponsesNativeMore(t *testing.T) {
	t.Run("the upstream's error event is relayed", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.events = []namedData{{"response.created", `{"type":"response.created","sequence_number":0,"response":{}}`}}
		upstream := `{"type":"error","code":"rate_limit_exceeded","message":"Slow down.","param":null,"sequence_number":1}`
		e.rich.nativeEnd = &providers.Error{Kind: providers.KindServerError, Message: "upstream sent an error event", Event: []byte(upstream)}
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi","stream":true}`)
		if len(r.events) != 2 || r.events[1] != "event: error\n"+upstream {
			t.Errorf("events %q", r.events)
		}
	})
	t.Run("a JSON answer without usage is estimated", func(t *testing.T) {
		e := newRespEnv(t)
		e.rich.native = `{"id":"resp_up","object":"response","status":"completed","model":"astra-up","output":[{"type":"message","content":[{"type":"output_text","text":"` + strings.Repeat("x", 400) + `"}]}]}`
		r := e.do(EndpointResponses, `{"model":"astra","input":"Hi"}`)
		ev := e.sink.only(t)
		if r.status != 200 || ev.UsageKnown || !ev.UsageEstimated || ev.Tokens.Output < 50 {
			t.Errorf("status %d, usage event %+v", r.status, ev)
		}
	})
}

// Client cache_control markers survive the shim translation: on a message
// item (message level), on content parts, and on function_call_output
// parts (the tool message keeps text parts with their markers).
func TestResponsesShimCacheControl(t *testing.T) {
	e := newRespEnv(t)
	body := `{"model":"sonnet","input":[` +
		`{"role":"user","content":"Long context","cache_control":{"type":"ephemeral"}},` +
		`{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"result","cache_control":{"type":"ephemeral"}}]}]}`
	if r := e.do(EndpointResponses, body); r.status != 200 {
		t.Fatalf("status %d, err %+v", r.status, r.err)
	}
	raw, _ := e.claude.calls[0].req.Chat.Field("messages")
	want := `[{"role":"user","content":"Long context","cache_control":{"type":"ephemeral"}},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}}],"tool_call_id":"c"}]`
	if string(raw) != want {
		t.Errorf("messages\n got %s\nwant %s", raw, want)
	}
}
