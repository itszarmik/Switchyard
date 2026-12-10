package config

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// policyByID returns the loaded policy id.
func policyByID(t *testing.T, c *Config, id string) *Policy {
	t.Helper()
	for i := range c.Policies {
		if c.Policies[i].ID == id {
			return &c.Policies[i]
		}
	}
	t.Fatalf("no policy %q", id)
	return nil
}

func TestExtendsFlattensConfigPolicies(t *testing.T) {
	yaml := withPolicies(`policies:
  - id: root
    baseline_model: m
    profile: cheap
    allow: ["m@*"]
    deny: ["m@b"]
    max_cost_per_request_usd: "0.50"
    on_unmet: reject
    substitution: {mode: equivalent, max_quality_drop: 0.2}
    cache: {exact: {enabled: true, ttl: 1h, scope: key}}
    hedging: {enabled: true, delay: 300ms, budget_ratio: 0.1}
    prompt_cache: {breakpoints: auto}
    rules:
      - {name: r-root, match: {key: k1}, set: {profile: balanced}}
  - id: mid
    extends: root
    profile: balanced
    cache: {exact: {enabled: false}}
    hedging: {max_extra_cost_ratio: 2}
    substitution: {max_quality_drop: 0}
    rules:
      - {name: r-mid, match: {key: k2}, set: {profile: quality}}
  - id: leaf
    extends: mid
    allow: []
    rules:
      - {name: r-leaf, when: 'stream && time.hour >= 22', set: {max_cost_per_request_usd: "0.1"}}
`)
	c := mustLoad(t, yaml, nil, nil).Config()
	leaf := policyByID(t, c, "leaf")
	if got, want := leaf.Chain(), []string{"leaf", "mid", "root"}; !slices.Equal(got, want) {
		t.Errorf("chain = %v, want %v", got, want)
	}
	var names, from []string
	for _, r := range leaf.Rules {
		names, from = append(names, r.Name), append(from, r.From)
	}
	if want := []string{"r-leaf", "r-mid", "r-root"}; !slices.Equal(names, want) {
		t.Errorf("rules = %v, want %v (child before parent)", names, want)
	}
	if want := []string{"", "mid", "root"}; !slices.Equal(from, want) {
		t.Errorf("rule from = %v, want %v", from, want)
	}
	if n := len(leaf.OwnRules()); n != 1 {
		t.Errorf("own rules = %d, want 1", n)
	}
	switch {
	case leaf.Profile != "balanced":
		t.Errorf("profile = %q, want balanced (from mid)", leaf.Profile)
	case leaf.Allow == nil || len(leaf.Allow) != 0:
		t.Errorf("allow = %#v, want an explicit empty list", leaf.Allow)
	case !slices.Equal(leaf.Deny, []string{"m@b"}):
		t.Errorf("deny = %v, want root's", leaf.Deny)
	case leaf.MaxCostPerRequestUSD.String() != "0.50" || leaf.OnUnmet != OnUnmetReject || leaf.BaselineModel != "m":
		t.Errorf("inherited scalars = %v %q %q", leaf.MaxCostPerRequestUSD, leaf.OnUnmet, leaf.BaselineModel)
	case leaf.Substitution.Mode != SubstitutionEquivalent || leaf.Substitution.MaxQualityDrop != 0:
		t.Errorf("substitution = %+v, want equivalent with mid's explicit 0", leaf.Substitution)
	case leaf.Cache.Exact.Enabled || leaf.Cache.Exact.Scope != CacheScopeKey || leaf.Cache.Exact.TTL.Std().Hours() != 1:
		t.Errorf("cache.exact = %+v, want root's merged with mid's enabled: false", leaf.Cache.Exact)
	case !leaf.Hedging.Enabled || leaf.Hedging.Delay != "300ms" || leaf.Hedging.BudgetRatio != 0.1 || leaf.Hedging.MaxExtraCostRatio != 2:
		t.Errorf("hedging = %+v, want merged field by field", leaf.Hedging)
	case leaf.PromptCache.Breakpoints != BreakpointsAuto || !leaf.PromptCache.AffinityOn():
		t.Errorf("prompt_cache = %+v", leaf.PromptCache)
	}
	if leaf.Meta.Set != nil {
		t.Errorf("Meta.Set is kept after loading: %v", leaf.Meta.Set)
	}
	root := policyByID(t, c, "root")
	if root.Meta.Chain != nil || root.Chain()[0] != "root" {
		t.Errorf("root chain = %v", root.Meta.Chain)
	}
	if PolicyHash(leaf) == PolicyHash(policyByID(t, c, "mid")) {
		t.Error("leaf and mid share a content hash")
	}
}

