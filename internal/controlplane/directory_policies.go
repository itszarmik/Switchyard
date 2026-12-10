package controlplane

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"switchyard/internal/config"
)

// Reasons a database policy is skipped (DESIGN §17.2), the reason label of
// switchyard_policy_skipped. A tenant or key that names a skipped policy is
// skipped for ReasonDanglingPolicy: it fails closed.
const (
	// ReasonPolicyInvalid is a policy that fails validation against the
	// configuration in force (config.CheckPolicy), such as one naming a
	// profile or model a reload removed.
	ReasonPolicyInvalid = "invalid_policy"
	// ReasonPolicyExtends is a policy whose extends chain cannot be
	// flattened: an unknown, skipped or out-of-scope ancestor, a cycle, or
	// a chain too deep.
	ReasonPolicyExtends = "bad_extends"
	// ReasonPolicyTenant is a tenant policy whose tenant the directory
	// does not hold.
	ReasonPolicyTenant = "dangling_tenant"
	// ReasonPolicyUnreadable is a policy whose stored body does not decode.
	ReasonPolicyUnreadable = "unreadable"
)

// ReservedPolicyID is the policy id the database may not use: the policy
// of every tenant without one, which only the configuration defines.
const ReservedPolicyID = "default"

// PolicySet is the database policies of a directory, each flattened onto
// its ancestors and validated against the directory's configuration. It
// is immutable; a directory whose policies and configuration did not
// change keeps its predecessor's set, so the gateway can tell, by the
// pointer, when to rebuild its engine overlay.
type PolicySet struct {
	cfg *config.Config
	// rows are the rows the set was built from, by id.
	rows map[string]*Policy
	// raw holds each row's decoded body, and flat each valid policy
	// flattened.
	raw  map[string]*config.Policy
	flat map[string]*config.Policy
	list []*config.Policy
	// skipped maps each skipped policy's id to its reason, and why to the
	// first problem, for the log.
	skipped map[string]string
	why     map[string]string
	// degraded maps each policy compiled with a feature turned off,
	// because this replica does not run it, to those features.
	degraded map[string][]string
	features *Features
}

// Config returns the configuration the set's policies are flattened on.
func (s *PolicySet) Config() *config.Config {
	if s == nil {
		return nil
	}
	return s.cfg
}

// Get returns the valid policy id, flattened, or nil.
func (s *PolicySet) Get(id string) *config.Policy {
	if s == nil {
		return nil
	}
	return s.flat[id]
}

// Policies returns the valid policies, flattened, sorted by id. The slice
// and the policies are shared; callers must not modify them.
func (s *PolicySet) Policies() []*config.Policy {
	if s == nil {
		return nil
	}
	return s.list
}

// Skipped returns the reason the policy id is skipped, or "".
func (s *PolicySet) Skipped(id string) string {
	if s == nil {
		return ""
	}
	return s.skipped[id]
}

// Len returns the number of valid policies.
func (s *PolicySet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.list)
}

// sameRows reports whether s was built from rows, at the same versions.
func (s *PolicySet) sameRows(rows map[string]*Policy) bool {
	if len(s.rows) != len(rows) {
		return false
	}
	for id, r := range rows {
		o := s.rows[id]
		if o == nil || o != r && o.Version != r.Version {
			return false
		}
	}
	return true
}

