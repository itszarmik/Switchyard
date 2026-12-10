package policy

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
)

// dbPolicies flattens the database policy bodies (by id) over cfg's
// policies and returns them as the directory would hand them over.
func dbPolicies(t testing.TB, cfg *config.Config, bodies map[string]string) []*config.Policy {
	t.Helper()
	raw := make(map[string]*config.Policy, len(bodies))
	for id, body := range bodies {
		b, err := config.DecodePolicyBody([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		p, err := b.Policy(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		raw[id] = &p
	}
	r := config.NewPolicyResolver(func(id string) *config.Policy {
		if p := raw[id]; p != nil {
			return p
		}
		for i := range cfg.Policies {
			if cfg.Policies[i].ID == id {
				return &cfg.Policies[i]
			}
		}
		return nil
	})
	var out []*config.Policy
	for id := range raw {
		p, err := r.Resolve(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		out = append(out, p)
	}
	return out
}

// overlay returns e with the database policies bodies.
func overlay(t testing.TB, e *Engine, cfg *config.Config, bodies map[string]string) *Engine {
	t.Helper()
	o, errs := e.WithPolicies(dbPolicies(t, cfg, bodies), nil)
	if len(errs) > 0 {
		t.Fatalf("WithPolicies: %v", errs)
	}
	return o
}

func TestDatabasePolicyResolvesLikeConfig(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"ops-strict": `{"profile":"cheap","allowed_profiles":["cheap","balanced"],"baseline_model":"m","require_tags":["zdr"],
			"substitution":{"mode":"equivalent","max_quality_drop":0.1},"routing_mode":"observe","on_unmet":"reject"}`,
		"ops-child": `{"extends":"strict","rules":[{"name":"r","when":"stream","set":{"profile":"balanced"}}]}`,
	})
	r := Request{Model: "auto", Stream: true}
	want, err := e.Resolve(config.Tenant{ID: "x", Policy: "strict"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := o.Resolve(config.Tenant{ID: "x", Policy: "ops-strict"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	want.PolicyID, want.PolicyHash = got.PolicyID, got.PolicyHash
	if !effEqual(want, got) {
		t.Errorf("database policy resolves differently:\n%+v\n%+v", want, got)
	}
	child, err := o.Resolve(config.Tenant{ID: "x", Policy: "ops-child"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	if child.Profile != "balanced" || child.MatchedRule != "r" || !slices.Equal(child.PolicyChain, []string{"ops-child", "strict"}) {
		t.Errorf("child = %+v", child)
	}
	if child.PolicyHash == "" || child.PolicyHash == e.PolicyHash("strict") {
		t.Errorf("child hash %q", child.PolicyHash)
	}
	// The base engine is untouched, and an overlay of another engine's
	// source is not reused.
	if e.HasPolicy("ops-strict") || !o.HasPolicy("strict") {
		t.Error("overlay leaks into the base engine or loses the config's policies")
	}
}

func effEqual(a, b Effective) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func TestWithPoliciesReusesAndSkips(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	ps := dbPolicies(t, cfg, map[string]string{
		"ops":        `{"baseline_model":"m"}`,
		"strict":     `{"baseline_model":"m"}`,
		"ops-bad":    `{"profile":"nope"}`,
		"~acme.mine": `{"extends":"ops","max_cost_per_request_usd":"0.01"}`,
	})
	o, errs := e.WithPolicies(ps, nil)
	if len(errs) != 2 || errs["strict"] == nil || errs["ops-bad"] == nil {
		t.Fatalf("errs = %v, want strict (config clash) and ops-bad", errs)
	}
	o2, _ := e.WithPolicies(ps, o)
	if o2.policies["ops"] != o.policies["ops"] || o2.policies["~acme.mine"] != o.policies["~acme.mine"] {
		t.Error("unchanged policies are compiled again")
	}
	if o2.policies["strict"] != e.policies["strict"] {
		t.Error("a database policy replaced a config one")
	}
}

func TestTenantPolicyScope(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~acme.mine":  `{"extends":"default","max_cost_per_request_usd":"0.01"}`,
		"~other.mine": `{"extends":"default"}`,
	})
	acme := config.Tenant{ID: "acme", Keys: []config.APIKey{{ID: "k", Policy: "~acme.mine"}, {ID: "o", Policy: "~other.mine"}}}
	eff, err := o.Resolve(acme, "k", Request{Model: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if eff.PolicyID != "~acme.mine" || eff.BasePolicyID != "default" || eff.MaxCostPerRequestNano != 10_000_000 {
		t.Errorf("eff = %+v", eff)
	}
	if _, err := o.Resolve(acme, "o", Request{Model: "auto"}); err == nil || !o.Known(acme, "k") || o.Known(acme, "o") {
		t.Errorf("another tenant's policy resolves: %v", err)
	}
	// A tenant policy cannot be a tenant's base.
	bad := config.Tenant{ID: "acme", Policy: "~acme.mine"}
	if _, err := o.Resolve(bad, "", Request{Model: "auto"}); err == nil {
		t.Error("a tenant policy as the tenant's base resolves")
	}
	if o.TenantEndpointsAllowed(bad, "") {
		t.Error("TenantEndpointsAllowed for a tenant whose base is a tenant policy")
	}
}

func TestTenantTighteningTable(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"base": `{"baseline_model":"m","allow":["m@*"],"deny":["x@*"],"max_cost_per_request_usd":"0.50","routing_mode":"enforce",
			"allowed_profiles":["cheap","balanced"],"profile":"balanced","shadow":{"sample_rate":0},
			"cache":{"exact":{"enabled":true,"scope":"user","ttl":"1h"},"semantic":{"enabled":false}},
			"prompt_cache":{"breakpoints":"auto","ttl":"1h"},
			"hedging":{"enabled":true,"delay":"200ms","budget_ratio":0.1},
			"rules":[{"name":"batch","match":{"tags":{"feature":"batch"}},"set":{"profile":"cheap"}}]}`,
		"~t.loose": `{"extends":"base","allow":[],"deny":[],"max_cost_per_request_usd":"5","profile":"quality",
			"cache":{"exact":{"scope":"key","ttl":"48h"},"semantic":{"enabled":true}},
			"prompt_cache":{"ttl":"5m"},"hedging":{"delay":"1s","budget_ratio":0.5},
			"rules":[{"name":"anything","set":{"allow":["*"],"max_cost_per_request_usd":"100","on_unmet":"best_effort","substitution":{"mode":"equivalent"}}}]}`,
		"~t.tight": `{"extends":"base","allow":["m@a"],"deny":["m@b"],"max_cost_per_request_usd":"0.05","profile":"cheap",
			"on_unmet":"reject","cache":{"exact":{"enabled":false}},"hedging":{"enabled":false}}`,
	})
	tn := config.Tenant{ID: "t", Policy: "base", Keys: []config.APIKey{{ID: "loose", Policy: "~t.loose"}, {ID: "tight", Policy: "~t.tight"}}}
	base, err := o.Resolve(tn, "", Request{Model: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	loose, err := o.Resolve(tn, "loose", Request{Model: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case !slices.Equal(loose.Allow, []string{"m@*"}) || loose.TenantAllow == nil:
		t.Errorf("loose allow %v / %v", loose.Allow, loose.TenantAllow)
	case !slices.Contains(loose.Deny, "x@*"):
		t.Errorf("loose deny %v", loose.Deny)
	case loose.MaxCostPerRequestNano != base.MaxCostPerRequestNano:
		t.Errorf("loose cap %d, base %d", loose.MaxCostPerRequestNano, base.MaxCostPerRequestNano)
	case loose.Profile != "balanced":
		t.Errorf("loose profile %q: quality is not allowed by the base", loose.Profile)
	case loose.Cache.Exact.Enabled || loose.Cache.Semantic.Enabled:
		t.Errorf("loose cache %+v: key vs user scope turns it off, semantic stays off", loose.Cache)
	case loose.PromptCache.TTL != config.PromptCacheTTL5m || loose.PromptCache.Breakpoints != config.BreakpointsAuto:
		t.Errorf("loose prompt cache %+v", loose.PromptCache)
	case loose.Hedging.Delay != "1s" || loose.Hedging.BudgetRatio != 0.1 || !loose.Hedging.Enabled:
		t.Errorf("loose hedging %+v", loose.Hedging)
	case loose.Substitution != SubstitutionPinned || loose.OnUnmet != base.OnUnmet:
		t.Errorf("loose substitution/on_unmet %q %q", loose.Substitution, loose.OnUnmet)
	}
	tight, err := o.Resolve(tn, "tight", Request{Model: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case !slices.Equal(tight.TenantAllow, []string{"m@a"}) || !slices.Contains(tight.Deny, "m@b"):
		t.Errorf("tight allow/deny %v %v", tight.TenantAllow, tight.Deny)
	case tight.MaxCostPerRequestNano != 50_000_000 || tight.Profile != "cheap" || tight.OnUnmet != OnUnmetReject:
		t.Errorf("tight %+v", tight)
	case tight.Cache.Exact.Enabled || tight.Hedging.Enabled:
		t.Errorf("tight cache/hedging on")
	}
	// The base's rule forces its profile over the tenant's.
	batch, err := o.Resolve(tn, "tight", Request{Model: "auto", Tags: map[string]string{"feature": "batch"}})
	if err != nil || batch.Profile != "cheap" {
		t.Errorf("batch %v %q", err, batch.Profile)
	}
	sel, err := o.SelectableProfiles(tn, "tight")
	if err != nil || !slices.Equal(sel, []string{"balanced", "cheap"}) {
		t.Errorf("selectable %v %v", sel, err)
	}
}

// permits reports whether eff lets deployment id with tags serve, as
// router.PolicyReason decides it.
func permits(eff *Effective, id string, tags []string) bool {
	m := func(g string) bool { ok, err := path.Match(g, id); return err == nil && ok }
	if slices.ContainsFunc(eff.Deny, m) {
		return false
	}
	if len(eff.Allow) > 0 && !slices.ContainsFunc(eff.Allow, m) {
		return false
	}
	if len(eff.TenantAllow) > 0 && !slices.ContainsFunc(eff.TenantAllow, m) {
		return false
	}
	for _, t := range eff.RequireTags {
		if !slices.Contains(tags, t) {
			return false
		}
	}
	return true
}

// randomPolicy returns a random policy body, as JSON, extending extends
// when it is set. Rules may try to loosen anything.
func randomPolicy(rng *rand.Rand, extends string) string {
	pick := func(xs ...string) string { return xs[rng.IntN(len(xs))] }
	globs := []string{"m@*", "m@a", "m@b", "*", "x@*"}
	list := func() string {
		n := rng.IntN(3)
		s := "["
		for i := range n {
			if i > 0 {
				s += ","
			}
			s += strconv.Quote(pick(globs...))
		}
		return s + "]"
	}
	tags := func() string {
		return pick(`[]`, `["zdr"]`, `["eu"]`, `["zdr","eu"]`)
	}
	price := func() string { return strconv.Quote(pick("0.001", "0.01", "0.5", "3", "100")) }
	fields := map[string]string{}
	maybe := func(k, v string) {
		if rng.IntN(2) == 0 {
			fields[k] = v
		}
	}
	if extends != "" {
		fields["extends"] = strconv.Quote(extends)
	} else {
		fields["baseline_model"] = `"m"`
		maybe("routing_mode", pick(`"enforce"`, `"observe"`))
		maybe("tenant_endpoints", pick(`"allow"`, `"deny"`))
		maybe("shadow", `{"sample_rate":0}`)
	}
	maybe("profile", strconv.Quote(pick("cheap", "balanced", "quality", "fast")))
	maybe("allowed_profiles", pick(`[]`, `["cheap"]`, `["cheap","balanced"]`, `["quality","fast"]`))
	maybe("allow", list())
	maybe("deny", list())
	maybe("prefer", list())
	maybe("require_tags", tags())
	maybe("substitution", `{"mode":`+pick(`"pinned"`, `"equivalent"`)+`,"max_quality_drop":`+pick("0", "0.05", "0.3")+`}`)
	maybe("max_cost_per_request_usd", price())
	maybe("on_unmet", pick(`"best_effort"`, `"reject"`))
	maybe("cache", `{"exact":{"enabled":`+pick("true", "false")+`,"scope":`+pick(`"tenant"`, `"key"`, `"user"`)+
		`,"ttl":`+pick(`"1h"`, `"10m"`)+`,"deterministic_only":`+pick("true", "false")+`},"semantic":{"enabled":`+pick("true", "false")+
		`,"min_similarity":`+pick("0.9", "0.99")+`,"max_chars":`+pick("100", "5000")+`}}`)
	maybe("prompt_cache", `{"affinity":`+pick("true", "false")+`,"breakpoints":`+pick(`"auto"`, `"off"`)+`,"ttl":`+pick(`"5m"`, `"1h"`)+`}`)
	maybe("hedging", `{"enabled":`+pick("true", "false")+`,"delay":`+pick(`"auto"`, `"100ms"`, `"2s"`)+
		`,"min_delay":`+pick(`"0s"`, `"50ms"`, `"1s"`)+`,"max_extra_cost_ratio":`+pick("0.5", "1", "3")+`,"budget_ratio":`+pick("0.01", "0.5")+`}`)
	nr := rng.IntN(4)
	rules := "["
	for i := range nr {
		if i > 0 {
			rules += ","
		}
		cond := pick(`"match":{"key":"k1"}`, `"match":{"tags":{"f":"b*"}}`, `"when":"stream"`, `"when":"header(\"x-env\") == \"prod\""`, ``)
		name := `"name":"r` + strconv.Itoa(i) + `"`
		if rng.IntN(4) == 0 {
			// A quality rule: min_quality and prefer only.
			rules += `{` + name + `,"when":"difficulty >= 0.5","set":{"min_quality":` + pick("0.5", "0.95") + `,"prefer":` + list() + `}}`
			continue
		}
		set := map[string]string{}
		smaybe := func(k, v string) {
			if rng.IntN(2) == 0 {
				set[k] = v
			}
		}
		smaybe("profile", strconv.Quote(pick("cheap", "balanced", "quality", "fast")))
		smaybe("allow", list())
		smaybe("deny", list())
		smaybe("require_tags", tags())
		smaybe("min_quality", pick("0.1", "0.9"))
		smaybe("max_cost_per_request_usd", price())
		smaybe("on_unmet", pick(`"best_effort"`, `"reject"`))
		smaybe("substitution", `{"mode":`+pick(`"pinned"`, `"equivalent"`)+`}`)
		smaybe("cache", `{"exact":{"enabled":true,"scope":"tenant","ttl":"720h"},"semantic":{"enabled":true,"min_similarity":0.5}}`)
		smaybe("hedging", `{"enabled":true,"delay":"auto","budget_ratio":1,"max_extra_cost_ratio":100}`)
		smaybe("prompt_cache", `{"affinity":true,"breakpoints":"auto","ttl":"1h"}`)
		if extends == "" {
			smaybe("routing_mode", pick(`"enforce"`, `"observe"`))
		}
		s := "{"
		first := true
		for k, v := range set {
			if !first {
				s += ","
			}
			first = false
			s += strconv.Quote(k) + ":" + v
		}
		s += "}"
		if cond != "" {
			cond += ","
		}
		rules += `{` + name + `,` + cond + `"set":` + s + `}`
	}
	fields["rules"] = rules + "]"
	out := "{"
	first := true
	for k, v := range fields {
		if !first {
			out += ","
		}
		first = false
		out += strconv.Quote(k) + ":" + v
	}
	return out + "}"
}

// randomRequest returns a random request.
func randomRequest(rng *rand.Rand) Request {
	pick := func(xs ...string) string { return xs[rng.IntN(len(xs))] }
	h := http.Header{}
	r := Request{
		Model: "auto", Task: pick("coding", "general"), Difficulty: rng.Float64(), KeyID: pick("k1", "k2"),
		Headers: h, Tags: map[string]string{}, Stream: rng.IntN(2) == 0, EstInputTokens: rng.Int64N(10000),
		Now: time.Unix(rng.Int64N(1<<31), 0),
	}
	if rng.IntN(3) == 0 {
		r.Profile = pick("cheap", "balanced", "quality", "fast")
	}
	if rng.IntN(2) == 0 {
		h.Set("X-Env", pick("prod", "dev"))
	}
	if rng.IntN(3) == 0 {
		h.Set(HeaderMaxCostUSD, pick("0.01", "50"))
	}
	if rng.IntN(3) == 0 {
		h.Set(HeaderMinQuality, pick("0.7", "0.99"))
	}
	if rng.IntN(2) == 0 {
		r.Tags["f"] = pick("batch", "chat")
	}
	if rng.IntN(4) == 0 {
		h.Set(HeaderProfile, pick("cheap", "balanced", "quality", "fast"))
	}
	if rng.IntN(4) == 0 {
		h.Set(HeaderMaxTTFTMs, pick("100", "5000"))
	}
	if rng.IntN(3) == 0 {
		r.KeyTags = []string{pick("prod", "eu", "batch")}
	}
	return r
}

// configChainBases is mainConfig with configuration chains a tenant's
// base may be (A1's shape: a configuration policy that extends another).
var configChainBases = strings.Replace(mainConfig, "  - id: nobase\n", `  - id: nobase
  - id: cbase
    extends: strict
    max_cost_per_request_usd: "0.20"
    deny: ["x@*"]
    rules:
      - {name: cb-night, when: 'stream && has(tags.f)', set: {profile: cheap, min_quality: 0.7}}
  - id: cbase2
    extends: cbase
    allowed_profiles: [cheap, balanced, fast]
    hedging: {enabled: true, delay: 300ms}
`, 1)

// TestTenantPolicyNeverLooser is the property test of DESIGN §13.4: for
// random base and tenant policies (whose rules try to loosen everything)
// and random requests, the tenant policy's effective policy is never
// looser than the base's on any field, and at least as tight as the
// tenant's own resolution on the fields it tightens.
func TestTenantPolicyNeverLooser(t *testing.T) {
	e, cfg := newEngine(t, configChainBases)
	rng := rand.New(rand.NewPCG(18, 4))
	deployments := []struct {
		id   string
		tags []string
	}{{"m@a", nil}, {"m@b", []string{"zdr"}}, {"m@c", []string{"zdr", "eu"}}, {"x@a", []string{"eu"}}}
	checked := 0
	for i := range 3000 {
		// The base: a random database policy, or a configuration chain.
		baseID := []string{"base", "base", "cbase", "cbase2", "strict"}[rng.IntN(5)]
		bodies := map[string]string{"base": randomPolicy(rng, "")}
		if rng.IntN(3) == 0 {
			bodies["~t.mid"] = randomPolicy(rng, baseID)
			bodies["~t.child"] = randomPolicy(rng, "~t.mid")
		} else {
			bodies["~t.child"] = randomPolicy(rng, baseID)
		}
		o, errs := e.WithPolicies(dbPolicies(t, cfg, bodies), nil)
		if len(errs) > 0 {
			t.Fatalf("case %d: %v\n%v", i, errs, bodies)
		}
		baseTenant := config.Tenant{ID: "t", Policy: baseID, Keys: []config.APIKey{{ID: "k1", Tags: []string{"prod"}}, {ID: "k2"}}}
		tn := config.Tenant{ID: "t", Policy: baseID, Keys: []config.APIKey{{ID: "k1", Policy: "~t.child", Tags: []string{"prod"}}, {ID: "k2", Policy: "~t.child"}}}
		parent := o.policies[baseID]
		for range 5 {
			r := randomRequest(rng)
			soft := ""
			if rng.IntN(4) == 0 {
				soft = []string{"cheap", "balanced"}[rng.IntN(2)]
			}
			resolve := func(tn config.Tenant) (Effective, error) {
				if soft != "" {
					return o.ResolveDowngraded(tn, r.KeyID, r, soft)
				}
				return o.Resolve(tn, r.KeyID, r)
			}
			pe, perr := resolve(baseTenant)
			got, err := resolve(tn)
			if perr != nil {
				if err == nil {
					t.Fatalf("case %d: the base refuses (%v) but the tenant policy resolves", i, perr)
				}
				continue
			}
			if err != nil {
				var mns *ModelNotSupportedError
				if !errors.As(err, &mns) {
					t.Fatalf("case %d: %v", i, err)
				}
				continue
			}
			checked++
			ce, _ := o.Resolve(config.Tenant{ID: "t", Policy: "~t.child"}, r.KeyID, r)
			ceiling := parent.maxSelectableQuality
			if soft != "" {
				ceiling = o.profiles[soft].MinQuality
			}
			fail := func(what string) {
				t.Fatalf("case %d: %s\nbodies: %v\nrequest: %+v\nbase: %+v\ngot: %+v", i, what, bodies, r, pe, got)
			}
			if pe.MaxCostPerRequestNano > 0 && (got.MaxCostPerRequestNano <= 0 || got.MaxCostPerRequestNano > pe.MaxCostPerRequestNano) {
				fail("cost cap above the base's")
			}
			if ce.PolicyID != "" && ce.MaxCostPerRequestNano > 0 && got.MaxCostPerRequestNano > ce.MaxCostPerRequestNano {
				fail("cost cap above the tenant's")
			}
			if got.Constraints.MinQuality < pe.Constraints.MinQuality || got.Constraints.QualityFloor < pe.Constraints.QualityFloor {
				fail("quality bar below the base's")
			}
			// Two-sided: the tenant never asks for more than the base lets
			// its callers ask for.
			if got.Constraints.MinQuality > max(pe.Constraints.MinQuality, ceiling) ||
				got.Constraints.QualityFloor > max(pe.Constraints.QualityFloor, ceiling) {
				fail("quality bar above the base's ceiling")
			}
			if allowed := parent.allowedProfiles; len(allowed) > 0 {
				if got.Profile != pe.Profile && !slices.Contains(allowed, got.Profile) {
					fail("profile outside the base's allowed profiles")
				}
				for _, a := range got.AllowedProfiles {
					if !slices.Contains(allowed, a) {
						fail("allowed profile outside the base's")
					}
				}
			}
			if got.Constraints.Objective != o.profiles[got.Profile].Objective {
				fail("objective of another profile")
			}
			for _, p := range pe.Prefer {
				if !slices.Contains(got.Prefer, p) {
					fail("prefer lost the base's " + p)
				}
			}
			if pe.Constraints.MaxTTFT > 0 && (got.Constraints.MaxTTFT <= 0 || got.Constraints.MaxTTFT > pe.Constraints.MaxTTFT) {
				fail("latency target above the base's")
			}
			for _, d := range deployments {
				if permits(&got, d.id, d.tags) && !permits(&pe, d.id, d.tags) {
					fail("permits " + d.id + ", which the base does not")
				}
			}
			if pe.Substitution == SubstitutionPinned && got.Substitution != SubstitutionPinned || got.MaxQualityDrop > pe.MaxQualityDrop {
				fail("substitution looser")
			}
			if pe.OnUnmet == OnUnmetReject && got.OnUnmet != OnUnmetReject {
				fail("on_unmet looser")
			}
			if got.RoutingMode != pe.RoutingMode || got.BaselineModel != pe.BaselineModel ||
				got.ShadowSampleRate != pe.ShadowSampleRate || got.NoTenantEndpoints != pe.NoTenantEndpoints {
				fail("an operator-only field changed")
			}

			c, pc := got.Cache, pe.Cache
			if c.Exact.Enabled && (!pc.Exact.Enabled || c.Exact.TTL > pc.Exact.TTL || pc.Exact.DeterministicOnly && !c.Exact.DeterministicOnly ||
				pc.Exact.Scope != config.CacheScopeTenant && c.Exact.Scope != pc.Exact.Scope) {
				fail("exact cache looser")
			}
			if c.Semantic.Enabled && (!pc.Semantic.Enabled || c.Semantic.MinSimilarity < pc.Semantic.MinSimilarity ||
				c.Semantic.TTL > pc.Semantic.TTL || c.Semantic.MaxChars > pc.Semantic.MaxChars ||
				pc.Exact.Scope != config.CacheScopeTenant && c.Exact.Scope != pc.Exact.Scope) {
				fail("semantic cache looser")
			}
			p, pp := got.PromptCache, pe.PromptCache
			if p.AffinityOn() && !pp.AffinityOn() || p.Breakpoints == config.BreakpointsAuto && pp.Breakpoints != config.BreakpointsAuto ||
				p.TTL == config.PromptCacheTTL1h && pp.TTL != config.PromptCacheTTL1h {
				fail("prompt cache looser")
			}
			h, ph := got.Hedging, pe.Hedging
			if h.Enabled && (!ph.Enabled || h.MinDelayStd() < ph.MinDelayStd() || h.MaxExtraCostRatio > ph.MaxExtraCostRatio || h.BudgetRatio > ph.BudgetRatio) {
				fail("hedging looser")
			}
			if pd, ok := ph.HedgeDelay(); ok {
				if d, ok := h.HedgeDelay(); !ok || d < pd {
					fail("hedge delay shorter")
				}
			}
		}
	}
	if checked < 3000 {
		t.Errorf("only %d resolutions checked", checked)
	}
}

func TestTrace(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~acme.mine": `{"extends":"default","rules":[{"name":"nightly","when":"stream && time.hour >= 22","set":{"max_cost_per_request_usd":"0.01"}}]}`,
	})
	acme := config.Tenant{ID: "acme", Keys: []config.APIKey{{ID: "k", Policy: "~acme.mine", Tags: []string{"eu"}}}}
	r := Request{Model: "auto", KeyTags: []string{"eu"}, Stream: true, Now: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	tr := o.Trace(acme, "k", r)
	if len(tr) == 0 || tr[0].Policy != "~acme.mine" || tr[0].Rule != "nightly" || tr[0].Matched || tr[0].Failed != "when: time.hour >= 22" {
		t.Fatalf("trace[0] = %+v", tr)
	}
	var eu *RuleTrace
	for i := range tr {
		if tr[i].Rule == "eu-keys-stay-in-eu" && tr[i].Policy == "~acme.mine" {
			eu = &tr[i]
		}
	}
	if eu == nil || !eu.Matched || !eu.Applied || eu.From != "default" {
		t.Errorf("inherited rule trace = %+v", eu)
	}
	if tr[len(tr)-1].Policy != "default" {
		t.Errorf("the base's rules are not traced: %+v", tr[len(tr)-1])
	}
	// The base's rule is the operator's: the tenant's key sees its name and
	// outcome, the operator the condition.
	if got := tr[1]; got.Rule != "staging-is-cheap" || got.Failed != ConditionNotMet {
		t.Errorf("trace[1] = %+v", got)
	}
	if got := o.TraceFull(acme, "k", r)[1]; got.Failed != "match.header" {
		t.Errorf("full trace[1] = %+v", got)
	}
}
