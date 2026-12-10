package controlplane

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/auth"
	"switchyard/internal/budget"
	"switchyard/internal/config"
)

// genKey returns a new key and its hash.
func genKey(t testing.TB) (key, hash string) {
	t.Helper()
	key, hash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, hash
}

// price parses a decimal.
func price(t testing.TB, s string) config.Price {
	t.Helper()
	p, err := config.ParsePrice(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// testConfig is a configuration with one policy, the profiles cheap and
// best, and the given tenants.
// testConfigPolicy reports whether testConfig defines the policy id, for
// Store.SetConfigPolicies.
func testConfigPolicy(id string) bool { return id == "gold" }

func testConfig(tenants ...config.Tenant) *config.Config {
	return &config.Config{
		Tenants:  tenants,
		Policies: []config.Policy{{ID: "gold"}},
		Routing:  config.Routing{Profiles: map[string]config.Profile{"cheap": {}, "best": {}}},
	}
}

// fixedClock is a settable clock.
type fixedClock struct{ t atomic.Int64 }

func newClock(t time.Time) *fixedClock {
	c := &fixedClock{}
	c.set(t)
	return c
}
func (c *fixedClock) set(t time.Time)     { c.t.Store(t.UnixNano()) }
func (c *fixedClock) now() time.Time      { return time.Unix(0, c.t.Load()) }
func (c *fixedClock) add(d time.Duration) { c.t.Add(int64(d)) }

// data builds a Data of tenants and keys at version 1.
func data(tenants []Tenant, keys []Key) *Data {
	d := &Data{Version: 1, Tenants: map[string]*Tenant{}, Keys: map[string]*Key{}}
	for i := range tenants {
		d.Tenants[tenants[i].ID] = &tenants[i]
	}
	for i := range keys {
		d.Keys[keys[i].ID] = &keys[i]
	}
	return d
}

// TestDirectoryConfigParity: for the configuration's keys a directory
// gives exactly the Principal auth.NewStore gives, with or without
// database data, and refuses what the store refuses.
func TestDirectoryConfigParity(t *testing.T) {
	k1, h1 := genKey(t)
	k2, h2 := genKey(t)
	k3, h3 := genKey(t)
	lim := &config.RateLimit{RequestsPerMinute: 5, Burst: 1}
	cfg := testConfig(
		config.Tenant{ID: "acme", Policy: "gold", RateLimit: config.RateLimit{RequestsPerMinute: 60, Burst: 10},
			Budgets: []config.Budget{
				{Scope: "tenant", Window: "month", LimitUSD: price(t, "100"), OnExhausted: "block"},
				{Scope: "key", Window: "day", LimitUSD: price(t, "1"), OnExhausted: "notify"},
			},
			Keys: []config.APIKey{{ID: "k1", Hash: h1, Tags: []string{"prod"}}, {ID: "k2", Hash: h2, Policy: "gold", RateLimit: lim}}},
		config.Tenant{ID: "beta", Keys: []config.APIKey{{ID: "k3", Hash: h3}}},
	)
	store := auth.NewStore(cfg.Tenants)
	_, dbHash := genKey(t)
	for _, d := range []*Data{nil, data([]Tenant{{ID: "db"}}, []Key{{ID: "dbk", TenantID: "db", Hash: dbHash}})} {
		dir := Build(BuildOptions{Config: cfg, Data: d})
		for _, key := range []string{k1, k2, k3, "sy_unknown", "not-a-key", strings.Repeat("sy_", 100)} {
			want, wantOK := store.Authenticate(key)
			got, ok := dir.Authenticate(key)
			if ok != wantOK || !cmp.Equal(got, want) {
				t.Errorf("Authenticate: %+v, %v; the store gives %+v, %v", got, ok, want, wantOK)
			}
		}
		if p, ok := dir.Caller("acme", "k2"); !ok || p.KeyID != "k2" || p.RateLimit != *lim || len(p.Budgets) != 2 {
			t.Errorf("Caller(acme, k2) = %+v, %v", p, ok)
		}
		if _, ok := dir.Caller("beta", "k1"); ok {
			t.Error("Caller found k1 under the wrong tenant")
		}
		if tn, db, ok := dir.Tenant("acme"); !ok || db || len(tn.Keys) != 2 {
			t.Errorf("Tenant(acme) = %+v, %v, %v", tn, db, ok)
		}
	}
	// A configuration built by hand may have keys without a valid hash:
	// they never authenticate, but Caller knows them, as the gateway's
	// tests expect.
	dir := Build(BuildOptions{Config: testConfig(config.Tenant{ID: "t1", Keys: []config.APIKey{{ID: "k1"}}})})
	if _, ok := dir.Caller("t1", "k1"); !ok || dir.Len() != 0 {
		t.Errorf("a key without a hash: Caller %v, Len %d", ok, dir.Len())
	}
}

// TestDirectoryDatabase: database tenants and keys authenticate with the
// database as their source, their tenant's settings, their own overrides
// and their budget scopes; deleted entries are not in Data.
func TestDirectoryDatabase(t *testing.T) {
	k1, h1 := genKey(t)
	k2, h2 := genKey(t)
	_, hc := genKey(t)
	cfg := testConfig(config.Tenant{ID: "cfg", Budgets: []config.Budget{{Scope: "tenant", Window: "day", LimitUSD: price(t, "5"), OnExhausted: "block"}},
		Keys: []config.APIKey{{ID: "ck", Hash: hc}}})
	lim := &config.RateLimit{RequestsPerMinute: 7, Burst: 2}
	d := data(
		[]Tenant{{ID: "acme", Policy: "gold", RateLimit: config.RateLimit{RequestsPerMinute: 60, Burst: 10},
			Budgets: []config.Budget{
				{Scope: "tenant", Window: "month", LimitUSD: price(t, "100"), OnExhausted: "block", SoftAt: 0.5, SoftProfile: "cheap"},
				{Scope: "key", Window: "day", LimitUSD: price(t, "1"), OnExhausted: "block"},
			}}},
		[]Key{{ID: "a1", TenantID: "acme", Hash: h1, Tags: []string{"eu"}}, {ID: "a2", TenantID: "acme", Hash: h2, Policy: "gold", RateLimit: lim}},
	)
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	dir := Build(BuildOptions{Config: cfg, Data: d, Metrics: m})
	p1, ok := dir.Authenticate(k1)
	want := config.Tenant{ID: "acme", Policy: "gold", RateLimit: d.Tenants["acme"].RateLimit, Budgets: d.Tenants["acme"].Budgets,
		Keys: []config.APIKey{{ID: "a1", Hash: h1, Tags: []string{"eu"}}}}
	if !ok || p1.Source != auth.SourceDatabase || p1.TenantID != "acme" || p1.KeyID != "a1" || !cmp.Equal(*p1.Tenant, want) ||
		p1.RateLimit != d.Tenants["acme"].RateLimit || !cmp.Equal(p1.Tags, []string{"eu"}) {
		t.Errorf("a1: %+v, %v (tenant %+v)", p1, ok, p1.Tenant)
	}
	if !cmp.Equal(p1.Budgets, budget.ScopesFor(*p1.Tenant, "a1")) {
		t.Errorf("a1 budgets %+v", p1.Budgets)
	}
	p2, ok := dir.Authenticate(k2)
	if !ok || p2.RateLimit != *lim || p2.Tenant.Keys[0].Policy != "gold" {
		t.Errorf("a2: %+v, %v", p2, ok)
	}
	var names []string
	for _, s := range dir.BudgetScopes() {
		names = append(names, s.Name)
	}
	// The gauge covers the configuration's budgets only.
	if want := []string{"cfg/day"}; !cmp.Equal(names, want) {
		t.Errorf("BudgetScopes = %v, want %v", names, want)
	}
	if tn, db, ok := dir.Tenant("acme"); !ok || !db || tn.Policy != "gold" || len(tn.Keys) != 0 {
		t.Errorf("Tenant(acme) = %+v, %v, %v", tn, db, ok)
	}
	if dir.Version() != 1 || dir.Len() != 3 {
		t.Errorf("Version %d, Len %d", dir.Version(), dir.Len())
	}
	for labels, want := range map[[2]string]float64{
		{"config", "tenants"}: 1, {"config", "keys"}: 1, {"database", "tenants"}: 1, {"database", "keys"}: 2,
	} {
		if got := testutil.ToFloat64(m.principals.WithLabelValues(labels[0], labels[1])); got != want {
			t.Errorf("principals%v = %v, want %v", labels, got, want)
		}
	}
	if got := testutil.ToFloat64(m.version); got != 1 {
		t.Errorf("version gauge %v", got)
	}
}

// TestDirectorySkips: the configuration wins collisions, and dangling
// references fail closed; each skip is logged and counted once, until it
// stops.
func TestDirectorySkips(t *testing.T) {
	kc, hc := genKey(t)
	cfg := testConfig(config.Tenant{ID: "cfg", Keys: []config.APIKey{{ID: "ck", Hash: hc}}})
	keys := map[string]string{}
	var rows []Key
	add := func(id, tenant, policy string, hash string) {
		k, h := genKey(t)
		if hash != "" {
			h, k = hash, kc
		}
		keys[id] = k
		rows = append(rows, Key{ID: id, TenantID: tenant, Hash: h, Policy: policy})
	}
	add("ok", "acme", "", "")
	add("ck", "acme", "", "")             // a config key's id
	add("same-hash", "acme", "", hc)      // a config key's hash
	add("dangling", "acme", "silver", "") // an unknown policy
	add("of-cfg", "cfg", "", "")          // under the colliding tenant
	add("of-bad", "bad", "", "")          // under a tenant with a dangling policy
	add("of-soft", "soft", "", "")        // under a tenant with a dangling soft profile
	tenants := []Tenant{
		{ID: "acme"}, {ID: "cfg"}, {ID: "bad", Policy: "silver"},
		{ID: "soft", Budgets: []config.Budget{{Scope: "tenant", Window: "day", LimitUSD: price(t, "1"), SoftAt: 0.5, SoftProfile: "nope"}}},
	}
	reg := prometheus.NewRegistry()
	m, _ := NewMetrics(reg)
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	dir := Build(BuildOptions{Config: cfg, Data: data(tenants, rows), Metrics: m, Logger: log})
	for id, want := range map[string]bool{"ok": true, "ck": false, "same-hash": false, "dangling": false, "of-cfg": false, "of-bad": false, "of-soft": false} {
		p, ok := dir.Authenticate(keys[id])
		if id == "same-hash" {
			// The key with the config key's hash authenticates as the
			// config key.
			if !ok || p.Source != auth.SourceConfig || p.KeyID != "ck" {
				t.Errorf("same-hash: %+v, %v; want the config key", p, ok)
			}
			continue
		}
		if ok != want {
			t.Errorf("%s: authenticated %v, want %v", id, ok, want)
		}
	}
	for _, c := range []struct{ kind, id, reason string }{
		{"tenant", "cfg", ReasonIDCollision}, {"tenant", "bad", ReasonDanglingPolicy}, {"tenant", "soft", ReasonDanglingProfile},
		{"key", "ck", ReasonIDCollision}, {"key", "same-hash", ReasonHashCollision}, {"key", "dangling", ReasonDanglingPolicy},
		{"key", "ok", ""}, {"tenant", "acme", ""},
	} {
		if got := dir.Skipped(c.kind, c.id); got != c.reason {
			t.Errorf("Skipped(%s %s) = %q, want %q", c.kind, c.id, got, c.reason)
		}
	}
	counts := func() map[string]float64 {
		out := map[string]float64{}
		for _, r := range []string{ReasonIDCollision, ReasonHashCollision, ReasonDanglingPolicy, ReasonDanglingProfile} {
			out[r] = testutil.ToFloat64(m.skipped.WithLabelValues(r))
		}
		return out
	}
	if got, want := counts(), map[string]float64{ReasonIDCollision: 2, ReasonHashCollision: 1, ReasonDanglingPolicy: 2, ReasonDanglingProfile: 1}; !cmp.Equal(got, want) {
		t.Errorf("skipped = %v, want %v", got, want)
	}
	if n := strings.Count(logs.String(), "is skipped"); n != 6 {
		t.Errorf("%d skip lines, want 6:\n%s", n, logs.String())
	}
	// The next build skips the same entries without counting or logging
	// them again; once the policy exists, the dangling key is back, and a
	// later skip counts again.
	logs.Reset()
	dir = Build(BuildOptions{Config: cfg, Data: data(tenants, rows), Metrics: m, Logger: log, Previous: dir})
	if logs.Len() != 0 || counts()[ReasonIDCollision] != 2 {
		t.Errorf("a rebuild logged or counted again: %v\n%s", counts(), logs.String())
	}
	fixed := testConfig(cfg.Tenants...)
	fixed.Policies = append(fixed.Policies, config.Policy{ID: "silver"})
	dir = Build(BuildOptions{Config: fixed, Data: data(tenants, rows), Metrics: m, Logger: log, Previous: dir})
	if _, ok := dir.Authenticate(keys["dangling"]); !ok {
		t.Error("the key is still refused once its policy exists")
	}
	Build(BuildOptions{Config: cfg, Data: data(tenants, rows), Metrics: m, Logger: log, Previous: dir})
	if got := counts()[ReasonDanglingPolicy]; got != 4 {
		t.Errorf("dangling_policy = %v after the policy went away again, want 4", got)
	}
}

// TestDirectoryExpiry: a database key stops authenticating at its expiry.
func TestDirectoryExpiry(t *testing.T) {
	key, hash := genKey(t)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clk := newClock(start)
	d := data([]Tenant{{ID: "acme"}}, []Key{{ID: "k", TenantID: "acme", Hash: hash, ExpiresAt: start.Add(time.Hour)}})
	dir := Build(BuildOptions{Config: testConfig(), Data: d, Now: clk.now})
	for _, c := range []struct {
		at   time.Duration
		want bool
	}{{0, true}, {time.Hour - time.Nanosecond, true}, {time.Hour, false}, {2 * time.Hour, false}} {
		clk.set(start.Add(c.at))
		if _, ok := dir.Authenticate(key); ok != c.want {
			t.Errorf("at +%s: authenticated %v, want %v", c.at, ok, c.want)
		}
	}
}

// TestDirectoryStaleness: with max_staleness, database keys are refused
// once the last sync is older than that, and counted; the configuration's
// keys keep working.
func TestDirectoryStaleness(t *testing.T) {
	ck, ch := genKey(t)
	dk, dh := genKey(t)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clk := newClock(start)
	var last atomic.Int64
	last.Store(start.UnixNano())
	m, _ := NewMetrics(prometheus.NewRegistry())
	cfg := testConfig(config.Tenant{ID: "cfg", Keys: []config.APIKey{{ID: "ck", Hash: ch}}})
	d := data([]Tenant{{ID: "acme"}}, []Key{{ID: "dk", TenantID: "acme", Hash: dh}})
	for _, c := range []struct {
		name     string
		maxStale time.Duration
		age      time.Duration
		wantDB   bool
	}{
		{"off", 0, time.Hour, true},
		{"fresh", 30 * time.Second, 30 * time.Second, true},
		{"stale", 30 * time.Second, 30*time.Second + time.Millisecond, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := Build(BuildOptions{Config: cfg, Data: d, LastSync: &last, MaxStaleness: c.maxStale, Now: clk.now, Metrics: m})
			clk.set(start.Add(c.age))
			before := testutil.ToFloat64(m.stale)
			if _, ok := dir.Authenticate(dk); ok != c.wantDB {
				t.Errorf("database key: %v, want %v", ok, c.wantDB)
			}
			if _, ok := dir.Authenticate(ck); !ok {
				t.Error("the config key is refused")
			}
			if got := testutil.ToFloat64(m.stale) - before; got != map[bool]float64{true: 0, false: 1}[c.wantDB] {
				t.Errorf("stale rejections +%v", got)
			}
			// A sync makes it fresh again.
			last.Store(clk.now().UnixNano())
			if _, ok := dir.Authenticate(dk); !ok {
				t.Error("the database key is refused after a sync")
			}
			last.Store(start.UnixNano())
		})
	}
	// Without a syncer (control plane off), max_staleness has no effect.
	dir := Build(BuildOptions{Config: cfg, Data: d, MaxStaleness: time.Second, Now: clk.now})
	clk.set(start.Add(time.Hour))
	if _, ok := dir.Authenticate(dk); !ok {
		t.Error("refused without a sync time")
	}
}

// TestHolder: a Holder authenticates against the directory in force.
func TestHolder(t *testing.T) {
	key, hash := genKey(t)
	h := NewHolder(Build(BuildOptions{Config: testConfig()}))
	if _, ok := h.Authenticate(key); ok {
		t.Fatal("authenticated an unknown key")
	}
	h.Store(Build(BuildOptions{Config: testConfig(), Data: data([]Tenant{{ID: "a"}}, []Key{{ID: "k", TenantID: "a", Hash: hash}})}))
	if p, ok := h.Authenticate(key); !ok || p.KeyID != "k" || h.Load().Len() != 1 {
		t.Errorf("after Store: %+v, %v", p, ok)
	}
	var nilDir *Directory
	if _, ok := nilDir.Authenticate(key); ok || nilDir.Len() != 0 || nilDir.BudgetScopes() != nil {
		t.Error("a nil directory authenticates")
	}
}

// bigData returns n database keys over n/100 tenants with a key budget,
// and one of the keys.
func bigData(t testing.TB, n int) (*Data, string) {
	t.Helper()
	d := &Data{Version: int64(n), Tenants: map[string]*Tenant{}, Keys: make(map[string]*Key, n)}
	var some string
	for i := range n {
		tid := fmt.Sprintf("t%05d", i/100)
		if d.Tenants[tid] == nil {
			d.Tenants[tid] = &Tenant{ID: tid, Budgets: []config.Budget{{Scope: "key", Window: "day", LimitUSD: price(t, "1"), OnExhausted: "block"}}}
		}
		key, hash := genKey(t)
		if i == n/2 {
			some = key
		}
		id := fmt.Sprintf("k%06d", i)
		d.Keys[id] = &Key{ID: id, TenantID: tid, Hash: hash, Tags: []string{"prod"}}
	}
	return d, some
}

// BenchmarkAuthenticate measures authentication against a directory, for
// a config key and a database key with an expiry and max_staleness, both
// among 1,000 keys: the auth package's BenchmarkAuthenticate is the
// baseline.
func BenchmarkAuthenticate(b *testing.B) {
	ck, ch := genKey(b)
	tenants := []config.Tenant{{ID: "a", Keys: []config.APIKey{{ID: "k", Hash: ch}}}}
	for i := range 1000 {
		_, h := genKey(b)
		tenants[0].Keys = append(tenants[0].Keys, config.APIKey{ID: fmt.Sprintf("x%d", i), Hash: h})
	}
	d, dk := bigData(b, 1000)
	for _, k := range d.Keys {
		k.ExpiresAt = time.Now().Add(time.Hour)
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	dir := Build(BuildOptions{Config: testConfig(tenants...), Data: d, LastSync: &last, MaxStaleness: time.Hour})
	for name, key := range map[string]string{"config": ck, "database": dk} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := dir.Authenticate(key); !ok {
					b.Fatal("Authenticate failed")
				}
			}
		})
	}
}

// BenchmarkBuild100k measures building a directory of 100,000 database
// keys, the work of each sync that changes something.
func BenchmarkBuild100k(b *testing.B) {
	d, _ := bigData(b, 100_000)
	cfg := testConfig()
	b.ReportAllocs()
	for b.Loop() {
		Build(BuildOptions{Config: cfg, Data: d})
	}
}
