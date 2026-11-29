package gateway

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"switchyard/internal/auth"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/promptcache"
	"switchyard/internal/providers"
	"switchyard/internal/router"
	"switchyard/internal/schema"
)

// Conversation turns: a system prompt and a first question, then the same
// with the answer and a second question.
const (
	pcSystem = `{"role":"system","content":"You are a careful assistant who answers briefly."}`
	pcTurn1  = `{"model":"m","messages":[` + pcSystem + `,{"role":"user","content":"What is a prefix cache?"}]}`
	pcTurn2  = `{"model":"m","messages":[` + pcSystem + `,{"role":"user","content":"What is a prefix cache?"},` +
		`{"role":"assistant","content":"A store of computed prompt prefixes."},{"role":"user","content":"And why route by it?"}]}`
)

// cachedBody is a chat.completion whose usage reports prompt tokens, of
// which cached were read from the cache and written written to it.
func cachedBody(prompt, cached, written int) string {
	return fmt.Sprintf(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":%d,"completion_tokens":2,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d}}}`,
		prompt, prompt+2, cached, written)
}

// pcEnv is an acctEnv whose model m has two deployments of equal price,
// a and b (input 1, output 1, cached_input 0.1 USD per million tokens),
// and c, dearer, with the default policy's prompt_cache block pc and the
// affinity store opts.
type pcEnv struct {
	*acctEnv
}

func newPCEnv(t *testing.T, pc config.PromptCachePolicy, opts PromptCacheOptions, edit func(*config.Config)) *pcEnv {
	t.Helper()
	sink := &captureSink{}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	cached := func(in, out, hit string) config.Pricing {
		p := price(in, out)
		p.CachedInput = config.Price{}
		var err error
		if p.CachedInput, err = config.ParsePrice(hit); err != nil {
			t.Fatal(err)
		}
		return p
	}
	e := newExecEnvOpts(t, r, func(c *config.Config) {
		c.Tenants = []config.Tenant{
			{ID: "t1", Keys: []config.APIKey{{ID: "k1"}}},
			{ID: "t2", Keys: []config.APIKey{{ID: "k1"}}},
		}
		c.Models[0].Deployments = []config.Deployment{
			{Provider: "c", UpstreamModel: "m-c", Pricing: cached("3", "3", "0.3")},
			{Provider: "a", UpstreamModel: "m-a", Pricing: cached("1", "1", "0.1")},
			{Provider: "b", UpstreamModel: "m-b", Pricing: cached("1", "1", "0.1")},
		}
		c.Policies = []config.Policy{{ID: "default", PromptCache: pc}}
		if edit != nil {
			edit(c)
		}
	}, func(o *Options) {
		o.Ledger, o.ConfigVersion, o.PromptCache = sink, "cfg-v1", opts
		o.Clock = func() time.Time { return now }
	})
	return &pcEnv{&acctEnv{execEnv: e, sink: sink, now: now}}
}

// wait waits for the affinity records in flight.
func (e *pcEnv) wait() { e.g.affinity.writes.wg.Wait() }

// prime serves one unrelated request on each of a and b, which report no
// cache tokens, so that both have the same measured latency and only the
// cost estimate tells them apart (otherwise one that has served a request
// wins the tie on its measured time to first token).
func (e *pcEnv) prime(t *testing.T) {
	t.Helper()
	for _, p := range []string{"a", "b"} {
		if r := e.do(EndpointChatCompletions, `{"model":"m@`+p+`","messages":[{"role":"user","content":"warm up"}]}`, nil); r.status != 200 {
			t.Fatalf("priming %s: %d %v", p, r.status, r.err)
		}
	}
	e.wait()
}

// affinity returns switchyard_prompt_cache_affinity_total{result}.
func (e *pcEnv) affinity(t *testing.T, result string) float64 {
	t.Helper()
	return metricValue(t, e.reg, "switchyard_prompt_cache_affinity_total", result)
}

var t2 = auth.Principal{TenantID: "t2", KeyID: "k1"}

// estAt is the input estimate, at token_ratio 1, of what position p of
// body's prefix chain covers: what a record there is bounded by.
func estAt(t *testing.T, body string, p int) int64 {
	t.Helper()
	req, err := schema.DecodeChatRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := promptcache.NewChain(req)
	if !ok {
		t.Fatal("NewChain failed")
	}
	return router.InputTokens(c.Bytes(p), 1)
}

