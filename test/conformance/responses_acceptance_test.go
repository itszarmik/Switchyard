package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"

	"switchyard/test/conformance/harness"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakegemini"
	"switchyard/test/fakeupstream"
)

// The P13 acceptance cases: the official openai-go Responses client
// through the gateway binary, against an OpenAI-native deployment
// (fakeupstream's /v1/responses), an Anthropic one and a Gemini one (the
// chat shim): a text answer, structured output and a two-turn
// function-calling loop, each with and without streaming (the SDK's
// accumulator); then the stateless refusals, a native-to-shim fallback,
// and the endpoint in logs and metrics.

// responsesEnv is a gateway in front of the three fakes.
type responsesEnv struct {
	g      *harness.Gateway
	key    string
	openai *fakeupstream.Server
	claude *fakeanthropic.Server
	gemini *fakegemini.Server
	client openai.Client
}

func startResponses(t *testing.T) *responsesEnv {
	t.Helper()
	e := &responsesEnv{
		openai: fakeupstream.New(fakeupstream.Options{APIKey: providerKey}),
		claude: fakeanthropic.New(fakeanthropic.Options{APIKey: providerKey}),
		gemini: fakegemini.New(fakegemini.Options{APIKey: providerKey}),
	}
	t.Cleanup(e.openai.Close)
	t.Cleanup(e.claude.Close)
	t.Cleanup(e.gemini.Close)
	key, hash, err := harness.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e.key = key
	cfg := fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 5s}
logging: {level: info, format: json}
providers:
  - {id: openai, type: openai, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: claude, type: anthropic, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: gemini, type: gemini, base_url: %q, api_key: "${PROVIDER_KEY}"}
models:
  - id: native
    capabilities: [streaming, stream_usage, tools, parallel_tools, json_mode, json_schema, responses]
    deployments:
      - {provider: openai, upstream_model: native-up, pricing: {input: "1", output: "2"}}
  - id: claude
    capabilities: [streaming, stream_usage, tools, parallel_tools, json_mode, json_schema]
    deployments:
      - {provider: claude, upstream_model: claude-up, pricing: {input: "3", output: "15"}}
  - id: gemini
    capabilities: [streaming, stream_usage, tools, parallel_tools, forced_tools, json_mode, json_schema]
    deployments:
      - {provider: gemini, upstream_model: gemini-up, pricing: {input: "2", output: "10"}}
  # Native first (cheaper), Claude through the shim as the fallback.
  - id: fallback
    capabilities: [streaming, stream_usage, tools]
    deployments:
      - provider: openai
        upstream_model: fallback-native
        capabilities: [streaming, stream_usage, tools, responses]
        pricing: {input: "1", output: "1"}
      - {provider: claude, upstream_model: fallback-claude, pricing: {input: "5", output: "5"}}
  # The shipped GPT-6 capabilities (no tools, responses), and a cheaper
  # Claude deployment that has no tools either: only the native one can
  # take a function-tools Responses request.
  - id: gpt6
    capabilities: [streaming, stream_usage, vision, json_mode, json_schema, responses, prompt_caching]
    deployments:
      - {provider: openai, upstream_model: gpt6-up, pricing: {input: "2", output: "10"}}
      - {provider: claude, upstream_model: gpt6-claude, pricing: {input: "1", output: "1"}}
# One retry per deployment, fast, and no breaker: the fakes fail on
# purpose in several cases.
routing:
  fallback: {retries_per_deployment: 1, backoff_base: 1ms, backoff_max: 2ms, retry_budget_min: 1000}
  breaker: {consecutive_failures: 1000000, min_requests: 1000000}
tenants:
  - {id: %s, keys: [{id: %s, hash: %q}]}
