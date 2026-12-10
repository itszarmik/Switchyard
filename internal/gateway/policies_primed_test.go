package gateway

import (
	"net/http"
	"slices"
	"testing"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/policy"
)

// Review round 3, B20 (reviewer B): a snapshot that a reload primed keeps its primed overlay forever,
// and engineIn returns it whenever the directory in force is flattened on
// another configuration than the snapshot's. That is the case in the
// reload window it was made for, but also for every request still on that
// snapshot after the *next* reload: those get the policy set from the
// time the snapshot was primed, ignoring every database policy change
// synced since (here a deny added later is lost: looser).
func TestReplacedSnapshotNeverServesStalePrimedOverlay(t *testing.T) {
	e := newPolicyEnv(t)
	// Reload 1: snapshot S2 on cfg2, primed with the database policies then.
	cfg2 := *e.cfg
	cfg2.Policies = slices.Clone(e.cfg.Policies)
	st, err := e.g.Stage(&cfg2, "v2")
	if err != nil {
		t.Fatal(err)
	}
	next := controlplane.Build(controlplane.BuildOptions{Config: &cfg2, Data: e.data, Previous: e.dir.Load()})
	st.PrimePolicies(next.Policies())
	st.Commit()
	e.dir.Store(next)
	e.cfg = &cfg2
	s2 := e.g.current()

	// A sync tightens ops: m@b denied too.
	e.setPolicies(t, map[string]string{
		"ops":        `{"extends":"gold","deny":["m@a","m@b"]}`,
		"~dbt.loose": `{"extends":"ops"}`,
	})
	deny := func(s *snapshot) []string {
		tn, _, _ := e.dir.Load().Tenant("dbt")
		eff, err := s.engine().Resolve(*tn, "k1", policy.Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		return eff.Deny
	}
	if d := deny(s2); !slices.Contains(d, "m@b") {
		t.Fatalf("before reload 2: deny %v", d)
	}

	// Reload 2: snapshot S3 on cfg3; its directory goes in force.
	cfg3 := cfg2
	cfg3.Policies = slices.Clone(cfg2.Policies)
	st, err = e.g.Stage(&cfg3, "v3")
	if err != nil {
		t.Fatal(err)
	}
	next = controlplane.Build(controlplane.BuildOptions{Config: &cfg3, Data: e.data, Previous: e.dir.Load()})
	st.PrimePolicies(next.Policies())
	st.Commit()
	e.dir.Store(next)
	e.cfg = &cfg3

	// A request still in flight on S2 resolves now.
	if d := deny(s2); !slices.Contains(d, "m@b") {
		t.Errorf("a request on the replaced snapshot S2 uses its primed overlay from reload 1: deny %v, without the m@b deny synced since", d)
	}
	_ = config.Tenant{}
}

// The same without a request on S2 between reload 1 and reload 2: the
// reload settles the snapshot once its directory is in force, so the
// primed overlay is gone even if nothing used it.
func TestSettledSnapshotDropsPrimedOverlay(t *testing.T) {
	e := newPolicyEnv(t)
	reload := func(version string) *snapshot {
		cfg := *e.cfg
		cfg.Policies = slices.Clone(e.cfg.Policies)
		st, err := e.g.Stage(&cfg, version)
		if err != nil {
			t.Fatal(err)
		}
		next := controlplane.Build(controlplane.BuildOptions{Config: &cfg, Data: e.data, Previous: e.dir.Load()})
		st.PrimePolicies(next.Policies())
		st.Commit()
		e.dir.Store(next)
		st.Settle()
		e.cfg = &cfg
		return st.s
	}
	s2 := reload("v2")
	if s2.policyCache.primed.Load() != nil {
		t.Fatal("a settled snapshot keeps its primed overlay")
	}
	e.setPolicies(t, map[string]string{
		"ops":        `{"extends":"gold","deny":["m@a","m@b"]}`,
		"~dbt.loose": `{"extends":"ops"}`,
	})
	reload("v3")
	tn, _, _ := e.dir.Load().Tenant("dbt")
	eff, err := s2.engine().Resolve(*tn, "k1", policy.Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(eff.Deny, "m@b") {
		t.Errorf("a request on the replaced snapshot: deny %v, without the m@b deny synced since", eff.Deny)
	}
}

// Review round 3, A20/B21: the router reads the globs of the policies in
// force from an index built with the overlay (and with the snapshot, for
// the configuration's), never from a cache filled by requests.
func TestOverlayHasGlobIndex(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	if s.globsFor(s.policy).Len() == 0 {
		t.Error("the configuration's policies have no glob index") // cfgops denies m@a
	}
	eng := s.engine()
	ix := s.globsFor(eng)
	if ix == nil || ix.Len() == 0 {
		t.Fatal("the overlay has no glob index")
	}
	e.setPolicies(t, map[string]string{"ops": `{"extends":"gold","deny":["m@b","x-*"]}`})
	ix2 := s.globsFor(s.engine())
	if ix2 == nil || ix2 == ix || ix2.Len() < 2 {
		t.Errorf("the new set's index: %v", ix2)
	}
	if r := e.chat("k1", "auto"); r.status != http.StatusOK {
		t.Errorf("a request: %d", r.status)
	}
}
