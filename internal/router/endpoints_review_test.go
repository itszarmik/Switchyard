package router

import (
	"testing"

	"switchyard/internal/catalog"
	"switchyard/internal/policy"
)

// TestTenantGlobsFollowPathMatch (P17 review B3, B22): one glob semantics
// for every deployment id. "*@~*" and "*@~acme.*" match every tenant-only
// deployment (whose names cannot contain '/'); a served catalog model with
// a '/' in its id is matched exactly as its catalog deployments are, so
// "*/*@~*" covers it and an allow or deny list treats it alike whoever
// serves it.
func TestTenantGlobsFollowPathMatch(t *testing.T) {
	tenant := func(id string) *catalog.Deployment { return &catalog.Deployment{ID: id, Provider: "~acme.e1"} }
	for _, glob := range []string{"*@~*", "*@~acme.*"} {
		if PolicyReason(&policy.Effective{Deny: []string{glob}}, tenant("x@~acme.e1")) == "" {
			t.Errorf("deny %q misses x@~acme.e1", glob)
		}
	}
	if PolicyReason(&policy.Effective{Deny: []string{"*/*@~*"}}, tenant("meta/llama@~acme.e1")) == "" {
		t.Error(`"*/*@~*" misses a served slashed model`)
	}
	for _, glob := range []string{"*-4@*", "*@*", "*llama*"} {
		pol := &policy.Effective{Deny: []string{glob}}
		cat := PolicyReason(pol, &catalog.Deployment{ID: "meta/llama-4@together", Provider: "together"})
		ten := PolicyReason(pol, tenant("meta/llama-4@~acme.e1"))
		if (cat == "") != (ten == "") {
			t.Errorf("deny %q treats the catalog's and the tenant's deployment of meta/llama-4 differently", glob)
		}
		allow := &policy.Effective{Allow: []string{glob}}
		cat = PolicyReason(allow, &catalog.Deployment{ID: "meta/llama-4@together", Provider: "together"})
		ten = PolicyReason(allow, tenant("meta/llama-4@~acme.e1"))
		if (cat == "") != (ten == "") {
			t.Errorf("allow %q treats the catalog's and the tenant's deployment of meta/llama-4 differently", glob)
		}
	}
	if PolicyReason(&policy.Effective{Deny: []string{"*@~globex.*"}}, tenant("x@~acme.e1")) != "" {
		t.Error("another tenant's glob matches")
	}
}
