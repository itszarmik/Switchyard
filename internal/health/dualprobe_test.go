package health

import (
	"testing"
	"time"

	"switchyard/internal/providers"
)

// P16 review round 3 (confirmation): probe slots of both circuits are freed whatever the outcome,
// and neither circuit is moved by the other's probes.
func TestBothCircuitsHalfOpenAccounting(t *testing.T) {
	cfg := testConfig() // consecutive 3, open_for 10s, half_open_probes 2
	tr, clk, _ := newTracker(cfg)
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for range 3 { // operator key refused: key circuit opens
		a, _ := d.Admit(false)
		d.Done(a, Result{Kind: providers.KindAuth})
	}
	for range 3 { // 5xx: breaker opens
		a, why := d.AdmitFor(false, true)
		if why != "" {
			t.Fatal(why)
		}
		d.Done(a, Result{Kind: providers.KindServerError, TenantKey: true})
	}
	if d.State() != StateOpen || d.OperatorKeyState() != StateOpen {
		t.Fatalf("breaker %s key %s", d.State(), d.OperatorKeyState())
	}
	clk.Advance(cfg.OpenFor + time.Second)
	// Both half-open. Two operator attempts take both circuits' slots.
	a1, w1 := d.Admit(false)
	a2, w2 := d.Admit(false)
	if w1 != "" || w2 != "" {
		t.Fatalf("%q %q", w1, w2)
	}
	if _, why := d.AdmitFor(false, true); why == "" {
		t.Fatal("a tenant attempt was admitted past the breaker's probes in flight")
	}
	// a1: a timeout reopens the breaker, frees the key probe.
	d.Done(a1, Result{Kind: providers.KindTimeout})
	// a2 (an old breaker probe now): a success closes the key circuit only.
	d.Done(a2, Result{})
	if d.State() != StateOpen {
		t.Errorf("breaker %s, want open (a2's breaker episode is over)", d.State())
	}
	if d.OperatorKeyState() != StateClosed {
		t.Errorf("key circuit %s, want closed by its probe's success", d.OperatorKeyState())
	}
	snap := tr.Snapshot().Providers[0].Deployments[0]
	if snap.Breaker.ProbesInFlight != 0 || snap.OperatorKey.ProbesInFlight != 0 {
		t.Errorf("probes leaked: breaker %d key %d", snap.Breaker.ProbesInFlight, snap.OperatorKey.ProbesInFlight)
	}
}
