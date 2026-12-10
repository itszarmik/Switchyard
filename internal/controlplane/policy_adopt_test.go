package controlplane

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// Review round 2, B12 (reviewer B): only a tombstone's id was refused
// while something named it, so a database policy could silently take an
// id that tenants still named after a reload removed it from the
// configuration, and they routed by it from then on. Any id that active
// tenants, keys or policies name is now taken only with ?adopt=true.
func TestCreatePolicyOnReferencedIDNeedsAdopt(t *testing.T) {
	e := newPolicyAdmin(t, nil) // acme's policy is the configuration's gold
	// A reload removes gold: acme now names a policy nobody defines.
	e.cfg.Policies = nil
	a := e.do("POST", "/admin/v1/policies", `{"id":"gold","allow":["*"]}`)
	if a.status != http.StatusConflict || !strings.Contains(a.body, `"policy_id_referenced"`) || !strings.Contains(a.body, "tenants acme") {
		t.Fatalf("taking the id tenant acme still names: %d %s", a.status, a.body)
	}
	if _, err := e.store.GetPolicy(context.Background(), "gold"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the refused policy was stored: %v", err)
	}
	e.expect("adopt", e.do("POST", "/admin/v1/policies?adopt=true", `{"id":"gold","allow":["*"]}`), http.StatusCreated)
	tn, err := e.store.GetTenant(context.Background(), "acme")
	if err != nil || tn.Policy != "gold" {
		t.Errorf("acme: %+v %v", tn, err)
	}
	// An id nothing names needs no adopt.
	e.expect("free id", e.do("POST", "/admin/v1/policies", `{"id":"fresh","allow":["*"]}`), http.StatusCreated)
}

