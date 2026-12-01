package conformance

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/test/conformance/harness"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakegemini"
	"switchyard/test/fakeupstream"
)

// The P15 acceptance cases, through the gateway binary: hedged requests
// against the three wire fakes (OpenAI, Anthropic, Gemini), each as the
// slow primary that loses and as the hedge that wins, as JSON and as a
// stream; and streaming coalescing.

// hedgeEnv is a gateway serving model hm on one deployment of each fake,
// priced so that the plan's order is primary, hedge, third.
type hedgeEnv struct {
	g      *harness.Gateway
	key    string
	openai *fakeupstream.Server
	claude *fakeanthropic.Server
	gemini *fakegemini.Server
}

// startHedge starts a hedgeEnv with the deployment order given by provider
// ids (openai, claude, gemini), cheapest first, and the default policy's
// hedging block hedging.
func startHedge(t *testing.T, order [3]string, hedging string) *hedgeEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the gateway; skipped with -short")
	}
	e := &hedgeEnv{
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
	price := map[string]int{}
	for i, id := range order {
		price[id] = i + 1
	}
	cfg := fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 5s}
logging: {level: info, format: json}
providers:
  - {id: openai, type: openai, base_url: %q, api_key: "${PROVIDER_KEY}", timeouts: {first_token: 10s}}
  - {id: claude, type: anthropic, base_url: %q, api_key: "${PROVIDER_KEY}", timeouts: {first_token: 10s}}
  - {id: gemini, type: gemini, base_url: %q, api_key: "${PROVIDER_KEY}", timeouts: {first_token: 10s}}
models:
  - id: hm
    capabilities: [streaming, stream_usage]
    deployments:
      - {provider: openai, upstream_model: hm-openai, pricing: {input: "%d", output: "%d"}}
      - {provider: claude, upstream_model: hm-claude, pricing: {input: "%d", output: "%d"}}
      - {provider: gemini, upstream_model: hm-gemini, pricing: {input: "%d", output: "%d"}}
routing: {fallback: {retries_per_deployment: 0}}
policies:
  - id: default
    hedging: %s
tenants:
  - {id: %s, keys: [{id: %s, hash: %q}]}