`, e.openai.BaseURL(), e.claude.BaseURL(), e.gemini.BaseURL(), harness.TenantID, harness.KeyID, hash)
	e.g = harness.RunYAML(t, []byte(cfg), harness.RunOptions{Race: raceEnabled, Env: []string{"PROVIDER_KEY=" + providerKey}})
	e.client = openai.NewClient(option.WithBaseURL(e.g.PublicURL+"/v1/"), option.WithAPIKey(key), option.WithMaxRetries(0))
	return e
}

func (e *responsesEnv) reset() {
	e.openai.Reset()
	e.claude.Reset()
	e.gemini.Reset()
}

// create sends params, as JSON or as a stream accumulated by the SDK's
// accumulator, and returns the response.
func (e *responsesEnv) create(t *testing.T, params responses.ResponseNewParams, stream bool) *responses.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if !stream {
		var raw *http.Response
		r, err := e.client.Responses.New(ctx, params, option.WithResponseInto(&raw))
		if err != nil {
			t.Fatalf("Responses.New: %v", err)
		}
		e.checkShimHeader(t, params.Model, raw.Header)
		return r
	}
	s := e.client.Responses.NewStreaming(ctx, params)
	defer s.Close()
	var acc responses.ResponseAccumulator
	last := int64(-1)
	// built rebuilds each item's text and arguments from the deltas
	// themselves, to check against the final output: the accumulator
	// returns the terminal event's output as is.
	built := map[string]string{}
	for s.Next() {
		ev := s.Current()
		switch ev.Type {
		case "response.output_text.delta", "response.function_call_arguments.delta":
			built[ev.ItemID] += ev.Delta
		}
		if ev.SequenceNumber <= last {
			t.Errorf("sequence_number %d after %d", ev.SequenceNumber, last)
		}
		last = ev.SequenceNumber
		var u responses.ResponsesServerEventUnion
		if err := json.Unmarshal([]byte(ev.RawJSON()), &u); err != nil {
			t.Fatalf("event %s: %v", ev.Type, err)
		}
		if err := acc.AddEvent(u); err != nil {
			t.Fatalf("accumulator rejected %s: %v", ev.Type, err)
		}
	}
	if err := s.Err(); err != nil {
		t.Fatalf("stream: %v", err)
	}
	r, err := acc.ReconstructedResponse()
	if err != nil {
		t.Fatalf("accumulator: %v (snapshot %+v)", err, acc.Snapshot())
	}
	for _, it := range r.Output {
		want := it.Arguments.OfString
		if it.Type == "message" {
			want = ""
			for _, c := range it.Content {
				want += c.Text
			}
		}
		if built[it.ID] != want {
			t.Errorf("item %s: the deltas give %q, the final output %q", it.ID, built[it.ID], want)
		}
	}
	return r
}

// checkShimHeader checks X-Switchyard-Shim: chat on the shim models only.
func (e *responsesEnv) checkShimHeader(t *testing.T, model string, h http.Header) {
	t.Helper()
	want := "chat"
	if model == "native" || model == "gpt6" {
		want = ""
	}
	if got := h.Get("X-Switchyard-Shim"); got != want {
		t.Errorf("%s: X-Switchyard-Shim %q, want %q", model, got, want)
	}
}

// upstreamPaths returns the paths each fake was sent since the last reset.
func (e *responsesEnv) upstream(model string) []fakeupstream.Request {
	switch model {
	case "claude":
		return e.claude.Requests()
	case "gemini":
		return e.gemini.Requests()
	}
	return e.openai.Requests()
}

var responsesWeatherTool = responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
	Name:        "get_weather",
	Description: openai.String("Get the weather for a location."),
	Parameters: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"location": map[string]any{"type": "string"},
			"unit":     map[string]any{"type": "string", "enum": []string{"celsius", "fahrenheit"}},
		},
		"required":             []string{"location", "unit"},
		"additionalProperties": false,
	},
	Strict: openai.Bool(true),
}}

func TestAcceptanceResponses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the gateway; skipped with -short")
	}
	e := startResponses(t)
	for _, model := range []string{"native", "claude", "gemini", "gpt6"} {
		for _, stream := range []bool{false, true} {
			name := model
			if stream {
				name += "/stream"
			}
			t.Run(name+"/text", func(t *testing.T) {
				if model == "gpt6" {
					t.Skip("without tools the cheaper Claude deployment serves gpt6 (see capability view)")
				}
				e.reset()
				r := e.create(t, responses.ResponseNewParams{
					Model:        model,
					Instructions: openai.String("Answer in one sentence."),
					Input:        responses.ResponseNewParamsInputUnion{OfString: openai.String("Say something")},
					Store:        openai.Bool(false),
				}, stream)
				if r.Status != "completed" || r.OutputText() != fakeupstream.Text || r.Usage.InputTokens <= 0 || r.Usage.OutputTokens <= 0 {
					t.Errorf("response %s", r.RawJSON())
				}
				reqs := e.upstream(model)
				if len(reqs) != 1 {
					t.Fatalf("upstream requests %d", len(reqs))
				}
				if model == "native" && (reqs[0].Path != "/v1/responses" || !strings.Contains(string(reqs[0].Body), `"store":false`)) {
					t.Errorf("native request %s %s", reqs[0].Path, reqs[0].Body)
				}
			})
			t.Run(name+"/structured output", func(t *testing.T) {
				if model == "gpt6" {
					t.Skip("without tools the cheaper Claude deployment serves gpt6 (see capability view)")
				}
				e.reset()
				r := e.create(t, responses.ResponseNewParams{
					Model: model,
					Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Capital of France?")},
					Text: responses.ResponseTextConfigParam{Format: responses.ResponseFormatTextConfigUnionParam{
						OfJSONSchema: &responses.ResponseFormatTextJSONSchemaConfigParam{
							Name: "answer",
							Schema: map[string]any{
								"type": "object",
								"properties": map[string]any{
									"answer":     map[string]any{"type": "string"},
									"confidence": map[string]any{"type": "number"},
								},
								"required":             []string{"answer", "confidence"},
								"additionalProperties": false,
							},
							Strict: openai.Bool(true),
						},
					}},
				}, stream)
				var got struct {
					Answer     string
					Confidence float64
				}
				if err := json.Unmarshal([]byte(r.OutputText()), &got); err != nil || got.Answer != "Paris" {
					t.Errorf("structured output %q: %v", r.OutputText(), err)
				}
			})
			t.Run(name+"/function calling", func(t *testing.T) {
				e.reset()
				user := responses.ResponseInputItemParamOfMessage("What's the weather in Paris?", responses.EasyInputMessageRoleUser)
				first := e.create(t, responses.ResponseNewParams{
					Model: model,
					Input: responses.ResponseNewParamsInputUnion{OfInputItemList: responses.ResponseInputParam{user}},
					Tools: []responses.ToolUnionParam{responsesWeatherTool},
				}, stream)
				var calls []responses.ResponseFunctionToolCall
				input := responses.ResponseInputParam{user}
				for _, item := range first.Output {
					switch item.Type {
					case "function_call":
						fc := item.AsFunctionCall()
						calls = append(calls, fc)
						p := fc.ToParam()
						input = append(input, responses.ResponseInputItemUnionParam{OfFunctionCall: &p})
					case "message":
						p := item.AsMessage().ToParam()
						input = append(input, responses.ResponseInputItemUnionParam{OfOutputMessage: &p})
					}
				}
				if len(calls) != 1 || calls[0].Name != "get_weather" || calls[0].CallID == "" || !json.Valid([]byte(calls[0].Arguments)) {
					t.Fatalf("first turn %s", first.RawJSON())
				}
				for _, c := range calls {
					out := responses.ResponseInputItemParamOfFunctionCallOutput(`{"temperature":21}`)
					out.OfFunctionCallOutput.CallID = openai.String(c.CallID)
					input = append(input, out)
				}
				second := e.create(t, responses.ResponseNewParams{
					Model:      model,
					Input:      responses.ResponseNewParamsInputUnion{OfInputItemList: input},
					Tools:      []responses.ToolUnionParam{responsesWeatherTool},
					ToolChoice: responses.ResponseNewParamsToolChoiceUnion{OfToolChoiceMode: openai.Opt(responses.ToolChoiceOptionsNone)},
				}, stream)
				if second.OutputText() != fakeupstream.Text {
					t.Errorf("second turn %s", second.RawJSON())
				}
				reqs := e.upstream(model)
				if len(reqs) != 2 {
					t.Fatalf("upstream requests %d", len(reqs))
				}
				// The second turn carried the call back upstream: its id as is
				// natively and on Anthropic; on Gemini, the gm1_ call id
				// decodes into the call's own id and its thought signature,
				// which the fake checks it issued.
				body := string(reqs[1].Body)
				if model == "gpt6" && (reqs[0].Path != "/v1/responses" || reqs[1].Path != "/v1/responses" || len(e.claude.Requests()) != 0) {
					t.Errorf("gpt6 was not served natively: paths %s %s, claude requests %d", reqs[0].Path, reqs[1].Path, len(e.claude.Requests()))
				}
				switch {
				case model == "gemini":
					if !strings.HasPrefix(calls[0].CallID, "gm1_") || !strings.Contains(body, `"functionResponse"`) || !strings.Contains(body, `"thoughtSignature"`) {
						t.Errorf("gemini call id %s, second request %s", calls[0].CallID, body)
					}
				case !strings.Contains(body, calls[0].CallID):
					t.Errorf("second upstream request lacks the call id %s: %s", calls[0].CallID, body)
				}
			})
		}
	}
	t.Run("capability view", func(t *testing.T) {
		// Chat completions see GPT-6's catalog list as is: no tools.
		e.reset()
		r := e.postJSON(t, "/v1/chat/completions", `{"model":"gpt6","messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}]}`)
		if r.status != http.StatusBadRequest || !strings.Contains(r.body, "no_eligible_model") {
			t.Errorf("chat with tools on gpt6: %d %s", r.status, r.body)
		}
		// The native deployment fails, and its retry too; the only other
		// one is a shim candidate without tools, which is not planned.
		e.openai.Script(fakeupstream.Behavior{Status: http.StatusServiceUnavailable})
		defer e.openai.Script(fakeupstream.Behavior{})
		r = e.postJSON(t, "/v1/responses", `{"model":"gpt6","input":"Weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`)
		if r.status != http.StatusBadGateway || r.header.Get("X-Switchyard-Attempts") != "2" || len(e.claude.Requests()) != 0 {
			t.Errorf("fallback: %d %v %s, claude requests %d", r.status, r.header, r.body, len(e.claude.Requests()))
		}
		// Without tools, the cheaper Claude deployment serves through the
		// shim, as before.
		e.openai.Script(fakeupstream.Behavior{})
		r = e.postJSON(t, "/v1/responses", `{"model":"gpt6","input":"Hi"}`)
		if r.status != http.StatusOK || r.header.Get("X-Switchyard-Provider") != "claude" || r.header.Get("X-Switchyard-Shim") != "chat" {
			t.Errorf("no tools: %d %v", r.status, r.header)
		}
	})
	t.Run("cache_control markers", func(t *testing.T) {
		body := `,"input":[{"role":"user","content":"` + strings.Repeat("Long context. ", 50) + `","cache_control":{"type":"ephemeral"}},` +
			`{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"21C","cache_control":{"type":"ephemeral"}}]}],` +
			`"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}],"tool_choice":"none"}`
		// Claude, through the shim, receives both markers.
		e.reset()
		if r := e.postJSON(t, "/v1/responses", `{"model":"claude"`+body); r.status != http.StatusOK {
			t.Fatalf("claude: %d %s", r.status, r.body)
		}
		if reqs := e.claude.Requests(); len(reqs) != 1 || strings.Count(string(reqs[0].Body), `"cache_control"`) < 2 {
			t.Errorf("claude request %s", reqs[0].Body)
		}
		// OpenAI, natively, receives none.
		e.reset()
		if r := e.postJSON(t, "/v1/responses", `{"model":"native"`+body); r.status != http.StatusOK {
			t.Fatalf("native: %d %s", r.status, r.body)
		}
		if reqs := e.openai.Requests(); len(reqs) != 1 || strings.Contains(string(reqs[0].Body), "cache_control") {
			t.Errorf("native request %s", reqs[0].Body)
		}
	})
	t.Run("named events on the wire", func(t *testing.T) {
		for _, model := range []string{"native", "claude"} {
			e.reset()
			names, raw := e.rawStream(t, fmt.Sprintf(`{"model":%q,"input":"Hi","stream":true}`, model))
			if names[0] != "response.created" || names[len(names)-1] != "response.completed" || strings.Contains(raw, "[DONE]") {
				t.Errorf("%s: events %v", model, names)
			}
		}
	})
	t.Run("stateless refusals", func(t *testing.T) {
		e.reset()
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		_, err := e.client.Responses.New(ctx, responses.ResponseNewParams{
			Model:              "claude",
			Input:              responses.ResponseNewParamsInputUnion{OfString: openai.String("Hi")},
			PreviousResponseID: openai.String("resp_123"),
		})
		var apiErr *openai.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Param != "previous_response_id" || apiErr.Code != "unsupported_parameter" {
			t.Errorf("previous_response_id: %v", err)
		}
		_, err = e.client.Responses.Get(ctx, "resp_123", responses.ResponseGetParams{})
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "unsupported_endpoint" {
			t.Errorf("retrieve: %v", err)
		}
		// Like every /v1 route, the stateless routes need a key.
		resp, err := http.Get(e.g.PublicURL + "/v1/responses/resp_123")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("retrieve without a key: %d", resp.StatusCode)
		}
		_, err = e.client.Responses.New(ctx, responses.ResponseNewParams{
			Model: "claude",
			Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Hi")},
			Tools: []responses.ToolUnionParam{{OfWebSearch: &responses.WebSearchToolParam{Type: responses.WebSearchToolTypeWebSearch}}},
		})
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Param != "tools" || apiErr.Code != "unsupported_parameter" {
			t.Errorf("web_search on the shim: %v", err)
		}
		if n := len(e.claude.Requests()) + len(e.openai.Requests()); n != 0 {
			t.Errorf("%d upstream requests", n)
		}
	})
	t.Run("native-to-shim fallback", func(t *testing.T) {
		e.reset()
		e.openai.Script(fakeupstream.Behavior{Status: http.StatusServiceUnavailable})
		defer e.openai.Script(fakeupstream.Behavior{})
		var raw *http.Response
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		r, err := e.client.Responses.New(ctx, responses.ResponseNewParams{
			Model: "fallback",
			Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Hi")},
		}, option.WithResponseInto(&raw))
		if err != nil {
			t.Fatal(err)
		}
		if r.OutputText() != fakeupstream.Text || raw.Header.Get("X-Switchyard-Provider") != "claude" ||
			raw.Header.Get("X-Switchyard-Shim") != "chat" || raw.Header.Get("X-Switchyard-Attempts") != "3" {
			t.Errorf("headers %v, body %s", raw.Header, r.RawJSON())
		}
		if reqs := e.openai.Requests(); len(reqs) != 2 || reqs[0].Path != "/v1/responses" {
			t.Errorf("openai requests %+v", reqs)
		}
	})
	t.Run("native retry", func(t *testing.T) {
		// One 503, then the retry on the same native deployment serves.
		for _, stream := range []bool{false, true} {
			e.reset()
			e.openai.Sequence(fakeupstream.Behavior{Status: http.StatusServiceUnavailable})
			r := e.create(t, responses.ResponseNewParams{Model: "native", Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Hi")}}, stream)
			if r.OutputText() != fakeupstream.Text {
				t.Errorf("stream %v: %s", stream, r.RawJSON())
			}
			if reqs := e.openai.Requests(); len(reqs) != 2 {
				t.Errorf("stream %v: %d upstream requests", stream, len(reqs))
			}
		}
	})
	t.Run("logs and metrics carry the endpoint", func(t *testing.T) {
		found := false
		for _, line := range e.g.Logs() {
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil && m["path"] == "/v1/responses" && m["status"] == float64(200) {
				found = true
				if m["deployment"] == nil || m["cost_usd"] == nil || m["prompt_tokens"] == nil {
					t.Errorf("request line %s", line)
				}
				break
			}
		}
		if !found {
			t.Error("no access-log line for /v1/responses")
		}
		resp, err := http.Get(e.g.AdminURL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		for _, want := range []string{`switchyard_requests_total{endpoint="/v1/responses",status_class="2xx"}`, `switchyard_overhead_duration_seconds_count{endpoint="/v1/responses"}`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("metrics lack %s", want)
			}
		}
	})
}

// rawStream posts body to /v1/responses and returns the event names it
// streamed, checking that each event's name is its data's type.
func (e *responsesEnv) rawStream(t *testing.T, body string) ([]string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.g.PublicURL+"/v1/responses", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var names []string
	var all strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	name := ""
	for sc.Scan() {
		line := sc.Text()
		all.WriteString(line + "\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var d struct{ Type string }
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d) != nil || d.Type != name {
				t.Errorf("event %q has data %s", name, line)
			}
			names = append(names, name)
			name = ""
		}
	}
	if len(names) == 0 {
		t.Fatalf("no events: %s", all.String())
	}
	return names, all.String()
}

type jsonReply struct {
	status int
	header http.Header
	body   string
}

// postJSON posts body to path with the client key.
func (e *responsesEnv) postJSON(t *testing.T, path, body string) jsonReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.g.PublicURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return jsonReply{status: resp.StatusCode, header: resp.Header, body: string(b)}
}
