package gateway

import (
	"sync"
	"testing"
	"time"

	"switchyard/internal/providers"
)

// P16 review B31: a required tenant whose only credential was rejected
// gets 400 tenant_credential_rejected while it is out of routing, and so
// does a request that passed routing but lost the probe claim to another:
// never 503 no_healthy_upstream. Run with -count=50.
func TestClaimLoserGetsCredentialAnswer(t *testing.T) {
	e := newByokEnv(t)
	e.b.script(reqKey, &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "b", Message: "upstream returned HTTP 401"})
	if res := e.chatAs("req", "k-req"); res.err == nil || res.err.Code != codeTenantCredentialRejected {
		t.Fatalf("first: %d %+v", res.status, res.err)
	}
	e.now.add(time.Minute + time.Second)
	var mu sync.Mutex
	codes := map[string]int{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 64 {
		wg.Go(func() {
			<-start
			res := e.chatAs("req", "k-req")
			code := ""
			if res.err != nil {
				code = res.err.Code
			}
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()
	for c, n := range codes {
		if c != codeTenantCredentialRejected {
			t.Errorf("%d requests answered %q, want %s: %v", n, c, codeTenantCredentialRejected, codes)
		}
	}
}

// P16 review B32: upstream_requests_total says which key an attempt used,
// so a tenant key's 429 or refusal can be kept out of the provider error
// rate; never a tenant or credential id.
func TestUpstreamRequestsCarryTheCredential(t *testing.T) {
	e := newByokEnv(t)
	e.a.script(prefKey, &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: time.Second, Provider: "a", Message: "429"})
	e.chatAs("pref", "k-pref") // the tenant's key on a is rate-limited, b serves
	e.chatAs("op", "k-op")     // the operator's key on a
	for _, tc := range []struct {
		labels []string
		want   float64
	}{
		{[]string{"tenant", "m", "rate_limited", "a"}, 1},
		{[]string{"operator", "m", "rate_limited", "a"}, 0},
		{[]string{"operator", "m", "ok", "b"}, 1},
		{[]string{"operator", "m", "ok", "a"}, 1},
	} {
		if got := metricValue(t, e.reg, "switchyard_upstream_requests_total", tc.labels...); got != tc.want {
			t.Errorf("upstream_requests_total%v = %v, want %v", tc.labels, got, tc.want)
		}
	}
}

// The hedge's probe claim is given back when its spend reservation
// refuses it, so a hedge that never starts does not hold a rejected
// credential's probe for the probe window.
func TestProbeClaimGivenBack(t *testing.T) {
	clk := &byokClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	tr := newCredTracker(clk.get, time.Minute)
	tr.reject("acme/c1", 7, "")
	clk.add(time.Minute + time.Second)
	at, ok := tr.claim("acme/c1", 7, "m@a")
	if !ok || at.IsZero() {
		t.Fatalf("claim after the recheck interval: %v %v", at, ok)
	}
	if _, ok := tr.claim("acme/c1", 7, "m@a"); ok {
		t.Fatal("a second claim within the probe window succeeded")
	}
	tr.unclaim("acme/c1", 7, "m@a", at)
	if _, ok := tr.claim("acme/c1", 7, "m@a"); !ok {
		t.Fatal("the given-back probe could not be claimed")
	}
	// A stale give-back does not free another request's claim.
	tr.unclaim("acme/c1", 7, "m@a", at.Add(-time.Second))
	if _, ok := tr.claim("acme/c1", 7, "m@a"); ok {
		t.Fatal("a stale unclaim freed the current claim")
	}
}
