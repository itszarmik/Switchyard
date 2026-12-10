package controlplane

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// policyRaceContract races deletes of policies against writes that
// reference them (tenants, keys, child policies) and creates against the
// per-tenant limit; afterwards no active row may name a deleted policy and
// no tenant may hold more than the limit. Both stores run it.
func policyRaceContract(t *testing.T, s Store) {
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
	const rounds = 25
	for r := range rounds {
		op := fmt.Sprintf("op%02d", r)
		tp := fmt.Sprintf("~acme.p%02d", r)
		_, err := s.CreatePolicy(ctx, policyRow(op, "", "gold", `{"extends":"gold"}`), CreatePolicyOptions{})
		must(err)
		_, err = s.CreatePolicy(ctx, policyRow(tp, "acme", op, `{"extends":"`+op+`"}`), CreatePolicyOptions{})
		must(err)
		_, h := genKey(t)
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = s.DeletePolicy(ctx, tp, 0) })
		wg.Go(func() {
			_, _ = s.CreateKey(ctx, Key{ID: fmt.Sprintf("k%02d", r), TenantID: "acme", Hash: h, Policy: tp})
		})
		wg.Go(func() {
			_, _ = s.CreatePolicy(ctx, policyRow(fmt.Sprintf("~acme.c%02d", r), "acme", tp, `{"extends":"`+tp+`"}`), CreatePolicyOptions{})
		})
		wg.Go(func() {
			_, _ = s.CreateTenant(ctx, Tenant{ID: fmt.Sprintf("t%02d", r), Policy: op})
		})
		wg.Go(func() {
			// op is in use by tp until tp's delete; racing them must never
			// leave tp (or a tenant) on a deleted op.
			_, _ = s.DeletePolicy(ctx, op, 0)
		})
		wg.Wait()
	}
	c, err := s.Changes(ctx, 0)
	must(err)
	active := map[string]bool{}
	for _, p := range c.Policies {
		active[p.ID] = true
	}
	for _, p := range c.Policies {
		if p.Extends != "" && p.Extends != "gold" && !active[p.Extends] {
			t.Errorf("policy %s extends deleted %s", p.ID, p.Extends)
		}
	}
	for _, k := range c.Keys {
		if k.Policy != "" && !active[k.Policy] {
			t.Errorf("key %s names deleted %s", k.ID, k.Policy)
		}
	}
	for _, tn := range c.Tenants {
		if tn.Policy != "" && !active[tn.Policy] {
			t.Errorf("tenant %s names deleted %s", tn.ID, tn.Policy)
		}
	}

	// The per-tenant limit under concurrent creates.
	_, err = s.CreateTenant(ctx, Tenant{ID: "lim"})
	must(err)
	const tries, limit = 16, 3
	var wg sync.WaitGroup
	errs := make([]error, tries)
	for i := range tries {
		wg.Go(func() {
			_, errs[i] = s.CreatePolicy(ctx, policyRow(fmt.Sprintf("~lim.x%02d", i), "lim", "", `{}`), CreatePolicyOptions{Limit: limit})
		})
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, ErrLimit):
			t.Errorf("create: %v", err)
		}
	}
	list, err := s.ListPolicies(ctx, "lim", Page{Limit: 100})
	must(err)
	if ok != limit || len(list) != limit {
		t.Errorf("%d creates succeeded, %d policies exist, limit %d", ok, len(list), limit)
	}
}

func TestMemoryStorePolicyRace(t *testing.T) {
	policyRaceContract(t, NewMemoryStore(nil))
}
