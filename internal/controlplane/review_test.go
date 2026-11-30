package controlplane

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/ratelimit"
)

// Regression tests for the P14 review's findings, ported from its probes
// (scratchpad p14/rv: probe_*_test.go). The cross-site finding (H1) is
// fixed in the admin listener's middleware and tested there
// (server.TestAdminRefusesBrowsers) and through the app
// (app.TestAdminRefusesCrossSiteThroughApp).

// swapSource reads from whichever store is current: a database restored
// from a backup, or a failover to an asynchronous standby that lacks the
// last commits.
type swapSource struct{ cur atomic.Pointer[MemoryStore] }

func (s *swapSource) Changes(ctx context.Context, since int64) (Changes, error) {
	return s.cur.Load().Changes(ctx, since)
}

// TestVersionRegression (M1): when the database's version goes back
// (failover to a standby that lacks the last commits, or a restore), the
// replica notices that the head is below its version and reloads
// everything, replacing its data: a key the database lost stops
// authenticating, a key written afterwards (at a version at or below the
// replica's) arrives, and the reload is logged and counted.
func TestVersionRegression(t *testing.T) {
	ctx := context.Background()
	primary := NewMemoryStore(nil)
	if _, err := primary.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil { // v1
		t.Fatal(err)
	}
	standby := NewMemoryStore(nil)
	standby.SetInstallation(primary.Installation())                          // a standby of the same database
	if _, err := standby.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil { // v1
		t.Fatal(err)
	}
	ghost := mustKey(t, primary, "acme", "ghost") // v2, lost in the failover
	extra := mustKey(t, primary, "acme", "extra") // v3, lost too

	src := &swapSource{}
	src.cur.Store(primary)
	r := newReplica(t, src, nil, 20*time.Millisecond)
	if !authenticates(r.h, ghost) || r.h.Load().Version() != 3 {
		t.Fatal("setup")
	}
	src.cur.Store(standby)                        // failover
	fresh := mustKey(t, standby, "acme", "fresh") // v2 on the new primary
	within(t, 2*time.Second, "the regression reload", func() bool {
		return authenticates(r.h, fresh) && !authenticates(r.h, ghost) && !authenticates(r.h, extra)
	})
	if n := testutil.ToFloat64(r.m.syncs.WithLabelValues(TriggerRegression, resultOK)); n != 1 {
		t.Errorf("regression syncs %v, want 1", n)
	}
	if !strings.Contains(r.log(), "the database's version went back") {
		t.Errorf("no WARN line for the regression:\n%s", r.log())
	}
	// Later writes on the new primary arrive incrementally again.
	later := mustKey(t, standby, "acme", "later")
	within(t, time.Second, "a later key", func() bool { return authenticates(r.h, later) })
	if n := testutil.ToFloat64(r.m.syncs.WithLabelValues(TriggerRegression, resultOK)); n != 1 {
		t.Errorf("regression syncs %v after recovery, want still 1", n)
	}
}

// TestPeriodicFullResync (M1): the periodic full reload replaces the
// database part, so a divergence an incremental read cannot see (a row
// gone while the head stayed ahead, as after a failover whose sequence ran
// ahead) heals within the interval.
func TestPeriodicFullResync(t *testing.T) {
	ctx := context.Background()
	a, b := NewMemoryStore(nil), NewMemoryStore(nil)
	b.SetInstallation(a.Installation())     // the same database, diverged
	ghost := mustKey(t, a, "acme", "ghost") // a at v2
	for _, id := range []string{"t1", "t2", "t3"} {
		if _, err := b.CreateTenant(ctx, Tenant{ID: id}); err != nil { // b at v3: its head is ahead
			t.Fatal(err)
		}
	}
	src := &swapSource{}
	src.cur.Store(a)
	m, _ := NewMetrics(prometheus.NewRegistry())
	h := NewHolder(nil)
	var s *Syncer
	s = NewSyncer(SyncerOptions{Source: src, PollInterval: time.Hour, FullResync: 50 * time.Millisecond, Metrics: m,
		Publish: func(d *Data) { h.Store(Build(BuildOptions{Config: testConfig(), Data: d, LastSync: s.LastSync()})) }})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	src.cur.Store(b)
	within(t, 2*time.Second, "the full reload", func() bool { return !authenticates(h, ghost) })
	if n := testutil.ToFloat64(m.syncs.WithLabelValues(TriggerFull, resultOK)); n < 1 {
		t.Errorf("full syncs %v", n)
	}
	if _, _, ok := h.Load().Tenant("t3"); !ok {
		t.Error("the full reload missed the new database's tenants")
	}
}