// buildPolicies returns the PolicySet of o's database policies, reusing
// prev's when neither they nor the configuration changed, and each policy
// prev flattened and validated whose chain did not change. tenants holds
// the database tenants the directory may keep.
func buildPolicies(o BuildOptions, tenants map[string]*Tenant, prev *PolicySet) *PolicySet {
	rows := o.Data.Policies
	if len(rows) == 0 {
		return nil
	}
	cfg := o.Config
	if prev != nil && prev.cfg == cfg && prev.sameRows(rows) && prev.features == o.Features {
		return prev
	}
	s := &PolicySet{
		cfg: cfg, rows: rows, raw: make(map[string]*config.Policy, len(rows)), flat: make(map[string]*config.Policy, len(rows)),
		skipped: map[string]string{}, why: map[string]string{}, degraded: map[string][]string{}, features: o.Features,
	}
	configIDs := make(map[string]*config.Policy, len(cfg.Policies))
	for i := range cfg.Policies {
		configIDs[cfg.Policies[i].ID] = &cfg.Policies[i]
	}
	skip := func(id, reason, why string) {
		s.skipped[id], s.why[id] = reason, why
	}
	for id, row := range rows {
		switch tenant, _, isTenant := config.TenantPolicyOf(id); {
		case configIDs[id] != nil || id == ReservedPolicyID:
			skip(id, ReasonIDCollision, "the configuration defines a policy with this id")
			continue
		case isTenant && tenants[tenant] == nil, isTenant != (row.TenantID != ""):
			skip(id, ReasonPolicyTenant, "its tenant is not in the directory")
			continue
		}
		if prev != nil && prev.raw[id] != nil && prev.rows[id].Version == row.Version {
			s.raw[id] = prev.raw[id]
			continue
		}
		p, err := row.Config()
		if err != nil {
			skip(id, ReasonPolicyUnreadable, "its stored body does not decode")
			continue
		}
		s.raw[id] = &p
	}
	r := config.NewPolicyResolver(func(id string) *config.Policy {
		if p := configIDs[id]; p != nil {
			return p
		}
		if s.skipped[id] != "" {
			return nil
		}
		return s.raw[id]
	})
	// Each policy, ancestors first through the resolver; then validation,
	// with a policy whose database ancestor is skipped skipped too.
	var check func(id string) bool
	check = func(id string) bool {
		if configIDs[id] != nil {
			return true
		}
		if s.skipped[id] != "" || s.raw[id] == nil {
			return false
		}
		if s.flat[id] != nil {
			return true
		}
		f, err := r.Resolve(id)
		if err != nil {
			skip(id, ReasonPolicyExtends, err.Error())
			return false
		}
		chain := f.Chain()
		tenant, _, isTenant := config.TenantPolicyOf(id)
		for _, a := range chain[1:] {
			at, _, aTenant := config.TenantPolicyOf(a)
			if aTenant && (!isTenant || at != tenant) {
				skip(id, ReasonPolicyExtends, "extends another tenant's policy, or an operator policy extends a tenant's")
				return false
			}
			if configIDs[a] == nil && !check(a) {
				skip(id, ReasonPolicyExtends, "its ancestor "+a+" is skipped")
				return false
			}
		}
		if reused := reusable(prev, cfg, rows, id, chain); reused != nil && prev.features == o.Features {
			s.flat[id] = reused
			if d := prev.degraded[id]; d != nil {
				s.degraded[id] = d
			}
			return true
		}
		if errs := config.Errors(config.CheckPolicy(cfg, f)); len(errs) > 0 {
			skip(id, ReasonPolicyInvalid, strings.TrimPrefix(errs[0].Path+": "+errs[0].Message, ": "))
			return false
		}
		if off := degrade(f, o.Features); off != nil {
			s.degraded[id] = off
		}
		s.flat[id] = f
		return true
	}
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		check(id)
	}
	for _, p := range s.flat {
		s.list = append(s.list, p)
	}
	slices.SortFunc(s.list, func(a, b *config.Policy) int { return cmp.Compare(a.ID, b.ID) })
	return s
}

// Degraded returns the features the policy id is compiled without on this
// replica, which does not run them, or nil.
func (s *PolicySet) Degraded(id string) []string {
	if s == nil {
		return nil
	}
	return s.degraded[id]
}