func TestExtendsErrors(t *testing.T) {
	chain := func(n int) string {
		s := "policies:\n  - {id: p0, baseline_model: m}\n"
		for i := 1; i <= n; i++ {
			s += "  - {id: p" + string(rune('0'+i)) + ", extends: p" + string(rune('0'+i-1)) + "}\n"
		}
		return s
	}
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"depth 4", withPolicies(chain(4)), nil},
		{"depth 5", withPolicies(chain(5)),
			[]want{errAt("policies[5].extends", "the extends chain p5 -> p4 -> p3 -> p2 -> p1 -> p0 is more than 4 deep")}},
		{"cycle", withPolicies(policiesYAML("{id: a, extends: b}", "{id: b, extends: a}")),
			[]want{errAt("policies[0].extends", "extends forms a cycle: a -> b -> a"),
				errAt("policies[1].extends", "extends forms a cycle: b -> a -> b")}},
		{"self", withPolicies(policiesYAML("{id: a, extends: a}")),
			[]want{errAt("policies[0].extends", "extends forms a cycle: a -> a")}},
		{"missing parent", withPolicies(policiesYAML("{id: a, baseline_model: m}", "{id: b, extends: a2}")),
			[]want{errAt("policies[1].extends", `extends unknown policy "a2" (chain b -> a2)`)}},
		{"missing grandparent", withPolicies(policiesYAML("{id: a, extends: zz}", "{id: b, extends: a}")),
			[]want{errAt("policies[0].extends", `extends unknown policy "zz" (chain a -> zz)`),
				errAt("policies[1].extends", `extends unknown policy "zz" (chain b -> a -> zz)`)}},
		{"when type error", withPolicies(policiesYAML(`{id: a, baseline_model: m, rules: [{name: r, when: 'model == 3'}]}`)),
			[]want{errAt("policies[0].rules[0].when", "1:7: == needs operands of the same type, got string and number")}},
		{"when content makes a quality rule", withPolicies(policiesYAML(`{id: a, baseline_model: m, rules: [{name: r, when: 'difficulty > 0.5', set: {profile: cheap}}]}`)),
			[]want{errAt("policies[0].rules[0].set.profile", "a quality rule")}},
		{"when quality rule may set min_quality", withPolicies(policiesYAML(`{id: a, baseline_model: m, rules: [{name: r, when: 'task == "coding"', set: {min_quality: 0.9}}]}`)), nil},
		{"when keeps a rule reachable", withPolicies(policiesYAML(`{id: a, baseline_model: m, rules: [{name: r, when: 'stream', set: {profile: cheap}}, {name: s, set: {profile: fast}}]}`)), nil},
		{"child rule names may repeat the parent's", withPolicies(policiesYAML(
			"{id: a, baseline_model: m, rules: [{name: r, match: {key: k}, set: {profile: cheap}}]}",
			"{id: b, extends: a, rules: [{name: r, match: {key: j}, set: {profile: fast}}]}")), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := problemsOf(t, tt.yaml, nil, nil)
			checkProblems(t, got, tt.wants...)
			if tt.wants == nil {
				for _, p := range got {
					if p.Severity == SeverityError {
						t.Errorf("unexpected error %v", p)
					}
				}
			}
		})
	}
}