// TestAffinityKeepsTheConversation: the first turn, served on b (pinned),
// records its prefix; the second turn, for the model, which would go to a
// on the tie, stays on b because b's estimate takes the recorded tokens
// at cached_input; the request line, the route reason, the metrics and
// the usage event say so.
func TestAffinityKeepsTheConversation(t *testing.T) {
	e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
	e.prime(t)
	// Steps go by call count: the first was the priming call.
	e.b.script(step{}, step{body: cachedBody(1200, 0, 1200)}, step{body: cachedBody(1300, 1200, 100)})

	first := e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
	if first.status != 200 {
		t.Fatalf("turn 1: %d %v", first.status, first.err)
	}
	if got := first.ann["prompt_cache"]; got != affinityMiss {
		t.Errorf("turn 1 prompt_cache = %v, want miss", got)
	}
	if first.ann["cached_tokens"] != int64(0) || first.ann["cache_write_tokens"] != int64(1200) {
		t.Errorf("turn 1 cached_tokens %v, cache_write_tokens %v", first.ann["cached_tokens"], first.ann["cache_write_tokens"])
	}
	e.wait()

	second := e.do(EndpointChatCompletions, pcTurn2, nil)
	if second.status != 200 || second.info.Provider != "b" {
		t.Fatalf("turn 2 served by %q (%d), want b; calls %s", second.info.Provider, second.status, e.calls())
	}
	if second.info.RouteReason != reasonPrefixAffinity || second.ann["route_reason"] != nil && second.ann["route_reason"] != reasonPrefixAffinity {
		t.Errorf("turn 2 route reason = %q", second.info.RouteReason)
	}
	// The record is bounded by the estimate of the prompt it covers: the
	// first turn's messages are far fewer than 1,200 tokens.
	if second.ann["prompt_cache"] != affinityHit || second.ann["prompt_cache_tokens"] != estAt(t, pcTurn1, 1) {
		t.Errorf("turn 2 prompt_cache %v, prompt_cache_tokens %v", second.ann["prompt_cache"], second.ann["prompt_cache_tokens"])
	}
	if second.ann["cached_tokens"] != int64(1200) || second.ann["cache_write_tokens"] != int64(100) {
		t.Errorf("turn 2 cached_tokens %v, cache_write_tokens %v", second.ann["cached_tokens"], second.ann["cache_write_tokens"])
	}
	// Two misses priming, one for turn 1, a hit for turn 2.
	if e.affinity(t, affinityMiss) != 3 || e.affinity(t, affinityHit) != 1 || e.affinity(t, affinityError) != 0 {
		t.Errorf("affinity metric: miss %v hit %v error %v", e.affinity(t, affinityMiss), e.affinity(t, affinityHit), e.affinity(t, affinityError))
	}
	// The ledger prices the cached tokens at cached_input: 0 uncached
	// input, 1,200 cached at 0.1, 100 written at input (no cache_write
	// price) and 2 output at 1: 120 + 100 + 2 = 222 µUSD-per-million, so
	// 0.000222 USD.
	evs := e.sink.events()
	ev := evs[len(evs)-1]
	if ev.Tokens.CachedInput != 1200 || ev.Tokens.CacheWrite != 100 || ev.Tokens.Input != 0 || ev.Cost.String() != "0.000222" {
		t.Errorf("turn 2 event: tokens %+v, cost %s; want 1200 cached, 100 written, cost 0.000222", ev.Tokens, ev.Cost)
	}
	if ev.RouteReason != reasonPrefixAffinity {
		t.Errorf("turn 2 event route_reason = %q", ev.RouteReason)
	}

	// Without the record (a fresh store), the same turn goes to a.
	cold := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
	cold.prime(t)
	if r := cold.do(EndpointChatCompletions, pcTurn2, nil); r.info.Provider != "a" || r.info.RouteReason != reasonCheapest {
		t.Errorf("cold turn 2 served by %q (%s), want a, cheapest_eligible", r.info.Provider, r.info.RouteReason)
	}
}

