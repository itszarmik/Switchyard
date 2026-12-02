package secrets

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// countingKMS wraps a KMS, counting unwraps, failing them on demand and
// holding them until released.
type countingKMS struct {
	KMS
	unwraps atomic.Int64
	fail    atomic.Bool
	gate    chan struct{} // when set, each unwrap waits on it
}

func (c *countingKMS) Unwrap(ctx context.Context, w []byte, id string, b Binding) ([]byte, error) {
	c.unwraps.Add(1)
	if c.gate != nil {
		<-c.gate
	}
	if c.fail.Load() {
		return nil, &Error{Backend: "local", Op: OpUnwrap, Reason: "the KMS failed", Status: 503}
	}
	return c.KMS.Unwrap(ctx, w, id, b)
}

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// resolverFixture returns a resolver over a counting local KMS, a sealed
// credential and its ref.
func resolverFixture(t *testing.T) (*CredentialResolver, *countingKMS, *clock, *CredentialRef, *Metrics) {
	t.Helper()
	kms := &countingKMS{KMS: newTestLocal(t, "k1")}
	s, err := Seal(context.Background(), kms, []byte("sk-tenant-key-1"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	r := NewCredentialResolver(ResolverOptions{KMS: kms, TTL: time.Minute, NegativeTTL: 10 * time.Second, Now: clk.now, Metrics: m})
	return r, kms, clk, &CredentialRef{ID: "cred_1", Version: 1, Binding: testBinding, Sealed: &s}, m
}

func TestResolverCachesForTTL(t *testing.T) {
	r, kms, clk, ref, m := resolverFixture(t)
	ctx := context.Background()
	for range 3 {
		if key, err := r.Resolve(ctx, ref); err != nil || key != "sk-tenant-key-1" {
			t.Fatalf("Resolve = %q, %v", key, err)
		}
	}
	if n := kms.unwraps.Load(); n != 1 {
		t.Errorf("%d unwraps for three resolutions within the TTL, want 1", n)
	}
	clk.add(61 * time.Second)
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if n := kms.unwraps.Load(); n != 2 {
		t.Errorf("%d unwraps after the TTL, want 2", n)
	}
	if got := testutil.ToFloat64(m.resolutions.WithLabelValues(ResolveHit)); got != 2 {
		t.Errorf("hits %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.cached); got != 1 {
		t.Errorf("cache entries %v, want 1", got)
	}
}

func TestResolverSingleflight(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	kms.gate = make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 50)
	for i := range errs {
		wg.Go(func() {
			key, err := r.Resolve(context.Background(), ref)
			if err == nil && key != "sk-tenant-key-1" {
				err = errors.New("wrong key")
			}
			errs[i] = err
		})
	}
	// Let every resolution reach the flight, then release the one unwrap.
	time.Sleep(50 * time.Millisecond)
	close(kms.gate)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if n := kms.unwraps.Load(); n != 1 {
		t.Errorf("%d unwraps for a burst of 50, want 1", n)
	}
}

func TestResolverNegativeCache(t *testing.T) {
	r, kms, clk, ref, m := resolverFixture(t)
	ctx := context.Background()
	kms.fail.Store(true)
	for range 5 {
		if _, err := r.Resolve(ctx, ref); err == nil {
			t.Fatal("Resolve succeeded with the KMS down")
		}
	}
	if n := kms.unwraps.Load(); n != 1 {
		t.Errorf("%d unwraps during an outage, want 1 (the failure is remembered)", n)
	}
	if got := testutil.ToFloat64(m.resolutions.WithLabelValues(ResolveNegative)); got != 4 {
		t.Errorf("negative %v, want 4", got)
	}
	kms.fail.Store(false)
	clk.add(11 * time.Second)
	if key, err := r.Resolve(ctx, ref); err != nil || key != "sk-tenant-key-1" {
		t.Errorf("after the outage: %q, %v", key, err)
	}
}

func TestResolverServesCachedDuringOutage(t *testing.T) {
	r, kms, clk, ref, m := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	kms.fail.Store(true)
	clk.add(61 * time.Second) // past the TTL: a refresh is due, and fails
	for range 3 {
		if key, err := r.Resolve(ctx, ref); err != nil || key != "sk-tenant-key-1" {
			t.Fatalf("during the outage: %q, %v", key, err)
		}
	}
	if got := testutil.ToFloat64(m.resolutions.WithLabelValues(ResolveStale)); got != 3 {
		t.Errorf("stale %v, want 3", got)
	}
	// Past one more TTL, the stale key is no longer served.
	clk.add(61 * time.Second)
	if _, err := r.Resolve(ctx, ref); err == nil {
		t.Error("a key past twice its TTL was served while the KMS failed")
	}
}

func TestResolverVersionInvalidates(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	s2, err := Seal(ctx, kms, []byte("sk-tenant-key-2"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	ref2 := &CredentialRef{ID: ref.ID, Version: 2, Binding: testBinding, Sealed: &s2}
	if key, err := r.Resolve(ctx, ref2); err != nil || key != "sk-tenant-key-2" {
		t.Fatalf("the new version: %q, %v", key, err)
	}
	// A request still holding the old version does not bring it back.
	if key, _ := r.Resolve(ctx, ref); key == "sk-tenant-key-1" {
		if key2, _ := r.Resolve(ctx, ref2); key2 != "sk-tenant-key-2" {
			t.Errorf("the old version replaced the new one: %q", key2)
		}
	}
	// A replaced key that does not decrypt is never served as the old one.
	s3, err := Seal(ctx, kms, []byte("sk-tenant-key-3"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	kms.fail.Store(true)
	ref3 := &CredentialRef{ID: ref.ID, Version: 3, Binding: testBinding, Sealed: &s3}
	if key, err := r.Resolve(ctx, ref3); err == nil {
		t.Errorf("version 3 resolved to %q with the KMS down", key)
	}
}

func TestResolverWithoutKMS(t *testing.T) {
	r := NewCredentialResolver(ResolverOptions{})
	if _, err := r.Resolve(context.Background(), &CredentialRef{ID: "c", Version: 1}); !errors.Is(err, ErrNoKMS) {
		t.Errorf("error %v, want ErrNoKMS", err)
	}
}

func TestResolverTampered(t *testing.T) {
	r, _, _, ref, _ := resolverFixture(t)
	moved := *ref
	moved.Binding.Tenant = "globex"
	if _, err := r.Resolve(context.Background(), &moved); !errors.Is(err, ErrOpen) {
		t.Errorf("error %v, want ErrOpen", err)
	}
}

func TestResolverForget(t *testing.T) {
	r, kms, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	_, _ = r.Resolve(ctx, ref)
	r.Forget(ref.Binding.Tenant, ref.ID)
	_, _ = r.Resolve(ctx, ref)
	if n := kms.unwraps.Load(); n != 2 {
		t.Errorf("%d unwraps, want 2 after Forget", n)
	}
}

// A cached credential costs no allocation.
func TestResolverHitAllocations(t *testing.T) {
	r, _, _, ref, _ := resolverFixture(t)
	ctx := context.Background()
	if _, err := r.Resolve(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = r.Resolve(ctx, ref) }); n != 0 {
		t.Errorf("%v allocations per cached resolution, want 0", n)
	}
}

func BenchmarkResolverHit(b *testing.B) {
	kms, err := NewLocal(newTestLocalConfig(), nil)
	if err != nil {
		b.Fatal(err)
	}
	s, _ := Seal(context.Background(), kms, []byte("sk-tenant-key-1"), testBinding)
	r := NewCredentialResolver(ResolverOptions{KMS: kms})
	ref := &CredentialRef{ID: "cred_1", Version: 1, Binding: testBinding, Sealed: &s}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, _ = r.Resolve(ctx, ref)
	}
}
