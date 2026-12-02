package secrets

import (
	"context"
	"testing"
	"time"
)

// cached reports whether r holds a plaintext for ref's credential.
func cached(r *CredentialResolver, ref *CredentialRef) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.entries[credKey{ref.Binding.Tenant, ref.ID}]; e != nil {
		return e.key
	}
	return ""
}

// P16 review A30: Forget is a tombstone. A request still on the previous
// directory that resolves a forgotten credential after the Forget is
// served, but the plaintext is not cached again; a new payload under the
// same id is cached as usual; the tombstone ends after two TTLs and is
// swept.
func TestForgetIsATombstone(t *testing.T) {
	r, _, clk, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	r.Forget(ref.Binding.Tenant, ref.ID) // the credential was deleted
	if key, err := r.Resolve(ctx, ref); err != nil || key != "sk-tenant-key-1" {
		t.Fatalf("a request still on the previous directory: %q %v", key, err)
	}
	if cached(r, ref) != "" {
		t.Fatal("the deleted credential's plaintext is cached again right after Forget")
	}

	// ForgetRef buries a payload this replica never decrypted.
	s2, err := Seal(ctx, r.o.KMS, []byte("sk-never-seen-here"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	other := &CredentialRef{ID: "cred_2", Version: 4, Binding: testBinding, Sealed: &s2}
	r.ForgetRef(other)
	if _, err := r.Resolve(ctx, other); err != nil {
		t.Fatal(err)
	}
	if cached(r, other) != "" {
		t.Fatal("a payload forgotten before this replica saw it was cached")
	}

	// A new payload under the same id is unaffected.
	s3, err := Seal(ctx, r.o.KMS, []byte("sk-tenant-key-new"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	replaced := &CredentialRef{ID: ref.ID, Version: 9, Binding: testBinding, Sealed: &s3}
	if _, err := r.Resolve(ctx, replaced); err != nil {
		t.Fatal(err)
	}
	if cached(r, replaced) != "sk-tenant-key-new" {
		t.Fatal("the replacement payload is not cached")
	}
	// ForgetRef of the old payload leaves the new one alone.
	r.ForgetRef(ref)
	if cached(r, replaced) != "sk-tenant-key-new" {
		t.Fatal("forgetting the old payload dropped the new one")
	}

	// After two TTLs the tombstone is gone.
	clk.add(2*r.o.TTL + time.Second)
	r.Sweep()
	r.mu.RLock()
	n := len(r.tombstones)
	r.mu.RUnlock()
	if n != 0 {
		t.Fatalf("%d tombstones left after two TTLs and a sweep", n)
	}
	if _, err := r.Resolve(ctx, other); err != nil || cached(r, other) == "" {
		t.Fatalf("after the tombstone ended the credential is not cached: %v", err)
	}
}

// The tombstones cost the hit path nothing.
func TestResolverHitDoesNotAllocateWithTombstones(t *testing.T) {
	r, _, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		s, _ := Seal(ctx, r.o.KMS, []byte("sk-forgotten-key-xx"), testBinding)
		r.ForgetRef(&CredentialRef{ID: ref.ID, Version: int64(100 + i), Binding: testBinding, Sealed: &s})
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = r.Resolve(ctx, ref) }); n != 0 {
		t.Fatalf("a hit allocates %v times", n)
	}
}
