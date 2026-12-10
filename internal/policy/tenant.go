package policy

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"switchyard/internal/config"
)

// Tenant policies (DESIGN §13.4). A tenant policy, "~<tenant>.<name>",
// belongs to one tenant and only tightens the policy the operator
// assigned to that tenant (its base: the tenant's policy, else "default",
// else the built-in policy). For each request both are resolved, rules
// and headers included, and the result is the base's effective policy
// tightened by the tenant's: whatever rules either has, the tenant's can
// never loosen the base's.

// Affinity values shared by tightened prompt-cache blocks, so that
// tightening allocates nothing. Never modified.
var (
	affinityOn  = true
	affinityOff = false
)

// tightenTenant returns pe, the effective policy of a tenant's base
// policy parent, tightened by ce, that of the tenant's policy, for the
// same request. forced reports whether pe's profile was forced (by a
// budget's soft profile or a governance rule), which the tenant's then
// cannot replace.
//
//   - Allow lists hold together: Allow stays the base's and TenantAllow
//     is the tenant's, and a deployment must match both.
//   - Deny lists and required tags accumulate.
//   - The cost cap, the latency target and max_quality_drop take the lower
//     value, the quality bar and floor the higher; pinned substitution
//     and on_unmet: reject win.
//   - The tenant's profile applies only when the base allows callers to
//     select it and did not force its own; the allowed profiles are those
//     both allow.
//   - The caches, prompt-cache affinity and breakpoints, and hedging can
//     only be turned down or off (see tightenCache, tightenPromptCache,
//     tightenHedging).
//   - Routing mode, baseline model, shadow sampling and tenant endpoints
//     are the base's.
func tightenTenant(e *Engine, parent *compiled, pe, ce Effective, forced bool, soft string, hv headerValues) Effective {
	out := pe
	out.PolicyID, out.PolicyHash, out.PolicyChain = ce.PolicyID, ce.PolicyHash, ce.PolicyChain
	out.BasePolicyID, out.BaseHash = pe.PolicyID, pe.PolicyHash
	// MatchedRule stays the base's; the tenant's rules are reported apart.
	out.TenantRule, out.TenantQualityRule = ce.MatchedRule, ce.MatchedQualityRule
	if !forced && ce.Profile != pe.Profile {
		if exists, ok := e.selectable(parent, ce.Profile); exists && ok {
			out.Profile = ce.Profile
			out.Constraints.Objective = ce.Constraints.Objective
		}
	}
	// The tenant may raise the quality bar, but never above what the base
	// lets its callers ask for: the highest bar among the profiles the
	// base allows, or under a budget's soft threshold the soft profile's
	// (review round 1, A2).
	ceiling := parent.maxSelectableQuality
	if soft != "" {
		ceiling = e.profiles[soft].MinQuality
	}
	c := &out.Constraints
	c.MinQuality = max(pe.Constraints.MinQuality, min(ce.Constraints.MinQuality, ceiling))
	c.QualityFloor = max(pe.Constraints.QualityFloor, min(ce.Constraints.QualityFloor, ceiling))
	c.MaxTTFT = minPositive(pe.Constraints.MaxTTFT, ce.Constraints.MaxTTFT)

	out.AllowedProfiles = intersectAll(pe.AllowedProfiles, ce.AllowedProfiles)
	out.Allow = pe.Allow
	out.TenantAllow = nil
	if len(ce.Allow) > 0 {
		out.TenantAllow = ce.Allow
	}
	out.Deny = union(pe.Deny, ce.Deny)
	out.RequireTags = union(pe.RequireTags, ce.RequireTags)
	// The tenant's preferences first, then the base's it does not repeat.
	out.Prefer = union(ce.Prefer, pe.Prefer)
	if pe.Substitution == SubstitutionPinned || ce.Substitution == SubstitutionPinned {
		out.Substitution = SubstitutionPinned
	}
	out.MaxQualityDrop = min(pe.MaxQualityDrop, ce.MaxQualityDrop)
	out.MaxCostPerRequestNano = minPositive(pe.MaxCostPerRequestNano, ce.MaxCostPerRequestNano)
	if ce.OnUnmet == OnUnmetReject {
		out.OnUnmet = OnUnmetReject
	}
	out.Cache = tightenCache(pe.Cache, ce.Cache)
	out.PromptCache = tightenPromptCache(pe.PromptCache, ce.PromptCache)
	out.Hedging = tightenHedging(pe.Hedging, ce.Hedging)
	out.Warnings = headerWarnings(union(pe.Warnings, tenantProfileWarnings(ce.Warnings, out.Profile == ce.Profile)), &out, hv, soft)
	return out
}