// TestAffinityRecords checks what a response records: the whole prompt
// and the tools-and-system prefix, scoped by tenant, for 5 minutes or an
// hour, only hashes, deployment ids, token counts and times; nothing when
// the provider reported no cache tokens, and the matched entry deleted
// then.
func TestAffinityRecords(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: promptcache.NewRedisStore(client)}, nil)
	e.a.script(step{body: cachedBody(900, 0, 900)})
	if r := e.do(EndpointChatCompletions, pcTurn1, nil); r.status != 200 {
		t.Fatalf("%d %v", r.status, r.err)
	}
	e.wait()
	keys := mr.Keys()
	if len(keys) != 2 {
		t.Fatalf("keys = %v, want the prompt's and the system prefix's", keys)
	}
	keyRE := regexp.MustCompile(`^sy:pa:v1:t1:[0-9a-f]{64}$`)
	values := map[string]bool{}
	for _, k := range keys {
		v, _ := mr.Get(k)
		if !keyRE.MatchString(k) || mr.TTL(k) != 5*time.Minute {
			t.Errorf("key %s (ttl %v)", k, mr.TTL(k))
		}
		values[v] = true
		for _, content := range []string{"careful", "prefix cache", "assistant", "user"} {
			if strings.Contains(k+v, content) {
				t.Errorf("the store holds content %q: %s = %s", content, k, v)
			}
		}
	}
	// An OpenAI-wire deployment caches implicitly: the whole prompt and
	// the system prefix are recorded, each min(900, its estimate).
	unix := e.now.Unix()
	prefix := fmt.Sprintf("v1|%d|%d|m@a", estAt(t, pcTurn1, 0), unix)
	if want := fmt.Sprintf("v1|%d|%d|m@a", estAt(t, pcTurn1, 1), unix); !values[want] || !values[prefix] {
		t.Errorf("values = %v, want %s and %s", values, want, prefix)
	}

	// Another tenant's identical conversation misses.
	e.a.script(step{body: cachedBody(1000, 0, 0)})
	if r := e.doAs(context.Background(), t2, EndpointChatCompletions, pcTurn2, nil); r.ann["prompt_cache"] != affinityMiss {
		t.Errorf("t2: prompt_cache = %v, want miss", r.ann["prompt_cache"])
	}
	e.wait()
	if n := len(mr.Keys()); n != 2 {
		t.Errorf("a response without cache tokens recorded: %d keys", n)
	}

	// t1's next turn matches on a; a reports nothing cached, so the
	// matched entry is deleted and nothing new is written.
	if r := e.do(EndpointChatCompletions, pcTurn2, nil); r.ann["prompt_cache"] != affinityHit || r.info.Provider != "a" {
		t.Fatalf("t1 turn 2: %v on %s", r.ann["prompt_cache"], r.info.Provider)
	}
	e.wait()
	if keys := mr.Keys(); len(keys) != 1 {
		t.Errorf("after a turn that cached nothing: keys %v, want only the prefix entry", keys)
	}

	// A request with 1-hour markers records for an hour.
	mr.FlushAll()
	e.a.script(step{body: cachedBody(900, 0, 900)})
	hour := strings.Replace(pcTurn1, `"content":"What is a prefix cache?"`, `"content":[{"type":"text","text":"What is a prefix cache?","cache_control":{"type":"ephemeral","ttl":"1h"}}]`, 1)
	e.do(EndpointChatCompletions, hour, nil)
	e.wait()
	for _, k := range mr.Keys() {
		if mr.TTL(k) != time.Hour {
			t.Errorf("1h request: %s ttl %v", k, mr.TTL(k))
		}
	}
}

// TestAffinitySkipped: no lookup and no record without affinity, for the
// legacy completions shim, and for a response-cache hit; the explain
// endpoint reads the store but neither counts nor writes.
func TestAffinitySkipped(t *testing.T) {
	off := false
	t.Run("affinity off", func(t *testing.T) {
		e := newPCEnv(t, config.PromptCachePolicy{Affinity: &off}, PromptCacheOptions{}, nil)
		e.a.script(step{body: cachedBody(900, 0, 900)})
		r := e.do(EndpointChatCompletions, pcTurn1, nil)
		e.wait()
		if _, ok := r.ann["prompt_cache"]; ok || e.affinity(t, affinityMiss) != 0 {
			t.Errorf("affinity off: prompt_cache %v, misses %v", r.ann["prompt_cache"], e.affinity(t, affinityMiss))
		}
		if n := e.g.affinity.store.(*promptcache.MemoryStore).Len(); n != 0 {
			t.Errorf("affinity off recorded %d entries", n)
		}
	})
	t.Run("legacy completions", func(t *testing.T) {
		e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
			c.Models[0].Deployments = c.Models[0].Deployments[1:2] // a only: served through the chat shim
			c.Models[0].Deployments[0].Capabilities = []string{"streaming", "stream_usage"}
		})
		e.a.script(step{body: cachedBody(900, 0, 900)})
		r := e.do(EndpointCompletions, `{"model":"m","prompt":"hi"}`, nil)
		e.wait()
		if _, ok := r.ann["prompt_cache"]; ok || e.affinity(t, affinityMiss) != 0 {
			t.Errorf("completions: %d, prompt_cache %v", r.status, r.ann["prompt_cache"])
		}
	})
	t.Run("explain reads but never writes or counts", func(t *testing.T) {
		e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
		e.b.script(step{body: cachedBody(1200, 0, 1200)})
		e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
		e.wait()
		store := e.g.affinity.store.(*promptcache.MemoryStore)
		before, misses := store.Len(), e.affinity(t, affinityMiss)
		r := e.do(EndpointExplain, pcTurn2, nil)
		e.wait()
		if r.status != 200 || !strings.Contains(r.body, `"prompt_cache": {`) || !strings.Contains(r.body, `"est_cached_tokens"`) {
			t.Fatalf("explain: %d %s", r.status, r.body)
		}
		if store.Len() != before || e.affinity(t, affinityMiss) != misses || e.affinity(t, affinityHit) != 0 {
			t.Errorf("explain wrote or counted: %d entries (was %d), hits %v", store.Len(), before, e.affinity(t, affinityHit))
		}
	})
	t.Run("a response-cache hit records nothing", func(t *testing.T) {
		e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
			c.Policies[0].Cache = exactOn
		})
		e.a.script(step{body: cachedBody(900, 0, 900)})
		e.do(EndpointChatCompletions, pcTurn1, nil)
		e.wait()
		e.g.cache.writes.wg.Wait()
		store := e.g.affinity.store.(*promptcache.MemoryStore)
		_ = store.Delete(context.Background(), nil)
		before := store.Len()
		hits := e.affinity(t, affinityHit) + e.affinity(t, affinityMiss)
		r := e.do(EndpointChatCompletions, pcTurn1, nil)
		e.wait()
		if r.info.Cache != "exact" || store.Len() != before || e.affinity(t, affinityHit)+e.affinity(t, affinityMiss) != hits {
			t.Errorf("exact hit: cache %q, entries %d (was %d)", r.info.Cache, store.Len(), before)
		}
	})
}

