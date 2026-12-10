package controlplane

import (
	"net/http"
	"strings"
	"testing"
)

// Review round 2, B10 (reviewer B): PATCH of a tenant or key that is on a database policy, changing
// anything but `policy`, is refused as "unknown policy": updateTenant and
// updateKey read (policyRefs) only the policy the patch names, yet
// checkTenant/checkKey validate the whole row, its current database
// policy included. The operator cannot change a database-policy tenant's
// budgets or rate limit, nor a key's tags or rate limit, without
// re-sending its policy; a tenant token cannot change its own key's
// expiry while the key is on one of its own policies.
func TestPatchOtherFieldsOnDatabasePolicy(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	acme := []string{"X-Test-Actor", "acme/tok"}
	e.expect("op", e.do("POST", "/admin/v1/policies", `{"id":"ops","extends":"gold"}`), http.StatusCreated)
	e.expect("assign", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"ops"}`), http.StatusOK)
	if a := e.do("PATCH", "/admin/v1/tenants/globex", `{"rate_limit":{"requests_per_minute":60}}`); a.status != http.StatusOK {
		t.Errorf("operator PATCH of globex's rate limit (tenant on database policy ops): %d %s", a.status, a.body)
	}
	e.expect("tenant policy", e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"mine","extends":"gold"}`, acme...), http.StatusCreated)
	e.expect("key", e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1","policy":"~acme.mine"}`, acme...), http.StatusCreated)
	if a := e.do("PATCH", "/admin/v1/keys/k1", `{"tags":["prod"]}`); a.status != http.StatusOK {
		t.Errorf("operator PATCH of k1's tags (key on ~acme.mine): %d %s", a.status, a.body)
	}
	if a := e.do("PATCH", "/admin/v1/keys/k1", `{"expires_at":"2030-01-01T00:00:00Z"}`, acme...); a.status != http.StatusOK {
		t.Errorf("tenant PATCH of its own key's expiry (key on ~acme.mine): %d %s", a.status, a.body)
	}
}

// TestPatchOtherFieldsKeepsPolicy: budgets, byok and a key's rate limit
// change too, and the policy stays as it was.
func TestPatchOtherFieldsKeepsPolicy(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	e.expect("op", e.do("POST", "/admin/v1/policies", `{"id":"ops","extends":"gold"}`), http.StatusCreated)
	e.expect("assign", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"ops"}`), http.StatusOK)
	e.expect("budgets", e.do("PATCH", "/admin/v1/tenants/globex", `{"budgets":[{"scope":"tenant","window":"day","limit_usd":"5"}]}`), http.StatusOK)
	e.expect("byok", e.do("PATCH", "/admin/v1/tenants/globex", `{"byok":"preferred"}`), http.StatusOK)
	e.expect("key", e.do("POST", "/admin/v1/tenants/globex/keys", `{"id":"gk","policy":"ops"}`), http.StatusCreated)
	a := e.do("PATCH", "/admin/v1/keys/gk", `{"rate_limit":{"requests_per_minute":10}}`)
	e.expect("key rate limit", a, http.StatusOK)
	if !strings.Contains(a.body, `"policy":"ops"`) {
		t.Errorf("the key lost its policy: %s", a.body)
	}
}
