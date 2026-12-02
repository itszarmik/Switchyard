package health

import (
	"slices"
	"strings"
	"testing"
	"time"

	"switchyard/internal/providers"
)

// refuse makes n operator-key attempts that the upstream refuses.
func refuse(t *testing.T, d *Deployment, n int) {
	t.Helper()
	for range n {
		a, why := d.Admit(false)
		if why != "" {
			t.Fatalf("admit: %s", why)
		}
		d.Done(a, Result{Kind: providers.KindAuth})
	}
}

// P16 review B22: a success of an operator-key attempt admitted before
// the key was refused (a long request in flight when the key was revoked)
// does not close the operator key's circuit: only a half-open probe does.
func TestLateOperatorSuccessKeepsKeyRejection(t *testing.T) {
	tr, _, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{})
	inflight, why := d.Admit(false)
	if why != "" {
		t.Fatal(why)
	}
	refuse(t, d, 3)
	if d.Skip() == "" {
		t.Fatal("the refusals did not put the operator key out")
	}
	d.Done(inflight, Result{})
	if r := d.Skip(); !strings.HasPrefix(r, "operator key rejected") {
		t.Fatalf("an operator success admitted before the refusals cleared the operator key's rejection: %q", r)
	}
	// A stream admitted before the refusals, committing afterwards, does
	// not close it either.
	d2 := tr.Deployment("m@b", "a", LatencyHint{})
	early, _ := d2.Admit(false)
	refuse(t, d2, 3)
	d2.Commit(early, time.Millisecond, true)
	d2.Finish(Result{Stream: true})
	if d2.OperatorKeyState() != StateOpen {
		t.Fatalf("a late stream closed the operator key's circuit: %s", d2.OperatorKeyState())
	}
}

// P16 review B23: after open_for the operator key's circuit is half-open
// and admits only half_open_probes operator-key attempts; tenant keys
// are not limited, and a probe's success closes it.
func TestOperatorKeyHalfOpenProbeLimit(t *testing.T) {
	cfg := testConfig()
	tr, clk, _ := newTracker(cfg)
	d := tr.Deployment("m@a", "a", LatencyHint{})
	refuse(t, d, 3)
	clk.Advance(cfg.OpenFor + 1)
	var probes []Admission
	for range 20 {
		if a, why := d.Admit(false); why == "" {
			probes = append(probes, a)
		} else if why != "operator key rejected, probes in flight" {
			t.Fatalf("reason %q", why)
		}
	}
	if len(probes) != cfg.HalfOpenProbes {
		t.Fatalf("%d operator-key attempts admitted after open_for, want half_open_probes %d", len(probes), cfg.HalfOpenProbes)
	}
	for range 5 {
		if _, why := d.AdmitFor(false, true); why != "" {
			t.Fatalf("a tenant key was held back by the operator key's probes: %s", why)
		}
	}
	// A probe that fails for another reason frees its slot.
	d.Done(probes[0], Result{Kind: providers.KindServerError})
	if _, why := d.Admit(false); why != "" {
		t.Fatalf("the slot of a probe that ended without a verdict was not freed: %s", why)
	}
	d.Done(probes[1], Result{})
	if d.OperatorKeyState() != StateClosed || d.Skip() != "" {
		t.Fatalf("a probe's success did not close the operator key's circuit: %s %q", d.OperatorKeyState(), d.Skip())
	}

	// A probe's refusal opens it again at once.
	refuse(t, d, 3)
	clk.Advance(cfg.OpenFor + 1)
	p, _ := d.Admit(false)
	d.Done(p, Result{Kind: providers.KindAuth})
	if d.OperatorKeyState() != StateOpen {
		t.Fatalf("a refused probe left the circuit %s", d.OperatorKeyState())
	}
	// A stream probe closes it at its commit point.
	clk.Advance(cfg.OpenFor + 1)
	p, _ = d.Admit(false)
	d.Commit(p, time.Millisecond, true)
	if d.OperatorKeyState() != StateClosed {
		t.Fatalf("a committed stream probe left the circuit %s", d.OperatorKeyState())
	}
	d.Finish(Result{Stream: true})
}

// P16 review B26: the operator key's refusals must be consecutive. A
// successful stream (Commit, then Finish) ends the run as a successful
// Done does, so sporadic refusals far apart never add up.
func TestStreamSuccessResetsOperatorRefusals(t *testing.T) {
	tr, _, _ := newTracker(testConfig()) // consecutive_failures 3
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for range 3 {
		refuse(t, d, 1)
		for range 10 {
			s, why := d.Admit(false)
			if why != "" {
				t.Fatalf("admit: %s", why)
			}
			d.Commit(s, time.Millisecond, true)
			d.Finish(Result{Stream: true})
		}
	}
	if r := d.Skip(); r != "" {
		t.Fatalf("three refusals, each followed by ten successful streams, put the operator key out: %q", r)
	}
	// Commit alone ends the run too: the upstream accepted the key.
	refuse(t, d, 2)
	s, _ := d.Admit(false)
	d.Commit(s, time.Millisecond, true)
	refuse(t, d, 2)
	if r := d.Skip(); r != "" {
		t.Fatalf("a committed stream did not end the run of refusals: %q", r)
	}
	// A tenant key's stream says nothing of the operator's key.
	a, _ := d.Admit(false)
	d.Done(a, Result{})
	refuse(t, d, 1)
	s, _ = d.AdmitFor(false, true)
	d.Commit(s, time.Millisecond, true)
	d.Finish(Result{Stream: true, TenantKey: true})
	refuse(t, d, 1)
	if snap := tr.Snapshot().Providers[0].Deployments[0].OperatorKey; snap.ConsecutiveFailures != 2 {
		t.Fatalf("operator key snapshot %+v, want 2 refusals in a row", snap)
	}
}

// P16 review B23: the operator key's circuit tells the Observer of its
// transitions, apart from the breaker's, and the snapshot shows it.
func TestOperatorKeyTransitionsAreObserved(t *testing.T) {
	cfg := testConfig()
	tr, clk, rec := newTracker(cfg)
	d := tr.Deployment("m@a", "a", LatencyHint{})
	refuse(t, d, 3)
	snap := tr.Snapshot().Providers[0].Deployments[0]
	if snap.OperatorKey.State != "open" || snap.OperatorKey.NextTransition == nil || snap.Breaker.State != "closed" {
		t.Fatalf("snapshot %+v", snap)
	}
	clk.Advance(cfg.OpenFor + 1)
	p, _ := d.Admit(false)
	d.Done(p, Result{})
	want := []string{"m@a operator_key->open", "m@a operator_key->half_open", "m@a operator_key->closed"}
	if got := rec.list(); !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
}
