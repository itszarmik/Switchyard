package controlplane

import (
	"net/http"
	"testing"
)

// Review round 1, B1 (reviewer B): control_plane.policies.enabled: false only locks the admin API's
// policy writes. Database policies stay in force at runtime (the directory
// and the gateway overlay use them), tenants and keys can still be pointed
// at them, and nobody can delete them until the flag is turned back on.
func TestPoliciesDisabledNotInForce(t *testing.T) {
	cfg := policyConfig()
	cfg.ControlPlane.Enabled = true
	cfg.ControlPlane.Policies.Enabled = false // the operator turned database policies off
	d, _ := policyData(t, policyRow("ops", "", "gold", `{"extends":"gold","profile":"cheap"}`))
	dir := Build(BuildOptions{Config: cfg, Data: d})
	if dir.Policies() != nil {
		t.Errorf("with control_plane.policies.enabled false the directory still holds %d database policies", dir.Policies().Len())
	}
	if _, _, ok := dir.Tenant("acme"); ok {
		t.Errorf("tenant acme (policy ops, a database policy) still authenticates with database policies off")
	}
}

func TestPoliciesDisabledAdmin(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	e.expect("create", e.do("POST", "/admin/v1/policies", `{"id":"ops","extends":"gold"}`), http.StatusCreated)
	// The operator turns database policies off (restart-only flag).
	e.cfg.ControlPlane.Policies.Enabled = false
	// Writes that point at the database policy are still accepted ...
	a := e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"ops"}`)
	if a.status == http.StatusOK {
		t.Errorf("with database policies off, a tenant was assigned the database policy ops: %d %s", a.status, a.body)
	}
	// ... while the policy itself can no longer be removed.
	e.expect("unassign", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":null}`), http.StatusOK)
	a = e.do("DELETE", "/admin/v1/policies/ops", "")
	if a.status != http.StatusOK {
		t.Errorf("with database policies off, the operator cannot delete the database policy that is still in force: %d %s", a.status, a.body)
	}
}
