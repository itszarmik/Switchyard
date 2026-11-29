package router

import (
	"slices"
	"testing"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
)

// cacheCatalog is two chat models of equal quality: big on an Anthropic
// provider c (input 3, output 15, cached_input 0.3, cache_write 3.75,
// cache_write_1h 6 USD per million tokens), and small on an
// OpenAI-compatible provider a (input 1, output 5, cached_input 0.1).
func cacheCatalog(tb testing.TB) *catalog.Catalog {
	tb.Helper()
	cfg := &config.Config{
		Providers: []config.Provider{{ID: "a", Type: "openai"}, {ID: "c", Type: "anthropic"}},
		Models: []config.Model{
			{ID: "big", Type: config.ModelTypeChat, TokenRatio: 1, Capabilities: []string{"prompt_caching"}, Quality: map[string]float64{"general": 0.9},
				Deployments: []config.Deployment{{Provider: "c", UpstreamModel: "big", Pricing: config.Pricing{
					Input: price(tb, "3"), Output: price(tb, "15"), CachedInput: price(tb, "0.3"),
					CacheWrite: price(tb, "3.75"), CacheWrite1h: price(tb, "6"),
				}, LatencyHint: config.LatencyHint{TTFTMs: 500}}}},
			{ID: "small", Type: config.ModelTypeChat, TokenRatio: 1, Quality: map[string]float64{"general": 0.9},
				Deployments: []config.Deployment{{Provider: "a", UpstreamModel: "small", Pricing: config.Pricing{
					Input: price(tb, "1"), Output: price(tb, "5"), CachedInput: price(tb, "0.1"),
				}, LatencyHint: config.LatencyHint{TTFTMs: 500}}}},
		},
	}
	c, err := catalog.New(cfg)
	if err != nil {
		tb.Fatal(err)
	}
	return c
}

// candidate returns the explanation of deployment id.
func candidate(tb testing.TB, e Explanation, id string) CandidateInfo {
	tb.Helper()
	i := slices.IndexFunc(e.Candidates, func(c CandidateInfo) bool { return c.Deployment == id })
	if i < 0 {
		tb.Fatalf("no candidate %s", id)
	}
	return e.Candidates[i]
}

