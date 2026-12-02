package secrets

// Regression tests from the P16 review (reviewer A's probes): the
// resolver's cache identity (A3, A6, A7) and plaintext lifetime (A4).

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A3: a rewrap (or any version bump that keeps the plaintext)
// throws away the resolver's ability to serve a cached key during a KMS
// outage. DESIGN/PLAN: "When the KMS is unavailable, cached credentials keep
// working". After POST /admin/v1/credentials/rewrap every replica sees a new
// version for every credential at once; if the KMS hiccups during the
// resulting unwrap storm, every credential becomes credential_unavailable
// although each replica still holds its (unchanged) plaintext.
func TestResolverRewrapIsAHit(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	// The operator rotates the local KEK and rewraps: same ciphertext, new
	// wrapped DEK, new version.
	moved, changed, err := Rewrap(ctx, newTestLocal(t, "k2"), ref.Sealed, ref.Binding)
	if err != nil || !changed {
		t.Fatalf("rewrap: %v %v", changed, err)
	}
	// The KMS now fails (throttled by the storm, or briefly down).
	kms.fail.Store(true)
	v2 := &CredentialRef{ID: ref.ID, Version: ref.Version + 1, Binding: ref.Binding, Sealed: &moved}
	key, err := r.Resolve(ctx, v2)
	if err != nil || key != "sk-tenant-key-1" {
		t.Errorf("after a rewrap during a KMS failure: Resolve = %q, %v; the replica still holds the unchanged plaintext of v1 but refuses to serve it", key, err)
	}
}

// A4: expired plaintext is only swept from the cache inside
// fill(), i.e. when some other credential is decrypted on this replica. A
// quiet replica (or one whose remaining tenants are all cache hits) keeps a
// deleted or replaced credential's plaintext in memory indefinitely; Forget
// is only called on the replica that served the DELETE. The gauge
// switchyard_credential_cache_entries keeps counting it too.
func TestResolverSweepsExpiredPlaintext(t *testing.T) {
	r, _, clk, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	// The credential is deleted on another replica: this one's directory
	// drops it, nobody calls Forget here. Hours pass with only cache hits
	// for other credentials (none in this probe) or no traffic at all.
	clk.add(24 * time.Hour)
	r.Sweep() // what Run does on its timer, and lookups as they pass by
	r.mu.RLock()
	held := 0
	for _, e := range r.entries {
		if e.key != "" {
			held++
		}
	}
	r.mu.RUnlock()
	if held != 0 {
		t.Errorf("%d plaintext key(s) still held 24h after the TTL (1m) and stale window (2m) ended", held)
	}
}

// A6: a cache hit is decided on (credential id, version) alone;
// the entry does not remember which binding (tenant, provider) or which
// ciphertext it was decrypted from. The control plane's versions are a
// sequence that a database restore or failover rewinds (the Syncer handles
// "the database's version went back" with a full reload, but nothing resets
// the resolver), so after a regression the same (id, version) can name
// another row: a credential re-created with the same id - ids are chosen by
// tenants and only unique within the surviving history - by another tenant,
// or the same tenant's next replacement. The replica then serves the
// plaintext it cached before the regression: another tenant's key, or a
// key that was replaced.
func TestResolverHitChecksPayload(t *testing.T) {
	r, _, _, refA, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, refA); err != nil { // tenant acme's key cached as (cred_1, v1)
		t.Fatal(err)
	}
	// After a restore, globex creates a credential that gets the same id and
	// version, with its own key.
	bBind := Binding{Tenant: "globex", Credential: refA.ID, Provider: "openai"}
	sB, err := Seal(ctx, newTestLocal(t, "k1"), []byte("sk-globex-own-key"), bBind)
	if err != nil {
		t.Fatal(err)
	}
	refB := &CredentialRef{ID: refA.ID, Version: refA.Version, Binding: bBind, Sealed: &sB}
	key, err := r.Resolve(ctx, refB)
	if key == "sk-tenant-key-1" {
		t.Errorf("globex's request got acme's plaintext key from the cache (err %v)", err)
	}
}