// failingAffinityStore is a promptcache.Store that fails, or hangs until its
// context is done.
type failingAffinityStore struct {
	hang bool
	mu   sync.Mutex
	sets int
}

func (s *failingAffinityStore) Get(ctx context.Context, keys []string) ([]promptcache.Entry, error) {
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("store down")
}

func (s *failingAffinityStore) Set(context.Context, []string, []promptcache.Entry, time.Duration) error {
	s.mu.Lock()
	s.sets++
	s.mu.Unlock()
	return errors.New("store down")
}

func (s *failingAffinityStore) Delete(context.Context, []string) error {
	return errors.New("store down")
}

// TestAffinityStoreFailure: a failing or hung store is a miss, counted as
// an error, within prompt_cache.lookup_timeout, and the request is served.
func TestAffinityStoreFailure(t *testing.T) {
	for _, hang := range []bool{false, true} {
		t.Run(fmt.Sprintf("hang=%v", hang), func(t *testing.T) {
			s := &failingAffinityStore{hang: hang}
			e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: s}, func(c *config.Config) {
				c.PromptCache.LookupTimeout = config.Duration(20 * time.Millisecond)
			})
			e.a.script(step{body: cachedBody(900, 0, 900)})
			start := time.Now()
			r := e.do(EndpointChatCompletions, pcTurn1, nil)
			elapsed := time.Since(start)
			e.wait()
			if r.status != 200 || r.ann["prompt_cache"] != affinityError || e.affinity(t, affinityError) != 1 {
				t.Errorf("status %d, prompt_cache %v, errors %v", r.status, r.ann["prompt_cache"], e.affinity(t, affinityError))
			}
			if elapsed > time.Second {
				t.Errorf("the request took %v with a hung store", elapsed)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.sets != 1 {
				t.Errorf("%d records attempted, want 1 (it fails and is dropped)", s.sets)
			}
		})
	}
}

// TestAffinityAcrossReplicas: two gateways sharing a Redis store share
// affinity; two with their own memory stores do not.
func TestAffinityAcrossReplicas(t *testing.T) {
	mr := miniredis.RunT(t)
	newClient := func() *redis.Client {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	r1 := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: promptcache.NewRedisStore(newClient())}, nil)
	r2 := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: promptcache.NewRedisStore(newClient())}, nil)
	r1.b.script(step{body: cachedBody(1200, 0, 1200)})
	r1.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
	r1.wait()
	r2.prime(t)
	r2.b.script(step{}, step{body: cachedBody(1300, 1200, 100)})
	if r := r2.do(EndpointChatCompletions, pcTurn2, nil); r.info.Provider != "b" || r.ann["prompt_cache"] != affinityHit {
		t.Errorf("replica 2 with Redis: served by %q, prompt_cache %v; want b, hit", r.info.Provider, r.ann["prompt_cache"])
	}

	m1 := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
	m2 := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
	m1.prime(t)
	m2.prime(t)
	m1.b.script(step{}, step{body: cachedBody(1200, 0, 1200)})
	m1.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
	m1.wait()
	if r := m2.do(EndpointChatCompletions, pcTurn2, nil); r.info.Provider != "a" || r.ann["prompt_cache"] != affinityMiss {
		t.Errorf("replica 2 in memory: served by %q, prompt_cache %v; want a, miss", r.info.Provider, r.ann["prompt_cache"])
	}
	if r := m1.do(EndpointChatCompletions, pcTurn2, nil); r.info.Provider != "b" {
		t.Errorf("replica 1 in memory: served by %q, want b", r.info.Provider)
	}
}

