package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"switchyard/internal/policy/expr"
	"switchyard/internal/policy/glob"
)

// Database policy limits' defaults and bounds (control_plane.policies).
const (
	// DefaultPoliciesPerTenant is control_plane.policies.max_per_tenant.
	DefaultPoliciesPerTenant = 20
	// DefaultPolicyRules is control_plane.policies.max_rules.
	DefaultPolicyRules = 64
	// DefaultOperatorPolicies is control_plane.policies.max_operator.
	DefaultOperatorPolicies = 500
	// MaxPoliciesPerTenant, MaxPolicyRules and MaxOperatorPolicies bound
	// what an operator may allow: every replica compiles every policy.
	MaxPoliciesPerTenant = 1000
	MaxPolicyRules       = 1000
	MaxOperatorPolicies  = 100_000
)

// LabelTenantPolicy stands, in metric labels, for every tenant policy's
// id, which is a tenant-chosen string (DESIGN §17.2).
const LabelTenantPolicy = "tenant_policy"

// TenantPolicyPrefix starts the id of every tenant policy,
// "~<tenant>.<name>": no config or operator policy id can contain "~" or
// ".".
const TenantPolicyPrefix = "~"

// TenantPolicyID returns the id of the tenant's policy name.
func TenantPolicyID(tenant, name string) string { return TenantPolicyPrefix + tenant + "." + name }

// TenantPolicyOf returns the tenant and name of a tenant policy id, and
// whether id is one.
func TenantPolicyOf(id string) (tenant, name string, ok bool) {
	rest, ok := strings.CutPrefix(id, TenantPolicyPrefix)
	if !ok {
		return "", "", false
	}
	tenant, name, ok = strings.Cut(rest, ".")
	return tenant, name, ok && idRE.MatchString(tenant) && idRE.MatchString(name)
}

// PolicyMetricLabel returns the policy id as a metric label: a tenant
// policy's is LabelTenantPolicy, every other is its id.
func PolicyMetricLabel(id string) string {
	if strings.HasPrefix(id, TenantPolicyPrefix) {
		return LabelTenantPolicy
	}
	return id
}

// What the tenant-written rules of one tenant policy's chain may cost on
// every request (DESIGN §13.4): at most MaxTenantChainGlobs glob
// conditions (match.model, each match.header and match.tags entry, each
// glob() in when) and MaxTenantChainUnits evaluation units (1 per rule,
// plus 1 per match condition and per when expression node).
const (
	MaxTenantChainGlobs = 32
	MaxTenantChainUnits = 2048
)

// TenantAuthored reports whether a tenant wrote the rule r of the
// flattened policy id: a rule of a tenant policy that is its own, or
// inherited from another of the tenant's policies, not from its base.
func TenantAuthored(id string, r *Rule) bool {
	if _, _, ok := TenantPolicyOf(id); !ok {
		return false
	}
	if r.From == "" {
		return true
	}
	_, _, ok := TenantPolicyOf(r.From)
	return ok
}

// TenantRuleCost returns how many glob conditions what the tenant wrote
// in p, a flattened tenant policy, has, and its evaluation units: per rule
// the tenant wrote, 1, plus 1 per match condition, per expression node,
// per class range of its globs and per entry of its set's lists; plus 1
// per entry of each list (allow, deny, prefer, require_tags) the tenant
// wrote. What p inherits from the operator's base is not counted.
func TenantRuleCost(p *Policy) (globs, units int) {
	ranges := func(pattern string) int {
		if g, err := glob.Compile(pattern); err == nil {
			return g.ClassRanges()
		}
		return 0
	}
	for _, leaf := range []string{"allow", "deny", "prefer", "require_tags"} {
		if !p.TenantWrote(leaf) {
			continue
		}
		for _, l := range [][]string{p.Allow, p.Deny, p.Prefer, p.RequireTags}[slices.Index([]string{"allow", "deny", "prefer", "require_tags"}, leaf)] {
			units += 1 + ranges(l)
		}
	}
	for i := range p.Rules {
		r := &p.Rules[i]
		if !TenantAuthored(p.ID, r) {
			continue
		}
		m := &r.Match
		conds := len(m.KeyTags) + len(m.Header) + len(m.Tags)
		for _, set := range []bool{m.Model != "", m.Profile != "", m.Task != "", m.DifficultyGte != 0, m.DifficultyLt != 0,
			m.Key != "", m.Stream != "", m.HasTools != "", m.HasImages != "", m.EstInputTokensGte != 0} {
			if set {
				conds++
			}
		}
		globs += len(m.Header) + len(m.Tags)
		if m.Model != "" {
			globs++
			conds += ranges(m.Model)
		}
		for _, g := range m.Header {
			conds += ranges(g)
		}
		for _, g := range m.Tags {
			conds += ranges(g)
		}
		s := &r.Set
		units += 1 + conds + len(s.Allow) + len(s.Deny) + len(s.Prefer) + len(s.RequireTags)
		if r.WhenExpr != "" {
			if prog, err := expr.CompileWith(r.WhenExpr, expr.Options{Tenant: true}); err == nil {
				globs += prog.Globs()
				units += prog.Nodes() + prog.ClassRanges()
			}
		}
	}
	return globs, units
}

