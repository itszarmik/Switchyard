package controlplane

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Review round 1, B2 (reviewer B): a tenant admin token can tell operator (and configuration) policy
// ids that exist from ids that do not, and read the chain of one it names,
// through the message of a refused extends (and through dry runs, which
// store nothing and are not audited). Operator policies answer the tenant
// as 403/404 everywhere else.
func TestTenantCannotEnumerateOperatorPolicies(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	e.expect("operator policy", e.do("POST", "/admin/v1/policies", `{"id":"vip-internal","extends":"gold"}`), http.StatusCreated)
	acme := []string{"X-Test-Actor", "acme/tok"}
	base := "/admin/v1/tenants/acme/policies?dry_run=true"
	exists := e.do("POST", base, `{"name":"p","extends":"vip-internal"}`, acme...)
	missing := e.do("POST", base, `{"name":"p","extends":"vip-nothing"}`, acme...)
	if exists.status != missing.status {
		t.Fatalf("statuses differ: %d vs %d", exists.status, missing.status)
	}
	msg := func(a answer) string {
		i := strings.Index(a.body, `"message":"`)
		return a.body[i:]
	}
	m1 := strings.ReplaceAll(msg(exists), "vip-internal", "X")
	m2 := strings.ReplaceAll(msg(missing), "vip-nothing", "X")
	if m1 != m2 {
		t.Errorf("a tenant token tells an existing operator policy from a missing one:\n exists:  %s\n missing: %s", msg(exists), msg(missing))
	}
	if strings.Contains(exists.body, `gold`) && strings.Contains(exists.body, "vip-internal") {
		t.Logf("the answer names the operator policy and the tenant's base: %s", exists.body)
	}
}

// Review round 1, B4 (reviewer B): a tenant admin token reads the whole of the operator policy it is
// assigned, rules included, as the "flattened" body of any dry run or of
// its own policies: an operator policy shared by several tenants that
// singles one out (match.key, key tags, header values, when literals)
// shows that to every other tenant's admins.
func TestTenantNeverReadsSharedBaseRules(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	e.expect("shared", e.do("POST", "/admin/v1/policies",
		`{"id":"shared","extends":"gold","rules":[{"name":"globex-vip","match":{"key":"globex-prod-1"},"set":{"deny":[]}},`+
			`{"name":"internal","when":"header(\"X-Internal-Override\") == \"letmein-7731\"","set":{"deny":[]}}]}`), http.StatusCreated)
	e.expect("acme on shared", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"shared"}`), http.StatusOK)
	e.expect("globex on shared", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"shared"}`), http.StatusOK)
	a := e.do("POST", "/admin/v1/tenants/acme/policies?dry_run=true", `{"name":"p","extends":"shared"}`, "X-Test-Actor", "acme/tok")
	e.expect("dry run", a, http.StatusOK)
	for _, secret := range []string{"globex-prod-1", "letmein-7731"} {
		if strings.Contains(a.body, secret) {
			t.Errorf("acme's admin token reads %q from the shared operator policy", secret)
		}
	}
}

// Review round 1, B7 (reviewer B): POST and PUT honor ?dry_run=true; DELETE ignores it and deletes
// for real (for an operator or a tenant token alike).
func TestPolicyDeleteRefusesDryRun(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	acme := []string{"X-Test-Actor", "acme/tok"}
	e.expect("create", e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"mine","extends":"gold"}`, acme...), http.StatusCreated)
	a := e.do("DELETE", "/admin/v1/tenants/acme/policies/mine?dry_run=true", "", acme...)
	p, err := e.store.GetPolicy(context.Background(), "~acme.mine")
	if err != nil {
		t.Fatal(err)
	}
	if p.Deleted() {
		t.Errorf("DELETE ?dry_run=true deleted the policy (status %d)", a.status)
	}
}

// TestTenantSeesItsOwnRulesAndBaseByName: a tenant token's view of its
// flattened policy keeps its own rules whole and the base's by name and
// source; the operator sees everything; a dry run is audited.
func TestTenantSeesItsOwnRulesAndBaseByName(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	e.expect("shared", e.do("POST", "/admin/v1/policies",
		`{"id":"shared","extends":"gold","rules":[{"name":"vip","match":{"key":"globex-prod-1"},"set":{"deny":[]}}]}`), http.StatusCreated)
	e.expect("acme on shared", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"shared"}`), http.StatusOK)
	body := `{"name":"p","extends":"shared","rules":[{"name":"mine","match":{"key":"acme-k"},"set":{"min_quality":0.7}}]}`
	a := e.do("POST", "/admin/v1/tenants/acme/policies?dry_run=true", body, "X-Test-Actor", "acme/tok")
	e.expect("tenant dry run", a, http.StatusOK)
	if !strings.Contains(a.body, `"acme-k"`) || !strings.Contains(a.body, `{"name":"vip","from":"shared"}`) || strings.Contains(a.body, "globex") {
		t.Errorf("tenant view: %s", a.body)
	}
	if !strings.Contains(a.body, `"chain":["~acme.p","shared"]`) {
		t.Errorf("tenant chain: %s", a.body)
	}
	if !strings.Contains(e.logText(), `"dry_run":true`) {
		t.Error("the dry run is not audited")
	}
	a = e.do("POST", "/admin/v1/tenants/acme/policies?dry_run=true", body)
	if !strings.Contains(a.body, "globex-prod-1") || !strings.Contains(a.body, `"chain":["~acme.p","shared","gold"]`) {
		t.Errorf("operator view: %s", a.body)
	}
	// A body may not set from.
	e.expect("from in a body", e.do("POST", "/admin/v1/policies", `{"id":"x","extends":"gold","rules":[{"name":"r","from":"gold"}]}`),
		http.StatusBadRequest, codeInvalidValue, "rules[0].from")
	_ = context.Background()
}

// TestReplaceThatBreaksChildren: replacing a policy so that a policy
// extending it would no longer validate answers 409
// policy_breaks_children (listed on a dry run) unless ?force=true.
func TestReplaceThatBreaksChildren(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	for _, b := range []string{`{"id":"deep","extends":"gold"}`, `{"id":"ops","extends":"gold"}`, `{"id":"c1","extends":"ops"}`,
		`{"id":"c2","extends":"c1"}`, `{"id":"c3","extends":"c2"}`} {
		e.expect("create", e.do("POST", "/admin/v1/policies", b), http.StatusCreated)
	}
	// ops one level deeper makes c3's chain c3 -> c2 -> c1 -> ops -> deep
	// -> gold, more than 4 deep: c3 would be skipped.
	put := `{"extends":"deep"}`
	a := e.do("PUT", "/admin/v1/policies/ops?dry_run=true", put)
	e.expect("dry run", a, http.StatusOK)
	if !strings.Contains(a.body, `"breaks_children":["c3"]`) {
		t.Errorf("dry run: %s", a.body)
	}
	a = e.do("PUT", "/admin/v1/policies/ops", put)
	e.expect("replace", a, http.StatusConflict, codeBreaksChildren, "extends")
	if !strings.Contains(a.body, "c3") || strings.Contains(a.body, "c2,") {
		t.Errorf("409 lists %s", a.body)
	}
	e.expect("forced", e.do("PUT", "/admin/v1/policies/ops?force=true", put), http.StatusOK)
	if got := e.rep.h.Load().Policies().Skipped("c3"); got != ReasonPolicyExtends {
		t.Errorf("after the forced replace c3 is skipped for %q", got)
	}
}