// slowSource delays every Changes call, as a database round trip does.
type slowSource struct {
	Source
	delay time.Duration
}

func (s slowSource) Changes(ctx context.Context, since int64) (Changes, error) {
	time.Sleep(s.delay)
	return s.Source.Changes(ctx, since)
}

// TestStalenessHealthyAtMinimum (M4): at the smallest max_staleness
// validation accepts (1s, and 3 × poll_interval), a healthy replica whose
// syncs each take a while never refuses its database key: the age counts
// from the start of the last read, and the margin covers a slow sync.
func TestStalenessHealthyAtMinimum(t *testing.T) {
	for _, c := range []struct{ poll, maxStale time.Duration }{
		{100 * time.Millisecond, time.Second},
		{400 * time.Millisecond, 1200 * time.Millisecond},
	} {
		t.Run(c.maxStale.String(), func(t *testing.T) {
			// Validation accepts this pair (and nothing smaller).
			cfg := config.ControlPlane{Enabled: true, PollInterval: config.Duration(c.poll), MaxStaleness: config.Duration(c.maxStale)}
			if cfg.MaxStaleness < config.Duration(config.MinMaxStaleness) || cfg.MaxStaleness < config.MaxStalenessPolls*cfg.PollInterval {
				t.Fatalf("%+v is below the validated minimum", cfg)
			}
			store := NewMemoryStore(nil)
			key := mustKey(t, store, "acme", "k1")
			h := NewHolder(nil)
			var s *Syncer
			s = NewSyncer(SyncerOptions{
				Source: slowSource{store, 60 * time.Millisecond}, PollInterval: c.poll,
				Publish: func(d *Data) {
					h.Store(Build(BuildOptions{Config: testConfig(), Data: d, LastSync: s.LastSync(), MaxStaleness: c.maxStale}))
				},
			})
			if err := s.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			refused := 0
			for deadline := time.Now().Add(3 * c.maxStale); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if _, ok := h.Authenticate(key); !ok {
					refused++
				}
			}
			if refused > 0 {
				t.Errorf("a healthy replica refused its database key %d times (poll %s, max_staleness %s)", refused, c.poll, c.maxStale)
			}
		})
	}
}

