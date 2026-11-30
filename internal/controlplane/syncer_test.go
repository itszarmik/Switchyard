package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// replica is one replica's sync state: a Syncer on a shared store,
// publishing into a Holder as the app does.
type replica struct {
	s      *Syncer
	h      *Holder
	m      *Metrics
	mu     sync.Mutex
	cfg    BuildOptions
	logs   *bytes.Buffer
	logsMu *sync.Mutex
}

// lockedWriter serializes writes to a buffer.
type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// newReplica starts a replica on src with the listener l (nil to poll
// only) and the poll interval poll.
func newReplica(t *testing.T, src Source, l Listener, poll time.Duration) *replica {
	t.Helper()
	m, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	r := &replica{m: m, logs: &bytes.Buffer{}, logsMu: &sync.Mutex{}}
	log := slog.New(slog.NewTextHandler(lockedWriter{r.logsMu, r.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.cfg = BuildOptions{Config: testConfig(), Metrics: m}
	r.h = NewHolder(Build(r.cfg))
	r.s = NewSyncer(SyncerOptions{
		Source: src, Listener: l, PollInterval: poll, Metrics: m, Logger: log,
		Publish: func(d *Data) {
			r.mu.Lock()
			defer r.mu.Unlock()
			o := r.cfg
			o.Data, o.LastSync, o.Previous = d, r.s.LastSync(), r.h.Load()
			r.h.Store(Build(o))
		},
	})
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.s.Close)
	return r
}

func (r *replica) log() string {
	r.logsMu.Lock()
	defer r.logsMu.Unlock()
	return r.logs.String()
}

// within reports how long until cond holds, polling every millisecond,
// or fails the test after limit.
func within(t *testing.T, limit time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > limit {
			t.Fatalf("%s: not within %s", what, limit)
		}
		time.Sleep(time.Millisecond)
	}
	return time.Since(start)
}

// mustKey creates a tenant (if new) and a key in store and returns the
// plaintext.
func mustKey(t *testing.T, store Store, tenant, id string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetTenant(ctx, tenant); errors.Is(err, ErrNotFound) {
		if _, err := store.CreateTenant(ctx, Tenant{ID: tenant}); err != nil {
			t.Fatal(err)
		}
	}
	key, hash := genKey(t)
	if _, err := store.CreateKey(ctx, Key{ID: id, TenantID: tenant, Hash: hash, Hint: key[len(key)-4:]}); err != nil {
		t.Fatal(err)
	}
	return key
}

func authenticates(h *Holder, key string) bool {
	_, ok := h.Authenticate(key)
	return ok
}

// TestSyncerPropagation: a key created through one store reaches two
// replicas by notification well within a second, and so does its
// revocation; with notifications lost, polling delivers within the
// interval.
func TestSyncerPropagation(t *testing.T) {
	store := NewMemoryStore(nil)
	existing := mustKey(t, store, "acme", "k0")
	a := newReplica(t, store, store, time.Hour)
	b := newReplica(t, store, store, time.Hour)
	for _, r := range []*replica{a, b} {
		if !authenticates(r.h, existing) || r.h.Load().Version() != 2 {
			t.Fatalf("the full load missed the existing key (version %d)", r.h.Load().Version())
		}
	}
	// Both listeners are registered once Start returns? They register in
	// the background: wait for the first notification to be seen.
	within(t, time.Second, "listeners", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.listeners) == 2
	})

	inRounds(t, func(n int) (bool, string) {
		id := fmt.Sprintf("k1-%d", n)
		key := mustKey(t, store, "acme", id)
		create := within(t, 10*time.Second, "the new key on b", func() bool { return authenticates(b.h, key) })
		if _, err := store.RevokeKey(context.Background(), id, 0); err != nil {
			t.Fatal(err)
		}
		revoke := within(t, 10*time.Second, "the revocation on b", func() bool { return !authenticates(b.h, key) })
		within(t, 10*time.Second, "the revocation on a", func() bool { return !authenticates(a.h, key) })
		return create <= time.Second && revoke <= time.Second,
			fmt.Sprintf("by notification, create on b after %s, revocation after %s (bound 1s)", create, revoke)
	})
	if n := testutil.ToFloat64(b.m.syncs.WithLabelValues(TriggerNotify, resultOK)); n < 2 {
		t.Errorf("notify syncs %v, want at least 2", n)
	}

	// Notifications lost: a polling replica still gets the change within
	// its interval.
	store.SetSilent(true)
	const poll = 200 * time.Millisecond
	c := newReplica(t, store, nil, poll)
	inRounds(t, func(n int) (bool, string) {
		late := mustKey(t, store, "acme", fmt.Sprintf("k2-%d", n))
		took := within(t, 10*time.Second, "the key by polling", func() bool { return authenticates(c.h, late) })
		if authenticates(a.h, late) {
			t.Error("a replica without polling got a change while notifications were off")
		}
		return took <= 2*poll, fmt.Sprintf("by polling after %s (interval %s, bound %s)", took, poll, 2*poll)
	})
	if n := testutil.ToFloat64(c.m.syncs.WithLabelValues(TriggerPoll, resultOK)); n < 1 {
		t.Errorf("poll syncs %v", n)
	}
}