// tenantProfileWarnings returns the tenant resolution's warnings without
// those saying the tenant's policy replaced or ignored the requested
// profile, unless applied: the tenant's profile is the one in force
// (review round 2, A13). Otherwise the base's profile is, and the base's
// own warnings say what happened to the request's profile.
func tenantProfileWarnings(warnings []string, applied bool) []string {
	tenantOnly := func(w string) bool {
		return strings.HasPrefix(w, warnProfileRule) || strings.HasPrefix(w, warnProfileNotAllowed)
	}
	if applied || !slices.ContainsFunc(warnings, tenantOnly) {
		return warnings
	}
	return slices.DeleteFunc(slices.Clone(warnings), tenantOnly)
}

// headerWarnings returns warnings without its cost, quality and latency
// header warnings, then one for each of those headers that the tightened
// eff did not apply, so that a warning always says what happened: the
// base's and the tenant's resolutions each judged the header against
// their own policy.
func headerWarnings(warnings []string, eff *Effective, hv headerValues, soft string) []string {
	numeric := func(w string) bool {
		switch w {
		case warnMaxCost, warnMinQuality, warnMinQualityCeiling, warnMinQualityBudget, warnMaxTTFT:
			return true
		}
		return false
	}
	if !slices.ContainsFunc(warnings, numeric) && hv.maxCostNano == 0 && !hv.hasMinQuality && hv.maxTTFT == 0 {
		return warnings
	}
	out := slices.DeleteFunc(slices.Clone(warnings), numeric)
	if c := hv.maxCostNano; c > 0 && eff.MaxCostPerRequestNano != c {
		out = append(out, warnMaxCost)
	}
	if q := hv.minQuality; hv.hasMinQuality && eff.Constraints.MinQuality != q {
		switch {
		case q < eff.Constraints.MinQuality:
			out = append(out, warnMinQuality)
		case soft != "":
			out = append(out, warnMinQualityBudget)
		default:
			out = append(out, warnMinQualityCeiling)
		}
	}
	if t := hv.maxTTFT; t > 0 && eff.Constraints.MaxTTFT != t {
		out = append(out, warnMaxTTFT)
	}
	return out
}

// minPositive returns the lower of a and b, where 0 means none.
func minPositive[T ~int64 | ~float64](a, b T) T {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	}
	return min(a, b)
}

// intersectAll returns the names in both a and b, where an empty list
// means every name; a when they share none, which leaves the base's set in
// force (a request then fails the tenant policy's own check).
func intersectAll(a, b []string) []string {
	switch {
	case len(b) == 0:
		return a
	case len(a) == 0:
		return b
	}
	var out []string
	for _, n := range a {
		if slices.Contains(b, n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return a
	}
	return out
}

// union returns a followed by the entries of b it lacks; a itself when b
// adds nothing, so that the common case allocates nothing.
func union(a, b []string) []string {
	if len(b)*(len(a)+len(b)) > 1024 {
		return unionSet(a, b)
	}
	return unionList(a, b)
}

// unionList is union by linear search, for short lists.
func unionList(a, b []string) []string {
	var out []string
	for _, s := range b {
		if !slices.Contains(a, s) && !slices.Contains(out, s) {
			if out == nil {
				out = slices.Clip(slices.Clone(a))
			}
			out = append(out, s)
		}
	}
	if out == nil {
		return a
	}
	return out
}

// unionSet is union for long lists, in time linear in their lengths
// (review round 2, A14): an operator's lists are not capped, and a tenant
// policy stored before its lists were capped is not refused when it is
// compiled.
func unionSet(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		seen[s] = struct{}{}
	}
	var out []string
	for _, s := range b {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		if out == nil {
			out = slices.Clip(slices.Clone(a))
		}
		out = append(out, s)
	}
	if out == nil {
		return a
	}
	return out
}

// tightenCache returns the cache block p (the base's) tightened by c (the
// tenant's): a cache is on only when both turn it on; TTLs, max_chars
// take the lower, min_similarity the higher value, and deterministic_only
// holds when either sets it. The scope is the narrower one: tenant is the
// widest; key and user share entries along different lines, so with one
// each neither cache is used.
func tightenCache(p, c config.CachePolicy) config.CachePolicy {
	out := p
	ex := &out.Exact
	ex.Enabled = p.Exact.Enabled && c.Exact.Enabled
	ex.TTL = min(p.Exact.TTL, c.Exact.TTL)
	ex.DeterministicOnly = p.Exact.DeterministicOnly || c.Exact.DeterministicOnly
	scopeOff := false
	switch {
	case p.Exact.Scope == c.Exact.Scope:
	case p.Exact.Scope == config.CacheScopeTenant:
		ex.Scope = c.Exact.Scope
	case c.Exact.Scope == config.CacheScopeTenant:
	default:
		scopeOff = true
	}
	se := &out.Semantic
	se.Enabled = p.Semantic.Enabled && c.Semantic.Enabled
	se.MinSimilarity = max(p.Semantic.MinSimilarity, c.Semantic.MinSimilarity)
	se.TTL = min(p.Semantic.TTL, c.Semantic.TTL)
	se.MaxChars = min(p.Semantic.MaxChars, c.Semantic.MaxChars)
	if scopeOff {
		ex.Enabled, se.Enabled = false, false
	}
	return out
}