// refsOutcomes runs the same reference writes on s with a configuration
// of {gold}, then {silver} (a reload removed gold), and returns each
// outcome, so that the memory and Postgres stores can be compared.
func refsOutcomes(t *testing.T, s Store) map[string]string {
	ctx := context.Background()
	cfgIDs := map[string]bool{"gold": true}
	s.SetConfigPolicies(func(id string) bool { return cfgIDs[id] })
	out := map[string]string{}
	res := func(name string, err error) {
		switch {
		case err == nil:
			out[name] = "ok"
		case errors.Is(err, ErrUnknownPolicy):
			out[name] = "unknown"
		case errors.Is(err, ErrInUse):
			out[name] = "in_use"
		case errors.Is(err, ErrPolicyIDReferenced):
			out[name] = "referenced"
		default:
			out[name] = err.Error()
		}
	}
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreatePolicy(ctx, policyRow("ops", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
	res("create ops extends gold", err)
	_, err = s.CreatePolicy(ctx, policyRow("dead", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
	res("create dead", err)
	_, err = s.DeletePolicy(ctx, "dead", 0)
	res("delete dead", err)
	_, err = s.CreateTenant(ctx, Tenant{ID: "t-gold", Policy: "gold"})
	res("tenant on config gold", err)
	_, err = s.CreateTenant(ctx, Tenant{ID: "t-none", Policy: "nowhere"})
	res("tenant on unknown id", err)
	_, err = s.CreateTenant(ctx, Tenant{ID: "t-dead", Policy: "dead"})
	res("tenant on deleted dead", err)
	_, err = s.CreatePolicy(ctx, policyRow("~acme.x", "acme", "~acme.nope", `{"extends":"~acme.nope"}`), CreatePolicyOptions{})
	res("tenant policy over missing own", err)

	delete(cfgIDs, "gold") // a reload removes gold
	cfgIDs["silver"] = true
	_, err = s.CreatePolicy(ctx, policyRow("ops2", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
	res("after reload: create extends removed gold", err)
	_, err = s.UpdatePolicy(ctx, "ops", 0, func(p *Policy) error { p.Body = []byte(`{"extends":"gold","profile":"cheap"}`); return nil })
	res("after reload: edit ops (still extends gold)", err)
	_, err = s.UpdateTenant(ctx, "t-gold", 0, func(tn *Tenant) error { tn.BYOK = "off"; return nil })
	res("after reload: unrelated edit of tenant on removed gold", err)
	_, h := genKey(t)
	_, err = s.CreateKey(ctx, Key{ID: "k", TenantID: "t-gold", Hash: h})
	res("after reload: key of tenant on removed gold", err)
	_, err = s.CreatePolicy(ctx, policyRow("gold", "", "silver", `{"extends":"silver"}`), CreatePolicyOptions{})
	res("after reload: create gold while t-gold and ops name it", err)
	_, err = s.CreatePolicy(ctx, policyRow("gold", "", "silver", `{"extends":"silver"}`), CreatePolicyOptions{Adopt: true})
	res("after reload: adopt gold", err)
	_, err = s.DeletePolicy(ctx, "gold", 0)
	res("delete gold while t-gold names it", err)
	cfgIDs["gold"] = true // a reload brings gold back: the row is shadowed
	_, err = s.DeletePolicy(ctx, "gold", 0)
	res("delete shadowed gold while t-gold names it", err)
	return out
}

// wantRefs are the outcomes both stores give.
var wantRefs = map[string]string{
	"create ops extends gold":                                "ok",
	"create dead":                                            "ok",
	"delete dead":                                            "ok",
	"tenant on config gold":                                  "ok",
	"tenant on unknown id":                                   "unknown",
	"tenant on deleted dead":                                 "unknown",
	"tenant policy over missing own":                         "unknown",
	"after reload: create extends removed gold":              "unknown",
	"after reload: edit ops (still extends gold)":            "unknown", // the parent is gone
	"after reload: unrelated edit of tenant on removed gold": "ok",
	"after reload: key of tenant on removed gold":            "ok",
	"after reload: create gold while t-gold and ops name it": "referenced",
	"after reload: adopt gold":                               "ok",
	"delete gold while t-gold names it":                      "in_use",
	"delete shadowed gold while t-gold names it":             "ok",
}

func checkRefsOutcomes(t *testing.T, got map[string]string) {
	t.Helper()
	for k, want := range wantRefs {
		if got[k] != want {
			t.Errorf("%s: %q, want %q", k, got[k], want)
		}
	}
}

func TestStoreRefsOutcomesMemory(t *testing.T) {
	checkRefsOutcomes(t, refsOutcomes(t, NewMemoryStore(nil)))
}

// Review round 2 (reviewer B, N3): a database row a configuration policy
// of the same id shadows could not be deleted while tenants named the id,
// although they use the configuration's policy.
func TestDeleteShadowedPolicyRow(t *testing.T) {
	e := newPolicyAdmin(t, nil) // acme's policy is the configuration's gold
	cfgPolicies := e.cfg.Policies
	e.cfg.Policies = nil
	e.expect("adopt gold", e.do("POST", "/admin/v1/policies?adopt=true", `{"id":"gold","allow":["*"]}`), http.StatusCreated)
	e.expect("child", e.do("POST", "/admin/v1/policies", `{"id":"child","extends":"gold"}`), http.StatusCreated)
	e.cfg.Policies = cfgPolicies // a reload brings gold back: the row is shadowed
	e.expect("delete the shadowed row", e.do("DELETE", "/admin/v1/policies/gold?source=database", ""), http.StatusOK)
	tn, err := e.store.GetTenant(context.Background(), "acme")
	if err != nil || tn.Policy != "gold" {
		t.Errorf("acme: %+v %v", tn, err)
	}
	// An unshadowed row in use is still refused.
	e.cfg.Policies = nil
	e.expect("adopt gold again", e.do("POST", "/admin/v1/policies?adopt=true", `{"id":"gold","allow":["*"]}`), http.StatusCreated)
	r := e.do("DELETE", "/admin/v1/policies/gold", "")
	if r.status != http.StatusConflict || !strings.Contains(r.body, "policy_in_use") {
		t.Errorf("deleting gold in use: %d %s", r.status, r.body)
	}
}
