package controlplane

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"switchyard/internal/config"
)

// storeContract checks the Store contract on a fresh, empty store: both
// MemoryStore (TestMemoryStoreContract) and PostgresStore (its integration
// test) must pass it, so the admin API's unit tests, which use the first,
// say something about the second.
func storeContract(t *testing.T, s Store) {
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
	start, err := s.Changes(ctx, 0)
	must(err)
	if start.Version != 0 || len(start.Tenants)+len(start.Keys) != 0 {
		t.Fatalf("a fresh store has %+v", start)
	}

	lim := config.RateLimit{RequestsPerMinute: 60, Burst: 0}
	budgets := []config.Budget{{Scope: "tenant", Window: "day", LimitUSD: price(t, "12.5"), SoftAt: 0.5, OnExhausted: "block", SoftProfile: "cheap"}}
	acme, err := s.CreateTenant(ctx, Tenant{ID: "acme", Policy: "gold", RateLimit: lim, Budgets: budgets})
	must(err)
	if acme.Version <= 0 || acme.CreatedAt.IsZero() || acme.UpdatedAt.IsZero() || acme.Deleted() ||
		acme.RateLimit != lim || len(acme.Budgets) != 1 || !acme.Budgets[0].LimitUSD.Equal(budgets[0].LimitUSD) || acme.Budgets[0].SoftProfile != "cheap" {
		t.Fatalf("created %+v", acme)
	}
	_, err = s.CreateTenant(ctx, Tenant{ID: "acme"})
	is(err, ErrDuplicateID)
	_, err = s.GetTenant(ctx, "nope")
	is(err, ErrNotFound)
	got, err := s.GetTenant(ctx, "acme")
	must(err)
	if got.Version != acme.Version || got.Policy != "gold" {
		t.Fatalf("get %+v", got)
	}

	keyLim := &config.RateLimit{RequestsPerMinute: 5, Burst: 1}
	exp := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	_, h1 := genKey(t)
	k1, err := s.CreateKey(ctx, Key{ID: "k1", TenantID: "acme", Hash: h1, Hint: "abcd", Tags: []string{"prod", "eu"}, Policy: "gold", RateLimit: keyLim, ExpiresAt: exp})
	must(err)
	if k1.Version <= acme.Version || k1.Hint != "abcd" || len(k1.Tags) != 2 || *k1.RateLimit != *keyLim || !k1.ExpiresAt.Equal(exp) || k1.Revoked() {
		t.Fatalf("created key %+v", k1)
	}
	_, h2 := genKey(t)
	k2, err := s.CreateKey(ctx, Key{ID: "k2", TenantID: "acme", Hash: h2})
	must(err)
	if k2.Tags != nil || k2.RateLimit != nil || !k2.ExpiresAt.IsZero() {
		t.Fatalf("a key without options: %+v", k2)
	}
	_, err = s.CreateKey(ctx, Key{ID: "k1", TenantID: "acme", Hash: "sha256:" + h2[7:9] + h1[9:]})
	is(err, ErrDuplicateID)
	_, err = s.CreateKey(ctx, Key{ID: "k3", TenantID: "acme", Hash: h1})
	is(err, ErrDuplicateHash)
	_, err = s.CreateKey(ctx, Key{ID: "k3", TenantID: "nope", Hash: "sha256:" + h2[7:9] + h1[9:]})
	is(err, ErrNotFound)

	// Changes since a version, and a full load.
	c, err := s.Changes(ctx, acme.Version)
	must(err)
	if c.Version != k2.Version || len(c.Tenants) != 0 || len(c.Keys) != 2 {
		t.Fatalf("changes since %d: %+v", acme.Version, c)
	}

	// Updates, with and without the expected version.
	up, err := s.UpdateTenant(ctx, "acme", acme.Version, func(t *Tenant) error {
		t.Policy, t.Budgets = "", nil
		return nil
	})
	must(err)
	if up.Version <= k2.Version || up.Policy != "" || len(up.Budgets) != 0 || !up.CreatedAt.Equal(acme.CreatedAt) {
		t.Fatalf("updated %+v", up)
	}
	_, err = s.UpdateTenant(ctx, "acme", acme.Version, func(*Tenant) error { return nil })
	is(err, ErrVersionMismatch)
	boom := errors.New("refused")
	_, err = s.UpdateTenant(ctx, "acme", 0, func(*Tenant) error { return boom })
	is(err, boom)
	if after, _ := s.GetTenant(ctx, "acme"); after.Version != up.Version {
		t.Fatal("a refused update changed the tenant")
	}
	uk, err := s.UpdateKey(ctx, "k1", k1.Version, func(k *Key) error {
		k.Tags, k.RateLimit, k.ExpiresAt, k.Hash = []string{"x"}, nil, time.Time{}, "sha256:ignored"
		return nil
	})
	must(err)
	if len(uk.Tags) != 1 || uk.RateLimit != nil || !uk.ExpiresAt.IsZero() || uk.Hash != h1 || uk.Hint != "abcd" {
		t.Fatalf("updated key %+v", uk)
	}
	_, err = s.UpdateKey(ctx, "nope", 0, func(*Key) error { return nil })
	is(err, ErrNotFound)

	// Rotation: with a grace period the old key expires, without one it
	// is revoked; one write, one version.
	_, h3 := genKey(t)
	old, created, err := s.RotateKey(ctx, "k1", 0, Key{ID: "k3", Hash: h3, Tags: []string{"x"}}, time.Hour)
	must(err)
	if old.Version != created.Version || old.Revoked() || old.GraceUntil.IsZero() || !old.ExpiresAt.IsZero() || created.TenantID != "acme" || len(created.Tags) != 1 {
		t.Fatalf("rotated %+v -> %+v", old, created)
	}
	_, h4 := genKey(t)
	old2, _, err := s.RotateKey(ctx, "k2", 0, Key{ID: "k4", Hash: h4}, 0)
	must(err)
	if !old2.Revoked() {
		t.Fatalf("rotation without grace: %+v", old2)
	}
	_, _, err = s.RotateKey(ctx, "k2", 0, Key{ID: "k5", Hash: h1}, 0)
	is(err, ErrDeleted)
	_, _, err = s.RotateKey(ctx, "k3", 0, Key{ID: "k5", Hash: h4}, 0)
	is(err, ErrDuplicateHash)

	// Revocation is idempotent.
	rv, err := s.RevokeKey(ctx, "k4", 0)
	must(err)
	again, err := s.RevokeKey(ctx, "k4", 0)
	must(err)
	if !rv.Revoked() || again.Version != rv.Version {
		t.Fatalf("revoke %+v, again %+v", rv, again)
	}
	_, err = s.UpdateKey(ctx, "k4", 0, func(*Key) error { return nil })
	is(err, ErrDeleted)

	// Listings: in id order, paged, with or without the revoked.
	keys, err := s.ListKeys(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(keys) != 2 || keys[0].ID != "k1" || keys[1].ID != "k3" {
		t.Fatalf("active keys %+v", keys)
	}
	keys, err = s.ListKeys(ctx, "acme", Page{Limit: 2, After: "k1", IncludeDeleted: true})
	must(err)
	if len(keys) != 2 || keys[0].ID != "k2" || keys[1].ID != "k3" {
		t.Fatalf("page after k1 %+v", keys)
	}

	// Deleting a tenant revokes its active keys in the same write.
	_, err = s.CreateTenant(ctx, Tenant{ID: "beta"})
	must(err)
	_, err = s.DeleteTenant(ctx, "acme", 1)
	is(err, ErrVersionMismatch)
	del, err := s.DeleteTenant(ctx, "acme", 0)
	must(err)
	k3, err := s.GetKey(ctx, "k3")
	must(err)
	if !del.Deleted() || !k3.Revoked() || k3.Version != del.Version {
		t.Fatalf("deleted %+v, its key %+v", del, k3)
	}
	again2, err := s.DeleteTenant(ctx, "acme", 0)
	must(err)
	if again2.Version != del.Version {
		t.Fatal("deleting again changed the tenant")
	}
	_, err = s.UpdateTenant(ctx, "acme", 0, func(*Tenant) error { return nil })
	is(err, ErrDeleted)
	_, h5 := genKey(t)
	_, err = s.CreateKey(ctx, Key{ID: "k9", TenantID: "acme", Hash: h5})
	is(err, ErrDeleted)
	ts, err := s.ListTenants(ctx, Page{Limit: 10})
	must(err)
	if len(ts) != 1 || ts[0].ID != "beta" {
		t.Fatalf("active tenants %+v", ts)
	}
	ts, err = s.ListTenants(ctx, Page{Limit: 10, IncludeDeleted: true})
	must(err)
	if len(ts) != 2 {
		t.Fatalf("all tenants %+v", ts)
	}

	// The full load leaves out what is gone, but its version covers it.
	full, err := s.Changes(ctx, 0)
	must(err)
	if full.Version != del.Version || len(full.Tenants) != 1 || len(full.Keys) != 0 {
		t.Fatalf("full load %+v (deleted at %d)", full, del.Version)
	}
	inc, err := s.Changes(ctx, k2.Version)
	must(err)
	if len(inc.Tenants) != 2 || len(inc.Keys) != 4 || inc.Version != full.Version {
		t.Fatalf("changes since %d: %d tenants, %d keys, version %d", k2.Version, len(inc.Tenants), len(inc.Keys), inc.Version)
	}
}

// pagingContract checks that a store pages tenants and keys in Go's byte
// order, whatever the database's collation, with ids holding '_', '-' and
// both cases (the store does not validate ids): the admin API merges the
// configuration's entries and sets its cursors in that order, so any other
// order would make a page skip entries.
func pagingContract(t *testing.T, s Store) {
	s.SetConfigPolicies(testConfigPolicy)
	ctx := context.Background()
	ids := []string{"ab", "a_c", "a-b", "aB", "a", "a_", "Z", "t_0a", "t-0b", "b"}
	for _, id := range ids {
		if _, err := s.CreateTenant(ctx, Tenant{ID: id}); err != nil {
			t.Fatal(err)
		}
		_, h := genKey(t)
		if _, err := s.CreateKey(ctx, Key{ID: "k" + id, TenantID: "ab", Hash: h}); err != nil {
			t.Fatal(err)
		}
	}
	want := slices.Sorted(slices.Values(ids))
	var tenants, keys []string
	for after := ""; ; {
		page, err := s.ListTenants(ctx, Page{After: after, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		tenants, after = append(tenants, page[0].ID), page[0].ID
	}
	for after := ""; ; {
		page, err := s.ListKeys(ctx, "ab", Page{After: after, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, k := range page {
			keys = append(keys, k.ID[1:])
		}
		after = page[len(page)-1].ID
	}
	if !slices.Equal(tenants, want) || !slices.Equal(keys, want) {
		t.Errorf("paged tenants %v and keys %v; want Go byte order %v", tenants, keys, want)
	}
}

func TestMemoryStoreContract(t *testing.T) {
	storeContract(t, NewMemoryStore(nil))
	pagingContract(t, NewMemoryStore(nil))
}
