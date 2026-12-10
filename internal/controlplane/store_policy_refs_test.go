package controlplane

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"switchyard/internal/config"
)

// Review round 1, B6 (reviewer B): inside the write, the stores take any operator-style id the
// database has no *active* row for as a configuration policy (which "the
// admin API checks"), so a tenant, a key or a child policy can be stored
// naming a deleted database policy: the documented ErrUnknownPolicy for "a
// database policy that ... is deleted" is never returned for operator
// ids. The admin API checks the reference before the write, so a delete
// that lands between its read and the write leaves a dangling reference
// (the tenant then fails closed while the admin API answered 200/201), and
// the tombstoned id can later be re-created with other content that the
// reference silently picks up.
func policyTombstoneRefContract(t *testing.T, s Store) {
	s.SetConfigPolicies(testConfigPolicy)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.CreateTenant(ctx, Tenant{ID: "acme"})
	must(err)
	_, err = s.CreatePolicy(ctx, policyRow("op", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
	must(err)
	_, err = s.DeletePolicy(ctx, "op", 0)
	must(err)

	if _, err := s.CreateTenant(ctx, Tenant{ID: "t1", Policy: "op"}); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("CreateTenant naming deleted policy op: %v, want ErrUnknownPolicy", err)
	}
	if _, err := s.UpdateTenant(ctx, "acme", 0, func(tn *Tenant) error { tn.Policy = "op"; return nil }); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("UpdateTenant naming deleted policy op: %v, want ErrUnknownPolicy", err)
	}
	_, h := genKey(t)
	if _, err := s.CreateKey(ctx, Key{ID: "k1", TenantID: "acme", Hash: h, Policy: "op"}); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("CreateKey naming deleted policy op: %v, want ErrUnknownPolicy", err)
	}
	if _, err := s.CreatePolicy(ctx, policyRow("child", "", "op", `{"extends":"op"}`), CreatePolicyOptions{}); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("CreatePolicy extending deleted policy op: %v, want ErrUnknownPolicy", err)
	}
}

func TestMemoryStorePolicyTombstoneRef(t *testing.T) {
	policyTombstoneRefContract(t, NewMemoryStore(nil))
}

// deleteOnRead is a store whose GetPolicy of id, the first time, lets
// the policy be deleted just after the read: the interleaving of a
// concurrent DELETE between the admin API's reference check and its write.
type deleteOnRead struct {
	*MemoryStore
	id   string
	once sync.Once
}

func (s *deleteOnRead) GetPolicy(ctx context.Context, id string) (Policy, error) {
	p, err := s.MemoryStore.GetPolicy(ctx, id)
	if id == s.id {
		s.once.Do(func() { _, _ = s.DeletePolicy(ctx, id, 0) })
	}
	return p, err
}

// Through the admin API: a tenant assigned an operator policy that a
// concurrent delete removes is stored naming the tombstone, answered 200,
// and then skipped by the directory as dangling.
func TestAdminPolicyDeleteRaceNeverDangles(t *testing.T) {
	var hook *deleteOnRead
	e := newAdminEnvWith(t, false, func(o *AdminOptions) {
		cfg := o.Config()
		cfg.ControlPlane.Enabled = true
		cfg.ControlPlane.Policies = config.PolicyLimits{Enabled: true, MaxPerTenant: 3, MaxRules: 2, MaxOperator: 5}
		for i := range cfg.Policies {
			config.ApplyPolicyDefaults(&cfg.Policies[i])
		}
		hook = &deleteOnRead{MemoryStore: o.Store.(*MemoryStore)}
		o.Store = hook
	})
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"globex"}`), http.StatusCreated)
	e.expect("op", e.do("POST", "/admin/v1/policies", `{"id":"op","extends":"gold"}`), http.StatusCreated)
	hook.id = "op" // the next read of op is followed by its delete
	a := e.do("PATCH", "/admin/v1/tenants/globex", `{"policy":"op"}`)
	tn, err := e.store.GetTenant(context.Background(), "globex")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.store.GetPolicy(context.Background(), "op")
	if a.status == http.StatusOK && tn.Policy == "op" && p.Deleted() {
		t.Errorf("the admin API answered 200 and stored tenant globex on deleted policy op (dangling: the tenant now fails closed)")
	}
}

// TestStoreResolvesReferencesAgainstConfig: with the configuration's
// policy ids, a write resolves a reference the database has no row for
// against them, within the write; a deleted id comes back only while
// nothing names it.
func TestStoreResolvesReferencesAgainstConfig(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore(nil)
	s.SetConfigPolicies(func(id string) bool { return id == "gold" })
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme", Policy: "nope"}); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("a tenant on an id neither the database nor the configuration has: %v", err)
	}
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme", Policy: "gold"}); err != nil {
		t.Fatalf("a tenant on the configuration's gold: %v", err)
	}
	if _, err := s.CreatePolicy(ctx, policyRow("ops", "", "nope", `{"extends":"nope"}`), CreatePolicyOptions{}); !errors.Is(err, ErrUnknownPolicy) {
		t.Errorf("a policy extending an unknown id: %v", err)
	}
	if _, err := s.CreatePolicy(ctx, policyRow("ops", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeletePolicy(ctx, "ops", 0); err != nil {
		t.Fatal(err)
	}
	// A row naming the tombstone (written before this check existed).
	s.mu.Lock()
	tn := s.tenants["acme"]
	tn.Policy = "ops"
	s.tenants["acme"] = tn
	s.mu.Unlock()
	_, err := s.CreatePolicy(ctx, policyRow("ops", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
	var refd *ReferencedError
	if !errors.As(err, &refd) || !errors.Is(err, ErrPolicyIDReferenced) || errors.Is(err, ErrInUse) || len(refd.Tenants) != 1 {
		t.Errorf("re-creating a deleted id a tenant still names: %v", err)
	}
	if _, err := s.CreatePolicy(ctx, policyRow("ops", "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{Adopt: true}); err != nil {
		t.Errorf("adopting: %v", err)
	}
}