// A7: after a version regression (restore/failover) the
// directory holds an older version than the cache entry. Resolve misses,
// decrypts, and then refuses to store the result (old.version > ref.Version),
// so EVERY request for that credential calls the KMS until the newer entry
// is swept (up to 2 TTLs): an unwrap per request, with neither the positive
// nor the negative cache applying.
func TestResolverCachesOlderVersions(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	newer := *ref
	newer.Version = 7
	if _, err := r.Resolve(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	before := kms.unwraps.Load()
	for range 50 {
		if _, err := r.Resolve(ctx, ref); err != nil { // the restored, older version
			t.Fatal(err)
		}
	}
	if n := kms.unwraps.Load() - before; n > 1 {
		t.Errorf("%d KMS unwraps for 50 requests of one credential at a regressed version", n)
	}
}

// A6: a restore that rewinds versions resets the resolver entirely.
func TestResolverReset(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	r.Reset()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if n := kms.unwraps.Load(); n != 2 {
		t.Errorf("%d unwraps, want 2 (one after the reset)", n)
	}
}

// A4: a lookup sweeps what has expired, at most once a sweepEvery.
func TestResolverLookupSweeps(t *testing.T) {
	r, _, clk, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	other := *ref
	other.ID = "cred_2"
	clk.add(3 * time.Hour)
	if _, err := r.Resolve(ctx, &other); err != nil {
		t.Fatal(err)
	}
	r.mu.RLock()
	_, held := r.entries[credKey{ref.Binding.Tenant, ref.ID}]
	r.mu.RUnlock()
	if held {
		t.Error("an expired entry survived a lookup after sweepEvery")
	}
}

// Run stops with its context.
func TestResolverRunStops(t *testing.T) {
	r := NewCredentialResolver(ResolverOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
}

// gateKMS blocks the Unwraps of one wrapped key until released, and
// counts every Unwrap.
type gateKMS struct {
	KMS
	slow    []byte // the wrapped key whose Unwraps wait
	gate    chan struct{}
	started chan struct{}
	once    sync.Once
	unwraps atomic.Int64
}

func (g *gateKMS) Unwrap(ctx context.Context, w []byte, id string, b Binding) ([]byte, error) {
	g.unwraps.Add(1)
	if bytes.Equal(w, g.slow) {
		g.once.Do(func() { close(g.started) })
		<-g.gate
	}
	return g.KMS.Unwrap(ctx, w, id, b)
}

// P16 review A22: a slow decryption of a replaced payload does not
// overwrite the entry of the newer one, nor come back after the sync's
// Forget; and while it runs, the current payload's requests share one
// decryption of their own.
func TestResolverOldFlightDoesNotOverwriteNewer(t *testing.T) {
	local := newTestLocal(t, "k1")
	ctx := context.Background()
	sOld, _ := Seal(ctx, local, []byte("sk-replaced-leaked-key"), testBinding)
	sNew, _ := Seal(ctx, local, []byte("sk-current-key"), testBinding)
	g := &gateKMS{KMS: local, slow: sOld.WrappedDEK, gate: make(chan struct{}), started: make(chan struct{})}
	r := NewCredentialResolver(ResolverOptions{KMS: g})
	refOld := &CredentialRef{ID: "cred_1", Version: 1, Binding: testBinding, Sealed: &sOld}
	refNew := &CredentialRef{ID: "cred_1", Version: 2, Binding: testBinding, Sealed: &sNew}

	done := make(chan struct{})
	go func() { _, _ = r.Resolve(ctx, refOld); close(done) }()
	<-g.started
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if key, err := r.Resolve(ctx, refNew); err != nil || key != "sk-current-key" {
				t.Errorf("%q %v", key, err)
			}
		})
	}
	wg.Wait()
	if n := g.unwraps.Load(); n != 2 {
		t.Errorf("%d unwraps, want the old payload's and one shared for the new one", n)
	}
	r.ForgetRef(refOld) // the sync of the replacement
	if _, err := r.Resolve(ctx, refNew); err != nil {
		t.Fatal(err)
	}
	close(g.gate)
	<-done
	r.mu.RLock()
	e := r.entries[credKey{testBinding.Tenant, "cred_1"}]
	r.mu.RUnlock()
	if e == nil || e.key != "sk-current-key" {
		t.Fatalf("the replaced key's plaintext overwrote the current entry: %+v", e)
	}

	// Forgotten while it decrypts: not cached when it ends.
	g2 := &gateKMS{KMS: local, slow: sNew.WrappedDEK, gate: make(chan struct{}), started: make(chan struct{})}
	r2 := NewCredentialResolver(ResolverOptions{KMS: g2})
	done = make(chan struct{})
	go func() { _, _ = r2.Resolve(ctx, refNew); close(done) }()
	<-g2.started
	r2.Forget(testBinding.Tenant, "cred_1")
	close(g2.gate)
	<-done
	r2.mu.RLock()
	e = r2.entries[credKey{testBinding.Tenant, "cred_1"}]
	r2.mu.RUnlock()
	if e != nil {
		t.Fatalf("a credential forgotten while it was decrypted is cached: %+v", e)
	}
}