// inRounds runs round up to five times, until it reports its timings
// within their bounds, as wall-clock tests here do (see the router's
// TestDecideLatencyP99): the first passing round counts. A functional
// failure inside round fails the test at once.
func inRounds(t testing.TB, round func(n int) (ok bool, timings string)) {
	t.Helper()
	for n := 1; n <= 5; n++ {
		ok, timings := round(n)
		t.Logf("round %d: %s", n, timings)
		if ok {
			return
		}
	}
	t.Fatal("over the bounds in five rounds")
}

// TestSyncerOutage: while the store fails, a replica keeps its directory,
// counts and logs the failure once, and recovers; Kick and WaitVersion
// give a writer read-your-writes on its replica.
func TestSyncerOutage(t *testing.T) {
	store := NewMemoryStore(nil)
	key := mustKey(t, store, "acme", "k1")
	r := newReplica(t, store, nil, 50*time.Millisecond)
	store.SetFailure(errors.New("connection refused"))
	within(t, 2*time.Second, "failed polls", func() bool {
		return testutil.ToFloat64(r.m.syncs.WithLabelValues(TriggerPoll, resultError)) >= 3
	})
	if !authenticates(r.h, key) {
		t.Error("the key stopped working during the outage")
	}
	logs := r.log()
	if n := strings.Count(logs, "level=WARN msg=\"control plane: sync failed"); n != 1 {
		t.Errorf("%d WARN lines for the outage, want 1:\n%s", n, logs)
	}
	lastBefore := r.s.LastSync().Load()
	store.SetFailure(nil)
	key2 := mustKey(t, store, "acme", "k2")
	within(t, 2*time.Second, "recovery", func() bool { return authenticates(r.h, key2) })
	if r.s.LastSync().Load() <= lastBefore || !strings.Contains(r.log(), "sync recovered") {
		t.Errorf("no recovery recorded:\n%s", r.log())
	}

	// A writer's own replica: Kick, then WaitVersion.
	slow := newReplica(t, store, nil, time.Hour)
	k3 := mustKey(t, store, "acme", "k3")
	slow.s.Kick()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !slow.s.WaitVersion(ctx, store.version) || !authenticates(slow.h, k3) {
		t.Error("WaitVersion after Kick did not see the write")
	}
	short, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	if slow.s.WaitVersion(short, store.version+100) {
		t.Error("WaitVersion reported a version never written")
	}
}

// TestSyncerStartFails: a full load that fails is an error, and starts
// nothing.
func TestSyncerStartFails(t *testing.T) {
	store := NewMemoryStore(nil)
	store.SetFailure(errors.New("down"))
	m, _ := NewMetrics(prometheus.NewRegistry())
	s := NewSyncer(SyncerOptions{Source: store, PollInterval: time.Millisecond, Metrics: m})
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded")
	}
	s.Close()
	if n := testutil.ToFloat64(m.syncs.WithLabelValues(TriggerStart, resultError)); n != 1 {
		t.Errorf("start errors %v", n)
	}
}

// TestSyncerAppliesDeletes: a deleted tenant takes its keys with it, and
// an updated key replaces the old one.
func TestSyncerAppliesDeletes(t *testing.T) {
	store := NewMemoryStore(nil)
	k1 := mustKey(t, store, "acme", "k1")
	k2 := mustKey(t, store, "beta", "k2")
	r := newReplica(t, store, store, time.Hour)
	ctx := context.Background()
	if _, err := store.UpdateKey(ctx, "k2", 0, func(k *Key) error { k.Tags = []string{"eu"}; return nil }); err != nil {
		t.Fatal(err)
	}
	within(t, time.Second, "the update", func() bool {
		p, ok := r.h.Authenticate(k2)
		return ok && len(p.Tags) == 1
	})
	if _, err := store.DeleteTenant(ctx, "acme", 0); err != nil {
		t.Fatal(err)
	}
	within(t, time.Second, "the deletion", func() bool { return !authenticates(r.h, k1) })
	d := r.s.Data()
	if d.Tenants["acme"] != nil || d.Keys["k1"] != nil || d.Keys["k2"] == nil {
		t.Errorf("data after the deletion: %+v", d)
	}
}
