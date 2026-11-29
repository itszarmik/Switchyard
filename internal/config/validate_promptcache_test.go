package config

import (
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// anthropicYAML returns a config whose provider c is an Anthropic
// provider serving chat model m (alongside a, an OpenAI-compatible one),
// with the cache_write_1h price given ("" for none), and the extra
// sections.
func anthropicYAML(price1h string, extra ...string) string {
	pricing := "{input: 1, output: 2, cache_write: 1.25"
	if price1h != "" {
		pricing += ", cache_write_1h: " + price1h
	}
	pricing += "}"
	s := "version: 1\nproviders:\n" + prov("a") +
		"  - id: c\n    type: anthropic\n    base_url: https://c.example\n" +
		"models:\n  - id: m\n    deployments:\n" +
		"      - {provider: a, upstream_model: up, pricing: {input: 1, output: 2}}\n" +
		"      - {provider: c, upstream_model: up, pricing: " + pricing + "}\n"
	for _, e := range extra {
		s += e
	}
	return s
}

func TestPromptCacheDefaults(t *testing.T) {
	cfg := mustLoad(t, cacheYAML(policiesYAML(
		"{id: none}",
		"{id: some, prompt_cache: {affinity: false, breakpoints: auto}}",
		"{id: ruled, rules: [{name: r, match: {key: k1}, set: {prompt_cache: {ttl: 1h}}}, {name: q, match: {key: k2}, set: {min_quality: 0.9}}]}",
	)), nil, nil).Config()

	on, off := true, false
	def := PromptCachePolicy{Affinity: &on, Breakpoints: BreakpointsOff, TTL: PromptCacheTTL5m}
	if diff := cmp.Diff(def, PromptCachePolicyWithDefaults(PromptCachePolicy{})); diff != "" {
		t.Errorf("PromptCachePolicyWithDefaults (-want +got):\n%s", diff)
	}
	tests := []struct {
		name string
		got  any
		want any
	}{
		{"unset policy block", cfg.Policies[0].PromptCache, def},
		{"partly set policy block", cfg.Policies[1].PromptCache, PromptCachePolicy{Affinity: &off, Breakpoints: BreakpointsAuto, TTL: PromptCacheTTL5m}},
		{"rule set.prompt_cache", *cfg.Policies[2].Rules[0].Set.PromptCache, PromptCachePolicy{Affinity: &on, Breakpoints: BreakpointsOff, TTL: PromptCacheTTL1h}},
		{"rule without set.prompt_cache", cfg.Policies[2].Rules[1].Set.PromptCache == nil, true},
		{"top-level prompt_cache", cfg.PromptCache, PromptCacheConfig{
			AffinityTTL: Duration(5 * time.Minute), Lookback: 8, LookupTimeout: Duration(20 * time.Millisecond), MaxEntries: 100000,
		}},
		{"affinity on by default", cfg.Policies[0].PromptCache.AffinityOn(), true},
		{"affinity off when set", cfg.Policies[1].PromptCache.AffinityOn(), false},
		{"a zero block has affinity on", PromptCachePolicy{}.AffinityOn(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, tt.got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}

	t.Run("breakpoints: off stays a string", func(t *testing.T) {
		// YAML 1.1 reads a bare off as false; the field is a string, so it
		// must stay "off".
		cfg := mustLoad(t, cacheYAML(policiesYAML("{id: p, prompt_cache: {breakpoints: off}}")), nil, nil).Config()
		if got := cfg.Policies[0].PromptCache.Breakpoints; got != BreakpointsOff {
			t.Errorf("breakpoints = %q, want off", got)
		}
	})
	t.Run("set values are kept", func(t *testing.T) {
		cfg := mustLoad(t, cacheYAML("prompt_cache: {affinity_ttl: 1h, lookback: 2, lookup_timeout: 5ms, max_entries: 3}\n"), nil, nil).Config()
		want := PromptCacheConfig{AffinityTTL: Duration(time.Hour), Lookback: 2, LookupTimeout: Duration(5 * time.Millisecond), MaxEntries: 3}
		if cfg.PromptCache != want {
			t.Errorf("prompt_cache = %+v, want %+v", cfg.PromptCache, want)
		}
	})
}

func TestPromptCacheValidation(t *testing.T) {
	pol := func(pc string) string { return policiesYAML("{id: p, prompt_cache: " + pc + "}") }
	const hourWarning = "1h breakpoints with an Anthropic deployment that has no pricing.cache_write_1h (m@c); its 1-hour cache writes are costed at cache_write, below what Anthropic bills (2× input)"
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"defaults", cacheYAML(policiesYAML("{id: p}")), nil},
		{"every value", cacheYAML(pol("{affinity: true, breakpoints: auto, ttl: 1h}")), nil},
		{"limits at the bounds", cacheYAML("prompt_cache: {affinity_ttl: 24h, lookback: 64, lookup_timeout: 1s, max_entries: 10000000}\n"), nil},
		{"lowest limits", cacheYAML("prompt_cache: {affinity_ttl: 1s, lookback: 1, lookup_timeout: 1ms, max_entries: 1}\n"), nil},

		{"unknown breakpoints", cacheYAML(pol("{breakpoints: always}")),
			[]want{errAt("policies[0].prompt_cache.breakpoints", `must be one of off, auto, got "always"`)}},
		{"unknown ttl", cacheYAML(pol("{ttl: 30m}")),
			[]want{errAt("policies[0].prompt_cache.ttl", `must be one of 5m, 1h, got "30m"`)}},
		{"affinity_ttl too short", cacheYAML("prompt_cache: {affinity_ttl: 500ms}\n"),
			[]want{errAt("prompt_cache.affinity_ttl", "must be between 1s and 24h0m0s, got 500ms")}},
		{"affinity_ttl too long", cacheYAML("prompt_cache: {affinity_ttl: 25h}\n"),
			[]want{errAt("prompt_cache.affinity_ttl", "got 25h0m0s")}},
		{"lookback too large", cacheYAML("prompt_cache: {lookback: 65}\n"),
			[]want{errAt("prompt_cache.lookback", "must be between 1 and 64, got 65")}},
		{"lookback negative", cacheYAML("prompt_cache: {lookback: -1}\n"),
			[]want{errAt("prompt_cache.lookback", "got -1")}},
		{"lookup_timeout too long", cacheYAML("prompt_cache: {lookup_timeout: 2s}\n"),
			[]want{errAt("prompt_cache.lookup_timeout", "must be at most 1s")}},
		{"max_entries too large", cacheYAML("prompt_cache: {max_entries: 10000001}\n"),
			[]want{errAt("prompt_cache.max_entries", "must be between 1 and 10000000")}},

		{"governance rule may set prompt_cache", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {prompt_cache: {affinity: false}}}]}")), nil},
		{"governance rule prompt_cache is validated", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {prompt_cache: {ttl: 2h}}}]}")),
			[]want{errAt("policies[0].rules[0].set.prompt_cache.ttl", `got "2h"`)}},
		{"quality rule may not set prompt_cache", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {task: coding}, set: {prompt_cache: {affinity: false}}}]}")),
			[]want{errAt("policies[0].rules[0].set.prompt_cache", msgQualityRuleSet)}},

		{"1h auto without the 1h price", anthropicYAML("", pol("{breakpoints: auto, ttl: 1h}")),
			[]want{warnAt("policies[0].prompt_cache.ttl", hourWarning)}},
		{"1h auto with the 1h price", anthropicYAML("2", pol("{breakpoints: auto, ttl: 1h}")), nil},
		{"5m auto needs no 1h price", anthropicYAML("", pol("{breakpoints: auto}")), nil},
		{"1h without auto needs no 1h price", anthropicYAML("", pol("{ttl: 1h}")), nil},
		{"the anthropic deployment denied", anthropicYAML("", policiesYAML("{id: p, deny: [m@c], prompt_cache: {breakpoints: auto, ttl: 1h}}")), nil},
		{"a rule with 1h auto", anthropicYAML("", policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {prompt_cache: {breakpoints: auto, ttl: 1h}}}]}")),
			[]want{warnAt("policies[0].rules[0].set.prompt_cache.ttl", hourWarning)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, tt.yaml, nil, nil), tt.wants...)
		})
	}
}