// tightenPromptCache returns the prompt_cache block p tightened by c:
// affinity is on only when both turn it on, automatic breakpoints only
// when both ask for them, and their TTL is 1h only when both ask for it.
func tightenPromptCache(p, c config.PromptCachePolicy) config.PromptCachePolicy {
	out := p
	out.Affinity = &affinityOff
	if p.AffinityOn() && c.AffinityOn() {
		out.Affinity = &affinityOn
	}
	if c.Breakpoints != config.BreakpointsAuto {
		out.Breakpoints = config.BreakpointsOff
	}
	if c.TTL != config.PromptCacheTTL1h {
		out.TTL = config.PromptCacheTTL5m
	}
	return out
}

// tightenHedging returns the hedging block p tightened by c: hedging is on
// only when both turn it on; min_delay takes the higher value and the
// ratios the lower; the delay is p's, or the longer one when both are
// fixed.
func tightenHedging(p, c config.HedgingPolicy) config.HedgingPolicy {
	out := p
	out.Enabled = p.Enabled && c.Enabled
	if pd, ok := p.HedgeDelay(); ok {
		if cd, ok := c.HedgeDelay(); ok && cd > pd {
			out.Delay = c.Delay
		}
	}
	if c.MinDelayStd() > p.MinDelayStd() {
		out.MinDelay = c.MinDelay
	}
	out.MaxExtraCostRatio = min(p.MaxExtraCostRatio, c.MaxExtraCostRatio)
	out.BudgetRatio = min(p.BudgetRatio, c.BudgetRatio)
	return out
}

// WithPolicies returns an overlay of e, an engine built by New: e's
// profiles and configuration policies plus ps, the control plane's
// database policies (DESIGN §17.2), each flattened and validated. An
// overlay is built once per change of the policies or the configuration,
// never per request. prev, when not nil, is an earlier overlay of e: a
// policy whose flattened source is the same pointer is reused rather than
// compiled again. A policy that cannot be compiled, or whose id the
// configuration uses, is left out (so a tenant or key that names it
// fails, as with an unknown policy) and returned with its error.
func (e *Engine) WithPolicies(ps []*config.Policy, prev *Engine) (*Engine, map[string]error) {
	out := *e
	out.policies = make(map[string]*compiled, len(e.config)+len(ps))
	maps.Copy(out.policies, e.config)
	var errs map[string]error
	fail := func(id string, err error) {
		if errs == nil {
			errs = make(map[string]error)
		}
		errs[id] = err
	}
	for _, p := range ps {
		if _, clash := e.config[p.ID]; clash {
			fail(p.ID, fmt.Errorf("policy: the configuration defines policy %q", p.ID))
			continue
		}
		if prev != nil {
			if c := prev.policies[p.ID]; c != nil && c.src == p && prev.profilesSame(e) {
				out.policies[p.ID] = c
				continue
			}
		}
		c, err := e.compile(p)
		if err != nil {
			fail(p.ID, err)
			continue
		}
		out.policies[p.ID] = c
	}
	return &out, errs
}

// profilesSame reports whether e and o resolve profiles the same way (o's
// compiled policies are valid in e): they were built from the same
// configuration.
func (e *Engine) profilesSame(o *Engine) bool {
	return e.builtin == o.builtin
}

// Globs calls f with every glob of the allow, deny and prefer lists of
// every policy of the engine, its rules' lists included, so that a router
// can match them against its deployments ahead of requests (review round
// 3, A20/B21): every glob a resolved policy's lists hold is one of them.
// A glob may be passed more than once.
func (e *Engine) Globs(f func(glob string)) {
	lists := func(ls ...[]string) {
		for _, l := range ls {
			for _, g := range l {
				f(g)
			}
		}
	}
	visit := func(c *compiled) {
		if c == nil {
			return
		}
		lists(c.allow, c.deny, c.prefer)
		for _, rs := range [][]rule{c.governance, c.quality} {
			for i := range rs {
				s := &rs[i].Set
				lists(s.Allow, s.Deny, s.Prefer)
			}
		}
	}
	for _, c := range e.policies {
		visit(c)
	}
	visit(e.builtin)
}

// HasPolicy reports whether id names a policy of the engine, a database
// policy of an overlay included.
func (e *Engine) HasPolicy(id string) bool { return e.policies[id] != nil }

// PolicyHash returns the content hash of the policy id, or "".
func (e *Engine) PolicyHash(id string) string {
	if p := e.policies[id]; p != nil {
		return p.hash
	}
	return ""
}
