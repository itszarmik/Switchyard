package controlplane

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// policyRow returns a policy row with the body body.
func policyRow(id, tenant, extends, body string) Policy {
	return Policy{ID: id, TenantID: tenant, Extends: extends, Body: []byte(body)}
}

// policyStoreContract checks the policy part of the Store contract on a
// fresh store; MemoryStore and PostgresStore both run it.
func policyStoreContract(t *testing.T, s Store) {
	s.SetConfigPolicies(testConfigPolicy)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	is := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("error %v, want %v", err, want)
		}
	}
	_, err := s.CreateTenant(ctx, Tenant{ID: "acme"})
	must(err)
	_, err = s.CreateTenant(ctx, Tenant{ID: "beta"})
	must(err)

	ops, err := s.CreatePolicy(ctx, policyRow("ops", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{Limit: 2})
	must(err)
	if ops.Version <= 0 || ops.CreatedAt.IsZero() || ops.Deleted() || string(ops.Body) == "" {
		t.Fatalf("created %+v", ops)
	}
	_, err = s.CreatePolicy(ctx, policyRow("ops", "", "", `{}`), CreatePolicyOptions{})
	is(err, ErrDuplicateID)
	_, err = s.CreatePolicy(ctx, policyRow("ops2", "", "", `{}`), CreatePolicyOptions{Limit: 2})
	must(err)
	_, err = s.CreatePolicy(ctx, policyRow("ops3", "", "", `{}`), CreatePolicyOptions{Limit: 2})
	is(err, ErrLimit)

	// Tenant policies: their tenant must be active; their chain stays in
	// scope and acyclic.
	_, err = s.CreatePolicy(ctx, policyRow("~nope.a", "nope", "ops", `{"extends":"ops"}`), CreatePolicyOptions{})
	is(err, ErrNotFound)
	a, err := s.CreatePolicy(ctx, policyRow("~acme.a", "acme", "ops", `{"extends":"ops"}`), CreatePolicyOptions{Limit: 3})
	must(err)
	_, err = s.CreatePolicy(ctx, policyRow("~acme.b", "acme", "~acme.a", `{"extends":"~acme.a"}`), CreatePolicyOptions{Limit: 3})
	must(err)
	_, err = s.CreatePolicy(ctx, policyRow("~beta.x", "beta", "~acme.a", `{"extends":"~acme.a"}`), CreatePolicyOptions{Limit: 3})
	is(err, ErrUnknownPolicy)
	_, err = s.CreatePolicy(ctx, policyRow("ops4", "", "~acme.a", `{"extends":"~acme.a"}`), CreatePolicyOptions{})
	is(err, ErrUnknownPolicy)
	_, err = s.CreatePolicy(ctx, policyRow("~acme.c", "acme", "~acme.zz", `{"extends":"~acme.zz"}`), CreatePolicyOptions{Limit: 3})
	is(err, ErrUnknownPolicy)
	_, err = s.UpdatePolicy(ctx, "~acme.a", 0, func(p *Policy) error { p.Extends = "~acme.b"; return nil })
	is(err, ErrPolicyCycle)
	_, err = s.UpdatePolicy(ctx, "~acme.a", a.Version+1000, func(p *Policy) error { return nil })
	is(err, ErrVersionMismatch)
	a2, err := s.UpdatePolicy(ctx, "~acme.a", a.Version, func(p *Policy) error {
		p.ID, p.TenantID, p.Body = "hijack", "beta", []byte(`{"extends":"ops","profile":"cheap"}`)
		return nil
	})
	must(err)
	if a2.ID != "~acme.a" || a2.TenantID != "acme" || a2.Version <= a.Version {
		t.Fatalf("update changed the id or tenant: %+v", a2)
	}
	list, err := s.ListPolicies(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(list) != 2 || list[0].ID != "~acme.a" || list[1].ID != "~acme.b" {
		t.Fatalf("acme's policies = %+v", list)
	}
	list, err = s.ListPolicies(ctx, "", Page{Limit: 10})
	must(err)
	if len(list) != 2 {
		t.Fatalf("operator policies = %+v", list)
	}

	// References: tenants may name operator policies, keys their own
	// tenant's too; never another tenant's.
	_, err = s.UpdateTenant(ctx, "beta", 0, func(tn *Tenant) error { tn.Policy = "~acme.a"; return nil })
	is(err, ErrUnknownPolicy)
	_, err = s.UpdateTenant(ctx, "beta", 0, func(tn *Tenant) error { tn.Policy = "ops"; return nil })
	must(err)
	_, h1 := genKey(t)
	_, err = s.CreateKey(ctx, Key{ID: "kb", TenantID: "beta", Hash: h1, Policy: "~acme.b"})
	is(err, ErrUnknownPolicy)
	_, err = s.CreateKey(ctx, Key{ID: "ka", TenantID: "acme", Hash: h1, Policy: "~acme.b"})
	must(err)
	_, h2 := genKey(t)
	_, err = s.CreateKey(ctx, Key{ID: "kc", TenantID: "acme", Hash: h2, Policy: "gold"})
	must(err) // a configuration policy, which the admin API checks
	_, err = s.UpdateKey(ctx, "kc", 0, func(k *Key) error { k.Policy = "~acme.gone"; return nil })
	is(err, ErrUnknownPolicy)

	// Delete: refused while referenced, naming the referrers.
	_, err = s.DeletePolicy(ctx, "ops", 0)
	var inUse *InUseError
	if !errors.As(err, &inUse) || !errors.Is(err, ErrInUse) || !slices.Equal(inUse.Tenants, []string{"beta"}) ||
		!slices.Equal(inUse.Policies, []string{"~acme.a"}) || len(inUse.Keys) != 0 {
		t.Fatalf("delete of an in-use policy: %v", err)
	}
	_, err = s.DeletePolicy(ctx, "~acme.b", 0)
	if !errors.As(err, &inUse) || !slices.Equal(inUse.Keys, []string{"ka"}) {
		t.Fatalf("delete of a key's policy: %v", err)
	}
	_, err = s.UpdateKey(ctx, "ka", 0, func(k *Key) error { k.Policy = ""; return nil })
	must(err)
	d, err := s.DeletePolicy(ctx, "~acme.b", 0)
	must(err)
	if !d.Deleted() {
		t.Fatalf("deleted %+v", d)
	}
	again, err := s.DeletePolicy(ctx, "~acme.b", 0)
	must(err)
	if again.Version != d.Version {
		t.Fatal("a second delete wrote")
	}
	_, err = s.UpdatePolicy(ctx, "~acme.b", 0, func(*Policy) error { return nil })
	is(err, ErrDeleted)
	// A deleted id may be created again.
	re, err := s.CreatePolicy(ctx, policyRow("~acme.b", "acme", "", `{}`), CreatePolicyOptions{Limit: 3})
	must(err)
	if re.Deleted() || re.Version <= d.Version {
		t.Fatalf("re-created %+v", re)
	}

	// Changes carry policies; deleting a tenant deletes its policies.
	c, err := s.Changes(ctx, 0)
	must(err)
	if len(c.Policies) != 4 {
		t.Fatalf("full load has %d policies", len(c.Policies))
	}
	dt, err := s.DeleteTenant(ctx, "acme", 0)
	must(err)
	c, err = s.Changes(ctx, dt.Version-1)
	must(err)
	n := 0
	for _, p := range c.Policies {
		if p.TenantID == "acme" && p.Deleted() && p.Version == dt.Version {
			n++
		}
	}
	if n != 2 || c.Head < dt.Version {
		t.Fatalf("the tenant delete deleted %d policies: %+v", n, c.Policies)
	}
}

func TestMemoryStorePolicyContract(t *testing.T) {
	policyStoreContract(t, NewMemoryStore(nil))
}

func TestInUseErrorMessage(t *testing.T) {
	e := &InUseError{Tenants: []string{"a"}, Keys: []string{"k1", "k2"}}
	if got := e.Error(); got != "controlplane: the policy is in use by tenants a; keys k1, k2" {
		t.Error(got)
	}
}