`, e.openai.BaseURL(), e.claude.BaseURL(), e.gemini.BaseURL(),
		price["openai"], price["openai"], price["claude"], price["claude"], price["gemini"], price["gemini"],
		hedging, harness.TenantID, harness.KeyID, hash)
	e.g = harness.RunYAML(t, []byte(cfg), harness.RunOptions{Race: raceEnabled, Env: []string{"PROVIDER_KEY=" + providerKey}})
	return e
}

// hold makes provider id hold every request until release is closed (or
// its client goes away).
func (e *hedgeEnv) hold(id string, release <-chan struct{}) {
	switch id {
	case "openai":
		e.openai.Script(fakeupstream.Behavior{Hold: release})
	case "claude":
		e.claude.Script(fakeanthropic.Behavior{Hold: release})
	case "gemini":
		e.gemini.Script(fakegemini.Behavior{Hold: release})
	}
}

// clientGone reports how many of provider id's requests saw their client
// go, and how many it received.
func (e *hedgeEnv) clientGone(id string) (gone, total int) {
	var at []time.Time
	switch id {
	case "openai":
		for _, r := range e.openai.Requests() {
			at = append(at, r.ClientGoneAt)
		}
	case "claude":
		for _, r := range e.claude.Requests() {
			at = append(at, r.ClientGoneAt)
		}
	case "gemini":
		for _, r := range e.gemini.Requests() {
			at = append(at, r.ClientGoneAt)
		}
	}
	for _, t := range at {
		if !t.IsZero() {
			gone++
		}
	}
	return gone, len(at)
}

// post sends a chat request for hm and returns the reply.
func (e *hedgeEnv) post(t *testing.T, stream bool) reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	body := fmt.Sprintf(`{"model":"hm","messages":[{"role":"user","content":"hello"}],"stream":%v}`, stream)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.g.PublicURL+"/v1/chat/completions", strings.NewReader(body))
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
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

// metric returns a /metrics series value, or -1.
func (e *hedgeEnv) metric(t *testing.T, series string) float64 {
	t.Helper()
	r := &relEnv{g: e.g}
	return r.metric(t, series)
}

// TestHedgeAcceptanceSlowPrimary: with hedging on and a primary that holds
// its answer, the hedge starts after the delay and answers; the client
// gets the hedge's answer, the primary's upstream sees its client go, and
// the headers, access log and metrics record the hedge. Each wire is the
// loser once and the winner once, as JSON and as a stream.
func TestHedgeAcceptanceSlowPrimary(t *testing.T) {
	for _, order := range [][3]string{
		{"openai", "claude", "gemini"},
		{"claude", "gemini", "openai"},
		{"gemini", "openai", "claude"},
	} {
		primary, hedge := order[0], order[1]
		t.Run(primary+"_hedged_by_"+hedge, func(t *testing.T) {
			e := startHedge(t, order, "{enabled: true, delay: 100ms, max_extra_cost_ratio: 3, budget_ratio: 1}")
			never := make(chan struct{})
			defer close(never)
			e.hold(primary, never)
			for i, stream := range []bool{false, true} {
				start := time.Now()
				r := e.post(t, stream)
				elapsed := time.Since(start)
				if r.status != http.StatusOK || r.header.Get("X-Switchyard-Provider") != hedge ||
					r.header.Get("X-Switchyard-Hedge") != "hedge" || r.header.Get("X-Switchyard-Attempts") != "2" {
					t.Fatalf("stream=%v: status %d, provider %q, hedge %q, attempts %q: %s", stream, r.status,
						r.header.Get("X-Switchyard-Provider"), r.header.Get("X-Switchyard-Hedge"), r.header.Get("X-Switchyard-Attempts"), r.body)
				}
				if stream && !strings.Contains(r.body, "data: [DONE]") {
					t.Errorf("stream=%v: body %s", stream, r.body)
				}
				if elapsed < 100*time.Millisecond {
					t.Errorf("stream=%v: answered in %v, before the delay", stream, elapsed)
				}
				// The primary's upstream sees its client go.
				waitUntil(t, "the primary's client to go", func() bool {
					gone, total := e.clientGone(primary)
					return total == i+1 && gone == i+1
				})
			}
			if got := e.metric(t, fmt.Sprintf(`switchyard_hedges_total{deployment="hm@%s",outcome="won_hedge"}`, primary)); got != 2 {
				t.Errorf("won_hedge = %v", got)
			}
			if got := e.metric(t, fmt.Sprintf(`switchyard_provider_in_flight{provider=%q}`, primary)); got != 0 {
				t.Errorf("primary slots in flight = %v", got)
			}
			r := &relEnv{g: e.g}
			lines := r.waitRequestLines(t, 2)
			for _, l := range lines {
				if l["hedge"] != "hedge" || l["hedge_delay_ms"] != float64(100) || l["deployment"] != "hm@"+hedge ||
					l["attempt_chain"] != fmt.Sprintf("hm@%s:ok:hedge,hm@%s:canceled", hedge, primary) {
					t.Errorf("access line %v", l)
				}
			}
		})
	}
}

// TestHedgeAcceptanceNoHedge: a primary that answers before the delay
// starts no hedge; with hedging off, nothing about hedging appears.
func TestHedgeAcceptanceNoHedge(t *testing.T) {
	order := [3]string{"openai", "claude", "gemini"}
	for _, tc := range []struct{ name, hedging string }{
		{"fast primary", "{enabled: true, delay: 5s, max_extra_cost_ratio: 3}"},
		{"hedging off", "{enabled: false}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := startHedge(t, order, tc.hedging)
			for _, stream := range []bool{false, true} {
				r := e.post(t, stream)
				if r.status != http.StatusOK || r.header.Get("X-Switchyard-Provider") != "openai" || r.header.Get("X-Switchyard-Hedge") != "" {
					t.Fatalf("status %d, headers %v", r.status, r.header)
				}
			}
			if n := len(e.claude.Requests()) + len(e.gemini.Requests()); n != 0 {
				t.Errorf("%d requests reached the other deployments", n)
			}
			if got := e.metric(t, `switchyard_hedges_total{deployment="hm@openai",outcome="launched"}`); got > 0 {
				t.Errorf("launched = %v", got)
			}
		})
	}
}

// TestCacheAcceptanceStreamCoalescing: N identical concurrent streaming
// requests make one upstream call, every client receives byte-identical
// event streams, and the followers are served as coalesced.
func TestCacheAcceptanceStreamCoalescing(t *testing.T) {
	const n = 20
	e := startCacheEnv(t, `{exact: {enabled: true}}`, "", 4, nil)
	release := make(chan struct{})
	e.up.Script(fakeupstream.Behavior{Hold: release, ChunkDelay: time.Millisecond})
	body := `{"model":"cm","stream":true,"messages":[{"role":"user","content":"Coalesce this stream."}]}`
	replies := make([]cacheReply, n)
	var wg sync.WaitGroup
	wg.Go(func() { replies[0] = e.post(t, "ka1", body) })
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if err := e.up.WaitReceived(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < n; i++ {
		wg.Go(func() { replies[i] = e.post(t, "ka1", body) })
	}
	e.waitMetric(t, n-1, "switchyard_cache_coalesce_waiting")
	close(release)
	wg.Wait()
	coalesced := 0
	for i, r := range replies {
		if r.status != http.StatusOK || r.body != replies[0].body || !strings.HasSuffix(r.body, "data: [DONE]\n\n") {
			t.Fatalf("reply %d: %d, same bytes %v:\n%s", i, r.status, r.body == replies[0].body, r.body)
		}
		if r.cache() == "coalesced" {
			coalesced++
		}
	}
	if calls := e.chatCalls(); calls != 1 || coalesced != n-1 {
		t.Errorf("%d upstream calls, %d coalesced; want 1 and %d", calls, coalesced, n-1)
	}
	if got := e.metric(t, "switchyard_cache_coalesced_streams_total", `outcome="served"`); got != n-1 {
		t.Errorf("coalesced streams served = %v, want %d", got, n-1)
	}
}