// TestCacheAwareEstimate checks the cache-aware estimate with
// hand-computed numbers, for an auto request of 10,000 input tokens
// (40,000 bytes at token_ratio 1) and 500 output tokens.
//
// Cold, small@a costs 10,000 × 1 + 500 × 5 = 12,500 µUSD-per-million, so
// 0.0125 USD, and big@c 10,000 × 3 + 500 × 15 = 0.0375 USD.
func TestCacheAwareEstimate(t *testing.T) {
	r := New(cacheCatalog(t), nil, config.Routing{})
	base := autoInput()
	base.InputBytes = 40_000

	tests := []struct {
		name      string
		affinity  *Affinity
		bp, hour  bool
		primary   string
		bigCost   string
		bigCached int64
		bigNotes  []string
	}{
		{"cold, no breakpoints", nil, false, false, "small@a", "0.0375", 0, nil},
		// 10,000 × 3.75 + 500 × 15 = 0.045.
		{"cold, breakpoints: the write premium", nil, true, false, "small@a", "0.045", 0, []string{NoteCacheWrite}},
		// 10,000 × 6 + 500 × 15 = 0.0675.
		{"cold, 1h breakpoints", nil, true, true, "small@a", "0.0675", 0, []string{NoteCacheWrite}},
		// 9,000 × 0.3 + 1,000 × 3.75 + 500 × 15 = 0.0027 + 0.00375 +
		// 0.0075 = 0.01395 > 0.0125: the cold, cheaper model wins.
		{"warm 9,000 tokens: staying is dearer", &Affinity{Deployment: "big@c", Tokens: 9000, Match: "turn", ReadAuto: true}, true, false,
			"small@a", "0.01395", 9000, []string{NotePromptCacheWarm, NoteCacheWrite}},
		// 9,800 × 0.3 + 200 × 3.75 + 500 × 15 = 0.00294 + 0.00075 +
		// 0.0075 = 0.01119 < 0.0125: the warm model wins.
		{"warm 9,800 tokens: staying is cheaper", &Affinity{Deployment: "big@c", Tokens: 9800, Match: "turn", ReadAuto: true}, true, false,
			"big@c", "0.01119", 9800, []string{NotePromptCacheWarm, NoteCacheWrite}},
		// Without breakpoints Anthropic reads nothing: no discount, the
		// cold 0.0375.
		{"warm, no breakpoints: no read, no discount", &Affinity{Deployment: "big@c", Tokens: 9000, Match: "turn", ReadAuto: true}, false, false,
			"small@a", "0.0375", 0, nil},
		// Breakpoints, but none at or after the matched position within
		// the lookback: no discount, and the write premium.
		{"warm, breakpoints that cannot read it", &Affinity{Deployment: "big@c", Tokens: 9000, Match: "turn"}, true, false,
			"small@a", "0.045", 0, []string{NoteCacheWrite}},
		// More tokens than the estimate: everything is cached, nothing is
		// written. 10,000 × 0.3 + 500 × 15 = 0.0105.
		{"warm beyond the estimate", &Affinity{Deployment: "big@c", Tokens: 50_000, Match: "prompt", ReadAuto: true}, true, false,
			"big@c", "0.0105", 10_000, []string{NotePromptCacheWarm}},
		{"affinity elsewhere", &Affinity{Deployment: "gone@x", Tokens: 9000, Match: "turn", ReadAuto: true}, false, false,
			"small@a", "0.0375", 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := base
			in.Affinity, in.AutoBreakpoints, in.BreakpointsTTL1h = tt.affinity, tt.bp, tt.hour
			dec, err := r.Decide(in)
			if err != nil {
				t.Fatal(err)
			}
			if got := dec.Plan[0].Deployment.ID; got != tt.primary {
				t.Errorf("primary = %s, want %s", got, tt.primary)
			}
			big, small := candidate(t, dec.Explanation, "big@c"), candidate(t, dec.Explanation, "small@a")
			if big.EstCostUSD != tt.bigCost || big.EstCachedTokens != tt.bigCached || !slices.Equal(big.Notes, tt.bigNotes) {
				t.Errorf("big@c: cost %s, cached %d, notes %q; want %s, %d, %q",
					big.EstCostUSD, big.EstCachedTokens, big.Notes, tt.bigCost, tt.bigCached, tt.bigNotes)
			}
			// small@a is OpenAI-compatible: never a write, never warm here.
			if small.EstCostUSD != "0.0125" || small.EstCachedTokens != 0 || len(small.Notes) != 0 {
				t.Errorf("small@a: %+v", small)
			}
			if pc := dec.Explanation.PromptCache; (pc != nil) != (tt.affinity != nil) ||
				pc != nil && (pc.Deployment != tt.affinity.Deployment || pc.Tokens != tt.affinity.Tokens || pc.Match != tt.affinity.Match) {
				t.Errorf("explanation prompt_cache = %+v", pc)
			}
		})
	}

	t.Run("no write below MinBreakpointTokens", func(t *testing.T) {
		in := base
		in.InputBytes, in.AutoBreakpoints = 4*(MinBreakpointTokens-1), true
		dec, _ := r.Decide(in)
		// 1,023 × 3 + 500 × 15 = 0.010569.
		if big := candidate(t, dec.Explanation, "big@c"); big.EstCostUSD != "0.010569" || len(big.Notes) != 0 {
			t.Errorf("big@c below the minimum: %+v", big)
		}
	})

	t.Run("no write premium without prompt_caching", func(t *testing.T) {
		cfg := &config.Config{
			Providers: []config.Provider{{ID: "c", Type: "anthropic"}},
			Models: []config.Model{{ID: "m", Type: config.ModelTypeChat, TokenRatio: 1, Deployments: []config.Deployment{
				{Provider: "c", UpstreamModel: "m", Pricing: config.Pricing{Input: price(t, "3"), Output: price(t, "15"), CacheWrite: price(t, "3.75")}},
			}}},
		}
		cat, err := catalog.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		in := base
		in.AutoBreakpoints = true
		dec, err := New(cat, nil, config.Routing{}).Decide(in)
		if err != nil {
			t.Fatal(err)
		}
		// 10,000 × 3 + 500 × 15 = 0.0375: no write premium.
		if c := candidate(t, dec.Explanation, "m@c"); c.EstCostUSD != "0.0375" || len(c.Notes) != 0 && slices.Contains(c.Notes, NoteCacheWrite) {
			t.Errorf("without prompt_caching: %+v", c)
		}
	})

	t.Run("a forward_cache_control host caches at breakpoints", func(t *testing.T) {
		cfg := &config.Config{
			Providers: []config.Provider{{ID: "o", Type: "openai", ForwardCacheControl: true}},
			Models: []config.Model{{ID: "m", Type: config.ModelTypeChat, TokenRatio: 1, Capabilities: []string{"prompt_caching"}, Deployments: []config.Deployment{
				{Provider: "o", UpstreamModel: "m", Pricing: config.Pricing{Input: price(t, "3"), Output: price(t, "15"), CachedInput: price(t, "0.3"), CacheWrite: price(t, "3.75")}},
			}}},
		}
		cat, err := catalog.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		router := New(cat, nil, config.Routing{})
		for _, tt := range []struct {
			name             string
			client, auto, rd bool
			want             string
		}{
			// Only client markers reach it (the openai adapter places no
			// automatic ones): 10,000 × 3.75 + 500 × 15 = 0.045.
			{"client markers are writes", true, false, false, "0.045"},
			// Automatic markers are not placed: plain input, 0.0375.
			{"automatic markers do not apply", false, true, true, "0.0375"},
			// The discount needs a client marker that reads it: 9,000 ×
			// 0.3 + 1,000 × 3.75 + 500 × 15 = 0.01395.
			{"a readable client marker", true, false, true, "0.01395"},
			{"no marker, no discount", false, false, true, "0.0375"},
		} {
			in := base
			in.ClientBreakpoints, in.AutoBreakpoints = tt.client, tt.auto
			in.Affinity = &Affinity{Deployment: "m@o", Tokens: 9000, Match: "turn", ReadClient: tt.rd, ReadAuto: tt.rd}
			dec, err := router.Decide(in)
			if err != nil {
				t.Fatal(err)
			}
			if got := candidate(t, dec.Explanation, "m@o").EstCostUSD; got != tt.want {
				t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
			}
		}
	})

	t.Run("client markers are priced as writes without prompt_caching", func(t *testing.T) {
		cfg := &config.Config{
			Providers: []config.Provider{{ID: "c", Type: "anthropic"}},
			Models: []config.Model{{ID: "m", Type: config.ModelTypeChat, TokenRatio: 1, Deployments: []config.Deployment{
				{Provider: "c", UpstreamModel: "m", Pricing: config.Pricing{Input: price(t, "3"), Output: price(t, "15"), CacheWrite: price(t, "3.75")}},
			}}},
		}
		cat, err := catalog.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		in := base
		in.ClientBreakpoints = true
		dec, err := New(cat, nil, config.Routing{}).Decide(in)
		if err != nil {
			t.Fatal(err)
		}
		// The adapter forwards client markers to every Anthropic
		// deployment: 10,000 × 3.75 + 500 × 15 = 0.045.
		if c := candidate(t, dec.Explanation, "m@c"); c.EstCostUSD != "0.045" {
			t.Errorf("client markers without prompt_caching: %+v", c)
		}
	})

	t.Run("an implicit cache needs no breakpoints", func(t *testing.T) {
		in := base
		in.Affinity = &Affinity{Deployment: "small@a", Tokens: 9000, Match: "turn"}
		dec, _ := r.Decide(in)
		// 9,000 × 0.1 + 1,000 × 1 + 500 × 5 = 0.0044.
		if c := candidate(t, dec.Explanation, "small@a"); c.EstCostUSD != "0.0044" || c.EstCachedTokens != 9000 {
			t.Errorf("small@a: %+v", c)
		}
	})

	t.Run("the remaining budget reads the pessimistic estimate", func(t *testing.T) {
		in := base
		in.Affinity, in.AutoBreakpoints = &Affinity{Deployment: "big@c", Tokens: 9800, ReadAuto: true}, true
		// 0.02 USD left: warm big@c's estimate (0.01119) fits, but budget
		// admission prices it at 10,000 × 3.75 + 500 × 15 = 0.045, so it
		// is excluded and small@a (0.0125) serves rather than a 429.
		in.BudgetRemainingMicro = 20_000
		in.BudgetOut = 500
		dec, err := r.Decide(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := planIDs(dec.Plan); !slices.Equal(got, []string{"small@a"}) {
			t.Errorf("plan = %v, want only small@a", got)
		}
		if got := reasons(dec.Explanation)["big@c"]; got != "est cost 0.045 USD > remaining budget 0.02 USD" {
			t.Errorf("big@c excluded by %q", got)
		}
		// The pessimistic output is admission's: BudgetOut, whether it
		// is larger than the routing estimate (max_tokens 4,000) or
		// smaller (expected_output_tokens 2,000 without max_tokens, where
		// admission charges 500).
		in.Affinity, in.AutoBreakpoints = nil, false
		in.BudgetOut = 4000 // 10,000 × 1 + 4,000 × 5 = 0.03 > 0.02
		dec, _ = r.Decide(in)
		if got := reasons(dec.Explanation)["small@a"]; got != "est cost 0.03 USD > remaining budget 0.02 USD" {
			t.Errorf("small@a with max_tokens 4000 excluded by %q", got)
		}
		in.EstOut, in.BudgetOut = 2000, 500 // routing 10,000 + 10,000 = 0.02; admission 10,000 + 2,500 = 0.0125
		in.BudgetRemainingMicro = 15_000
		dec, err = r.Decide(in)
		if err != nil || dec.Plan[0].Deployment.ID != "small@a" {
			t.Errorf("expected_output_tokens above admission's: plan %v, err %v; want small@a kept", planIDs(dec.Plan), err)
		}
	})

	t.Run("the cost cap reads the cache-aware estimate", func(t *testing.T) {
		in := base
		in.Affinity, in.AutoBreakpoints = &Affinity{Deployment: "big@c", Tokens: 9800, ReadAuto: true}, true
		in.Policy.MaxCostPerRequestNano = 11_500_000 // 0.0115 USD: only warm big@c fits
		dec, err := r.Decide(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := planIDs(dec.Plan); !slices.Equal(got, []string{"big@c"}) {
			t.Errorf("plan = %v, want only the warm big@c", got)
		}
	})

	t.Run("unset cache prices fall back as accounting does", func(t *testing.T) {
		cfg := &config.Config{
			Providers: []config.Provider{{ID: "c", Type: "anthropic"}},
			Models: []config.Model{{ID: "m", Type: config.ModelTypeChat, TokenRatio: 1, Capabilities: []string{"prompt_caching"}, Deployments: []config.Deployment{
				{Provider: "c", UpstreamModel: "m", Pricing: config.Pricing{Input: price(t, "2"), Output: price(t, "4"), CacheWrite: price(t, "2.5")}},
			}}},
		}
		cat, err := catalog.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		in := base
		in.Affinity, in.AutoBreakpoints, in.BreakpointsTTL1h = &Affinity{Deployment: "m@c", Tokens: 4000, ReadAuto: true}, true, true
		dec, err := New(cat, nil, config.Routing{}).Decide(in)
		if err != nil {
			t.Fatal(err)
		}
		// Cached at input (no cached_input), the 1h write at cache_write
		// (no cache_write_1h): 4,000 × 2 + 6,000 × 2.5 + 500 × 4 = 0.025.
		if got := candidate(t, dec.Explanation, "m@c").EstCostUSD; got != "0.025" {
			t.Errorf("cost = %s, want 0.025", got)
		}
	})
}
