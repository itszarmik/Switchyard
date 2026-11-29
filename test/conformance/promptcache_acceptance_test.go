package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"switchyard/test/conformance/harness"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakeupstream"
)

// The P12 acceptance cases (docs/PLAN.md) that run through the binary:
// a conversation that stays on the deployment holding its prefix, with
// the ledger pricing the cached tokens at cached_input (criterion 1); a
// warm pricier model kept over a cold cheaper one exactly when the
// cache-aware estimate says so (criterion 2); and affinity shared by two
// replicas through Redis, with a Redis failure served as a counted miss
// (criterion 6). The fakes simulate the providers' prompt caches.

// pcEnv is a gateway, or two sharing storage, in front of two fake
// Messages APIs (an1, an2) with the cache simulation on and an
// OpenAI-wire fake (oa).
type pcEnv struct {
	gws      []*harness.Gateway
	key      string
	an1, an2 *fakeanthropic.Server
	oa       *fakeupstream.Server
	http     *http.Client
}

// startPC starts replicas gateways with the models, policy (the default
// policy's extra fields) and extra top-level sections given. In the YAML,
// AN1, AN2 and OA stand for the fakes' base URLs.
func startPC(t *testing.T, replicas int, models, policy, extra string) *pcEnv {
	t.Helper()
	e := &pcEnv{
		an1:  fakeanthropic.New(fakeanthropic.Options{APIKey: providerKey, Cache: &fakeanthropic.CacheOptions{}}),
		an2:  fakeanthropic.New(fakeanthropic.Options{APIKey: providerKey, Cache: &fakeanthropic.CacheOptions{}}),
		oa:   fakeupstream.New(fakeupstream.Options{APIKey: providerKey}),
		http: &http.Client{Timeout: callTimeout},
	}
	t.Cleanup(e.an1.Close)
	t.Cleanup(e.an2.Close)
	t.Cleanup(e.oa.Close)
	key, hash, err := harness.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e.key = key
	models = strings.NewReplacer("AN1", e.an1.BaseURL(), "AN2", e.an2.BaseURL(), "OA", e.oa.BaseURL()).Replace(models)
	cfg := fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 5s}
logging: {level: info, format: json}
providers:
  - {id: an1, type: anthropic, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: an2, type: anthropic, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: oa, type: openai, base_url: %q, api_key: "${PROVIDER_KEY}"}
%s
policies:
  - id: default
%s
tenants:
  - id: t1
    keys: [{id: k1, hash: %q}]
%s
`, e.an1.BaseURL(), e.an2.BaseURL(), e.oa.BaseURL(), models, policy, hash, extra)
	for range replicas {
		e.gws = append(e.gws, harness.RunYAML(t, []byte(cfg), harness.RunOptions{Race: raceEnabled, Env: []string{"PROVIDER_KEY=" + providerKey}}))
	}
	return e
}

// pcReply is one gateway response.
type pcReply struct {
	status int
	header http.Header
	body   []byte
}

// usage returns the reply's usage.
func (r pcReply) usage(t *testing.T) (prompt, completion, cached, written int64) {
	t.Helper()
	var c struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			Details          struct {
				Cached  int64 `json:"cached_tokens"`
				Written int64 `json:"cache_write_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(r.body, &c); err != nil {
		t.Fatalf("response %s: %v", r.body, err)
	}
	return c.Usage.PromptTokens, c.Usage.CompletionTokens, c.Usage.Details.Cached, c.Usage.Details.Written
}

// post sends body to path on replica i.
func (e *pcEnv) post(t *testing.T, i int, path, body string) pcReply {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.gws[i].PublicURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return pcReply{status: resp.StatusCode, header: resp.Header, body: b}
}

// chat sends a chat completion to replica i and fails on anything but 200.
func (e *pcEnv) chat(t *testing.T, i int, body string) pcReply {
	t.Helper()
	r := e.post(t, i, "/v1/chat/completions", body)
	if r.status != http.StatusOK {
		t.Fatalf("chat on replica %d: %d %s", i, r.status, r.body)
	}
	return r
}