// applyPolicyLimitDefaults fills control_plane.policies.
func applyPolicyLimitDefaults(l *PolicyLimits) {
	setDefault(&l.MaxPerTenant, DefaultPoliciesPerTenant)
	setDefault(&l.MaxRules, DefaultPolicyRules)
	setDefault(&l.MaxOperator, DefaultOperatorPolicies)
}

// validatePolicyLimits checks control_plane.policies.
func (st *loadState) validatePolicyLimits(c *Config) {
	l := &c.ControlPlane.Policies
	const base = "control_plane.policies"
	if l.Enabled && !c.ControlPlane.Enabled {
		st.errorAt(base+".enabled", "requires control_plane.enabled: database policies are stored in the control plane's database")
	}
	st.checkIntRange(base+".max_per_tenant", l.MaxPerTenant, 1, MaxPoliciesPerTenant)
	st.checkIntRange(base+".max_rules", l.MaxRules, 1, MaxPolicyRules)
	st.checkIntRange(base+".max_operator", l.MaxOperator, 1, MaxOperatorPolicies)
}

// markPolicySets records, on every policy, the fields the files (or the
// overrides) set, relative to the policy, so that flattening copies only
// those from a child.
func (st *loadState) markPolicySets(c *Config) {
	mark := func(path string) {
		rest, ok := strings.CutPrefix(path, "policies[")
		if !ok {
			return
		}
		n, rel, ok := strings.Cut(rest, "].")
		if !ok {
			return
		}
		i, err := strconv.Atoi(n)
		if err != nil || i < 0 || i >= len(c.Policies) {
			return
		}
		c.Policies[i].MarkSet(rel)
	}
	for path := range st.pos {
		if st.explicit(path) {
			mark(path)
		}
	}
	for path := range st.overridden {
		mark(path)
	}
}

// flattenPolicies replaces every config policy that extends another with
// its flattened form (DESIGN §13.3), and reports an unknown parent, a
// cycle or a chain deeper than MaxExtendsDepth at its extends, naming the
// chain. A policy that cannot be flattened gets the defaults of one that
// extends nothing, so that the rest of validation does not report
// follow-on errors.
func (st *loadState) flattenPolicies(c *Config) {
	byID := make(map[string]*Policy, len(c.Policies))
	extends := false
	for i := range c.Policies {
		p := &c.Policies[i]
		if _, dup := byID[p.ID]; !dup && p.ID != "" {
			byID[p.ID] = p
		}
		extends = extends || p.Extends != ""
	}
	if !extends {
		for i := range c.Policies {
			c.Policies[i].Meta.Set, c.Policies[i].Meta.Flat = nil, true
		}
		return
	}
	r := NewPolicyResolver(func(id string) *Policy { return byID[id] })
	out := make(map[int]Policy)
	for i := range c.Policies {
		p := &c.Policies[i]
		if p.Extends == "" || byID[p.ID] != p {
			continue // a root, or a duplicate id, which validation reports
		}
		ep := indexPath("policies", i) + ".extends"
		f, err := r.Resolve(p.ID)
		if err != nil {
			msg := err.Error()
			if !mayQuote(p.Extends) {
				msg = "extends an unknown policy"
			}
			st.errorAt(ep, msg)
			q := ClonePolicy(p)
			applyOnePolicyDefaults(&q, q.IsSet)
			out[i] = q
			continue
		}
		out[i] = *f
	}
	for i, p := range out {
		c.Policies[i] = p
	}
	// Every loaded policy is final: its defaults are applied with what its
	// file set, which Meta.Set no longer holds, so a resolver must take it
	// as it is (A1).
	for i := range c.Policies {
		c.Policies[i].Meta.Set, c.Policies[i].Meta.Flat = nil, true
	}
}