// TestAffinityObserveMode: in observe mode the served (pinned) decision
// ignores affinity, while the decision it measures uses it.
func TestAffinityObserveMode(t *testing.T) {
	e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
		c.Policies[0].RoutingMode = "observe"
	})
	e.prime(t)
	e.b.script(step{}, step{body: cachedBody(1200, 0, 1200)})
	e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
	e.wait()
	r := e.do(EndpointChatCompletions, pcTurn2, nil)
	if r.info.Provider != "a" || r.info.RouteReason != reasonObserve {
		t.Errorf("observe: served by %q (%s), want a, observe", r.info.Provider, r.info.RouteReason)
	}
	if r.ann["prompt_cache"] != affinityHit {
		t.Errorf("observe: prompt_cache = %v, want hit", r.ann["prompt_cache"])
	}
	rt := e.do(EndpointExplain, pcTurn2, nil)
	if !strings.Contains(rt.body, `"plan": [
    "m@b"`) {
		t.Errorf("the measured decision does not use affinity:\n%s", rt.body)
	}
}

// promptAdapter records each request's prompt-cache options and reports
// breakpoints as an adapter that placed them would.
type promptAdapter struct {
	*scripted
	mu   sync.Mutex
	opts []providers.PromptCache
}

func (a *promptAdapter) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	a.mu.Lock()
	a.opts = append(a.opts, req.PromptCache)
	a.mu.Unlock()
	if req.Breakpoints != nil {
		req.Breakpoints(providers.BreakpointsAuto, 2)
		req.Breakpoints(providers.BreakpointsClient, 0)
	}
	return a.scripted.Chat(ctx, req)
}

// TestBreakpointOptions: each attempt carries the effective policy's
// breakpoints and ttl, and the breakpoints it reports are counted by
// provider and source; the router prices the writes.
func TestBreakpointOptions(t *testing.T) {
	// a is an Anthropic provider whose deployment declares
	// prompt_caching, b an OpenAI-wire one.
	anthropicA := func(c *config.Config) {
		c.Providers[0].Type = "anthropic"
		c.Models[0].Deployments[1].Capabilities = []string{"streaming", "stream_usage", "prompt_caching"}
	}
	e := newPCEnv(t, config.PromptCachePolicy{Breakpoints: config.BreakpointsAuto, TTL: config.PromptCacheTTL1h}, PromptCacheOptions{}, anthropicA)
	pa := &promptAdapter{scripted: e.a}
	e.g.current().adapters["a"] = pa
	if r := e.do(EndpointChatCompletions, pcTurn1, nil); r.status != 200 {
		t.Fatalf("%d %v", r.status, r.err)
	}
	if !slices.Equal(pa.opts, []providers.PromptCache{{Auto: true, TTL1h: true}}) {
		t.Errorf("options = %+v", pa.opts)
	}
	if got := metricValue(t, e.reg, "switchyard_prompt_cache_breakpoints_total", "a", "auto"); got != 2 {
		t.Errorf("breakpoints_total{a,auto} = %v, want 2", got)
	}
	if got := metricValue(t, e.reg, "switchyard_prompt_cache_breakpoints_total", "a", "client"); got != 0 {
		t.Errorf("breakpoints_total{a,client} = %v, want 0", got)
	}

	// An OpenAI-wire deployment never gets automatic breakpoints.
	pb := &promptAdapter{scripted: e.b}
	e.g.current().adapters["b"] = pb
	e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
	if !slices.Equal(pb.opts, []providers.PromptCache{{TTL1h: true}}) {
		t.Errorf("OpenAI-wire options = %+v, want no automatic breakpoints", pb.opts)
	}

	off := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, anthropicA)
	po := &promptAdapter{scripted: off.a}
	off.g.current().adapters["a"] = po
	off.do(EndpointChatCompletions, pcTurn1, nil)
	if !slices.Equal(po.opts, []providers.PromptCache{{}}) {
		t.Errorf("default options = %+v, want none", po.opts)
	}
}

