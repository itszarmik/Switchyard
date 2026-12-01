package policy

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"switchyard/internal/config"
)

// defaultPromptCache is a prompt_cache block with every default.
var defaultPromptCache = config.PromptCachePolicyWithDefaults(config.PromptCachePolicy{})

// defaultHedging is a hedging block with every default.
var defaultHedging = config.HedgingPolicyWithDefaults(config.HedgingPolicy{})

// TestResolvePromptCache checks that the effective prompt_cache block is
// the base policy's, with defaults, replaced whole by a governance rule's
// set.prompt_cache, and that a configuration built by hand gets the
// defaults and has set.prompt_cache refused on a quality rule.
func TestResolvePromptCache(t *testing.T) {
	off := false
	cfg := &config.Config{
		Policies: []config.Policy{{
			ID:          "default",
			PromptCache: config.PromptCachePolicy{Breakpoints: config.BreakpointsAuto},
			Rules: []config.Rule{{Name: "r", Match: config.RuleMatch{Key: "k2"}, Set: config.PolicyOverride{
				PromptCache: &config.PromptCachePolicy{Affinity: &off},
			}}},
		}},
	}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	base := defaultPromptCache
	base.Breakpoints = config.BreakpointsAuto
	ruled := defaultPromptCache
	ruled.Affinity = &off
	for _, tt := range []struct {
		key  string
		want config.PromptCachePolicy
	}{{"k1", base}, {"k2", ruled}} {
		t.Run(tt.key, func(t *testing.T) {
			got, err := e.Resolve(config.Tenant{ID: "acme"}, tt.key, Request{Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got.PromptCache); diff != "" {
				t.Errorf("PromptCache (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("built-in policy", func(t *testing.T) {
		e, err := New(&config.Config{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := e.Resolve(config.Tenant{ID: "acme"}, "k", Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(defaultPromptCache, got.PromptCache); diff != "" || !got.PromptCache.AffinityOn() {
			t.Errorf("built-in PromptCache (-want +got):\n%s", diff)
		}
	})

	t.Run("quality rule may not set prompt_cache", func(t *testing.T) {
		bad := &config.Config{Policies: []config.Policy{{
			ID: "p",
			Rules: []config.Rule{{Name: "q", Match: config.RuleMatch{Task: "coding"}, Set: config.PolicyOverride{
				PromptCache: &config.PromptCachePolicy{},
			}}},
		}}}
		if _, err := New(bad); err == nil || !strings.Contains(err.Error(), "may only set min_quality and prefer") {
			t.Errorf("New = %v, want the quality rule rejected", err)
		}
	})
}
