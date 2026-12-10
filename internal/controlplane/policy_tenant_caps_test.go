package controlplane

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// Review round 2, B11 (reviewer B): the tenant glob caps applied to the
// lists of the flattened tenant policy, which it inherits from the
// operator's base unless it sets its own, so an operator base with a
// pattern over the tenant caps made every tenant policy over it invalid.
// The caps and the list length cap apply only to what the tenant wrote,
// and the evaluation budget counts only the tenant's own rules.

// uncappedBase is a base with what an operator may write and a tenant may
// not: a pattern of 20 stars, a deny list of 100 entries and a rule with a
// star-heavy header glob.
func uncappedBase() string {
	stars := strings.Repeat("a*", 20)
	deny := []string{strconv.Quote(stars)}
	for i := range 99 {
		deny = append(deny, strconv.Quote("x@"+strconv.Itoa(i)))
	}
	return `{"extends":"gold","deny":[` + strings.Join(deny, ",") + `],"rules":[{"name":"ops","match":{"header":{"x-a":"` + stars + `"}},"set":{"deny":["y@*"]}}]}`
}

func TestTenantCapsSkipBaseLists(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	acme := []string{"X-Test-Actor", "acme/tok"}
	e.expect("shared", e.do("POST", "/admin/v1/policies", `{"id":"shared",`+strings.TrimPrefix(uncappedBase(), "{")), http.StatusCreated)
	e.expect("acme on shared", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"shared"}`), http.StatusOK)
	e.expect("a tenant policy that adds only a cost cap",
		e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"mine","extends":"shared","max_cost_per_request_usd":"0.01"}`, acme...), http.StatusCreated)
	e.expect("a tenant policy with its own rules",
		e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"rules","extends":"shared","rules":[{"name":"r","when":"stream","set":{"deny":["z@*"]}}]}`, acme...), http.StatusCreated)
	// What the tenant writes is still capped.
	r := e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"own","extends":"shared","deny":["`+strings.Repeat("a*", 20)+`"]}`, acme...)
	if r.status != http.StatusUnprocessableEntity && r.status != http.StatusBadRequest || !strings.Contains(r.body, "runs of *") {
		t.Errorf("a tenant's own star-heavy deny pattern: %d %s", r.status, r.body)
	}
	var long []string
	for i := range 65 {
		long = append(long, strconv.Quote("x@"+strconv.Itoa(i)))
	}
	r = e.do("POST", "/admin/v1/tenants/acme/policies", `{"name":"long","extends":"shared","deny":[`+strings.Join(long, ",")+`]}`, acme...)
	if r.status != http.StatusUnprocessableEntity && r.status != http.StatusBadRequest || !strings.Contains(r.body, "at most 64 entries") {
		t.Errorf("a tenant's own deny list of 65 entries: %d %s", r.status, r.body)
	}
}

func TestDirectoryKeepsTenantPolicyOverUncappedBase(t *testing.T) {
	cfg := policyConfig()
	cfg.ControlPlane.Policies.Enabled = true
	d, _ := policyData(t,
		policyRow("ops", "", "gold", uncappedBase()),
		policyRow("~acme.mine", "acme", "ops", `{"extends":"ops","max_cost_per_request_usd":"0.01"}`),
		policyRow("~acme.child", "acme", "~acme.mine", `{"extends":"~acme.mine","rules":[{"name":"r","when":"stream"}]}`),
	)
	dir := Build(BuildOptions{Config: cfg, Data: d})
	for _, id := range []string{"ops", "~acme.mine", "~acme.child"} {
		if dir.Policies().Get(id) == nil {
			t.Errorf("%s skipped: %s", id, dir.Policies().Skipped(id))
		}
	}
}
