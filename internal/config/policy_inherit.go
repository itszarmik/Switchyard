package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"switchyard/internal/policy/expr"
)

// MaxExtendsDepth is how many extends links a policy's chain may follow
// to its root (DESIGN §13.3): a chain holds at most 5 policies.
const MaxExtendsDepth = 4

// policyLeaf is one field of a policy that a child either sets or
// inherits: its path relative to the policy, as the YAML and the JSON body
// spell it, and how to copy it from one policy to another.
type policyLeaf struct {
	path string
	copy func(dst, src *Policy)
}

// policyLeaves are the fields flattening copies from a child that sets
// them. Rules, which a child prepends to its parent's, and the id and
// extends, which are the child's own, are not among them.
var policyLeaves = []policyLeaf{
	{"profile", func(d, s *Policy) { d.Profile = s.Profile }},
	{"allowed_profiles", func(d, s *Policy) { d.AllowedProfiles = slices.Clone(s.AllowedProfiles) }},
	{"allow", func(d, s *Policy) { d.Allow = slices.Clone(s.Allow) }},
	{"deny", func(d, s *Policy) { d.Deny = slices.Clone(s.Deny) }},
	{"prefer", func(d, s *Policy) { d.Prefer = slices.Clone(s.Prefer) }},
	{"require_tags", func(d, s *Policy) { d.RequireTags = slices.Clone(s.RequireTags) }},
	{"substitution.mode", func(d, s *Policy) { d.Substitution.Mode = s.Substitution.Mode }},
	{"substitution.max_quality_drop", func(d, s *Policy) { d.Substitution.MaxQualityDrop = s.Substitution.MaxQualityDrop }},
	{"routing_mode", func(d, s *Policy) { d.RoutingMode = s.RoutingMode }},
	{"baseline_model", func(d, s *Policy) { d.BaselineModel = s.BaselineModel }},
	{"max_cost_per_request_usd", func(d, s *Policy) { d.MaxCostPerRequestUSD = s.MaxCostPerRequestUSD }},
	{"on_unmet", func(d, s *Policy) { d.OnUnmet = s.OnUnmet }},
	{"shadow.sample_rate", func(d, s *Policy) { d.Shadow.SampleRate = s.Shadow.SampleRate }},
	{"cache.exact.enabled", func(d, s *Policy) { d.Cache.Exact.Enabled = s.Cache.Exact.Enabled }},
	{"cache.exact.ttl", func(d, s *Policy) { d.Cache.Exact.TTL = s.Cache.Exact.TTL }},
	{"cache.exact.scope", func(d, s *Policy) { d.Cache.Exact.Scope = s.Cache.Exact.Scope }},
	{"cache.exact.deterministic_only", func(d, s *Policy) { d.Cache.Exact.DeterministicOnly = s.Cache.Exact.DeterministicOnly }},
	{"cache.semantic.enabled", func(d, s *Policy) { d.Cache.Semantic.Enabled = s.Cache.Semantic.Enabled }},
	{"cache.semantic.min_similarity", func(d, s *Policy) { d.Cache.Semantic.MinSimilarity = s.Cache.Semantic.MinSimilarity }},
	{"cache.semantic.ttl", func(d, s *Policy) { d.Cache.Semantic.TTL = s.Cache.Semantic.TTL }},
	{"cache.semantic.max_chars", func(d, s *Policy) { d.Cache.Semantic.MaxChars = s.Cache.Semantic.MaxChars }},
	{"prompt_cache.affinity", func(d, s *Policy) { d.PromptCache.Affinity = clonePtr(s.PromptCache.Affinity) }},
	{"prompt_cache.breakpoints", func(d, s *Policy) { d.PromptCache.Breakpoints = s.PromptCache.Breakpoints }},
	{"prompt_cache.ttl", func(d, s *Policy) { d.PromptCache.TTL = s.PromptCache.TTL }},
	{"hedging.enabled", func(d, s *Policy) { d.Hedging.Enabled = s.Hedging.Enabled }},
	{"hedging.delay", func(d, s *Policy) { d.Hedging.Delay = s.Hedging.Delay }},
	{"hedging.min_delay", func(d, s *Policy) { d.Hedging.MinDelay = clonePtr(s.Hedging.MinDelay) }},
	{"hedging.max_extra_cost_ratio", func(d, s *Policy) { d.Hedging.MaxExtraCostRatio = s.Hedging.MaxExtraCostRatio }},
	{"hedging.budget_ratio", func(d, s *Policy) { d.Hedging.BudgetRatio = s.Hedging.BudgetRatio }},
	{"tenant_endpoints", func(d, s *Policy) { d.TenantEndpoints = s.TenantEndpoints }},
}

