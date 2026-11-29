package promptcache

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// clock is a settable clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// storeContract checks what every Store does. advance moves its time.
func storeContract(t *testing.T, s Store, advance func(time.Duration)) {
	ctx := t.Context()
	a := Entry{Deployment: "m@a", Tokens: 1200, Unix: 1_800_000_000}
	b := Entry{Deployment: "m@b|odd", Tokens: 0, Unix: 1}

	got, err := s.Get(ctx, []string{"k1", "k2"})
	if err != nil || len(got) != 2 || got[0].set() || got[1].set() {
		t.Fatalf("Get on an empty store = %v, %v", got, err)
	}
	if got, err := s.Get(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("Get of no keys = %v, %v", got, err)
	}
	if err := s.Set(ctx, []string{"k1", "k2"}, []Entry{a, b}, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, []string{"k2", "missing", "k1"})
	if err != nil || got[0] != b || got[1].set() || got[2] != a {
		t.Errorf("Get = %+v, %v", got, err)
	}
	// A record replaces the entry and refreshes its expiry.
	advance(50 * time.Second)
	a2 := Entry{Deployment: "m@c", Tokens: 3000, Unix: 1_800_000_050}
	if err := s.Set(ctx, []string{"k1"}, []Entry{a2}, time.Minute); err != nil {
		t.Fatal(err)
	}
	advance(20 * time.Second)
	got, _ = s.Get(ctx, []string{"k1", "k2"})
	if got[0] != a2 || got[1].set() {
		t.Errorf("after 70s: Get = %+v, want k1 refreshed and k2 expired", got)
	}
	if err := s.Delete(ctx, []string{"k1", "never"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, []string{"k1"}); got[0].set() {
		t.Errorf("deleted entry = %+v", got[0])
	}
	if err := s.Set(ctx, []string{"k"}, []Entry{a}, 0); err == nil {
		t.Error("Set with ttl 0 succeeded")
	}
	if err := s.Set(ctx, []string{"k", "l"}, []Entry{a}, time.Minute); err == nil {
		t.Error("Set with mismatched lengths succeeded")
	}
}

func TestMemoryStoreContract(t *testing.T) {
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	storeContract(t, NewMemoryStore(10, c.Now), c.Advance)
}

func TestRedisStoreContract(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	storeContract(t, NewRedisStore(client), mr.FastForward)

	// Only hashes, deployment ids, token counts and times are stored.
	_ = NewRedisStore(client).Set(t.Context(), []string{"sy:pa:v1:acme:ab"}, []Entry{{Deployment: "m@a", Tokens: 7, Unix: 9}}, time.Minute)
	if v, _ := mr.Get("sy:pa:v1:acme:ab"); v != "v1|7|9|m@a" {
		t.Errorf("stored value = %q", v)
	}
	if ttl := mr.TTL("sy:pa:v1:acme:ab"); ttl != time.Minute {
		t.Errorf("ttl = %v, want 1m", ttl)
	}

	// A value of another format is a miss, not an error.
	if err := mr.Set("sy:pa:v1:acme:old", "v0|whatever"); err != nil {
		t.Fatal(err)
	}
	if err := mr.Set("sy:pa:v1:acme:bad", "v1|x|1|m@a"); err != nil {
		t.Fatal(err)
	}
	got, err := NewRedisStore(client).Get(t.Context(), []string{"sy:pa:v1:acme:old", "sy:pa:v1:acme:bad"})
	if err != nil || got[0].set() || got[1].set() {
		t.Errorf("Get of foreign values = %+v, %v", got, err)
	}
}

// TestRedisStoreFailures checks that a Redis that is down or slow fails
// within the context's deadline, which the gateway turns into a miss.
func TestRedisStoreFailures(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	s := NewRedisStore(client)

	mr.SetError("LOADING")
	if _, err := s.Get(t.Context(), []string{"k"}); err == nil || !strings.Contains(err.Error(), "promptcache: redis mget") {
		t.Errorf("Get on an erroring Redis = %v", err)
	}
	if err := s.Set(t.Context(), []string{"k"}, []Entry{{Deployment: "d"}}, time.Minute); err == nil {
		t.Error("Set on an erroring Redis succeeded")
	}
	if err := s.Delete(t.Context(), []string{"k"}); err == nil {
		t.Error("Delete on an erroring Redis succeeded")
	}
	mr.SetError("")

	mr.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.Get(ctx, []string{"k"})
	if err == nil {
		t.Fatal("Get on a closed Redis succeeded")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Get on a closed Redis took %v", d)
	}
	_ = errors.Unwrap(err)
}

func TestMemoryStoreEvicts(t *testing.T) {
	c := &clock{now: time.Unix(0, 0)}
	s := NewMemoryStore(2, c.Now)
	ctx := t.Context()
	e := Entry{Deployment: "d", Tokens: 1}
	_ = s.Set(ctx, []string{"a", "b"}, []Entry{e, e}, time.Minute)
	_, _ = s.Get(ctx, []string{"a"}) // a is now the most recently used
	_ = s.Set(ctx, []string{"c"}, []Entry{e}, time.Minute)
	got, _ := s.Get(ctx, []string{"a", "b", "c"})
	if !got[0].set() || got[1].set() || !got[2].set() || s.Len() != 2 {
		t.Errorf("after eviction: %+v, len %d; want b evicted", got, s.Len())
	}
}

func TestMemoryStoreConcurrent(t *testing.T) {
	s := NewMemoryStore(64, nil)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 500 {
				k := []string{string(rune('a' + (g+i)%26))}
				_ = s.Set(t.Context(), k, []Entry{{Deployment: "d", Tokens: int64(i)}}, time.Minute)
				_, _ = s.Get(t.Context(), k)
				if i%7 == 0 {
					_ = s.Delete(t.Context(), k)
				}
			}
		})
	}
	wg.Wait()
	if s.Len() > 64 {
		t.Errorf("Len = %d", s.Len())
	}
}

func TestEntryEncoding(t *testing.T) {
	for _, e := range []Entry{{Deployment: "m@a", Tokens: 0, Unix: 0}, {Deployment: "x|y@p", Tokens: 1 << 40, Unix: -5}} {
		if got, ok := decodeEntry(e.encode()); !ok || got != e {
			t.Errorf("round trip of %+v = %+v, %v", e, got, ok)
		}
	}
	for _, bad := range []string{"", "v1|", "v1|1|2|", "v1|-1|2|d", "v2|1|2|d", "v1|1|d"} {
		if _, ok := decodeEntry(bad); ok {
			t.Errorf("%q decoded", bad)
		}
	}
}
