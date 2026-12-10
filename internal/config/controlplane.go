package config

import (
	"fmt"
	"strings"
	"time"
)

// Control-plane settings (DESIGN §17.2).
const (
	// DefaultControlPlanePollInterval is control_plane.poll_interval.
	DefaultControlPlanePollInterval = 5 * time.Second
	// MinControlPlanePollInterval is the shortest poll_interval.
	MinControlPlanePollInterval = 100 * time.Millisecond
	// MinMaxStaleness is the shortest max_staleness, and
	// MaxStalenessPolls the number of poll intervals it must cover.
	MinMaxStaleness   = time.Second
	MaxStalenessPolls = 3
)

// validateControlPlane checks control_plane: enabled requires the
// Postgres ledger, whose database holds the tenants and keys;
// poll_interval is at least 100ms; and max_staleness, when set, is at
// least 1s and three poll intervals. A healthy replica's directory is up to
// one interval plus a read and a rebuild old just before each poll ends
// (the age counts from the start of the last successful read), so a margin
// of two more intervals keeps a replica that syncs on time, or misses one
// poll, from refusing its keys.
func (st *loadState) validateControlPlane(c *Config) {
	cp := &c.ControlPlane
	if cp.Enabled && c.Storage.Ledger.Driver != "postgres" {
		st.errorAt("control_plane.enabled", "requires storage.ledger.driver postgres: the control plane stores its tenants and keys in the ledger's database")
	}
	if cp.PollInterval < Duration(MinControlPlanePollInterval) {
		st.errorAt("control_plane.poll_interval", fmt.Sprintf("must be at least %s, got %s", MinControlPlanePollInterval, cp.PollInterval))
	}
	switch {
	case cp.MaxStaleness < 0:
		st.errorAt("control_plane.max_staleness", "must not be negative; use 0 to keep serving the last directory however old it is")
	case cp.MaxStaleness > 0 && (cp.MaxStaleness < Duration(MinMaxStaleness) || cp.MaxStaleness < MaxStalenessPolls*cp.PollInterval):
		st.errorAt("control_plane.max_staleness", fmt.Sprintf("must be at least 1s and at least %d × control_plane.poll_interval (%s), or 0 to turn it off",
			MaxStalenessPolls, time.Duration(MaxStalenessPolls*cp.PollInterval)))
	}
}

// tenantPrefix is the path prefix CheckTenant validates under and strips.
const tenantPrefix = "tenants[0]"

// ApplyTenantDefaults fills the defaults of a tenant that does not come
// from a config file, such as a control-plane tenant (DESIGN §17.2), as
// loading fills a config tenant's: on_exhausted on its budgets and the
// burst of its rate_limit and of its keys' rate_limits. A burst that
// explicit reports as set is kept even when 0; explicit gets the path
// within the tenant ("rate_limit.burst", "keys[0].rate_limit.burst") and
// may be nil.
func ApplyTenantDefaults(t *Tenant, explicit func(path string) bool) {
	applyTenantBudgetDefaults(t)
	applyTenantRateLimitDefaults(t, "", func(path string) bool { return explicit != nil && explicit(path) })
}

// CheckTenant validates t, a tenant that does not come from a config file
// (a control-plane tenant, DESIGN §17.2), with the rules a config tenant
// follows (see Load): its id; its keys' ids, hashes and tags; its budgets
// (scope, window, limit_usd, soft_at, on_exhausted, and soft_profile,
// which must be a profile of c); its rate_limit and its keys'; and its
// policy and its keys', which must be policies of c. Its defaults must
// have been applied (ApplyTenantDefaults). It returns the errors, with
// paths within the tenant such as "budgets[0].limit_usd" ("" for the
// tenant itself), sorted by path; warnings are left out. Collisions with
// c's own tenants, keys and hashes are not checked: they are the
// caller's to report.
func CheckTenant(c *Config, t *Tenant) []Problem { return CheckTenantWith(c, t, nil) }

// CheckTenantWith is CheckTenant with the policies extra returns (nil for
// an unknown id), such as the control plane's database policies (DESIGN
// §17.2), as valid policy references besides c's own. The caller decides
// which ids extra returns for the tenant and its keys (their scope).
func CheckTenantWith(c *Config, t *Tenant, extra func(id string) *Policy) []Problem {
	st := newLoadState("", LoadOptions{})
	ts := []Tenant{*t}
	st.validateTenantEntries(ts)
	base := tenantPrefix
	st.checkRateLimit(base+".rate_limit", t.RateLimit)
	for j := range t.Keys {
		if l := t.Keys[j].RateLimit; l != nil {
			st.checkRateLimit(indexPath(base+".keys", j)+".rate_limit", *l)
		}
	}
	refs := configRefs(c)
	refs.extra = extra
	st.validatePolicyRefs(ts, refs)
	var out []Problem
	for _, p := range st.problems {
		if p.Severity != SeverityError {
			continue
		}
		p.File, p.Line = "", 0
		p.Path = strings.TrimPrefix(strings.TrimPrefix(p.Path, tenantPrefix), ".")
		out = append(out, p)
	}
	sortProblems(out)
	return out
}

// configRefs returns the profiles and policies of c, a loaded
// configuration, which tenants, keys and budgets resolve against.
func configRefs(c *Config) *policyRefs {
	refs := &policyRefs{
		profiles:    make(map[string]bool, len(c.Routing.Profiles)),
		policies:    make(map[string]*Policy, len(c.Policies)),
		policyPaths: make(map[string]string, len(c.Policies)),
	}
	for n := range c.Routing.Profiles {
		refs.profiles[n] = true
	}
	for i := range c.Policies {
		p := &c.Policies[i]
		refs.policies[p.ID] = p
		refs.policyPaths[p.ID] = indexPath("policies", i)
	}
	return refs
}