// clonePtr returns a copy of *p, or nil.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// IsSet reports whether the policy's source sets the field at path,
// relative to the policy (such as "cache.exact.enabled"). A policy built
// by hand sets nothing.
func (p *Policy) IsSet(path string) bool { return p.Meta.Set[path] }

// SetPaths returns the paths of the fields the policy's source sets,
// sorted.
func (p *Policy) SetPaths() []string {
	out := make([]string, 0, len(p.Meta.Set))
	for k := range p.Meta.Set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// MarkSet records that the policy's source sets the fields at paths: for
// a policy built in code that flattening should treat as given.
func (p *Policy) MarkSet(paths ...string) {
	if p.Meta.Set == nil {
		p.Meta.Set = make(map[string]bool, len(paths))
	}
	for _, s := range paths {
		p.Meta.Set[s] = true
	}
}

// Chain returns the policy's inheritance chain once flattened: its own id,
// then each ancestor's, root last. A policy that extends nothing is its
// own chain.
func (p *Policy) Chain() []string {
	if len(p.Meta.Chain) == 0 {
		return []string{p.ID}
	}
	return slices.Clone(p.Meta.Chain)
}

// LeafFrom returns the id of the policy of the chain the flattened
// policy's leaf (such as "deny") comes from: the policy that set it, or the
// chain's root.
func (p *Policy) LeafFrom(leaf string) string {
	if id, ok := p.Meta.FieldFrom[leaf]; ok {
		return id
	}
	chain := p.Chain()
	return chain[len(chain)-1]
}

// TenantWrote reports whether the leaf of the flattened tenant policy p
// was written by a tenant (by one of the tenant's own policies), not
// inherited from the operator's base.
func (p *Policy) TenantWrote(leaf string) bool {
	_, _, ok := TenantPolicyOf(p.LeafFrom(leaf))
	return ok
}

// OwnRules returns the policy's own rules, without those it inherits.
func (p *Policy) OwnRules() []Rule { return p.Rules[:len(p.Rules)-p.Meta.Inherited] }

// RuleIsQuality reports whether r is a quality rule (see IsQualityRule):
// its match uses task, difficulty or input size, or its when expression
// reads task, difficulty or est_input_tokens. An expression that does not
// compile counts by its match alone; validation reports it.
func RuleIsQuality(r *Rule) bool {
	if IsQualityRule(&r.Match) {
		return true
	}
	if r.WhenExpr == "" {
		return false
	}
	prog, err := expr.Compile(r.WhenExpr)
	return err == nil && prog.ReadsContent()
}

// ClonePolicy returns a copy of p that shares no slices, maps or pointers
// with it.
func ClonePolicy(p *Policy) Policy {
	c := *p
	c.AllowedProfiles = slices.Clone(p.AllowedProfiles)
	c.Allow, c.Deny = slices.Clone(p.Allow), slices.Clone(p.Deny)
	c.Prefer, c.RequireTags = slices.Clone(p.Prefer), slices.Clone(p.RequireTags)
	c.PromptCache.Affinity = clonePtr(p.PromptCache.Affinity)
	c.Hedging.MinDelay = clonePtr(p.Hedging.MinDelay)
	c.Meta.Chain = slices.Clone(p.Meta.Chain)
	if p.Meta.FieldFrom != nil {
		c.Meta.FieldFrom = make(map[string]string, len(p.Meta.FieldFrom))
		for k, v := range p.Meta.FieldFrom {
			c.Meta.FieldFrom[k] = v
		}
	}
	if p.Meta.Set != nil {
		c.Meta.Set = make(map[string]bool, len(p.Meta.Set))
		for k, v := range p.Meta.Set {
			c.Meta.Set[k] = v
		}
	}
	if p.Rules != nil {
		c.Rules = make([]Rule, len(p.Rules))
		for i := range p.Rules {
			c.Rules[i] = cloneRule(&p.Rules[i])
		}
	}
	return c
}

// cloneRule returns a copy of r that shares nothing with it.
func cloneRule(r *Rule) Rule {
	c := *r
	m := &c.Match
	m.KeyTags = slices.Clone(r.Match.KeyTags)
	if r.Match.Header != nil {
		m.Header = make(map[string]string, len(r.Match.Header))
		for k, v := range r.Match.Header {
			m.Header[k] = v
		}
	}
	if r.Match.Tags != nil {
		m.Tags = make(map[string]string, len(r.Match.Tags))
		for k, v := range r.Match.Tags {
			m.Tags[k] = v
		}
	}
	s := &c.Set
	s.Prefer, s.Allow = slices.Clone(r.Set.Prefer), slices.Clone(r.Set.Allow)
	s.Deny, s.RequireTags = slices.Clone(r.Set.Deny), slices.Clone(r.Set.RequireTags)
	s.Cache = clonePtr(r.Set.Cache)
	if pc := clonePtr(r.Set.PromptCache); pc != nil {
		pc.Affinity = clonePtr(pc.Affinity)
		s.PromptCache = pc
	}
	if h := clonePtr(r.Set.Hedging); h != nil {
		h.MinDelay = clonePtr(h.MinDelay)
		s.Hedging = h
	}
	return c
}

// applyOnePolicyDefaults fills the defaults of a policy that extends
// nothing, as loading does: substitution, routing_mode, on_unmet,
// tenant_endpoints, the cache, prompt_cache and hedging blocks and its
// rules' blocks. explicit reports whether a path relative to the policy
// is set, for the defaults that apply only to unset fields.
func applyOnePolicyDefaults(p *Policy, explicit func(rel string) bool) {
	ex := func(rel string) bool { return explicit != nil && explicit(rel) }
	setDefault(&p.Substitution.Mode, defaultSubstitutionMode)
	if !ex("substitution.max_quality_drop") {
		setDefault(&p.Substitution.MaxQualityDrop, DefaultMaxQualityDrop)
	}
	setDefault(&p.RoutingMode, defaultRoutingMode)
	setDefault(&p.OnUnmet, defaultOnUnmet)
	setDefault(&p.TenantEndpoints, TenantEndpointsAllow)
	p.Cache = CachePolicyWithDefaults(p.Cache)
	p.PromptCache = PromptCachePolicyWithDefaults(p.PromptCache)
	p.Hedging = hedgingWithDefaults(p.Hedging, func(k string) bool { return ex("hedging." + k) })
	applyRuleBlockDefaults(p, ex)
}

// applyRuleBlockDefaults fills the defaults of the cache, prompt_cache
// and hedging blocks the policy's rules set.
func applyRuleBlockDefaults(p *Policy, explicit func(rel string) bool) {
	for j := range p.Rules {
		s := &p.Rules[j].Set
		if s.Cache != nil {
			*s.Cache = CachePolicyWithDefaults(*s.Cache)
		}
		if s.PromptCache != nil {
			*s.PromptCache = PromptCachePolicyWithDefaults(*s.PromptCache)
		}
		if s.Hedging != nil {
			base := indexPath("rules", j) + ".set.hedging."
			*s.Hedging = hedgingWithDefaults(*s.Hedging, func(k string) bool { return explicit != nil && explicit(base+k) })
		}
	}
}

// ApplyPolicyDefaults fills the defaults of p, a policy that does not come
// from a config file (a database policy), as loading fills a config
// policy's, with the fields p's source sets (IsSet) as the explicit ones:
// every default when p extends nothing, otherwise only its rules' blocks'
// (the rest comes from its parent when it is flattened).
func ApplyPolicyDefaults(p *Policy) {
	if p.Extends == "" {
		applyOnePolicyDefaults(p, p.IsSet)
		return
	}
	applyRuleBlockDefaults(p, p.IsSet)
}

// mergePolicy returns child flattened onto parent, a flattened policy:
// parent's fields with each field child sets replacing parent's, child's
// own rules followed by parent's, and the chain of child then parent's.
func mergePolicy(parent, child *Policy) Policy {
	out := ClonePolicy(parent)
	out.ID, out.Extends = child.ID, child.Extends
	for _, l := range policyLeaves {
		if child.Meta.Set[l.path] {
			l.copy(&out, child)
			if out.Meta.FieldFrom == nil {
				out.Meta.FieldFrom = map[string]string{}
			}
			out.Meta.FieldFrom[l.path] = child.ID
		}
	}
	own := child.OwnRules()
	rules := make([]Rule, 0, len(own)+len(parent.Rules))
	for i := range own {
		rules = append(rules, cloneRule(&own[i]))
	}
	for i := range parent.Rules {
		r := cloneRule(&parent.Rules[i])
		if r.From == "" {
			r.From = parent.ID
		}
		rules = append(rules, r)
	}
	out.Rules, out.Meta.Inherited, out.Meta.Flat = rules, len(parent.Rules), true
	out.Meta.Chain = append([]string{child.ID}, parent.Chain()...)
	out.Meta.Set = nil
	if child.Meta.Set != nil {
		out.Meta.Set = make(map[string]bool, len(child.Meta.Set))
		for k, v := range child.Meta.Set {
			out.Meta.Set[k] = v
		}
	}
	return out
}

// errExtends is an inheritance error, with the chain that led to it.
type errExtends struct{ msg string }

func (e *errExtends) Error() string { return e.msg }

// PolicyResolver flattens policies (DESIGN §13.3). Raw holds the policies
// by id as their sources give them, before flattening; Resolve returns
// each flattened, with its defaults. It is not safe for concurrent use.
type PolicyResolver struct {
	raw  func(id string) *Policy
	done map[string]*Policy
	errs map[string]error
}

// NewPolicyResolver returns a resolver over the policies raw returns by id
// (nil for an unknown id). A policy raw returns is never modified.
func NewPolicyResolver(raw func(id string) *Policy) *PolicyResolver {
	return &PolicyResolver{raw: raw, done: map[string]*Policy{}, errs: map[string]error{}}
}

// Resolve returns policy id flattened onto its ancestors, with its
// defaults applied, or an error naming the chain when an ancestor is
// unknown, the chain has a cycle or is deeper than MaxExtendsDepth, or an
// ancestor cannot be flattened itself.
func (r *PolicyResolver) Resolve(id string) (*Policy, error) {
	return r.resolve(id, nil)
}

func (r *PolicyResolver) resolve(id string, path []string) (*Policy, error) {
	chain := append(slices.Clone(path), id)
	if slices.Contains(path, id) {
		return nil, &errExtends{"extends forms a cycle: " + strings.Join(chain, " -> ")}
	}
	out := r.done[id]
	if out == nil {
		if err := r.errs[id]; err != nil && len(path) == 0 {
			return nil, err
		}
		if len(path) > MaxExtendsDepth {
			return nil, deepChain(chain)
		}
		raw := r.raw(id)
		if raw == nil {
			if len(path) == 0 {
				return nil, &errExtends{fmt.Sprintf("unknown policy %q", id)}
			}
			return nil, &errExtends{fmt.Sprintf("extends unknown policy %q (chain %s)", id, strings.Join(chain, " -> "))}
		}
		p := ClonePolicy(raw)
		switch {
		case p.Meta.Flat:
			// Already flattened (a loaded configuration policy that
			// extends another): final, its chain and fields as they are.
			out = &p
		case p.Extends == "":
			applyOnePolicyDefaults(&p, p.IsSet)
			p.Meta.Chain, p.Meta.Inherited = nil, 0
			out = &p
		default:
			applyRuleBlockDefaults(&p, p.IsSet)
			parent, err := r.resolve(p.Extends, chain)
			if err != nil {
				if len(path) == 0 {
					r.errs[id] = err
				}
				return nil, err
			}
			m := mergePolicy(parent, &p)
			out = &m
		}
		if len(out.Chain())-1 <= MaxExtendsDepth {
			r.done[id] = out
		}
	}
	if len(path)+len(out.Chain())-1 > MaxExtendsDepth {
		return nil, deepChain(append(slices.Clone(path), out.Chain()...))
	}
	return out, nil
}

// deepChain is the error of a chain deeper than MaxExtendsDepth.
func deepChain(chain []string) error {
	return &errExtends{fmt.Sprintf("the extends chain %s is more than %d deep", strings.Join(chain, " -> "), MaxExtendsDepth)}
}

// ErrorIsExtends reports whether err is an inheritance error of Resolve.
func ErrorIsExtends(err error) bool {
	var e *errExtends
	return errors.As(err, &e)
}
