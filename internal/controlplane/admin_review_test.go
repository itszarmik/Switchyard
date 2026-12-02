package controlplane

import (
	"net/http"
	"strings"
	"testing"
)

// Regression tests from the P16 review: reserved credential ids (A8),
// hints that are never the whole key (A9), and a tenant token that cannot
// tell another tenant's objects from unknown ids (B4).

func TestCredentialIDsReservedForTheLedger(t *testing.T) {
	e := newByokAdmin(t)
	for _, id := range []string{"operator", "config", "config-openai"} {
		a := e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"`+id+`","provider":"a","api_key":"`+adminTenantKey+`"}`)
		e.expect("reserved id "+id, a, http.StatusBadRequest, codeInvalidBody, "id")
	}
	e.expect("an ordinary id", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"operator-key","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
}

func TestCredentialHintIsNeverTheWholeKey(t *testing.T) {
	e := newByokAdmin(t)
	for _, key := range []string{"Zq9x", "Zq9xAb3dEf6hIj9"} { // 4 and 15 characters
		a := e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"c9","provider":"a","api_key":"`+key+`"}`)
		e.expect("a short key", a, http.StatusBadRequest, codeInvalidValue, "api_key")
		if strings.Contains(a.body, key) {
			t.Errorf("the answer echoes the key: %s", a.body)
		}
	}
	a := e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"c9","provider":"a","api_key":"Zq9xAb3dEf6hIj9k"}`)
	e.expect("16 characters", a, http.StatusCreated)
	var c credentialObject
	a.json(t, &c)
	if c.Hint != "Ij9k" {
		t.Errorf("hint %q", c.Hint)
	}
}

// TestTenantTokenCannotProbeOtherTenants: for a tenant token, another
// tenant's object (a configuration key, or a credential id another tenant
// uses) answers exactly as an unknown id does. API key ids stay global
// (docs/admin-api.md says so), so creating a key with an id in use is
// still a 409.
func TestTenantTokenCannotProbeOtherTenants(t *testing.T) {
	e := newByokAdmin(t)
	e.expect("globex cred", e.do("POST", "/admin/v1/tenants/globex/credentials", `{"id":"globex-openai","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	e.expect("globex key", e.do("POST", "/admin/v1/tenants/globex/keys", `{"id":"globex-prod"}`), http.StatusCreated)
	acme := []string{"X-Test-Actor", "acme/ops", "If-Match", `"v1"`}
	cases := []struct {
		name               string
		method, other, nob string
		body               string
	}{
		// "ck" is the configuration tenant cfg's key.
		{"patch config key", "PATCH", "/admin/v1/keys/ck", "/admin/v1/keys/nobody-has-this", `{"expires_at":null}`},
		{"revoke config key", "DELETE", "/admin/v1/keys/ck", "/admin/v1/keys/nobody-has-this", ""},
		{"rotate config key", "POST", "/admin/v1/keys/ck/rotate", "/admin/v1/keys/nobody-has-this/rotate", ""},
		{"get config key", "GET", "/admin/v1/keys/ck", "/admin/v1/keys/nobody-has-this", ""},
		{"patch another tenant's key", "PATCH", "/admin/v1/keys/globex-prod", "/admin/v1/keys/nobody-has-this", `{"expires_at":null}`},
		{"revoke another tenant's key", "DELETE", "/admin/v1/keys/globex-prod", "/admin/v1/keys/nobody-has-this", ""},
		{"another tenant's credential", "GET", "/admin/v1/tenants/globex/credentials/globex-openai", "/admin/v1/tenants/globex/credentials/nope", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			other := e.do(c.method, c.other, c.body, acme...)
			nob := e.do(c.method, c.nob, c.body, acme...)
			if other.status != nob.status || other.status != http.StatusNotFound {
				t.Errorf("another tenant's object answers %d %s, an unknown id %d %s", other.status, other.body, nob.status, nob.body)
			}
		})
	}
	t.Run("credential id of another tenant", func(t *testing.T) {
		other := e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"globex-openai","provider":"b","api_key":"`+adminTenantKey+`"}`, acme...)
		if other.status != http.StatusCreated {
			t.Errorf("acme cannot use an id another tenant uses: %d %s", other.status, other.body)
		}
	})
}

// C5: ?verify=true is limited per tenant.
func TestVerifyIsRateLimited(t *testing.T) {
	e := newByokAdmin(t)
	for i := range verifyPerMinute {
		id := []string{"v0", "v1", "v2", "v3", "v4"}[i]
		e.expect("verify", e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true",
			`{"id":"`+id+`","provider":"a","api_key":"`+rejectedKey+`"}`), http.StatusBadRequest, codeCredentialRejected)
	}
	a := e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"v5","provider":"a","api_key":"`+adminTenantKey+`"}`)
	e.expect("over the limit", a, http.StatusTooManyRequests, codeVerifyLimit)
	if a.header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	// Another tenant has its own allowance; storing without verify is not limited.
	e.expect("globex", e.do("POST", "/admin/v1/tenants/globex/credentials?verify=true", `{"id":"g1","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	e.expect("no verify", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"v6","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	e.clock.add(verifyWindow)
	e.expect("after a minute", e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"v7","provider":"b","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
}

// P16 review B27: a ?verify=true request takes one of the tenant's
// verifications only once it has passed every other check and the
// provider is about to be called, so malformed requests use none.
func TestVerifySlotTakenOnlyBeforeTheProviderCall(t *testing.T) {
	e := newByokAdmin(t)
	bad := []struct{ name, method, path, body string }{
		{"not json", "POST", "/admin/v1/tenants/acme/credentials?verify=true", `{`},
		{"bad id", "POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"-x","provider":"a","api_key":"` + adminTenantKey + `"}`},
		{"reserved id", "POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"operator","provider":"a","api_key":"` + adminTenantKey + `"}`},
		{"unknown provider", "POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"x1","provider":"zz","api_key":"` + adminTenantKey + `"}`},
		{"short key", "POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"x2","provider":"a","api_key":"short"}`},
		{"unknown tenant", "POST", "/admin/v1/tenants/nobody/credentials?verify=true", `{"id":"x3","provider":"a","api_key":"` + adminTenantKey + `"}`},
	}
	for range 2 {
		for _, b := range bad {
			if res := e.do(b.method, b.path, b.body); res.status < 400 || res.status == http.StatusTooManyRequests {
				t.Fatalf("%s: %d", b.name, res.status)
			}
		}
	}
	e.expect("create", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"c1","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	// A replace with a stale If-Match is refused before the provider call.
	for range 3 {
		res := e.do("PUT", "/admin/v1/tenants/acme/credentials/c1?verify=true", `{"api_key":"`+adminTenantKey+`"}`, "If-Match", `"v999999"`)
		if res.status != http.StatusPreconditionFailed {
			t.Fatalf("stale If-Match: %d %s", res.status, res.body)
		}
	}
	for i := range verifyPerMinute {
		id := []string{"v0", "v1", "v2", "v3", "v4"}[i]
		e.expect("verify "+id, e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true",
			`{"id":"`+id+`","provider":"b","api_key":"`+rejectedKey+`"}`), http.StatusBadRequest, codeCredentialRejected)
	}
	e.expect("over the limit", e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true",
		`{"id":"v5","provider":"b","api_key":"`+adminTenantKey+`"}`), http.StatusTooManyRequests, codeVerifyLimit)
	if n := len(e.verified); n != verifyPerMinute {
		t.Errorf("%d provider calls, want %d", n, verifyPerMinute)
	}
}