// TestStaleAndExpiredRefusalsDoNotLockOutAddress (M2): a database key
// refused because the directory is stale gets 503 control_plane_stale with
// Retry-After, and an expired one 401 invalid_api_key, and neither counts
// against the address's failed authentications, so the configuration's
// keys keep working from that address; unknown keys still count.
func TestStaleAndExpiredRefusalsDoNotLockOutAddress(t *testing.T) {
	ck, ch := genKey(t)
	dk, dh := genKey(t)
	ek, eh := genKey(t)
	clk := newClock(time.Now())
	var last atomic.Int64
	last.Store(clk.now().UnixNano())
	d := data([]Tenant{{ID: "db"}}, []Key{{ID: "dk", TenantID: "db", Hash: dh}, {ID: "ek", TenantID: "db", Hash: eh, ExpiresAt: clk.now().Add(time.Second)}})
	m, _ := NewMetrics(prometheus.NewRegistry())
	dir := Build(BuildOptions{
		Config: testConfig(config.Tenant{ID: "cfg", Keys: []config.APIKey{{ID: "ck", Hash: ch}}}),
		Data:   d, LastSync: &last, MaxStaleness: 10 * time.Second, Now: clk.now, Metrics: m,
	})
	af, err := ratelimit.NewAuthFailures(ratelimit.AuthFailuresOptions{
		PerMinute: func() int { return config.DefaultAuthFailuresPerMinute }, Now: clk.now, Registerer: prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := auth.Middleware(NewHolder(dir), auth.Options{Guard: af.Check})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	send := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.RemoteAddr = "198.51.100.9:5555"
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if send(ck).Code != http.StatusNoContent || send(dk).Code != http.StatusNoContent || send(ek).Code != http.StatusNoContent {
		t.Fatal("setup")
	}

	// The key expires: a loop with it never trips the limiter.
	clk.add(2 * time.Second)
	for range 40 {
		w := send(ek)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"code":"invalid_api_key"`) {
			t.Fatalf("expired key: %d %s, want 401 invalid_api_key", w.Code, w.Body)
		}
	}
	if code := send(ck).Code; code != http.StatusNoContent {
		t.Errorf("after 40 expired-key requests, the config key from the same address got %d", code)
	}

	// The directory goes stale: 503, Retry-After, and nothing counted.
	clk.add(10 * time.Second)
	for range 40 {
		w := send(dk)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" ||
			!strings.Contains(w.Body.String(), `"code":"control_plane_stale"`) || !strings.Contains(w.Body.String(), `"type":"server_error"`) {
			t.Fatalf("stale key: %d %v %s, want 503 control_plane_stale with Retry-After 1", w.Code, w.Header(), w.Body)
		}
	}
	if code := send(ck).Code; code != http.StatusNoContent {
		t.Errorf("after 40 stale refusals, the config key from the same address got %d; config keys must keep working", code)
	}
	if n := testutil.ToFloat64(m.stale); n != 40 {
		t.Errorf("stale rejections %v, want 40", n)
	}

	// Unknown keys (guesses, revoked keys) still count.
	for range config.DefaultAuthFailuresPerMinute {
		send("sy_unknown-key-guess")
	}
	if code := send(ck).Code; code != http.StatusTooManyRequests {
		t.Errorf("after %d unknown keys, the address got %d, want 429", config.DefaultAuthFailuresPerMinute, code)
	}
}

// TestAdminPagingWithPunctuation (M3): paged listings through the admin
// API with ids holding '_' and '-' see every entry, in byte order, the
// order the Postgres store now uses too (COLLATE "C"; see
// TestPostgresPagingByteOrder).
func TestAdminPagingWithPunctuation(t *testing.T) {
	ms := NewMemoryStore(nil)
	ctx := context.Background()
	ids := []string{"a_c", "ab", "a-b", "a", "t_00", "t-00", "b"}
	for _, id := range ids {
		if _, err := ms.CreateTenant(ctx, Tenant{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testConfig(config.Tenant{ID: "a_b"}, config.Tenant{ID: "aa"})
	admin := NewAdmin(AdminOptions{Store: ms, Config: func() *config.Config { return cfg }, Now: time.Now})
	var seen []string
	after := ""
	for range 20 {
		w := httptest.NewRecorder()
		admin.listTenants(w, httptest.NewRequest(http.MethodGet, "/admin/v1/tenants?limit=1&after="+after, nil))
		var l listObject[tenantObject]
		answer{status: w.Code, body: w.Body.String()}.json(t, &l)
		for _, x := range l.Data {
			seen = append(seen, x.ID)
		}
		if !l.HasMore {
			break
		}
		after = l.NextAfter
	}
	want := slices.SortedFunc(slices.Values(append(ids, "a_b", "aa")), cmp.Compare[string])
	if !slices.Equal(seen, want) {
		t.Errorf("paging with limit=1 saw %v; want %v", seen, want)
	}
}

// TestListTenantsDuringReload (L1): the listing loads the configuration
// once, so a reload that lands mid-listing cannot make it index past the
// end.
func TestListTenantsDuringReload(t *testing.T) {
	before := testConfig(config.Tenant{ID: "a"}, config.Tenant{ID: "b"}, config.Tenant{ID: "c"})
	after := testConfig(config.Tenant{ID: "a"})
	var calls atomic.Int32
	admin := NewAdmin(AdminOptions{Config: func() *config.Config {
		if calls.Add(1) == 1 {
			return before
		}
		return after
	}})
	w := httptest.NewRecorder()
	admin.listTenants(w, httptest.NewRequest(http.MethodGet, "/admin/v1/tenants", nil))
	var l listObject[tenantObject]
	answer{status: w.Code, body: w.Body.String()}.json(t, &l)
	if len(l.Data) != 3 || calls.Load() != 1 {
		t.Errorf("listing %+v with %d configuration loads; want the 3 tenants of one load", l.Data, calls.Load())
	}
}

// TestFarFutureExpiry (L2): an expires_at past the int64 nanosecond range
// (9999-12-31, a common "never") means never, not "already expired".
func TestFarFutureExpiry(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	a := e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1","expires_at":"9999-12-31T00:00:00Z"}`)
	e.expect("create", a, http.StatusCreated)
	var k createdKey
	a.json(t, &k)
	if k.Status != statusActive || !authenticates(e.rep.h, k.Key) {
		t.Errorf("a key with expires_at 9999-12-31 is %q and authenticates: %v", k.Status, authenticates(e.rep.h, k.Key))
	}
	if expiryNanos(time.Unix(0, 1<<62)) != 1<<62 || expiryNanos(time.Date(2262, 4, 12, 0, 0, 0, 0, time.UTC)) != 0 {
		t.Error("expiryNanos does not clamp at the int64 range")
	}
}

// TestSkippedTenantKeysMarked (L3): the keys of a skipped database tenant
// are marked skipped with the tenant's reason, without being counted or
// logged again, and the admin API shows it.
func TestSkippedTenantKeysMarked(t *testing.T) {
	_, h1 := genKey(t)
	m, _ := NewMetrics(prometheus.NewRegistry())
	d := data([]Tenant{{ID: "cfg"}, {ID: "bad", Policy: "nope"}}, []Key{{ID: "k1", TenantID: "cfg", Hash: h1}, {ID: "k2", TenantID: "bad", Hash: "sha256:" + strings.Repeat("a", 64)}})
	dir := Build(BuildOptions{Config: testConfig(config.Tenant{ID: "cfg"}), Data: d, Metrics: m})
	if dir.Skipped("key", "k1") != ReasonIDCollision || dir.Skipped("key", "k2") != ReasonDanglingPolicy {
		t.Errorf("keys of skipped tenants: %q, %q", dir.Skipped("key", "k1"), dir.Skipped("key", "k2"))
	}
	if n := testutil.ToFloat64(m.skipped.WithLabelValues(ReasonIDCollision)); n != 1 {
		t.Errorf("id_collision counted %v times, want once (the tenant)", n)
	}
	admin := NewAdmin(AdminOptions{Config: func() *config.Config { return testConfig() }, Directory: func() *Directory { return dir }})
	if o := admin.dbKeyObject(d.Keys["k2"]); o.Skipped != ReasonDanglingPolicy {
		t.Errorf("listed key %+v, want skipped dangling_policy", o)
	}
}

// TestRotateCopiesFromTheWrite (L5): rotation copies the key's settings as
// the write reads them, does not pass on an expiry a rotation set, and
// refuses an expired or revoked key with 409 key_inactive.
func TestRotateCopiesFromTheWrite(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	e.expect("key", e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1","tags":["a"]}`), http.StatusCreated)
	// A change committed just before the rotation is on the new key.
	e.expect("patch", e.do("PATCH", "/admin/v1/keys/k1", `{"tags":["b"],"policy":"gold"}`), http.StatusOK)
	var r1 createdKey
	e.do("POST", "/admin/v1/keys/k1/rotate", `{"grace":"1h"}`).json(t, &r1)
	if !slices.Equal(r1.Tags, []string{"b"}) || r1.Policy != "gold" || r1.ExpiresAt != nil || r1.Previous.GraceUntil == nil {
		t.Fatalf("first rotation: %+v", r1)
	}
	// Rotating the old key again (a retry) does not hand its grace expiry
	// to the new key.
	var r2 createdKey
	a := e.do("POST", "/admin/v1/keys/k1/rotate", `{"grace":"5m"}`)
	e.expect("rotate again", a, http.StatusCreated)
	a.json(t, &r2)
	if r2.ExpiresAt != nil {
		t.Errorf("the retried rotation's new key expires at %v; it must not inherit the grace expiry", r2.ExpiresAt)
	}
	// An own expiry is passed on.
	exp := e.clock.now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	e.expect("own expiry", e.do("PATCH", "/admin/v1/keys/"+r2.ID, `{"expires_at":"`+exp+`"}`), http.StatusOK)
	var r3 createdKey
	e.do("POST", "/admin/v1/keys/"+r2.ID+"/rotate", "").json(t, &r3)
	if r3.ExpiresAt == nil || r3.ExpiresAt.Format(time.RFC3339) != exp {
		t.Errorf("the new key's expiry %v, want the old key's own %s", r3.ExpiresAt, exp)
	}
	// An expired key cannot be rotated.
	e.clock.add(2 * time.Hour) // k1 is past its grace period
	e.expect("rotate an expired key", e.do("POST", "/admin/v1/keys/k1/rotate", ""), http.StatusConflict, codeInactive)
	e.checkAudit(auditKeyRotate, "rejected", "reason", codeInactive)
	ctx := context.Background()
	if _, _, err := e.store.RotateKey(ctx, "k1", 0, Key{ID: "x", Hash: "sha256:" + strings.Repeat("b", 64)}, 0); !errors.Is(err, ErrInactive) {
		t.Errorf("store: %v, want ErrInactive", err)
	}
}

// TestRetriedRotationKeepsOwnExpiry (N1, the review's probe): the key's
// own expiry and a rotation's grace end are kept apart, so a retried
// rotation of a key in its grace period gives the new key the old key's
// own expiry, not none; the old key stops at the earlier of the two, and
// a grace end never moves later.
func TestRetriedRotationKeepsOwnExpiry(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	own := e.clock.now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	var k createdKey
	e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"temp","expires_at":"`+own.Format(time.RFC3339)+`"}`).json(t, &k)
	var r1, r2, r3 createdKey
	e.do("POST", "/admin/v1/keys/temp/rotate", `{"grace":"1h"}`).json(t, &r1)
	if r1.ExpiresAt == nil || !r1.ExpiresAt.Equal(own) || r1.GraceUntil != nil {
		t.Fatalf("first rotation: new key expires %v, grace %v; want %s and none", r1.ExpiresAt, r1.GraceUntil, own)
	}
	firstGrace := *r1.Previous.GraceUntil
	if r1.Previous.ExpiresAt == nil || !r1.Previous.ExpiresAt.Equal(own) {
		t.Errorf("the old key lost its own expiry: %+v", r1.Previous)
	}
	// A retry within the grace period, with a longer grace: the new key
	// still gets the own expiry, and the grace end does not move later.
	e.clock.add(10 * time.Minute)
	a := e.do("POST", "/admin/v1/keys/temp/rotate", `{"grace":"2h"}`)
	e.expect("retry", a, http.StatusCreated)
	a.json(t, &r2)
	if r2.ExpiresAt == nil || !r2.ExpiresAt.Equal(own) {
		t.Errorf("the retried rotation's new key expires at %v; want the key's own expiry %s", r2.ExpiresAt, own)
	}
	if !r2.Previous.GraceUntil.Equal(firstGrace) {
		t.Errorf("a longer grace moved the end from %s to %s; it must never extend", firstGrace, r2.Previous.GraceUntil)
	}
	// A shorter one moves it earlier.
	e.do("POST", "/admin/v1/keys/temp/rotate", `{"grace":"1m"}`).json(t, &r3)
	if want := e.clock.now().Add(time.Minute); !r3.Previous.GraceUntil.Equal(want) {
		t.Errorf("a shorter grace: end %s, want %s", r3.Previous.GraceUntil, want)
	}
	if !authenticates(e.rep.h, k.Key) {
		t.Fatal("the old key must work until its grace ends")
	}
	e.clock.add(time.Minute)
	if authenticates(e.rep.h, k.Key) {
		t.Error("the old key works after its grace period ended")
	}
	var old keyObject
	e.do("GET", "/admin/v1/keys/temp", "").json(t, &old)
	if old.Status != statusExpired || old.ExpiresAt == nil || old.GraceUntil == nil {
		t.Errorf("the old key: %+v, want expired with both fields shown", old)
	}
	// The own expiry still wins when it is the earlier: a key whose own
	// expiry comes before its grace end stops at its own expiry.
	short := e.clock.now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
	var s createdKey
	e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"short","expires_at":"`+short+`"}`).json(t, &s)
	e.expect("rotate", e.do("POST", "/admin/v1/keys/short/rotate", `{"grace":"2h"}`), http.StatusCreated)
	e.clock.add(30 * time.Minute)
	if authenticates(e.rep.h, s.Key) {
		t.Error("the key outlived its own expiry because of a longer grace period")
	}
}

// TestExpiryRange (N2, the review's probe): the admin API refuses an
// expires_at outside 1970-01-01 to 9999-12-31, and Build never wraps: a
// row written with year 1500 is treated as expired, 9999 as never.
func TestExpiryRange(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	var k createdKey
	e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1"}`).json(t, &k)
	for _, at := range []string{"1500-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "1969-12-31T23:59:59Z"} {
		e.expect("PATCH "+at, e.do("PATCH", "/admin/v1/keys/k1", `{"expires_at":"`+at+`"}`), http.StatusBadRequest, codeInvalidValue, "expires_at")
		e.expect("create "+at, e.do("POST", "/admin/v1/tenants/acme/keys", `{"expires_at":"`+at+`"}`), http.StatusBadRequest, codeInvalidValue, "expires_at")
	}
	e.expect("past but in range", e.do("PATCH", "/admin/v1/keys/k1", `{"expires_at":"1970-01-01T00:00:00Z"}`), http.StatusOK)
	if authenticates(e.rep.h, k.Key) {
		t.Error("a key expired at 1970-01-01 authenticates")
	}
	// Rows written directly, outside the API's range.
	ctx := context.Background()
	for at, want := range map[string]bool{"1500-01-01T00:00:00Z": false, "1000-06-01T00:00:00Z": false, "9999-12-31T00:00:00Z": true, "1677-09-21T00:12:44Z": false} {
		ts, _ := time.Parse(time.RFC3339, at)
		key, hash := genKey(t)
		id := "row" + strings.NewReplacer("-", "", ":", "", "T", "", "Z", "").Replace(at)
		if _, err := e.store.CreateKey(ctx, Key{ID: id, TenantID: "acme", Hash: hash, ExpiresAt: ts}); err != nil {
			t.Fatal(err)
		}
		e.rep.s.Kick()
		within(t, time.Second, "the row", func() bool { _, ok := e.rep.h.Load().Caller("acme", id); return ok })
		if got := authenticates(e.rep.h, key); got != want {
			t.Errorf("a row expiring %s authenticates %v, want %v", at, got, want)
		}
	}
}

// slowSwap delays the reads after the first, as a database under load
// does.
type slowSwap struct {
	src *swapSource
	n   atomic.Int32
}

func (s *slowSwap) Changes(ctx context.Context, since int64) (Changes, error) {
	if s.n.Add(1) > 1 {
		time.Sleep(300 * time.Millisecond)
	}
	return s.src.Changes(ctx, since)
}

// TestAppliedHeaderAfterRegression (N3, the review's probe): after the
// database's history went back, a write's version is at or below the
// replica's; X-Switchyard-Applied is true only once a sync that started
// after the write has made it this replica's, and then the key works.
func TestAppliedHeaderAfterRegression(t *testing.T) {
	ctx := context.Background()
	primary, standby := NewMemoryStore(nil), NewMemoryStore(nil)
	standby.SetInstallation(primary.Installation())
	for _, s := range []*MemoryStore{primary, standby} {
		if _, err := s.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		mustKey(t, primary, "acme", id) // primary at v4
	}
	src := &swapSource{}
	src.cur.Store(primary)
	r := newReplica(t, &slowSwap{src: src}, nil, time.Hour) // polls rarely: the write's Kick is what syncs
	src.cur.Store(standby)                                  // failover to v1
	admin := NewAdmin(AdminOptions{Store: standby, Config: func() *config.Config { return testConfig() }, Directory: r.h.Load, Syncer: r.s})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/tenants/acme/keys", strings.NewReader(`{"id":"fresh"}`))
	req.SetPathValue("id", "acme")
	admin.createKey(w, req)
	var k createdKey
	answer{status: w.Code, body: w.Body.String()}.json(t, &k)
	applied := w.Header().Get(HeaderApplied)
	if applied == "true" && !authenticates(r.h, k.Key) {
		t.Errorf("X-Switchyard-Applied: true, but the key does not authenticate on this replica yet")
	}
	if applied != "true" {
		t.Errorf("X-Switchyard-Applied %q: the regression reload (two 300ms reads) fits the second the write waits", applied)
	}
}

// TestWrongInstallationRefused (N5): a replica refuses data from a database
// whose installation id differs from the one it loaded at startup (a DSN
// or DNS mistake), on incremental reads and replacing reloads alike: it
// keeps its directory, logs at ERROR, counts
// syncs_total{result="wrong_installation"}, and lets its staleness grow,
// so max_staleness applies.
func TestWrongInstallationRefused(t *testing.T) {
	ctx := context.Background()
	mine := NewMemoryStore(nil)
	key := mustKey(t, mine, "acme", "k1")
	other := NewMemoryStore(nil) // another environment's database
	mustKey(t, other, "acme", "k1")
	foreign := mustKey(t, other, "beta", "k9")
	empty := NewMemoryStore(nil)
	src := &swapSource{}
	src.cur.Store(mine)
	m, _ := NewMetrics(prometheus.NewRegistry())
	logs := &strings.Builder{}
	var logMu sync.Mutex
	h := NewHolder(nil)
	var s *Syncer
	s = NewSyncer(SyncerOptions{Source: src, PollInterval: 20 * time.Millisecond, FullResync: 50 * time.Millisecond, Metrics: m,
		Logger: slog.New(slog.NewTextHandler(lockedStringWriter{&logMu, logs}, nil)),
		Publish: func(d *Data) {
			h.Store(Build(BuildOptions{Config: testConfig(), Data: d, LastSync: s.LastSync(), MaxStaleness: 2 * time.Second}))
		}})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, db := range []*MemoryStore{other, empty} {
		src.cur.Store(db)
		within(t, 2*time.Second, "refused syncs", func() bool {
			return testutil.ToFloat64(m.syncs.WithLabelValues(TriggerFull, resultWrongInstallation)) >= 1 &&
				testutil.ToFloat64(m.syncs.WithLabelValues(TriggerPoll, resultWrongInstallation)) >= 1
		})
		if !authenticates(h, key) || authenticates(h, foreign) {
			t.Errorf("after switching to another database, our key works %v and the foreign key works %v; want true, false", authenticates(h, key), authenticates(h, foreign))
		}
	}
	logMu.Lock()
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "another database") {
		t.Errorf("no ERROR line:\n%s", logs.String())
	}
	logMu.Unlock()
	// Staleness grows: max_staleness refuses the key.
	within(t, 5*time.Second, "staleness", func() bool { return !authenticates(h, key) })
	// Back on the right database, it recovers.
	src.cur.Store(mine)
	within(t, 2*time.Second, "recovery", func() bool { return authenticates(h, key) })
}