func TestPolicyBodyRoundTrip(t *testing.T) {
	yaml := withPolicies(`policies:
  - id: full
    profile: cheap
    allowed_profiles: [cheap, balanced]
    allow: ["m@*"]
    deny: []
    prefer: ["m@a"]
    require_tags: [zdr]
    substitution: {mode: equivalent, max_quality_drop: 0}
    routing_mode: observe
    baseline_model: m
    max_cost_per_request_usd: "0.050"
    on_unmet: reject
    shadow: {sample_rate: 0}
    cache: {exact: {enabled: true, ttl: 90m, scope: user, deterministic_only: true}, semantic: {min_similarity: 0.9, max_chars: 100}}
    prompt_cache: {affinity: false, breakpoints: auto, ttl: 5m}
    hedging: {enabled: true, delay: 250ms, min_delay: 0s, max_extra_cost_ratio: 1.5, budget_ratio: 0.2}
    tenant_endpoints: deny
    rules:
      - name: night
        when: 'time.hour >= 22 || header("x-team") == "batch"'
        match: {model: "gpt-*", key_tags: [prod], header: {X-Env: "p*"}, tags: {team: a}, stream: "true", has_tools: "false"}
        set:
          profile: balanced
          allow: []
          deny: ["m@b"]
          substitution: {mode: pinned}
          max_cost_per_request_usd: "0.010"
          cache: {exact: {enabled: false}}
          prompt_cache: {breakpoints: "off"}
          hedging: {enabled: false, budget_ratio: 0.3}
      - {name: hard, match: {difficulty_gte: 0.5, est_input_tokens_gte: 100}, set: {min_quality: 0.9, prefer: ["m@a"]}}
`)
	p := policyByID(t, mustLoad(t, yaml, nil, nil).Config(), "full")
	data, err := json.Marshal(NewPolicyBody(p, false))
	if err != nil {
		t.Fatal(err)
	}
	b, err := DecodePolicyBody(data)
	if err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	got, err := b.Policy("full")
	if err != nil {
		t.Fatal(err)
	}
	ApplyPolicyDefaults(&got)
	got.Meta = PolicyMeta{Flat: true}
	if diff := cmp.Diff(*p, got); diff != "" {
		t.Errorf("YAML -> Policy -> JSON -> Policy (-want +got):\n%s\nbody: %s", diff, data)
	}
	if PolicyHash(p) != PolicyHash(&got) {
		t.Error("the round trip changes the content hash")
	}
	if !strings.Contains(string(data), `"max_cost_per_request_usd":"0.050"`) {
		t.Errorf("price is not kept exactly: %s", data)
	}
}