// degrade turns off, in f, every feature f turns on that feats says this
// replica does not run, and returns their names, or nil: a policy written
// on another replica never silently does nothing here, and never fails
// closed here either (review round 1).
func degrade(f *config.Policy, feats *Features) []string {
	if feats == nil {
		return nil
	}
	var off []string
	note := func(name string) {
		if !slices.Contains(off, name) {
			off = append(off, name)
		}
	}
	cache := func(c *config.CachePolicy) {
		if c.Exact.Enabled && !feats.ExactCache {
			c.Exact.Enabled = false
			note("exact_cache")
		}
		if c.Semantic.Enabled && !feats.SemanticCache {
			c.Semantic.Enabled = false
			note("semantic_cache")
		}
	}
	affinityOff := false
	cache(&f.Cache)
	if f.Shadow.SampleRate > 0 && !feats.Shadow {
		f.Shadow.SampleRate = 0
		note("shadow")
	}
	if f.PromptCache.AffinityOn() && !feats.PromptCacheAffinity {
		f.PromptCache.Affinity = &affinityOff
		note("prompt_cache_affinity")
	}
	for i := range f.Rules {
		s := &f.Rules[i].Set
		if s.Cache != nil {
			c := *s.Cache
			cache(&c)
			s.Cache = &c
		}
		if pc := s.PromptCache; pc != nil && pc.AffinityOn() && !feats.PromptCacheAffinity {
			p := *pc
			p.Affinity = &affinityOff
			s.PromptCache = &p
			note("prompt_cache_affinity")
		}
	}
	return off
}

// reusable returns prev's flattened, validated policy id when it holds
// for rows under cfg: the same configuration, and every database policy of
// its chain at the version prev built it from.
func reusable(prev *PolicySet, cfg *config.Config, rows map[string]*Policy, id string, chain []string) *config.Policy {
	if prev == nil || prev.cfg != cfg || prev.flat[id] == nil || !slices.Equal(prev.flat[id].Chain(), chain) {
		return nil
	}
	for _, a := range chain {
		cur, old := rows[a], prev.rows[a]
		if (cur == nil) != (old == nil) || cur != nil && cur.Version != old.Version {
			return nil
		}
	}
	return prev.flat[id]
}

// policyKnown reports whether a database tenant (keyTenant "") or a key of
// the database tenant keyTenant may name the policy id in the directory:
// "" (the default), a policy of cfg, or a valid database policy in scope
// (for a tenant, an operator policy; for a key, an operator policy or its
// own tenant's).
func policyKnown(cfg map[string]bool, set *PolicySet, id, keyTenant string) bool {
	if id == "" || cfg[id] {
		return true
	}
	if set.Get(id) == nil {
		return false
	}
	tenant, _, isTenant := config.TenantPolicyOf(id)
	return !isTenant || keyTenant != "" && tenant == keyTenant
}

// Policies returns the directory's database policies, or nil when it has
// none. The set is shared and immutable.
func (d *Directory) Policies() *PolicySet {
	if d == nil {
		return nil
	}
	return d.policies
}

// recordPolicySkips logs each policy that starts being skipped (once, as
// d.skip does for tenants and keys) and records the skipped policies in the
// metrics.
func (d *Directory) recordPolicySkips(o BuildOptions) {
	s := d.policies
	if s == nil {
		o.Metrics.policiesSkipped(nil)
		o.Metrics.policiesDegraded(nil)
		return
	}
	for _, id := range slices.Sorted(maps.Keys(s.skipped)) {
		reason := s.skipped[id]
		name := "policy:" + id
		d.skipped[name] = reason
		if o.Previous != nil && o.Previous.skipped[name] == reason {
			continue
		}
		if o.Logger != nil {
			o.Logger.Warn("control plane: a database policy is skipped; tenants and keys that use it cannot authenticate",
				"policy", id, "reason", reason, "problem", s.why[id])
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.degraded)) {
		name := "policy-degraded:" + id
		reason := strings.Join(s.degraded[id], ",")
		d.skipped[name] = reason
		if o.Previous != nil && o.Previous.skipped[name] == reason {
			continue
		}
		if o.Logger != nil {
			o.Logger.Warn("control plane: a database policy turns on a feature this replica does not run; it is compiled here with the feature off",
				"policy", id, "features", reason)
		}
	}
	o.Metrics.policiesSkipped(s.skipped)
	o.Metrics.policiesDegraded(s.degraded)
}
