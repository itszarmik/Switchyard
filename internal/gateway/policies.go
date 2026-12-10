package gateway

import (
	"log/slog"
	"sync"
	"sync/atomic"

	"switchyard/internal/controlplane"
	"switchyard/internal/policy"
	"switchyard/internal/router"
)

// Database policies (DESIGN §13, §17.2). The directory in force holds the
// control plane's policies, flattened and validated against its
// configuration (controlplane.PolicySet). The policy layer joins them to
// a snapshot's engine as an immutable overlay (policy.Engine.WithPolicies),
// built once per change of the snapshot or of the policy set, lazily on
// the first request that needs it and under a lock, never per request. A
// request reads the overlay with one atomic load; with no database
// policies, the snapshot's own engine serves, as before.

// policyOverlay is a snapshot's engine joined to one policy set.
type policyOverlay struct {
	set *controlplane.PolicySet
	eng *policy.Engine
	// globs indexes the globs of eng's policies over the snapshot's
	// deployments, built with it (review round 3, A20/B21).
	globs *router.GlobIndex
}

// globsFor returns the glob index of the engine eng, one of the
// snapshot's: its own, or an overlay's; nil for another, whose globs the
// router then matches directly.
func (g *snapshot) globsFor(eng *policy.Engine) *router.GlobIndex {
	if eng == g.policy {
		return g.globs
	}
	if c := g.policyCache; c != nil {
		for _, ov := range []*policyOverlay{c.cur.Load(), c.primed.Load()} {
			if ov != nil && ov.eng == eng {
				return ov.globs
			}
		}
	}
	return nil
}

// newOverlay returns the overlay of set on g's engine, prev the overlay
// it replaces or nil, and its glob index.
func (g *snapshot) newOverlay(set *controlplane.PolicySet, prev *policyOverlay) (*policyOverlay, map[string]error) {
	var prevEng *policy.Engine
	prevGlobs := g.globs
	if prev != nil {
		prevEng, prevGlobs = prev.eng, prev.globs
	}
	eng, errs := g.policy.WithPolicies(set.Policies(), prevEng)
	ov := &policyOverlay{set: set, eng: eng}
	if g.router != nil {
		ov.globs = g.router.NewGlobIndex(eng, prevGlobs)
	}
	return ov, errs
}

// policyCache is a snapshot's overlay (review round 1, B5): built once per
// snapshot and policy set, kept on the snapshot (and freed with it), so a
// request still on a replaced snapshot reuses its overlay instead of
// building one per call; an overlay of a set no longer in force serves its
// request but is never kept.
type policyCache struct {
	cur atomic.Pointer[policyOverlay]
	// primed is the overlay of the policy set of the directory a reload
	// puts in force with the snapshot, built before the snapshot is
	// committed (Staged.PrimePolicies). Until that directory is in force,
	// the one in force holds policies flattened on the previous
	// configuration, and the snapshot serves primed instead (review round
	// 2).
	primed atomic.Pointer[policyOverlay]
	mu     sync.Mutex
	log    *slog.Logger
}

// engine returns the policy engine for a request that starts now on g.
func (g *snapshot) engine() *policy.Engine { return g.engineIn(g.directory()) }

// engineIn returns the policy engine for the directory dir, which the
// request loaded: the snapshot's own when it has no database policies,
// else the overlay of its policy set, built if need be. Reading it is one
// atomic load and a pointer comparison.
func (g *snapshot) engineIn(dir *controlplane.Directory) *policy.Engine {
	set := dir.Policies()
	if set == nil || g.policyCache == nil {
		return g.policy
	}
	c := g.policyCache
	if ov := c.cur.Load(); ov != nil && ov.set == set {
		if c.primed.Load() != nil {
			c.primed.Store(nil) // its set is in force: settled
		}
		return ov.eng
	}
	if ov := c.primed.Load(); ov != nil && set.Config() != g.cfg && set.Config() != ov.set.Config() {
		// The directory in force is flattened on another configuration
		// than this snapshot's: a reload has committed the snapshot and
		// is about to put its directory in force (until then, Settle has
		// not run). The primed overlay is never served once its own set,
		// or a newer one, has been in force (review round 3, B20).
		return ov.eng
	}
	return g.buildOverlay(set)
}

// PrimePolicies compiles the database policies of set, the policy set of
// the directory that will be put in force with the staged snapshot, for
// the snapshot, before it is committed: its first request then uses
// policies flattened on its own configuration, never those of the
// directory in force, flattened on the previous one (review round 2).
func (st *Staged) PrimePolicies(set *controlplane.PolicySet) {
	s := st.s
	if set == nil || s.policyCache == nil {
		return
	}
	var prev *policyOverlay
	if cur := st.g.current(); cur != nil && cur.policyCache != nil {
		// Reuse what did not change: compiled policies when the
		// configurations agree, and glob matches when the deployments do.
		if ov := cur.policyCache.cur.Load(); ov != nil {
			prev = &policyOverlay{eng: ov.eng, globs: ov.globs}
		}
	}
	ov, errs := s.newOverlay(set, prev)
	for id, err := range errs {
		if s.policyCache.log != nil {
			s.policyCache.log.Debug("policy: a database policy does not compile against the staged configuration; its tenants and keys fail closed",
				"policy", id, "error", err)
		}
	}
	s.policyCache.primed.Store(ov)
	s.policyCache.cur.Store(ov)
}

// Settle tells the staged snapshot, once committed, that the directory
// whose policies PrimePolicies compiled for it is in force: the primed
// overlay is never served again (review round 3, B20). A request on the
// snapshot then uses the overlay of the policy set in force, whatever
// set later syncs and reloads put in force.
func (st *Staged) Settle() {
	if c := st.s.policyCache; c != nil {
		c.primed.Store(nil)
	}
}

// buildOverlay returns the overlay of set on g's engine, reusing the
// policies of the overlay in place whose flattened source did not change,
// and keeps it only while set is still the directory's.
func (g *snapshot) buildOverlay(set *controlplane.PolicySet) *policy.Engine {
	c := g.policyCache
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.cur.Load()
	if cur != nil && cur.set == set {
		return cur.eng // another request built it meanwhile
	}
	ov, errs := g.newOverlay(set, cur)
	for id, err := range errs {
		// The directory validated them against its configuration; one
		// that does not compile against this snapshot's (a reload in
		// progress) fails closed until they agree.
		if c.log != nil {
			c.log.Debug("policy: a database policy does not compile against the configuration in force; its tenants and keys fail until the directory catches up",
				"policy", id, "error", err)
		}
	}
	if set == g.directory().Policies() {
		c.cur.Store(ov)
		c.primed.Store(nil) // superseded: a newer set is in force
	}
	return ov.eng
}