// TestControlPlaneStatus (N5): GET /admin/v1/control-plane shows the
// installation id, version and last sync, and only "enabled": false with
// the control plane off.
func TestControlPlaneStatus(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	var st statusObject
	e.do("GET", "/admin/v1/control-plane", "").json(t, &st)
	if !st.Enabled || !st.Writable || st.InstallationID != e.store.Installation() || st.Version != 1 || st.LastSyncAt == nil {
		t.Errorf("status %+v (store installation %s)", st, e.store.Installation())
	}
	off := newAdminEnv(t, true)
	a := off.do("GET", "/admin/v1/control-plane", "")
	if a.status != http.StatusOK || strings.TrimSpace(a.body) != `{"object":"control_plane","enabled":false,"version":0,"writable":false}` {
		t.Errorf("disabled: %d %s", a.status, a.body)
	}
}

// TestWritesRefusedOnWrongInstallation (N7): while the replica refuses its
// database as another installation, or before its full load, the admin
// API's writes answer 503 control_plane_unavailable without touching the
// database; reads still work, and writes resume once the replica syncs
// from its own database again.
func TestWritesRefusedOnWrongInstallation(t *testing.T) {
	ctx := context.Background()
	mine, other := NewMemoryStore(nil), NewMemoryStore(nil)
	mustKey(t, mine, "acme", "k1")
	if _, err := other.CreateTenant(ctx, Tenant{ID: "beta"}); err != nil {
		t.Fatal(err)
	}
	src := &swapSource{}
	src.cur.Store(mine)
	r := newReplica(t, src, nil, 20*time.Millisecond)
	// The admin API's store is the database the DSN now points at.
	var store atomic.Pointer[MemoryStore]
	store.Store(mine)
	admin := func() *Admin {
		return NewAdmin(AdminOptions{Store: store.Load(), Config: func() *config.Config { return testConfig() }, Directory: r.h.Load, Syncer: r.s})
	}
	post := func(path, body string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.SetPathValue("id", "acme")
		if strings.HasSuffix(path, "/keys") {
			admin().createKey(w, req)
		} else {
			admin().createTenant(w, req)
		}
		return w.Code, w.Body.String()
	}
	if code, body := post("/admin/v1/tenants", `{"id":"t1"}`); code != http.StatusCreated {
		t.Fatalf("a write on the right database: %d %s", code, body)
	}
	// A DSN mistake: reads and writes now reach another installation.
	src.cur.Store(other)
	store.Store(other)
	within(t, 2*time.Second, "the refusal", func() bool { return !r.s.Writable() })
	before, _ := other.Changes(ctx, 0)
	for _, c := range []struct{ path, body string }{
		{"/admin/v1/tenants", `{"id":"t2"}`}, {"/admin/v1/tenants/acme/keys", `{"id":"k2"}`},
	} {
		if code, body := post(c.path, c.body); code != http.StatusServiceUnavailable || !strings.Contains(body, `"code":"control_plane_unavailable"`) {
			t.Errorf("POST %s against a refused database: %d %s, want 503 control_plane_unavailable", c.path, code, body)
		}
	}
	if after, _ := other.Changes(ctx, 0); after.Version != before.Version {
		t.Errorf("a refused write reached the foreign database (version %d -> %d)", before.Version, after.Version)
	}
	var st statusObject
	w := httptest.NewRecorder()
	admin().status(w, httptest.NewRequest(http.MethodGet, "/admin/v1/control-plane", nil))
	answer{status: w.Code, body: w.Body.String()}.json(t, &st)
	if st.Writable {
		t.Errorf("status %+v, want writable false", st)
	}
	// Back on the right database, writes resume.
	src.cur.Store(mine)
	store.Store(mine)
	within(t, 2*time.Second, "recovery", r.s.Writable)
	if code, body := post("/admin/v1/tenants", `{"id":"t3"}`); code != http.StatusCreated {
		t.Errorf("a write after recovery: %d %s", code, body)
	}

	// Before its full load, a Syncer vouches for nothing.
	unstarted := NewSyncer(SyncerOptions{Source: mine, PollInterval: time.Hour})
	w = httptest.NewRecorder()
	NewAdmin(AdminOptions{Store: mine, Config: func() *config.Config { return testConfig() }, Syncer: unstarted}).
		createTenant(w, httptest.NewRequest(http.MethodPost, "/admin/v1/tenants", strings.NewReader(`{"id":"t4"}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("a write before the full load: %d, want 503", w.Code)
	}
}

// lockedStringWriter serializes writes to a strings.Builder.
type lockedStringWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w lockedStringWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// TestAppliedHeader (L8): every write says whether this replica had
// applied it before answering.
func TestAppliedHeader(t *testing.T) {
	e := newAdminEnv(t, false)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/admin/v1/tenants", `{"id":"acme"}`},
		{"PATCH", "/admin/v1/tenants/acme", `{"policy":"gold"}`},
		{"POST", "/admin/v1/tenants/acme/keys", `{"id":"k1"}`},
		{"PATCH", "/admin/v1/keys/k1", `{"tags":["x"]}`},
		{"POST", "/admin/v1/keys/k1/rotate", `{"grace":"1m"}`},
		{"DELETE", "/admin/v1/keys/k1", ""},
		{"DELETE", "/admin/v1/tenants/acme", ""},
	} {
		a := e.do(c.method, c.path, c.body)
		if a.status >= 300 || a.header.Get(HeaderApplied) != "true" {
			t.Errorf("%s %s: %d, %s %q", c.method, c.path, a.status, HeaderApplied, a.header.Get(HeaderApplied))
		}
	}
	// Without a syncer the change is not known to be applied.
	admin := NewAdmin(AdminOptions{Store: NewMemoryStore(nil), Config: func() *config.Config { return testConfig() }})
	w := httptest.NewRecorder()
	admin.createTenant(w, httptest.NewRequest(http.MethodPost, "/admin/v1/tenants", strings.NewReader(`{"id":"x"}`)))
	if w.Code != http.StatusCreated || w.Header().Get(HeaderApplied) != "false" {
		t.Errorf("without a syncer: %d %q", w.Code, w.Header().Get(HeaderApplied))
	}
}

// BenchmarkMiddleware measures authentication through the whole auth
// middleware, against the old key store and the directory (the review's
// probe of the Principal's growth: the allocation count is the same).
func BenchmarkMiddleware(b *testing.B) {
	key, hash := genKey(b)
	tenants := []config.Tenant{{ID: "a", Keys: []config.APIKey{{ID: "k", Hash: hash}}}}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	b.Logf("sizeof(auth.Principal) = %d", unsafe.Sizeof(auth.Principal{}))
	for name, a := range map[string]auth.Authenticator{
		"store":     auth.NewStore(tenants),
		"directory": NewHolder(Build(BuildOptions{Config: testConfig(tenants...)})),
	} {
		h := auth.Middleware(a, auth.Options{})(next)
		b.Run(name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+key)
			w := httptest.NewRecorder()
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(w, req)
			}
		})
	}
}

// fakeRow scans fixed values, as a pgx row would.
type fakeRow []any

func (r fakeRow) Scan(dest ...any) error {
	for i, d := range dest {
		switch p := d.(type) {
		case *string:
			*p = r[i].(string)
		case *[]string:
			*p = nil
		case *[]byte:
			*p = nil
		case **time.Time:
			*p, _ = r[i].(*time.Time)
		case *time.Time:
			*p = r[i].(time.Time)
		case *int64:
			*p = r[i].(int64)
		default:
			return errors.New("fakeRow: unexpected destination")
		}
	}
	return nil
}

// TestStoredZeroTimeExpired (third-round nit): a stored expiry of exactly
// 0001-01-01T00:00:00Z, Go's zero time, scans as expired, not as never;
// NULL stays never.
func TestStoredZeroTimeExpired(t *testing.T) {
	zero, now := time.Time{}, time.Now()
	for _, c := range []struct {
		name           string
		expires, grace *time.Time
		wantExpired    bool
	}{
		{"null", nil, nil, false},
		{"zero expires_at", &zero, nil, true},
		{"zero grace_until", nil, &zero, true},
	} {
		k, err := scanKey(fakeRow{"k1", "acme", "sha256:x", "", nil, "", nil, c.expires, c.grace, now, now, (*time.Time)(nil), int64(1)})
		if err != nil {
			t.Fatal(err)
		}
		if got := k.Expired(now); got != c.wantExpired {
			t.Errorf("%s: expired %v, want %v (expiry %v)", c.name, got, c.wantExpired, k.Expiry())
		}
		if c.wantExpired && expiryNanos(k.Expiry()) != 1 {
			t.Errorf("%s: the directory's expiry %d, want 1 (expired)", c.name, expiryNanos(k.Expiry()))
		}
	}
}