// TestPriceChangeCacheWrite1h checks that a dated change may set only the
// 1-hour write price, and that it applies from its date.
func TestPriceChangeCacheWrite1h(t *testing.T) {
	p := Pricing{Input: mustPrice(t, "1"), Changes: []PriceChange{{From: "2026-12-01", CacheWrite1h: mustPrice(t, "2")}}}
	if !p.Changes[0].Sets() {
		t.Fatal("a change with only cache_write_1h sets no price")
	}
	if p.At(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)).CacheWrite1h.IsSet() {
		t.Error("cache_write_1h set before the change")
	}
	if got := p.At(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)).CacheWrite1h; got.String() != "2" {
		t.Errorf("cache_write_1h after the change = %s, want 2", got)
	}
}

func TestForwardCacheControlValidation(t *testing.T) {
	ok := "version: 1\nproviders:\n" + prov("a", "forward_cache_control: true") + "models:\n" + chatModel("", "")
	checkProblems(t, problemsOf(t, ok, nil, nil))
	bad := anthropicYAML("", "") // provider c is anthropic
	bad = strings.Replace(bad, "    base_url: https://c.example\n", "    base_url: https://c.example\n    forward_cache_control: true\n", 1)
	checkProblems(t, problemsOf(t, bad, nil, nil), errAt("providers[1].forward_cache_control", "applies only to type openai providers"))
}
