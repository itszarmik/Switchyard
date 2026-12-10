package gateway

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"switchyard/internal/providers"
	"switchyard/internal/schema"
	"switchyard/internal/usage"
)

// Regression tests from the P16 review (reviewer B's probes, findings B1,
// B2, B3 and B5): health isolation in both directions and on the hedge's
// late-failure path, payer attribution of overhead, and dry runs that
// must not claim a rejected credential's probe.

// B2 (429): the operator's own key being rate-limited on
// provider a starts the deployment's shared cooldown, which then excludes
// a for dbt, a required tenant that pays with its own key on a and has its
// own provider rate limits. dbt should still be served on a with its key.
func TestOperatorCooldownDoesNotBlockBYOKTenant(t *testing.T) {
	e := newByokEnv(t)
	e.a.script("", &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: time.Minute, Provider: "a", Message: "429"})
	// op (operator key) is rate-limited on a and falls back to b.
	if res := e.chatAs("op", "k-op"); res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("op: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	e.a.calls()
	e.b.calls()
	// dbt's own key on a is fine.
	res := e.chatAs("dbt", "k-dbt")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("dbt (own key on a) is refused because the operator's key is rate-limited: status %d err %+v", res.status, res.err)
	}
}

// B2 (401): the operator's key being refused on a opens the
// shared breaker (KindAuth counts toward it), which then excludes a for
// dbt, whose own key on a works.
func TestOperatorKeyRefusalDoesNotBlockBYOKTenant(t *testing.T) {
	e := newByokEnv(t)
	e.a.script("", &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"})
	for range 3 {
		if res := e.chatAs("op", "k-op"); res.status != 200 || res.info.Provider != "b" {
			t.Fatalf("op: %d on %q %+v", res.status, res.info.Provider, res.err)
		}
	}
	e.a.calls()
	e.b.calls()
	res := e.chatAs("dbt", "k-dbt")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("dbt (own key on a) is refused because the operator's key was refused on a: status %d err %+v", res.status, res.err)
	}
}

// B5: an explain dry run of a tenant whose credential is
// rejected, after the recheck interval, takes the one probe slot
// (credTracker.skip sets probeAt), so the tenant's next real request
// still skips its credential for probeWindow (30s).
func TestExplainDoesNotClaimCredentialProbe(t *testing.T) {
	e := newByokEnv(t)
	e.a.script(prefKey, &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"})
	if res := e.chatAs("pref", "k-pref"); res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("pref first: %d on %q", res.status, res.info.Provider)
	}
	e.a.script(prefKey, nil) // the tenant fixed its account
	e.now.add(time.Minute + time.Second)
	e.a.calls()
	e.b.calls()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if _, xe := e.g.ExplainRequest(context.Background(), "pref", "k-pref", http.Header{}, body); xe != nil {
		t.Fatal(xe)
	}
	res := e.chatAs("pref", "k-pref")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("after the recheck interval, the real request did not probe the credential (explain took the probe): served on %q", res.info.Provider)
	}
}

// B3: the ledger's credential column names one payer per event, but
// the event's OverheadCost includes billed attempts on other providers
// paid by another credential. pref's billed failure on a (its own key)
// is recorded under credential "operator" (b served it).
func TestOverheadAttributedToItsPayer(t *testing.T) {
	e := newByokEnv(t)
	e.a.script(prefKey, &providers.Error{Kind: providers.KindServerError, Status: 200, Provider: "a", Message: "malformed",
		Billed: true, BilledUsage: &schema.Usage{PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000}})
	e.g.current().adapters["a"] = sendingAdapter{e.a}
	res := e.chatAs("pref", "k-pref")
	if res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("pref: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	evs := e.sink.events()
	if len(evs) != 2 {
		t.Fatalf("%d events, want the request's and one overhead-only event of the tenant's key", len(evs))
	}
	ev, other := evs[0], evs[1]
	if ev.Credential != PaidByOperator || !ev.OverheadCost.IsZero() || ev.OverheadOnly {
		t.Errorf("the request's event: credential %q overhead %s", ev.Credential, ev.OverheadCost)
	}
	want, _ := usage.ParseMoney("0.002")
	if !other.OverheadOnly || other.Credential != "pref/config:a" || !other.OverheadCost.Equal(want) || other.Tenant != "pref" ||
		other.ID == ev.ID || other.Deployment != "m@a" || !other.Cost.IsZero() || other.Tokens != (usage.Tokens{}) {
		t.Errorf("the overhead event: %+v", other)
	}
}

// sendingAdapter is a keyAdapter whose calls count as sent to the
// upstream (the gateway's httptrace hook fires), as a real HTTP call's do.
type sendingAdapter struct{ *keyAdapter }

func (a sendingAdapter) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	if tr := httptrace.ContextClientTrace(ctx); tr != nil && tr.WroteRequest != nil {
		tr.WroteRequest(httptrace.WroteRequestInfo{})
	}
	return a.keyAdapter.Chat(ctx, req)
}

