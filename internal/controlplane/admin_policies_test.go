package controlplane

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// The admin API of database policies (DESIGN §17.2).

// newPolicyAdmin returns the admin API with database policies on, the
// configuration's policy gold (with its defaults, as loading gives it)
// and the database tenants acme (base gold) and globex.
func newPolicyAdmin(t *testing.T, features *Features) *adminEnv {
	t.Helper()
	e := newAdminEnvWith(t, false, func(o *AdminOptions) {
		cfg := o.Config()
		cfg.ControlPlane.Enabled = true
		cfg.ControlPlane.Policies = config.PolicyLimits{Enabled: true, MaxPerTenant: 3, MaxRules: 2, MaxOperator: 5}
		for i := range cfg.Policies {
			config.ApplyPolicyDefaults(&cfg.Policies[i])
		}
		if features != nil {
			o.Features = func() Features { return *features }
		}
	})
	for _, body := range []string{`{"id":"acme","policy":"gold"}`, `{"id":"globex"}`} {
		e.expect("tenant", e.do("POST", "/admin/v1/tenants", body), http.StatusCreated)
	}
	return e
}

func TestPolicyRoutesScope(t *testing.T) {
	for _, r := range NewAdmin(AdminOptions{}).Routes() {
		if strings.HasPrefix(r.Pattern, "GET /admin/v1/policies") || strings.Contains(r.Pattern, " /admin/v1/policies") {
			if r.Tenant {
				t.Errorf("%s takes tenant tokens: operator policies are the operator's", r.Pattern)
			}
		}
		if strings.Contains(r.Pattern, "/tenants/{id}/policies") && !r.Tenant {
			t.Errorf("%s does not take tenant tokens", r.Pattern)
		}
	}
}

