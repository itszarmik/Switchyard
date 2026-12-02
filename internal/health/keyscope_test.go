package health

import (
	"strings"
	"testing"
	"time"

	"switchyard/internal/providers"
)

// Key-scoped outcomes (bring your own key, P16 review B2): the operator
// key's refusals and 429s keep the deployment out for the operator's key
// only; a tenant's own key ignores them, and the tenant key's own
// outcomes touch neither.
func TestOperatorKeyOutcomesDoNotBlockTenantKeys(t *testing.T) {
	tr, clk, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for range 3 {
		a, why := d.Admit(false)
		if why != "" {
			t.Fatalf("Admit: %s", why)
		}
		d.Done(a, Result{Kind: providers.KindAuth})
	}
	if d.State() != StateClosed {
		t.Errorf("the operator key's refusals opened the shared breaker: %s", d.State())
	}
	if r := d.Skip(); !strings.HasPrefix(r, "operator key rejected") {
		t.Errorf("operator Skip = %q", r)
	}
	if r := d.SkipFor(true); r != "" {
		t.Errorf("tenant SkipFor = %q, want the deployment usable with the tenant's key", r)
	}
	a, why := d.AdmitFor(false, true)
	if why != "" {
		t.Fatalf("tenant AdmitFor: %s", why)
	}
	// A tenant key's success says nothing of the operator's key.
	d.Done(a, Result{TenantKey: true})
	if r := d.Skip(); r == "" {
		t.Error("a tenant key's success cleared the operator key's rejection")
	}
	// After open_for, one more refusal puts it out again; a success clears it.
	clk.Advance(10 * time.Second)
	a, why = d.Admit(false)
	if why != "" {
		t.Fatalf("after open_for: %s", why)
	}
	d.Done(a, Result{Kind: providers.KindAuth})
	if d.Skip() == "" {
		t.Error("a refusal after open_for did not put the operator key out again")
	}
	clk.Advance(10 * time.Second)
	a, _ = d.Admit(false)
	d.Done(a, Result{})
	if r := d.Skip(); r != "" {
		t.Errorf("after an operator success: %q", r)
	}

	// The operator key's 429: a cooldown for the operator only.
	a, _ = d.Admit(false)
	d.Done(a, Result{Kind: providers.KindRateLimited, RetryAfter: 3 * time.Second})
	if r := d.Skip(); !strings.HasPrefix(r, "rate-limit cooldown") || d.SkipFor(true) != "" {
		t.Errorf("operator %q, tenant %q", r, d.SkipFor(true))
	}
	clk.Advance(4 * time.Second)
	// A tenant key's 429 and refusals touch nothing shared.
	for range 5 {
		a, _ := d.AdmitFor(false, true)
		d.Done(a, Result{Kind: providers.KindRateLimited, TenantKey: true})
		a, _ = d.AdmitFor(false, true)
		d.Done(a, Result{Kind: providers.KindAuth, TenantKey: true})
	}
	if r := d.Skip(); r != "" || d.State() != StateClosed {
		t.Errorf("a tenant key's outcomes changed the shared health: %q %s", r, d.State())
	}
	if snap := tr.Snapshot(); len(snap.Providers) != 1 || snap.Providers[0].Deployments[0].OperatorKey.State != "closed" {
		t.Errorf("snapshot %+v", snap)
	}
}