// TestAdmissionPricesCacheWrites: budget admission stays pessimistic with
// breakpoints: on a deployment the request carries breakpoints to, the
// input estimate is priced at cache_write (cache_write_1h for 1-hour
// markers), never at the cheaper input or cached_input. Client markers go
// to every deployment that caches at breakpoints (Anthropic, and an
// openai provider with forward_cache_control), automatic ones only to
// Anthropic ones with prompt_caching; a plain OpenAI-wire deployment is
// priced at input.
func TestAdmissionPricesCacheWrites(t *testing.T) {
	e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
		c.Providers[0].Type = "anthropic"         // a: with prompt_caching
		c.Providers[1].Type = "anthropic"         // b: without
		c.Providers[2].ForwardCacheControl = true // c: OpenAI-wire, forwarding markers
		c.Models[0].Deployments[1].Capabilities = []string{"streaming", "stream_usage", "prompt_caching"}
		for _, i := range []int{0, 1, 2} {
			d := &c.Models[0].Deployments[i]
			var err error
			if d.Pricing.CacheWrite, err = config.ParsePrice("1.25"); err != nil {
				t.Fatal(err)
			}
			if d.Pricing.CacheWrite1h, err = config.ParsePrice("2"); err != nil {
				t.Fatal(err)
			}
		}
	})
	s := e.g.current()
	dep := func(id string) *catalog.Deployment {
		res, err := s.catalog.Resolve(id)
		if err != nil {
			t.Fatal(err)
		}
		return res.Candidates[0]
	}
	onA, onB, onC := dep("m@a"), dep("m@b"), dep("m@c")
	client := promptcache.Markers{Count: 1, Positions: []int{1}}
	clientHour := promptcache.Markers{Count: 1, Hour: true, Positions: []int{1}}
	// 4,000,000 bytes is 1,000,000 input tokens: 1 USD at input on a and
	// b; on c, 3 at input and cache writes of 1.25 and 2 (below its input
	// price), so a write there is never priced below input.
	for _, tt := range []struct {
		name      string
		pc        promptState
		a, b, cee int64
	}{
		{"no breakpoints", promptState{}, 1_000_000, 1_000_000, 3_000_000},
		{"automatic 5-minute", promptState{auto: true}, 1_250_000, 1_000_000, 3_000_000},
		{"automatic 1-hour", promptState{auto: true, hour: true}, 2_000_000, 1_000_000, 3_000_000},
		{"client markers", promptState{markers: client}, 1_250_000, 1_250_000, 3_000_000},
		{"client 1-hour markers", promptState{markers: clientHour, hour: true}, 2_000_000, 2_000_000, 3_000_000},
	} {
		rec := &record{inBytes: 4_000_000, route: &routed{pc: tt.pc}}
		if got := s.estimate(rec, onA); got != tt.a {
			t.Errorf("%s on m@a: estimate %d µUSD, want %d", tt.name, got, tt.a)
		}
		if got := s.estimate(rec, onB); got != tt.b {
			t.Errorf("%s on m@b (Anthropic without prompt_caching): estimate %d µUSD, want %d", tt.name, got, tt.b)
		}
		if got := s.estimate(rec, onC); got != tt.cee {
			t.Errorf("%s on the forwarding OpenAI-wire m@c: estimate %d µUSD, want %d", tt.name, got, tt.cee)
		}
		// Admission never undershoots: whatever the provider bills for
		// the request's input (all of it written, at most), the estimate
		// covers it.
		for _, d := range []*catalog.Deployment{onA, onB, onC} {
			worst := d.Prices.Input.Float64()
			if tt.pc.sendsMarkers(d) {
				worst = max(worst, d.Prices.CacheWrite.Float64())
				if tt.pc.hour {
					worst = max(worst, d.Prices.CacheWrite1h.Float64())
				}
			}
			if got := s.estimate(rec, d); float64(got) < worst*1_000_000 {
				t.Errorf("%s on %s: estimate %d µUSD below the worst bill %v", tt.name, d.ID, got, worst*1_000_000)
			}
		}
	}

	// A forwarding OpenAI-wire deployment whose write price is above its
	// input is priced at the write price for client markers only: the
	// openai adapter places no automatic ones.
	e2 := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
		c.Providers[1].ForwardCacheControl = true // b
		var err error
		if c.Models[0].Deployments[2].Pricing.CacheWrite, err = config.ParsePrice("1.25"); err != nil {
			t.Fatal(err)
		}
	})
	res, _ := e2.g.current().catalog.Resolve("m@b")
	fwd := res.Candidates[0]
	if got := e2.g.current().estimate(&record{inBytes: 4_000_000, route: &routed{pc: promptState{markers: client}}}, fwd); got != 1_250_000 {
		t.Errorf("client markers on a forwarding host: %d µUSD, want 1250000", got)
	}
	if got := e2.g.current().estimate(&record{inBytes: 4_000_000, route: &routed{pc: promptState{auto: true}}}, fwd); got != 1_000_000 {
		t.Errorf("automatic markers on a forwarding host: %d µUSD, want 1000000 (none are placed)", got)
	}
}