func TestOperatorPolicies(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	const base = "/admin/v1/policies"
	e.expect("config id", e.do("POST", base, `{"id":"gold"}`), http.StatusConflict, codeIDConflict, "id")
	e.expect("default", e.do("POST", base, `{"id":"default"}`), http.StatusConflict, codeIDConflict, "id")
	e.expect("bad id", e.do("POST", base, `{"id":"Bad"}`), http.StatusBadRequest, codeInvalidValue, "id")
	e.expect("unknown field", e.do("POST", base, `{"id":"ops","budgets":[]}`), http.StatusBadRequest, codeInvalidBody)
	e.expect("bad price", e.do("POST", base, `{"id":"ops","max_cost_per_request_usd":"x"}`), http.StatusBadRequest, codeInvalidValue, "max_cost_per_request_usd")
	e.expect("bad profile", e.do("POST", base, `{"id":"ops","extends":"gold","profile":"turbo"}`), http.StatusBadRequest, codeInvalidValue, "profile")
	e.expect("bad when", e.do("POST", base, `{"id":"ops","extends":"gold","rules":[{"name":"r","when":"stream =="}]}`),
		http.StatusBadRequest, codeInvalidValue, "rules[0].when")
	e.expect("too many rules", e.do("POST", base, `{"id":"ops","rules":[{"name":"a"},{"name":"b"},{"name":"c"}]}`), http.StatusBadRequest, codeInvalidValue, "rules")
	e.expect("unknown parent", e.do("POST", base, `{"id":"ops","extends":"nope"}`), http.StatusBadRequest, codeInvalidValue, "extends")

	// A dry run validates and flattens, and stores nothing.
	a := e.do("POST", base+"?dry_run=true", `{"id":"ops","extends":"gold","profile":"cheap","max_cost_per_request_usd":"0.25"}`)
	e.expect("dry run", a, http.StatusOK)
	var dry policyObject
	a.json(t, &dry)
	if !dry.DryRun || dry.Hash == "" || dry.Flattened == nil || *dry.Flattened.Profile != "cheap" || dry.Flattened.OnUnmet == nil ||
		len(dry.Chain) != 2 || dry.Chain[1] != "gold" {
		t.Fatalf("dry run = %s", a.body)
	}
	if _, err := e.store.GetPolicy(context.Background(), "ops"); err == nil {
		t.Fatal("a dry run stored the policy")
	}

	a = e.do("POST", base, `{"id":"ops","extends":"gold","profile":"cheap","max_cost_per_request_usd":"0.25"}`)
	e.expect("create", a, http.StatusCreated)
	var created policyObject
	a.json(t, &created)
	if created.Hash != dry.Hash || created.Source != "database" || a.header.Get("ETag") != etag(created.Version) ||
		a.header.Get(HeaderApplied) != "true" || created.Policy.Profile == nil || created.Policy.OnUnmet != nil {
		t.Fatalf("created %s", a.body)
	}
	e.expect("duplicate", e.do("POST", base, `{"id":"ops"}`), http.StatusConflict, codeIDConflict)
	if !strings.Contains(e.logText(), `"action":"policy.create"`) {
		t.Error("no audit line")
	}

	a = e.do("GET", base, "")
	e.expect("list", a, http.StatusOK)
	if !strings.Contains(a.body, `"id":"gold","source":"config"`) || !strings.Contains(a.body, `"id":"ops"`) {
		t.Errorf("list = %s", a.body)
	}
	a = e.do("GET", base+"/ops", "")
	e.expect("get", a, http.StatusOK)
	var got policyObject
	a.json(t, &got)
	if got.Hash != created.Hash || got.Skipped != "" {
		t.Errorf("get = %s", a.body)
	}

	// Replace needs the current ETag; the hash follows the content.
	e.expect("stale", e.do("PUT", base+"/ops", `{"extends":"gold"}`, "If-Match", etag(created.Version+100)), http.StatusPreconditionFailed, codePrecondition)
	a = e.do("PUT", base+"/ops", `{"extends":"gold","profile":"best"}`, "If-Match", etag(created.Version))
	e.expect("replace", a, http.StatusOK)
	var replaced policyObject
	a.json(t, &replaced)
	if replaced.Hash == created.Hash || replaced.Version <= created.Version {
		t.Errorf("replace = %s", a.body)
	}
	e.expect("rename", e.do("PUT", base+"/ops", `{"id":"other"}`), http.StatusBadRequest, codeImmutable)

	// In use: a tenant names it; then a child policy.
	e.expect("assign", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"ops"}`), http.StatusOK)
	e.expect("child", e.do("POST", base, `{"id":"ops-child","extends":"ops"}`), http.StatusCreated)
	a = e.do("DELETE", base+"/ops", "")
	e.expect("in use", a, http.StatusConflict, codePolicyInUse)
	if !strings.Contains(a.body, "tenants globex") || !strings.Contains(a.body, "policies ops-child") {
		t.Errorf("in use = %s", a.body)
	}
	e.expect("delete child", e.do("DELETE", base+"/ops-child", ""), http.StatusOK)
	e.expect("unassign", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":null}`), http.StatusOK)
	e.expect("delete", e.do("DELETE", base+"/ops", ""), http.StatusOK)
	e.expect("delete config", e.do("DELETE", base+"/gold", ""), http.StatusConflict, codeReadOnly)
	e.expect("assign deleted", e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"ops"}`), http.StatusBadRequest, codeInvalidValue, "policy")
}

func TestPoliciesDisabled(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("off", e.do("POST", "/admin/v1/policies", `{"id":"ops"}`), http.StatusNotFound, codePoliciesOff)
}

func TestTenantPolicies(t *testing.T) {
	e := newPolicyAdmin(t, nil)
	acme := []string{"X-Test-Actor", "acme/tok"}
	base := "/admin/v1/tenants/acme/policies"
	do := func(method, path, body string, h ...string) answer {
		return e.do(method, path, body, append(h, acme...)...)
	}

	e.expect("operator-only field", do("POST", base, `{"name":"mine","extends":"gold","routing_mode":"observe"}`),
		http.StatusBadRequest, codeOperatorOnly, "routing_mode")
	e.expect("operator-only shadow", do("POST", base, `{"name":"mine","extends":"gold","shadow":{"sample_rate":0}}`),
		http.StatusBadRequest, codeOperatorOnly, "shadow.sample_rate")
	e.expect("rule routing_mode", do("POST", base, `{"name":"mine","extends":"gold","rules":[{"name":"r","set":{"routing_mode":"observe"}}]}`),
		http.StatusBadRequest, codeOperatorOnly, "rules[0].set.routing_mode")
	e.expect("no base", do("POST", base, `{"name":"mine"}`), http.StatusBadRequest, codeInvalidValue, "extends")
	e.expect("id not name", do("POST", base, `{"id":"mine","extends":"gold"}`), http.StatusBadRequest, codeInvalidBody, "id")

	a := do("POST", base, `{"name":"mine","extends":"gold","max_cost_per_request_usd":"0.01","deny":["x@*"]}`)
	e.expect("create", a, http.StatusCreated)
	var mine policyObject
	a.json(t, &mine)
	if mine.ID != "~acme.mine" || mine.Name != "mine" || mine.Tenant != "acme" || a.header.Get("Location") != base+"/mine" {
		t.Fatalf("created %s", a.body)
	}
	e.expect("child", do("POST", base, `{"name":"night","extends":"~acme.mine","rules":[{"name":"n","when":"time.hour >= 22","set":{"profile":"cheap"}}]}`), http.StatusCreated)
	e.expect("limit", do("POST", base, `{"name":"c","extends":"gold"}`), http.StatusCreated)
	e.expect("over limit", do("POST", base, `{"name":"d","extends":"gold"}`), http.StatusConflict, codePolicyLimit)

	// Another tenant: its path is 404 to acme's token, and it cannot
	// extend acme's policies.
	e.expect("other tenant's list", do("GET", "/admin/v1/tenants/globex/policies", ""), http.StatusNotFound, codeTenantMissing)
	e.expect("other tenant's policy", e.do("GET", "/admin/v1/tenants/globex/policies/mine", "", "X-Test-Actor", "globex/g"), http.StatusNotFound, codePolicyMissing)
	e.expect("extend another's", e.do("POST", "/admin/v1/tenants/globex/policies", `{"name":"x","extends":"~acme.mine"}`, "X-Test-Actor", "globex/g"),
		http.StatusBadRequest, codeInvalidValue, "extends")
	e.expect("globex must root at the built-in", e.do("POST", "/admin/v1/tenants/globex/policies", `{"name":"x","extends":"gold"}`, "X-Test-Actor", "globex/g"),
		http.StatusBadRequest, codeInvalidValue, "extends")
	e.expect("globex root", e.do("POST", "/admin/v1/tenants/globex/policies", `{"name":"x","profile":"cheap"}`, "X-Test-Actor", "globex/g"), http.StatusCreated)

	// Keys: a tenant token assigns its own policies to its own keys.
	a = do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1","policy":"~acme.mine"}`)
	e.expect("key with own policy", a, http.StatusCreated)
	e.expect("key with operator policy", do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k2","policy":"gold"}`), http.StatusForbidden, codeForbiddenScope, "policy")
	e.expect("key with another's", do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k2","policy":"~globex.x"}`), http.StatusForbidden, codeForbiddenScope, "policy")
	e.expect("operator: another tenant's policy", e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k3","policy":"~globex.x"}`), http.StatusBadRequest, codeInvalidValue)
	e.expect("switch", do("PATCH", "/admin/v1/keys/k1", `{"policy":"~acme.night"}`), http.StatusOK)
	e.expect("operator assigns gold", e.do("PATCH", "/admin/v1/keys/k1", `{"policy":"gold"}`), http.StatusOK)
	e.expect("tenant cannot replace the operator's", do("PATCH", "/admin/v1/keys/k1", `{"policy":"~acme.mine"}`), http.StatusForbidden, codeForbiddenScope)
	e.expect("nor clear it", do("PATCH", "/admin/v1/keys/k1", `{"policy":null}`), http.StatusForbidden, codeForbiddenScope)
	e.expect("operator: tenant policy as base", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"~acme.mine"}`), http.StatusBadRequest, codeInvalidValue)

	// Change, then delete, refused while in use.
	a = do("GET", base+"/mine", "")
	e.expect("get", a, http.StatusOK)
	var cur policyObject
	a.json(t, &cur)
	e.expect("replace", do("PUT", base+"/mine", `{"extends":"gold","max_cost_per_request_usd":"0.02"}`, "If-Match", etag(cur.Version)), http.StatusOK)
	e.expect("in use by night", do("DELETE", base+"/mine", ""), http.StatusConflict, codePolicyInUse)
	e.expect("delete night", do("DELETE", base+"/night", ""), http.StatusOK)
	e.expect("delete", do("DELETE", base+"/mine", ""), http.StatusOK)
}

func TestPolicyFeatureNotEnabled(t *testing.T) {
	e := newPolicyAdmin(t, &Features{ExactCache: true})
	base := "/admin/v1/policies"
	e.expect("semantic", e.do("POST", base, `{"id":"s","extends":"gold","cache":{"semantic":{"enabled":true}}}`),
		http.StatusBadRequest, codeFeatureNotEnabled, "cache.semantic.enabled")
	e.expect("affinity", e.do("POST", base, `{"id":"s","extends":"gold","prompt_cache":{"affinity":true}}`),
		http.StatusBadRequest, codeFeatureNotEnabled, "prompt_cache.affinity")
	e.expect("rule cache", e.do("POST", base, `{"id":"s","extends":"gold","rules":[{"name":"r","match":{"key":"k"},"set":{"cache":{"semantic":{"enabled":true}}}}]}`),
		http.StatusBadRequest, codeFeatureNotEnabled, "rules[0].set.cache.semantic.enabled")
	e.expect("exact runs", e.do("POST", base, `{"id":"s","extends":"gold","cache":{"exact":{"enabled":true}}}`), http.StatusCreated)
}
