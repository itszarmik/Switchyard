package gateway

import (
	"testing"
	"time"

	"switchyard/internal/providers"
)

// P16 review B40: a 404 to a tenant's own key (a model its organization
// or project may not use) is key-scoped, like a 403: that credential is
// out of that deployment until the recheck interval, so its requests stop
// paying a failed attempt each. An operator key's 404 is unchanged.
func TestTenantKeyNotFoundIsLikeForbidden(t *testing.T) {
	e := newByokEnv(t)
	notFound := &providers.Error{Kind: providers.KindNotFound, Status: 404, Provider: "a", Message: "upstream returned HTTP 404"}
	e.a.script(prefKey, notFound)
	if res := e.chatAs("pref", "k-pref"); res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("first: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if calls := e.a.calls(); len(calls) != 1 || calls[0] != prefKey {
		t.Fatalf("calls to a: %q", calls)
	}
	if st := e.g.CredentialStatus("pref", "config:a", keyVersion(prefKey)); st != "rejected" {
		t.Fatalf("credential status %q, want rejected", st)
	}
	if got := metricValue(t, e.reg, "switchyard_credential_attempts_total", "tenant", "not_found", "a"); got != 1 {
		t.Errorf("credential_attempts_total{tenant,not_found} = %v", got)
	}
	// Within the recheck interval no attempt goes to a with the tenant's key.
	if res := e.chatAs("pref", "k-pref"); res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("second: %d on %q", res.status, res.info.Provider)
	}
	if calls := e.a.calls(); len(calls) != 0 {
		t.Fatalf("a was tried again with the rejected key: %q", calls)
	}
	// After it, one probe; it succeeds and the credential is clear.
	e.a.script(prefKey, nil)
	e.now.add(time.Minute + time.Second)
	if res := e.chatAs("pref", "k-pref"); res.info.Provider != "a" {
		t.Fatalf("after the recheck interval: served on %q", res.info.Provider)
	}
	if st := e.g.CredentialStatus("pref", "config:a", keyVersion(prefKey)); st != "" {
		t.Fatalf("after a successful probe the credential is %q", st)
	}

	// The operator's key: no credential state, a is tried every time.
	e.a.calls()
	e.a.script("", notFound)
	for range 2 {
		e.chatAs("op", "k-op")
	}
	if calls := e.a.calls(); len(calls) != 2 || calls[0] != "" || calls[1] != "" {
		t.Fatalf("operator calls to a: %q, want 2 with the operator's key", calls)
	}
}