// TestBudgetFilterUsesAdmissionsOutput (review N3): the remaining-budget
// filter prices the output as admission does: without max_tokens,
// admission charges 500 tokens even when routing.expected_output_tokens
// is higher, so a deployment that fits admission is not excluded.
func TestBudgetFilterUsesAdmissionsOutput(t *testing.T) {
	e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, func(c *config.Config) {
		c.Routing.ExpectedOutputTokens = 100_000
		c.Tenants[0].Budgets = []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: mustPrice(t, "0.01")}}
	})
	// m@a: routing estimates 100,000 output tokens (0.1 USD); admission
	// charges 500 (0.0005 USD) plus the input, within the 0.01 left.
	r := e.do(EndpointExplain, pcTurn1, nil)
	if r.status != 200 || strings.Contains(r.body, "remaining budget") {
		t.Errorf("explain: %d %s; want no candidate excluded by the remaining budget", r.status, r.body)
	}
	if served := e.do(EndpointChatCompletions, pcTurn1, nil); served.status != 200 || served.info.Provider != "a" {
		t.Errorf("served %d by %q, want 200 by a", served.status, served.info.Provider)
	}
}

// longTurn is a chat request whose system prompt and first question are
// each well above router.MinBreakpointTokens, and the client marker (if
// any) given on the question.
func longTurn(model, marker string) string {
	sys := strings.Repeat("You are a careful assistant who answers briefly. ", 120)
	q := strings.Repeat("What is a prefix cache, and why does it matter? ", 120)
	cc := ""
	if marker != "" {
		cc = `,"cache_control":` + marker
	}
	return `{"model":"` + model + `","messages":[{"role":"system","content":"` + sys + `"},` +
		`{"role":"user","content":[{"type":"text","text":"` + q + `"` + cc + `}]}]}`
}