func TestPolicyBodyOwnFieldsAndDefaults(t *testing.T) {
	b, err := DecodePolicyBody([]byte(`{"extends":"base","hedging":{"budget_ratio":0},"substitution":{"max_quality_drop":0},
		"rules":[{"name":"r","set":{"hedging":{"max_extra_cost_ratio":0}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := b.Policy("~t.x")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"extends", "hedging.budget_ratio", "rules", "rules[0].set.hedging.max_extra_cost_ratio", "substitution.max_quality_drop"}
	if got := p.SetPaths(); !slices.Equal(got, want) {
		t.Errorf("set paths = %v, want %v", got, want)
	}
	// Stored form: only what the body sets.
	data, _ := json.Marshal(NewPolicyBody(&p, true))
	if got := string(data); got != `{"extends":"base","substitution":{"max_quality_drop":0},"rules":[{"name":"r","set":{"hedging":{"max_extra_cost_ratio":0}}}],"hedging":{"budget_ratio":0}}` {
		t.Errorf("own body = %s", got)
	}
	// A root with an explicit 0 keeps it; a missing one gets the default.
	b2, _ := DecodePolicyBody([]byte(`{"substitution":{"max_quality_drop":0},"hedging":{"enabled":true}}`))
	root, _ := b2.Policy("r")
	ApplyPolicyDefaults(&root)
	if root.Substitution.MaxQualityDrop != 0 || root.Hedging.BudgetRatio != DefaultHedgeBudgetRatio || root.RoutingMode != RoutingModeEnforce {
		t.Errorf("defaults = %+v %+v %q", root.Substitution, root.Hedging, root.RoutingMode)
	}
}

func TestDecodePolicyBodyStrict(t *testing.T) {
	for _, body := range []string{
		`{"budgets":[]}`,
		`{"profile":3}`,
		`{"rules":[{"name":"r","match":{"stream":"yes"}}]}`,
		`{} {}`,
		`{"max_cost_per_request_usd":0.5}`,
	} {
		if _, err := DecodePolicyBody([]byte(body)); err == nil {
			t.Errorf("%s: decoded", body)
		}
	}
	for _, tt := range []struct{ body, path string }{
		{`{"max_cost_per_request_usd":"abc"}`, "max_cost_per_request_usd"},
		{`{"cache":{"exact":{"ttl":"60"}}}`, "cache.exact.ttl"},
		{`{"hedging":{"min_delay":"-1s"}}`, "hedging.min_delay"},
		{`{"rules":[{"name":"r","set":{"max_cost_per_request_usd":"1e3"}}]}`, "rules[0].set.max_cost_per_request_usd"},
	} {
		b, err := DecodePolicyBody([]byte(tt.body))
		if err != nil {
			t.Fatalf("%s: %v", tt.body, err)
		}
		_, err = b.Policy("p")
		var be *BodyError
		if !errors.As(err, &be) || be.Path != tt.path {
			t.Errorf("%s: error %v, want a BodyError at %s", tt.body, err, tt.path)
		}
	}
}

func TestCheckPolicy(t *testing.T) {
	c := mustLoad(t, withPolicies(policiesYAML("{id: base, baseline_model: m}")), nil, nil).Config()
	resolve := func(body string) *Policy {
		t.Helper()
		b, err := DecodePolicyBody([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		p, err := b.Policy("~t.x")
		if err != nil {
			t.Fatal(err)
		}
		r := NewPolicyResolver(func(id string) *Policy {
			if id == "~t.x" {
				return &p
			}
			for i := range c.Policies {
				if c.Policies[i].ID == id {
					return &c.Policies[i]
				}
			}
			return nil
		})
		f, err := r.Resolve("~t.x")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	tests := []struct {
		body  string
		wants []want
	}{
		{`{"extends":"base","profile":"cheap"}`, nil},
		{`{"extends":"base","profile":"turbo"}`, []want{errAt("profile", `unknown profile "turbo"`)}},
		{`{"extends":"base","rules":[{"name":"r","when":"stream &&"}]}`, []want{errAt("rules[0].when", "1:10: expected an operand")}},
		{`{"extends":"base","cache":{"semantic":{"enabled":true}}}`, []want{errAt("cache.semantic.enabled", "semantic_cache.embedding_model")}},
		{`{"extends":"base","shadow":{"sample_rate":0.1}}`, []want{errAt("shadow.sample_rate", "evaluation.judge.model")}},
		{`{"extends":"base","tenant_endpoints":"maybe"}`, []want{errAt("tenant_endpoints", "must be one of allow, deny")}},
		{`{"extends":"base","hedging":{"budget_ratio":0}}`, []want{errAt("hedging.budget_ratio", "must be greater than 0")}},
		{`{"baseline_model":"nope"}`, []want{errAt("baseline_model", `unknown model "nope"`)}},
	}
	for _, tt := range tests {
		t.Run(tt.body, func(t *testing.T) {
			got := Errors(CheckPolicy(c, resolve(tt.body)))
			checkProblems(t, got, tt.wants...)
			if len(got) != len(tt.wants) {
				t.Errorf("got %v, want %d errors", got, len(tt.wants))
			}
		})
	}
}

func TestTenantPolicyID(t *testing.T) {
	id := TenantPolicyID("acme", "night")
	if id != "~acme.night" {
		t.Fatal(id)
	}
	if tn, n, ok := TenantPolicyOf(id); !ok || tn != "acme" || n != "night" {
		t.Errorf("TenantPolicyOf = %q %q %v", tn, n, ok)
	}
	for _, bad := range []string{"acme", "~acme", "~.x", "~a.B", "~a.b.c"} {
		if _, _, ok := TenantPolicyOf(bad); ok {
			t.Errorf("TenantPolicyOf(%q) ok", bad)
		}
	}
	if PolicyMetricLabel(id) != LabelTenantPolicy || PolicyMetricLabel("ops") != "ops" {
		t.Error("PolicyMetricLabel")
	}
}
