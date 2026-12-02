package gateway

import (
	"context"
	"sync"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/providers"
	"switchyard/internal/secrets"
	"switchyard/internal/usage"
)

// P16 review B21: after the recheck interval, a rejected credential gets
// exactly one probe however many requests arrive together: the claim is
// a compare-and-set taken once the attempt is admitted, and the requests
// that lose it skip the credential's plan entry. Run with -count=50.
func TestRejectedCredentialProbedOnce(t *testing.T) {
	e := newByokEnv(t)
	bad := &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"}
	e.a.script(prefKey, bad)
	if res := e.chatAs("pref", "k-pref"); res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("first: %d on %q", res.status, res.info.Provider)
	}
	e.a.calls()
	e.now.add(time.Minute + time.Second)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 64 {
		wg.Go(func() {
			<-start
			if res := e.chatAs("pref", "k-pref"); res.status != 200 {
				t.Errorf("status %d %+v", res.status, res.err)
			}
		})
	}
	close(start)
	wg.Wait()
	n := 0
	for _, k := range e.a.calls() {
		if k == prefKey {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d attempts were sent with the rejected key after the recheck interval, want exactly 1 probe", n)
	}
}

// P16 review B25: credential health orders its updates on the gateway's
// clock (Options.Clock) alone. With a clock a day ahead of the wall
// clock, a successful probe still clears the rejection.
func TestCredentialOrderingUsesGatewayClock(t *testing.T) {
	for _, skew := range []time.Duration{24 * time.Hour, -24 * time.Hour} {
		e := newByokEnv(t)
		e.now.mu.Lock()
		e.now.t = time.Now().Add(skew)
		e.now.mu.Unlock()
		e.a.script(prefKey, &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"})
		e.chatAs("pref", "k-pref")
		if st := e.g.CredentialStatus("pref", "config:a", keyVersion(prefKey)); st != "rejected" {
			t.Fatalf("skew %s: after a refusal the credential is %q", skew, st)
		}
		e.a.script(prefKey, nil)
		e.now.add(time.Minute + time.Second)
		if res := e.chatAs("pref", "k-pref"); res.info.Provider != "a" {
			t.Fatalf("skew %s: the probe went to %q", skew, res.info.Provider)
		}
		if st := e.g.CredentialStatus("pref", "config:a", keyVersion(prefKey)); st != "" {
			t.Fatalf("skew %s: after a successful probe the credential is still %q", skew, st)
		}
	}
}

// P16 review B26: a successful stream with the operator's key ends the
// run of the key's refusals, as a successful non-streaming answer does,
// so refusals far apart never take a working operator key out.
func TestOperatorStreamSuccessResetsRefusals(t *testing.T) {
	e := newByokEnv(t) // breaker.consecutive_failures 2
	refused := &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"}
	for i := range 4 {
		e.a.script("", refused)
		if res := e.chatAs("op", "k-op"); res.status != 200 || res.info.Provider != "b" {
			t.Fatalf("refusal %d: %d on %q", i, res.status, res.info.Provider)
		}
		e.a.script("", nil)
		if res := e.streamAs("op", "k-op"); res.status != 200 || res.info.Provider != "a" {
			t.Fatalf("after refusal %d, the operator's stream was served on %q, want a: one refusal at a time must not take the key out", i, res.info.Provider)
		}
	}
	// Two refusals in a row still do.
	e.a.script("", refused)
	e.chatAs("op", "k-op")
	e.chatAs("op", "k-op")
	e.a.script("", nil)
	if res := e.streamAs("op", "k-op"); res.info.Provider != "b" {
		t.Fatalf("two refusals in a row left the operator key on a: served on %q", res.info.Provider)
	}
	if got := metricValue(t, e.reg, "switchyard_circuit_state", "m@a", "operator_key"); got != 2 {
		t.Fatalf("operator_key circuit_state = %v, want 2 (open)", got)
	}
	if got := metricValue(t, e.reg, "switchyard_circuit_state", "m@a", "deployment"); got != 0 {
		t.Fatalf("deployment circuit_state = %v, want 0", got)
	}
	if got := metricValue(t, e.reg, "switchyard_circuit_transitions_total", "m@a", "operator_key", "open"); got != 1 {
		t.Fatalf("operator_key transitions to open = %v, want 1", got)
	}
}

// P16 review B20: the shadow and judge calls of a sampled request run on
// the operator's keys. When the tenant's own key paid for the request,
// the gateway records the operator's overhead-only event that reports
// put the shadow cost on, carrying the request's status, cache status
// and category.
func TestSampledTenantKeyRequestGetsOperatorCarrier(t *testing.T) {
	const tenantKey = "sk-t1-own-key-for-cheap-0123456789"
	e := newShadowEnv(t, "", 1, func(c *config.Config) {
		c.Tenants[0].BYOK = config.BYOKPreferred
		c.Tenants[0].Credentials = map[string]config.Secret{"cheap": config.NewSecret(tenantKey)}
	})
	if res := e.do("req-1", `{"model":"auto",`+shadowMsgs+`}`, false); res.status != 200 {
		t.Fatalf("status %d %+v", res.status, res.err)
	}
	if len(e.sh.all()) != 1 {
		t.Fatal("the request was not sampled")
	}
	evs := e.sink.events()
	if len(evs) != 2 {
		t.Fatalf("%d events, want the request's and the operator's carrier", len(evs))
	}
	ev, carrier := evs[0], evs[1]
	if ev.Credential != "t1/config:cheap" || ev.OverheadOnly {
		t.Fatalf("request event: credential %q overhead-only %v", ev.Credential, ev.OverheadOnly)
	}
	if carrier.ID != "req-1"+usage.OperatorOverheadSuffix || !carrier.OverheadOnly || carrier.Credential != usage.CredentialOperator ||
		!carrier.OverheadCost.IsZero() || carrier.Status != ev.Status || carrier.CacheStatus != ev.CacheStatus || carrier.Category != ev.Category {
		t.Fatalf("carrier %+v", carrier)
	}
	if usage.ShadowCarrierID(carrier) != "req-1" || usage.ShadowCarrierID(ev) != "" {
		t.Fatal("the carrier rule does not pick the operator's event")
	}

	// An operator-paid request carries its own shadow cost: no extra event.
	e = newShadowEnv(t, "", 1)
	e.do("req-2", `{"model":"auto",`+shadowMsgs+`}`, false)
	if evs := e.sink.events(); len(evs) != 1 || usage.ShadowCarrierID(evs[0]) != "req-2" {
		t.Fatalf("operator-paid: %d events", len(evs))
	}
}

// P16 review A20: a credential's health is kept under its key's payload
// (controlplane.Credential.Fingerprint), not its row version: a rewrap,
// which bumps the version, keeps a rejection or a cooldown; a replaced
// key starts afresh.
func TestCredentialHealthSurvivesRewrap(t *testing.T) {
	kms := testLocalKMS(t, "k1", "k2")
	ctx := context.Background()
	c := &controlplane.Credential{ID: "c1", TenantID: "acme", Provider: "a", Version: 3}
	var err error
	if c.Sealed, err = secrets.Seal(ctx, kms, []byte(dbtKey), c.Binding()); err != nil {
		t.Fatal(err)
	}
	rewrapped := *c
	rewrapped.Version = 8
	rewrapped.Sealed.WrappedDEK, rewrapped.Sealed.KeyID = []byte("another-wrapping"), "k2"
	replaced := *c
	replaced.Version = 9
	if replaced.Sealed, err = secrets.Seal(ctx, kms, []byte(dbtKey+"-new"), c.Binding()); err != nil {
		t.Fatal(err)
	}
	clk := &byokClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	tr := newCredTracker(clk.get, time.Minute)
	tr.reject(c.Key(), c.Fingerprint(), "")
	tr.limit(c.Key(), c.Fingerprint(), time.Hour)
	if got := tr.skip(rewrapped.Key(), rewrapped.Fingerprint(), ""); got != reasonCredentialRejected {
		t.Errorf("after a rewrap: %q, want the rejection kept", got)
	}
	if got := tr.Status(rewrapped.Key(), rewrapped.Fingerprint()); got != "rejected" {
		t.Errorf("status after a rewrap: %q", got)
	}
	if got := tr.skip(replaced.Key(), replaced.Fingerprint(), ""); got != "" {
		t.Errorf("a replaced key: %q, want a fresh start", got)
	}
}
