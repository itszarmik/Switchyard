//go:build integration

package controlplane

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestPostgresEndpointStoreContract(t *testing.T) {
	t.Parallel()
	endpointStoreContract(t, openStore(t, schemaDSN(t)))
}

// TestPostgresEndpointKeyBinding runs endpointKeyBindingContract on
// Postgres (P17 review A5, A6, B4).
func TestPostgresEndpointKeyBinding(t *testing.T) {
	t.Parallel()
	endpointKeyBindingContract(t, openStore(t, schemaDSN(t)))
}

// TestPostgresEndpointLimitConcurrent: concurrent creates never take a
// tenant past max_per_tenant, since the count is taken under the write
// lock.
func TestPostgresEndpointLimitConcurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t, schemaDSN(t))
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	const tries, limit = 12, 3
	var wg sync.WaitGroup
	errs := make([]error, tries)
	for i := range tries {
		wg.Go(func() {
			e := testEndpoint(t, "acme", "e"+string(rune('a'+i)))
			_, errs[i] = s.CreateEndpoint(ctx, e, limit)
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
	list, err := s.ListEndpoints(ctx, "acme", Page{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if ok != limit || len(list) != limit {
		t.Fatalf("%d creates succeeded and %d endpoints exist, want %d", ok, len(list), limit)
	}
}