// policyPrefix is the path prefix CheckPolicy validates under and strips.
const policyPrefix = "policies[0]"

// CheckPolicy validates p, a policy that does not come from a config file
// (a database policy, DESIGN §17.2), against c, a loaded configuration,
// with the rules a config policy follows (see Load): its profiles,
// globs, tags, substitution, routing mode, baseline model, cost cap,
// on_unmet, rules (their when expressions included), shadow sampling (the
// judge and the shadow budget it needs), cache blocks (the embedding model
// the semantic cache needs), prompt_cache and hedging blocks and
// tenant_endpoints. p must be flattened (PolicyResolver), so that the
// fields it inherits are checked as it uses them; its own rules are the
// ones checked. Its id is the caller's to check. It returns the problems,
// errors and warnings, with paths within the policy such as
// "rules[0].when" ("" for the policy itself), sorted by path.
func CheckPolicy(c *Config, p *Policy) []Problem {
	st := newLoadState("", LoadOptions{})
	_, _, st.tenantPolicy = TenantPolicyOf(p.ID)
	models := make(map[string]*Model, len(c.Models))
	for i := range c.Models {
		if _, dup := models[c.Models[i].ID]; !dup {
			models[c.Models[i].ID] = &c.Models[i]
		}
	}
	refs := configRefs(c)
	if len(refs.profiles) == 0 {
		for n := range DefaultProfiles() {
			refs.profiles[n] = true
		}
	}
	base := policyPrefix
	st.validatePolicy(base, p, refs, models, c.Aliases)

	if r := p.Shadow.SampleRate; !(r >= 0 && r <= 1) {
		st.errorAt(base+".shadow.sample_rate", "must be between 0 and 1, got "+strconv.FormatFloat(r, 'g', -1, 64))
	} else if r > 0 {
		judge := c.Evaluation.Judge.Model
		var judgeDeps []namedDeployment
		switch {
		case judge == "":
			st.errorAt(base+".shadow.sample_rate", "shadow sampling needs evaluation.judge.model in the configuration")
		case !c.Evaluation.Shadow.DailyBudgetUSD.IsSet():
			st.errorAt(base+".shadow.sample_rate", "shadow sampling needs evaluation.shadow.daily_budget_usd in the configuration")
		default:
			judgeDeps, _ = chatDeployments(judge, models, providerTags(c), st.now)
		}
		st.checkSamplingPolicy(base, p, models, providerTags(c), judge, judgeDeps)
	}
	if at := st.checkPolicyCache(base, p); at != "" && c.SemanticCache.EmbeddingModel == "" {
		st.errorAt(at+".semantic.enabled", "the semantic cache needs semantic_cache.embedding_model in the configuration")
	}
	provs := make(map[string]*Provider, len(c.Providers))
	for i := range c.Providers {
		provs[c.Providers[i].ID] = &c.Providers[i]
	}
	st.checkPolicyPromptCache(base, p, c.Models, provs)
	if at := st.checkPolicyHedging(c, base, p); at != "" && c.Routing.Fallback.MaxDeployments == 1 {
		st.warnAt(at+".enabled", "hedging is enabled but routing.fallback.max_deployments is 1, so no plan has a deployment to hedge to")
	}
	if p.TenantEndpoints != "" {
		st.checkOneOf(base+".tenant_endpoints", p.TenantEndpoints, TenantEndpointsAllow, TenantEndpointsDeny)
	}
	if st.tenantPolicy {
		if globs, units := TenantRuleCost(p); globs > MaxTenantChainGlobs || units > MaxTenantChainUnits {
			st.errorAt(base+".rules", fmt.Sprintf("the tenant's rules in this policy's chain have %d glob conditions and cost %d evaluation units on every request; "+
				"at most %d and %d (each rule costs 1, plus 1 per match condition and per when expression node)",
				globs, units, MaxTenantChainGlobs, MaxTenantChainUnits))
		}
	}
	out := make([]Problem, 0, len(st.problems))
	for _, pr := range st.problems {
		pr.File, pr.Line = "", 0
		pr.Path = strings.TrimPrefix(strings.TrimPrefix(pr.Path, policyPrefix), ".")
		out = append(out, pr)
	}
	sortProblems(out)
	return out
}

// Errors returns the errors among ps.
func Errors(ps []Problem) []Problem {
	var out []Problem
	for _, p := range ps {
		if p.Severity == SeverityError {
			out = append(out, p)
		}
	}
	return out
}