// metric sums the samples of name on replica i whose labels include all
// of labels.
func (e *pcEnv) metric(t *testing.T, i int, name string, labels ...string) float64 {
	t.Helper()
	resp, err := e.http.Get(e.gws[i].AdminURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sum float64
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		ok := true
		for _, l := range labels {
			ok = ok && strings.Contains(line, l)
		}
		if f := strings.Fields(line); ok && len(f) == 2 {
			v, _ := strconv.ParseFloat(f[1], 64)
			sum += v
		}
	}
	return sum
}

// waitRecords waits until replica i has written at least n affinity
// records (switchyard_prompt_cache_records_total{result="written"}): a
// record lands asynchronously after the response.
func (e *pcEnv) waitRecords(t *testing.T, i int, n float64) {
	t.Helper()
	deadline := time.Now().Add(callTimeout)
	for e.metric(t, i, "switchyard_prompt_cache_records_total", `result="written"`) < n {
		if time.Now().After(deadline) {
			t.Fatalf("replica %d wrote fewer than %v affinity records", i, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// logLine returns the access-log line of the request with request ID id
// on replica i, waiting for it.
func (e *pcEnv) logLine(t *testing.T, i int, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(callTimeout)
	for time.Now().Before(deadline) {
		for _, l := range e.gws[i].Logs() {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["request_id"] == id && m["msg"] == "request" {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no access-log line for %s", id)
	return nil
}

// usdPerMillion prices tokens at a price in USD per million tokens,
// exactly.
func usdPerMillion(tokens int64, price string) *big.Rat {
	p, _ := new(big.Rat).SetString(price)
	return p.Mul(p, big.NewRat(tokens, 1_000_000))
}

// claudeModels is one model, claude, on an1 and an2 at the same list
// price (input 3, output 15, cached_input 0.3, cache_write 3.75 USD per
// million tokens). an1 is expected to answer in 20 ms and an2 in 20 ms
// too, but an2's fake waits 100 ms before answering, so once an2 has
// served a request it is the slower one: without affinity, a tie on
// cost goes to an1.
const claudeModels = `models:
  - id: claude
    capabilities: [streaming, stream_usage, prompt_caching, json_mode, tools]
    quality: {general: 0.9}
    deployments:
      - {provider: an1, upstream_model: claude-up, latency_hint: {ttft_ms: 20}, pricing: {input: "3", output: "15", cached_input: "0.3", cache_write: "3.75"}}
      - {provider: an2, upstream_model: claude-up, latency_hint: {ttft_ms: 20}, pricing: {input: "3", output: "15", cached_input: "0.3", cache_write: "3.75"}}`

// conversation returns a chat request for model with a long system
// prompt and the turns given, alternating user and assistant.
func conversation(model string, turns ...string) string {
	// The system prompt is well above router.MinBreakpointTokens (1,024),
	// so that the prefix position is recorded on Anthropic.
	msgs := []string{`{"role":"system","content":` + strconv.Quote(strings.Repeat("You are a patient tutor. ", 200)) + `}`}
	for i, t := range turns {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, `{"role":"`+role+`","content":`+strconv.Quote(t)+`}`)
	}
	return `{"model":"` + model + `","messages":[` + strings.Join(msgs, ",") + `]}`
}

// TestPromptCacheAcceptanceConversationStays (criterion 1): the first
// turn, pinned to claude@an2, is cached there by the gateway's automatic
// breakpoints; the second turn, for claude, stays on an2 (route reason
// prefix_affinity) and reads the first turn's prompt from an2's cache,
// while with affinity off it goes to an1, which wins the tie on latency.
// The ledger's report prices the cached tokens at cached_input.
func TestPromptCacheAcceptanceConversationStays(t *testing.T) {
	turn1 := conversation("claude@an2", "Explain prompt caching.")
	turn2 := conversation("claude", "Explain prompt caching.", "It stores computed prefixes.", "Why does routing care?")

	for _, affinity := range []bool{true, false} {
		t.Run(fmt.Sprintf("affinity=%v", affinity), func(t *testing.T) {
			e := startPC(t, 1, claudeModels, fmt.Sprintf("    prompt_cache: {affinity: %v, breakpoints: auto}", affinity), "")
			e.an2.Script(fakeanthropic.Behavior{TTFT: 100 * time.Millisecond})
			first := e.chat(t, 0, turn1)
			_, _, cached1, written1 := first.usage(t)
			if cached1 != 0 || written1 == 0 {
				t.Fatalf("turn 1: cached %d, written %d; want a write and no read", cached1, written1)
			}
			if affinity {
				e.waitRecords(t, 0, 1)
			}
			second := e.chat(t, 0, turn2)
			reason := second.header.Get("X-Switchyard-Route-Reason")
			_, _, cached2, written2 := second.usage(t)
			calls1, calls2 := len(e.an1.Requests()), len(e.an2.Requests())
			if !affinity {
				if calls1 != 1 || reason != "cheapest_eligible" || cached2 != 0 {
					t.Errorf("affinity off: an1 %d calls, an2 %d, reason %s, cached %d; want turn 2 on an1, cold", calls1, calls2, reason, cached2)
				}
				return
			}
			if calls1 != 0 || calls2 != 2 || reason != "prefix_affinity" {
				t.Fatalf("turn 2: an1 %d calls, an2 %d, reason %s; want both turns on an2, prefix_affinity", calls1, calls2, reason)
			}
			// an2's cache holds the first turn's whole prompt: everything
			// it wrote is read, and only the new turns are written.
			if cached2 != written1 || written2 == 0 {
				t.Errorf("turn 2: cached %d, written %d; want turn 1's %d read and the rest written", cached2, written2, written1)
			}
			line := e.logLine(t, 0, second.header.Get("X-Request-Id"))
			// The record is bounded by the gateway's estimate of the
			// prompt it covers (bytes / 4), which differs from the
			// provider's count.
			if pt, _ := line["prompt_cache_tokens"].(float64); line["prompt_cache"] != "hit" || pt <= 0 || pt > float64(written1) || line["cached_tokens"] != float64(cached2) {
				t.Errorf("request line: prompt_cache %v, prompt_cache_tokens %v, cached_tokens %v", line["prompt_cache"], line["prompt_cache_tokens"], line["cached_tokens"])
			}
			if got := e.metric(t, 0, "switchyard_prompt_cache_affinity_total", `result="hit"`); got != 1 {
				t.Errorf("affinity hits = %v, want 1", got)
			}
			if got := e.metric(t, 0, "switchyard_prompt_cache_breakpoints_total", `provider="an2"`, `source="auto"`); got != 4 {
				t.Errorf("automatic breakpoints on an2 = %v, want 4 (2 per turn)", got)
			}

			// The ledger: turn 2's cached tokens at 0.3, its writes at
			// 3.75, its uncached input at 3 and its output at 15.
			prompt2, out2, _, _ := second.usage(t)
			want := usdPerMillion(cached2, "0.3")
			want.Add(want, usdPerMillion(written2, "3.75"))
			want.Add(want, usdPerMillion(prompt2-cached2-written2, "3"))
			want.Add(want, usdPerMillion(out2, "15"))
			if got, _ := new(big.Rat).SetString(second.header.Get("X-Switchyard-Cost-Usd")); got == nil || got.Cmp(want) != 0 {
				t.Errorf("turn 2 cost %s, want %s", second.header.Get("X-Switchyard-Cost-Usd"), want.FloatString(9))
			}
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, e.gws[0].PublicURL+"/switchyard/v1/usage", nil)
			req.Header.Set("Authorization", "Bearer "+e.key)
			resp, err := e.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var rep struct {
				Totals struct {
					Tokens struct {
						CachedInput int64 `json:"cached_input"`
						CacheWrite  int64 `json:"cache_write"`
					} `json:"tokens"`
					CostUSD string `json:"cost_usd"`
				} `json:"totals"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
				t.Fatal(err)
			}
			if rep.Totals.Tokens.CachedInput != cached2 || rep.Totals.Tokens.CacheWrite != written1+written2 {
				t.Errorf("ledger tokens %+v, want cached %d and writes %d", rep.Totals.Tokens, cached2, written1+written2)
			}
			t.Logf("turn 1 wrote %d tokens on an2; turn 2 read %d and wrote %d, cost %s USD", written1, cached2, written2, second.header.Get("X-Switchyard-Cost-Usd"))
		})
	}
}

// warmModels is big, on the Anthropic fake an1 (input 3, output 15,
// cached_input 0.3, cache_write 3.75), and small, on the OpenAI-wire fake
// (input 1, output 5, cached_input 0.1), of equal quality.
const warmModels = `models:
  - id: big
    capabilities: [streaming, stream_usage, prompt_caching]
    quality: {general: 0.9}
    deployments:
      - {provider: an1, upstream_model: big-up, pricing: {input: "3", output: "15", cached_input: "0.3", cache_write: "3.75"}}
  - id: small
    capabilities: [streaming, stream_usage]
    quality: {general: 0.9}
    deployments:
      - {provider: oa, upstream_model: small-up, pricing: {input: "1", output: "5", cached_input: "0.1"}}
routing:
  expected_output_tokens: 500`

// sizedMessages returns a system message with sys and a user message
// padded so that the two, as raw JSON, are exactly n bytes: the gateway's
// estimate of what position 1 of the prefix chain covers is then n / 4
// tokens.
func sizedMessages(t *testing.T, sys string, n int) string {
	t.Helper()
	build := func(pad int) string {
		return `{"role":"system","content":` + strconv.Quote(sys) + `},{"role":"user","content":"` + strings.Repeat("q", pad) + `"}`
	}
	pad := n - (len(build(0)) - 1) // the comma between them is not part of either
	if pad < 0 {
		t.Fatalf("%d bytes cannot hold the system prompt", n)
	}
	out := build(pad)
	if got := len(out) - 1; got != n {
		t.Fatalf("messages are %d bytes, want %d", got, n)
	}
	return out
}

// explainOf is the part of an explanation the tests read.
type explainOf struct {
	Estimates struct {
		InputTokens int64 `json:"input_tokens"`
	} `json:"estimates"`
	PromptCache *struct {
		Match      string `json:"match"`
		Deployment string `json:"deployment"`
		Tokens     int64  `json:"tokens"`
	} `json:"prompt_cache"`
	Candidates []struct {
		Deployment      string `json:"deployment"`
		EstCostUSD      string `json:"est_cost_usd"`
		EstCachedTokens int64  `json:"est_cached_tokens"`
		ExcludedBy      string `json:"excluded_by"`
	} `json:"candidates"`
	Plan []string `json:"plan"`
}

// explain returns replica i's explanation of body.
func (e *pcEnv) explain(t *testing.T, i int, body string) explainOf {
	t.Helper()
	r := e.post(t, i, "/switchyard/v1/route/explain", body)
	var x explainOf
	if err := json.Unmarshal(r.body, &x); err != nil || r.status != 200 {
		t.Fatalf("explain: %d %s", r.status, r.body)
	}
	return x
}

// costs maps each candidate of x to its estimate.
func (x explainOf) costs() map[string]string {
	out := map[string]string{}
	for _, c := range x.Candidates {
		out[c.Deployment] = c.EstCostUSD
	}
	return out
}

// TestPromptCacheAcceptanceWarmVersusCheap (criterion 2): with model
// auto, big, warm, is kept over small, cold and cheaper, exactly when its
// cache-aware estimate is lower. The first turn, for big, is a system
// prompt and a question of exactly 4 × T bytes, so T tokens by the
// gateway's estimate, and its scripted usage reports those T tokens
// written; the record of its last message, where the automatic
// conversation marker sat, is T. The second turn, for auto, extends it and
// is exactly 40,000 bytes, so 10,000 input tokens, with 500 output tokens
// expected. Per million tokens:
//
//   - small, cold: 10,000 × 1 + 500 × 5 = 12,500, so 0.0125 USD.
//   - big with T = 9,000: 9,000 × 0.3 + 1,000 × 3.75 (the uncached rest
//     is written: the gateway places breakpoints) + 500 × 15 = 2,700 +
//     3,750 + 7,500 = 13,950, so 0.01395 USD > 0.0125: small serves.
//   - big with T = 9,800: 9,800 × 0.3 + 200 × 3.75 + 500 × 15 = 2,940 +
//     750 + 7,500 = 11,190, so 0.01119 USD < 0.0125: big serves.
//
// The explanation shows both estimates and the cached tokens behind them.
func TestPromptCacheAcceptanceWarmVersusCheap(t *testing.T) {
	e := startPC(t, 1, warmModels, "    baseline_model: big\n    prompt_cache: {breakpoints: auto}", "")
	tests := []struct {
		name    string
		sys     string
		tokens  int
		bigCost string
		serves  string
	}{
		{"staying is dearer", strings.Repeat("Answer as a ship's pilot would. ", 40), 9000, "0.01395", "small"},
		{"staying is cheaper", strings.Repeat("Answer as a lighthouse keeper would. ", 40), 9800, "0.01119", "big"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs := sizedMessages(t, tt.sys, 4*tt.tokens)
			e.an1.Script(fakeanthropic.Behavior{Usage: &fakeanthropic.Usage{InputTokens: 0, CacheCreationInputTokens: tt.tokens, OutputTokens: 5}})
			first := e.chat(t, 0, `{"model":"big","messages":[`+msgs+`]}`)
			if _, _, _, w := first.usage(t); w != int64(tt.tokens) {
				t.Fatalf("turn 1 wrote %d, want %d", w, tt.tokens)
			}
			e.an1.Script(fakeanthropic.Behavior{})
			e.waitRecords(t, 0, float64(i+1))
			// The second turn: turn 1's messages, its answer, a new
			// question, 40,000 bytes in all.
			build := func(pad int) string {
				return `{"model":"auto","messages":[` + msgs + `,{"role":"assistant","content":"Noted."},{"role":"user","content":"` + strings.Repeat("r", pad) + `"}]}`
			}
			turn2 := build(40_000 - len(build(0)))
			if len(turn2) != 40_000 {
				t.Fatalf("turn 2 is %d bytes", len(turn2))
			}

			x := e.explain(t, 0, turn2)
			if x.Estimates.InputTokens != 10_000 || x.PromptCache == nil || x.PromptCache.Deployment != "big@an1" ||
				x.PromptCache.Tokens != int64(tt.tokens) || x.PromptCache.Match != "turn" {
				t.Errorf("explanation: input %d, prompt_cache %+v", x.Estimates.InputTokens, x.PromptCache)
			}
			for _, c := range x.Candidates {
				if c.Deployment == "big@an1" && c.EstCachedTokens != int64(tt.tokens) {
					t.Errorf("big@an1 est_cached_tokens = %d, want %d", c.EstCachedTokens, tt.tokens)
				}
			}
			costs := x.costs()
			if costs["big@an1"] != tt.bigCost || costs["small@oa"] != "0.0125" {
				t.Errorf("estimates %v, want big@an1 %s and small@oa 0.0125", costs, tt.bigCost)
			}
			if len(x.Plan) == 0 || x.Plan[0] != tt.serves+map[string]string{"big": "@an1", "small": "@oa"}[tt.serves] {
				t.Errorf("plan %v, want %s first", x.Plan, tt.serves)
			}
			served := e.chat(t, 0, turn2)
			if m := served.header.Get("X-Switchyard-Model"); m != tt.serves {
				t.Errorf("served by %s, want %s", m, tt.serves)
			}
			t.Logf("T = %d: big@an1 %s, small@oa %s; served by %s (%s)", tt.tokens, costs["big@an1"], costs["small@oa"],
				served.header.Get("X-Switchyard-Model"), served.header.Get("X-Switchyard-Route-Reason"))
		})
	}
}

// TestPromptCacheAcceptanceReplicas (criterion 6): two replicas sharing
// the state Redis share affinity: a conversation whose first turn one
// replica served on an2 stays there on the other. Only hashes, deployment
// ids, token counts and times are stored. With Redis gone, the lookup is
// a miss counted as an error, and the request is served.
func TestPromptCacheAcceptanceReplicas(t *testing.T) {
	state, cacheRedis := miniredis.RunT(t), miniredis.RunT(t)
	storage := fmt.Sprintf("storage: {mode: redis, redis: {state_url: \"redis://%s/0\", cache_url: \"redis://%s/0\"}}", state.Addr(), cacheRedis.Addr())
	e := startPC(t, 2, claudeModels, "    prompt_cache: {breakpoints: auto}", storage)
	e.an2.Script(fakeanthropic.Behavior{TTFT: 100 * time.Millisecond})
	turn1 := conversation("claude@an2", "Explain prompt caching.")
	turn2 := conversation("claude", "Explain prompt caching.", "It stores computed prefixes.", "Why does routing care?")
	first := e.chat(t, 0, turn1)
	_, _, _, written1 := first.usage(t)

	keyRE := regexp.MustCompile(`^sy:pa:v1:t1:[0-9a-f]{64}$`)
	valueRE := regexp.MustCompile(`^v1\|[0-9]+\|[0-9]+\|claude@an2$`)
	deadline := time.Now().Add(callTimeout)
	var keys []string
	for time.Now().Before(deadline) {
		keys = nil
		for _, k := range state.Keys() {
			if strings.HasPrefix(k, "sy:pa:") {
				keys = append(keys, k)
			}
		}
		if len(keys) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(keys) != 2 {
		t.Fatalf("affinity keys in Redis: %v, want the prompt's and the system prefix's", keys)
	}
	for _, k := range keys {
		v, _ := state.Get(k)
		if !keyRE.MatchString(k) || !valueRE.MatchString(v) || strings.Contains(v, "tutor") {
			t.Errorf("stored %s = %s: want only a hash, a token count, a time and the deployment", k, v)
		}
	}

	second := e.chat(t, 1, turn2)
	_, _, cached2, _ := second.usage(t)
	if reason := second.header.Get("X-Switchyard-Route-Reason"); len(e.an1.Requests()) != 0 || reason != "prefix_affinity" || cached2 != written1 {
		t.Errorf("replica 2: an1 %d calls, reason %s, cached %d (turn 1 wrote %d); want an2, prefix_affinity, all read",
			len(e.an1.Requests()), reason, cached2, written1)
	}
	if got := e.metric(t, 1, "switchyard_prompt_cache_affinity_total", `result="hit"`); got != 1 {
		t.Errorf("replica 2 hits = %v, want 1", got)
	}

	state.Close()
	r := e.post(t, 1, "/v1/chat/completions", conversation("claude", "Another question."))
	if r.status != http.StatusOK {
		t.Fatalf("with Redis down: %d %s", r.status, r.body)
	}
	if got := e.metric(t, 1, "switchyard_prompt_cache_affinity_total", `result="error"`); got != 1 {
		t.Errorf("replica 2 errors with Redis down = %v, want 1", got)
	}
}

// The review's repros (scratchpad p12/review.md), as regression tests:
// an entry is recorded only where the provider can serve it from cache,
// a discount is estimated only where the request can read it, and the
// budget filter is as pessimistic as admission.

// markedQuestion returns a chat request for model with the system prompt
// sys and one user message carrying a client cache_control marker on its
// only text part, padded to n bytes.
func markedQuestion(t *testing.T, model, sys, q string, n int) string {
	t.Helper()
	build := func(pad int) string {
		return `{"model":"` + model + `","messages":[{"role":"system","content":` + strconv.Quote(sys) +
			`},{"role":"user","content":[{"type":"text","text":` + strconv.Quote(q+strings.Repeat("q", pad)) + `,"cache_control":{"type":"ephemeral"}}]}]}`
	}
	pad := n - len(build(0))
	if pad < 0 {
		t.Fatal("the body cannot hold the system prompt")
	}
	return build(pad)
}

// TestPromptCacheRegressionNoPhantomPrefix (review H1): a client marker
// only on the last block puts no breakpoint after the system prompt, so
// Anthropic holds nothing there; a new conversation with the same system
// prompt must get no prefix discount, and goes to the cheaper model.
func TestPromptCacheRegressionNoPhantomPrefix(t *testing.T) {
	e := startPC(t, 1, warmModels, "    baseline_model: big", "")
	sys := strings.Repeat("Answer as a lighthouse keeper would. ", 1050) // about 39 KB
	if _, _, _, w := e.chat(t, 0, markedQuestion(t, "big", sys, "Question A? ", 40_000)).usage(t); w == 0 {
		t.Fatal("conversation A wrote nothing on big")
	}
	e.waitRecords(t, 0, 1)
	b := markedQuestion(t, "auto", sys, "Question B? ", 40_000)
	if x := e.explain(t, 0, b); x.PromptCache != nil {
		t.Errorf("conversation B matched %+v: no breakpoint sat after the system prompt", x.PromptCache)
	}
	served := e.chat(t, 0, b)
	if m := served.header.Get("X-Switchyard-Model"); m != "small" {
		t.Errorf("conversation B served by %s (%s), want small", m, served.header.Get("X-Switchyard-Route-Reason"))
	}
}

// TestPromptCacheRegressionBudget (review H2): with 0.02 USD of budget
// left, the warm big's discounted estimate (0.01119) fits but admission
// prices it at 10,000 × 3.75 + 500 × 15 = 0.045; the router's budget
// filter must use that pessimistic estimate, so small (0.0125) serves
// with 200 instead of a 429.
func TestPromptCacheRegressionBudget(t *testing.T) {
	// Turn 1 costs 9,800 × 3.75 + 5 × 15 = 36,825 per million tokens; the
	// limit leaves 0.02 after it.
	e := startPC(t, 1, warmModels, "    baseline_model: big\n    prompt_cache: {breakpoints: auto}",
		"    budgets: [{scope: tenant, window: day, limit_usd: \"0.056825\"}]\n")
	sys := strings.Repeat("Answer as a lighthouse keeper would. ", 40)
	msgs := sizedMessages(t, sys, 4*9800)
	e.an1.Script(fakeanthropic.Behavior{Usage: &fakeanthropic.Usage{CacheCreationInputTokens: 9800, OutputTokens: 5}})
	first := e.chat(t, 0, `{"model":"big","max_tokens":500,"messages":[`+msgs+`]}`)
	if c := first.header.Get("X-Switchyard-Cost-Usd"); c != "0.036825" {
		t.Fatalf("turn 1 cost %s, want 0.036825", c)
	}
	e.an1.Script(fakeanthropic.Behavior{})
	e.waitRecords(t, 0, 1)
	build := func(pad int) string {
		return `{"model":"auto","max_tokens":500,"messages":[` + msgs + `,{"role":"assistant","content":"Noted."},{"role":"user","content":"` + strings.Repeat("r", pad) + `"}]}`
	}
	turn2 := build(40_000 - len(build(0)))
	x := e.explain(t, 0, turn2)
	if x.PromptCache == nil || x.costs()["big@an1"] != "0.01119" {
		t.Errorf("explanation: prompt_cache %+v, estimates %v; want the warm 0.01119", x.PromptCache, x.costs())
	}
	r := e.post(t, 0, "/v1/chat/completions", turn2)
	if r.status != http.StatusOK || r.header.Get("X-Switchyard-Model") != "small" {
		t.Errorf("turn 2: %d by %q: %s; want 200 by small", r.status, r.header.Get("X-Switchyard-Model"), r.body)
	}
}

// TestPromptCacheRegressionNoMarkerNoDiscount (review M1): Anthropic reads
// its cache only through breakpoints, so a turn without markers (and
// breakpoints off) gets no discount on the deployment that holds its
// prefix, and goes to the cheaper model.
func TestPromptCacheRegressionNoMarkerNoDiscount(t *testing.T) {
	e := startPC(t, 1, warmModels, "    baseline_model: big", "")
	sys := strings.Repeat("Answer as a lighthouse keeper would. ", 1050)
	a := markedQuestion(t, "big", sys, "Question A? ", 40_000)
	e.chat(t, 0, a)
	e.waitRecords(t, 0, 1)
	plain := strings.Replace(strings.Replace(a, `,"cache_control":{"type":"ephemeral"}`, ``, 1), `"model":"big"`, `"model":"auto"`, 1)
	b := strings.TrimSuffix(plain, "]}") + `,{"role":"assistant","content":"Noted."},{"role":"user","content":"And?"}]}`
	x := e.explain(t, 0, b)
	if x.PromptCache == nil {
		t.Fatal("the turn does not match conversation A's record")
	}
	for _, c := range x.Candidates {
		if c.Deployment == "big@an1" && c.EstCachedTokens != 0 {
			t.Errorf("big@an1 est_cached_tokens = %d without breakpoints", c.EstCachedTokens)
		}
	}
	if m := e.chat(t, 0, b).header.Get("X-Switchyard-Model"); m != "small" {
		t.Errorf("served by %s, want small", m)
	}
}

// TestPromptCacheRegressionRenderedPrefix (review M2): a system message
// added mid-conversation changes the system prompt Anthropic renders
// first, so nothing of the earlier turn is cached any more: the chain must
// miss everywhere rather than claim the earlier prompt's tokens.
func TestPromptCacheRegressionRenderedPrefix(t *testing.T) {
	e := startPC(t, 1, claudeModels, "    prompt_cache: {breakpoints: auto}", "")
	doc := strings.Repeat("A long document line. ", 2000)
	sys := `{"role":"system","content":"Be brief."}`
	u1 := `{"role":"user","content":` + strconv.Quote(doc) + `}`
	e.chat(t, 0, `{"model":"claude@an2","messages":[`+sys+`,`+u1+`]}`)
	e.waitRecords(t, 0, 1)
	same := `{"model":"claude","messages":[` + sys + `,` + u1 + `,{"role":"assistant","content":"ok"},{"role":"user","content":"Summarize."}]}`
	if x := e.explain(t, 0, same); x.PromptCache == nil {
		t.Fatal("the next turn does not match: the test proves nothing")
	}
	moved := `{"model":"claude","messages":[` + sys + `,` + u1 + `,{"role":"assistant","content":"ok"},{"role":"system","content":"Note: today is Sunday."},{"role":"user","content":"Summarize."}]}`
	if x := e.explain(t, 0, moved); x.PromptCache != nil {
		t.Errorf("a mid-conversation system message still matched %+v", x.PromptCache)
	}
	for _, rf := range []string{`"response_format":{"type":"json_object"},`, `"tool_choice":"none","tools":[{"type":"function","function":{"name":"f"}}],`} {
		if x := e.explain(t, 0, strings.Replace(same, `"model":"claude",`, `"model":"claude",`+rf, 1)); x.PromptCache != nil {
			t.Errorf("%s still matched %+v", rf, x.PromptCache)
		}
	}
}

// TestPromptCacheRegressionToolMarkerPrefix (review N1): client markers on
// the last tool and the last block, with a large unmarked system prompt
// between them. Anthropic holds an entry after the tools only, so a new
// conversation with the same tools and system prompt must get no prefix
// discount for the system prompt, and goes to the cheaper model.
func TestPromptCacheRegressionToolMarkerPrefix(t *testing.T) {
	e := startPC(t, 1, strings.ReplaceAll(warmModels, "stream_usage", "stream_usage, tools"), "    baseline_model: big", "")
	sys := strings.Repeat("Answer as a lighthouse keeper would. ", 1050)
	tools := `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}},"cache_control":{"type":"ephemeral"}}],`
	body := func(model, q string) string {
		return `{"model":"` + model + `",` + tools + `"messages":[{"role":"system","content":` + strconv.Quote(sys) +
			`},{"role":"user","content":[{"type":"text","text":` + strconv.Quote(q) + `,"cache_control":{"type":"ephemeral"}}]}]}`
	}
	if _, _, _, w := e.chat(t, 0, body("big", "Question A?")).usage(t); w == 0 {
		t.Fatal("conversation A wrote nothing")
	}
	e.waitRecords(t, 0, 1)
	b := body("auto", "Question B?")
	if x := e.explain(t, 0, b); x.PromptCache != nil {
		t.Errorf("conversation B matched %+v: the tool marker caches only the tools", x.PromptCache)
	}
	if m := e.chat(t, 0, b).header.Get("X-Switchyard-Model"); m != "small" {
		t.Errorf("conversation B served by %s, want small", m)
	}
}