// B1: a hedge lane that failed on its own just before the race
// was decided for the other lane is recorded by hedgeRace.recordLate,
// which reports the raw kind to the deployment's shared health and never
// calls credOutcome. With a tenant's key that the provider rate-limits
// (or refuses), the shared cooldown (or breaker) is hit for every tenant,
// and the tenant's own credential is not marked.
func TestHedgeLateFailureGoesToCredentialHealth(t *testing.T) {
	e := newByokEnv(t)
	g := e.g.current()
	ctx := context.Background()
	p, ok := g.directory().Caller("pref", "k-pref")
	if !ok {
		t.Fatal("no caller")
	}
	rec := &record{ctx: ctx, tenant: "pref", keyID: "k-pref", caller: p.Tenant, authenticated: true}
	rec.byok = g.newByok(ctx, rec, g.directory())
	if rec.byok.tenantSlot("a") == nil {
		t.Fatal("pref has no credential slot for a")
	}
	entry := &planEntry{d: g.catalog.Deployment("m@a"), health: g.deps["m@a"], prov: g.provs["a"]}
	if !entry.prov.Acquire() {
		t.Fatal("acquire")
	}
	adm, _ := entry.health.Admit(false)
	lctx, cancel := context.WithCancel(ctx)
	l := &lane{id: lanePrimary, e: entry, adm: adm, ctx: lctx, cancel: cancel, start: time.Now(),
		span: trace.SpanFromContext(ctx),
		st:   staged{call: func(context.Context) (*providers.Response, error) { return nil, nil }},
		err:  &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: time.Minute, Provider: "a", Message: "429"}}
	r := &hedgeRace{g: g, ctx: ctx, rec: rec}
	r.recordLate(l)
	if why := entry.health.Skip(); why != "" {
		t.Errorf("pref's rate-limited own key put the shared deployment m@a out for every tenant: %q", why)
	}
	if st := g.credHealth.Status("pref/config:a", keyVersion(prefKey)); st != "rate_limited" {
		t.Errorf("pref's credential status %q, want rate_limited", st)
	}
	// op, on the operator's key, is now refused a as well.
	if res := e.chatAs("op", "k-op"); res.info.Provider != "a" {
		t.Errorf("op served on %q (status %d): the shared cooldown from pref's key excludes a", res.info.Provider, res.status)
	}
}

// C1: a 403 is often one model the key may not use: it takes only that
// deployment out of the tenant's routing; a 401 takes the whole key.
func TestCredential403IsPerDeployment(t *testing.T) {
	tr := newCredTracker(func() time.Time { return time.Unix(1000, 0) }, time.Minute)
	tr.reject("t/c", 1, "m@a")
	if r := tr.skip("t/c", 1, "m@a"); r != reasonCredentialRejected {
		t.Errorf("the refused deployment: %q", r)
	}
	if r := tr.skip("t/c", 1, "n@a"); r != "" {
		t.Errorf("another deployment of the provider after a 403: %q", r)
	}
	if r := tr.skip("t/c", 1, ""); r != "" {
		t.Errorf("the whole credential after a 403: %q", r)
	}
	if st := tr.Status("t/c", 1); st != "rejected" {
		t.Errorf("status %q", st)
	}
	tr.reject("t/c", 1, "")
	if r := tr.skip("t/c", 1, ""); r != reasonCredentialRejected {
		t.Errorf("after a 401: %q", r)
	}
}

// C2: the 429 of a rate-limited tenant key says how long its cooldown
// still runs.
func TestCredentialCooldownRetryAfter(t *testing.T) {
	e := newByokEnv(t)
	e.b.script(reqKey, &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: 7 * time.Second, Provider: "b", Message: "429"})
	e.chatAs("req", "k-req")
	e.now.add(2 * time.Second)
	res := e.chatAs("req", "k-req")
	if res.err == nil || res.err.Code != codeTenantCredentialLimited || res.err.RetryAfter != 5*time.Second {
		t.Fatalf("in the cooldown: %+v", res.err)
	}
}

// C3: a success of an attempt that started before a newer refusal or
// cooldown does not clear it.
func TestCredentialHealthIsOrdered(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := newCredTracker(func() time.Time { return now }, time.Minute)
	started := now
	now = now.Add(time.Second)
	tr.limit("t/c", 1, 10*time.Second)
	tr.succeed("t/c", 1, "m@a", started) // began before the 429
	if r := tr.skip("t/c", 1, ""); r != reasonCredentialLimited {
		t.Errorf("an older success cleared a newer cooldown: %q", r)
	}
	tr.succeed("t/c", 1, "m@a", now.Add(time.Millisecond))
	if r := tr.skip("t/c", 1, ""); r != "" {
		t.Errorf("a newer success did not clear it: %q", r)
	}
}

// B5: eligibility has no side effect; only an attempt sent with the
// credential claims its probe, after which the others stay out.
func TestCredentialProbeClaimedBySentAttempt(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := newCredTracker(func() time.Time { return now }, time.Minute)
	tr.reject("t/c", 1, "")
	now = now.Add(2 * time.Minute)
	for range 3 {
		if r := tr.skip("t/c", 1, ""); r != "" {
			t.Fatalf("eligibility after the recheck: %q", r)
		}
	}
	tr.claim("t/c", 1, "m@a")
	if r := tr.skip("t/c", 1, ""); r != reasonCredentialRejected {
		t.Errorf("while a probe is in flight: %q", r)
	}
}