// TestAffinityRecordsBreakpoints (H1): on an Anthropic deployment, which
// caches only at breakpoints, a response records the positions where
// breakpoints sat in the request sent, each bounded by its estimate: the
// automatic markers' (the system prefix and the last message), or the
// client's; a prefix with no breakpoint is never recorded. Records are
// counted in switchyard_prompt_cache_records_total.
func TestAffinityRecordsBreakpoints(t *testing.T) {
	anthropicA := func(c *config.Config) {
		c.Providers[0].Type = "anthropic"
		c.Models[0].Deployments[1].Capabilities = []string{"streaming", "stream_usage", "prompt_caching", "tools"}
	}
	keysOf := func(e *pcEnv, mr *miniredis.Miniredis) map[string]string {
		e.wait()
		out := map[string]string{}
		for _, k := range mr.Keys() {
			out[k], _ = mr.Get(k)
		}
		return out
	}
	newEnv := func(t *testing.T, pc config.PromptCachePolicy) (*pcEnv, *miniredis.Miniredis) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = client.Close() })
		e := newPCEnv(t, pc, PromptCacheOptions{Store: promptcache.NewRedisStore(client)}, anthropicA)
		e.a.script(step{body: cachedBody(5000, 0, 5000)})
		return e, mr
	}
	req, _ := schema.DecodeChatRequest([]byte(longTurn("m", "")))
	chain, _ := promptcache.NewChain(req)
	key := func(p int) string { return chain.Key("t1", p) }

	t.Run("automatic markers", func(t *testing.T) {
		e, mr := newEnv(t, config.PromptCachePolicy{Breakpoints: config.BreakpointsAuto})
		e.do(EndpointChatCompletions, longTurn("m@a", ""), nil)
		got := keysOf(e, mr)
		if len(got) != 2 || got[key(0)] == "" || got[key(1)] == "" {
			t.Fatalf("keys %v, want the prefix and the last message", got)
		}
		if want := fmt.Sprintf("v1|%d|", estAt(t, longTurn("m", ""), 0)); !strings.HasPrefix(got[key(0)], want) {
			t.Errorf("prefix entry %s, want %s… (bounded by its estimate)", got[key(0)], want)
		}
		if want := fmt.Sprintf("v1|%d|", min(5000, estAt(t, longTurn("m", ""), 1))); !strings.HasPrefix(got[key(1)], want) {
			t.Errorf("last-message entry %s, want %s… (min of T and its estimate)", got[key(1)], want)
		}
		if got := metricValue(t, e.reg, "switchyard_prompt_cache_records_total", recordWritten); got != 1 {
			t.Errorf("records written = %v", got)
		}
	})
	t.Run("a client marker on the last message only", func(t *testing.T) {
		e, mr := newEnv(t, config.PromptCachePolicy{})
		e.do(EndpointChatCompletions, longTurn("m@a", `{"type":"ephemeral"}`), nil)
		got := keysOf(e, mr)
		if len(got) != 1 || got[key(1)] == "" {
			t.Errorf("keys %v, want only the last message: no breakpoint sat after the system prompt", got)
		}
	})
	t.Run("a forward_cache_control host records only at client markers", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = client.Close() })
		e := newPCEnv(t, config.PromptCachePolicy{Breakpoints: config.BreakpointsAuto}, PromptCacheOptions{Store: promptcache.NewRedisStore(client)},
			func(c *config.Config) { c.Providers[1].ForwardCacheControl = true }) // b
		e.b.script(step{body: cachedBody(5000, 0, 5000)})
		e.do(EndpointChatCompletions, longTurn("m@b", `{"type":"ephemeral"}`), nil)
		if got := keysOf(e, mr); len(got) != 1 || got[key(1)] == "" {
			t.Errorf("keys %v, want only the marked last message", got)
		}
		mr.FlushAll()
		e.b.script(step{body: cachedBody(5000, 0, 5000)})
		e.do(EndpointChatCompletions, longTurn("m@b", ""), nil) // auto does not apply to it
		if got := keysOf(e, mr); len(got) != 0 {
			t.Errorf("keys %v, want none: the openai adapter places no automatic markers", got)
		}
	})
	t.Run("a tool marker with system content records no prefix", func(t *testing.T) {
		e, mr := newEnv(t, config.PromptCachePolicy{})
		body := strings.Replace(longTurn("m@a", `{"type":"ephemeral"}`), `"messages":`, `"tools":[{"type":"function","function":{"name":"f"},"cache_control":{"type":"ephemeral"}}],"messages":`, 1)
		e.do(EndpointChatCompletions, body, nil)
		req, _ := schema.DecodeChatRequest([]byte(body))
		c, _ := promptcache.NewChain(req)
		if got := keysOf(e, mr); len(got) != 1 || got[c.Key("t1", 1)] == "" {
			t.Errorf("keys %v, want only the last message: the tool marker ends before the system prompt", got)
		}
	})
	t.Run("no breakpoints, nothing recorded", func(t *testing.T) {
		e, mr := newEnv(t, config.PromptCachePolicy{})
		e.do(EndpointChatCompletions, longTurn("m@a", ""), nil)
		if got := keysOf(e, mr); len(got) != 0 {
			t.Errorf("keys %v, want none", got)
		}
	})
	t.Run("below the minimum, nothing recorded", func(t *testing.T) {
		e, mr := newEnv(t, config.PromptCachePolicy{Breakpoints: config.BreakpointsAuto})
		e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@a"`, 1), nil)
		if got := keysOf(e, mr); len(got) != 0 {
			t.Errorf("keys %v, want none for a prompt below %d tokens", got, router.MinBreakpointTokens)
		}
	})
	t.Run("deleted, dropped and failed records are counted", func(t *testing.T) {
		e := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{}, nil)
		e.prime(t)
		e.b.script(step{}, step{body: cachedBody(1200, 0, 1200)}, step{body: cachedBody(1300, 0, 0)})
		e.do(EndpointChatCompletions, strings.Replace(pcTurn1, `"m"`, `"m@b"`, 1), nil)
		e.wait()
		e.do(EndpointChatCompletions, pcTurn2, nil) // matched on b, which reports nothing cached
		e.wait()
		if got := metricValue(t, e.reg, "switchyard_prompt_cache_records_total", recordDeleted); got != 1 {
			t.Errorf("records deleted = %v, want 1", got)
		}
		s := &failingAffinityStore{}
		f := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: s}, nil)
		f.a.script(step{body: cachedBody(900, 0, 900)})
		f.do(EndpointChatCompletions, pcTurn1, nil)
		f.wait()
		if got := metricValue(t, f.reg, "switchyard_prompt_cache_records_total", recordError); got != 1 {
			t.Errorf("records failed = %v, want 1", got)
		}
		c := newPCEnv(t, config.PromptCachePolicy{}, PromptCacheOptions{Store: promptcache.NewCircuit(&failingAffinityStore{}, promptcache.CircuitOptions{Failures: 1})}, nil)
		c.a.script(step{body: cachedBody(900, 0, 900)})
		c.do(EndpointChatCompletions, pcTurn1, nil) // the lookup fails and opens the circuit
		c.wait()
		r := c.do(EndpointChatCompletions, pcTurn1, nil)
		c.wait()
		if r.ann["prompt_cache"] != affinitySkipped || metricValue(t, c.reg, "switchyard_prompt_cache_affinity_total", affinitySkipped) != 1 {
			t.Errorf("open circuit: prompt_cache %v", r.ann["prompt_cache"])
		}
		if got := metricValue(t, c.reg, "switchyard_prompt_cache_records_total", recordDropped); got != 2 {
			t.Errorf("records dropped with the circuit open = %v, want 2", got)
		}
	})
}
