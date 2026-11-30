//go:build integration

package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/config"
)

// These tests need a real Postgres, at SWITCHYARD_TEST_POSTGRES_DSN in URL
// form (make test-integration starts one). Each test works in a schema of
// its own. Notifications are per database, not per schema, so a replica
// may be woken by another test's writes: that costs it a sync, nothing
// more.

const dsnEnv = "SWITCHYARD_TEST_POSTGRES_DSN"

// schemaDSN returns a DSN whose search_path is a new schema, dropped when
// the test ends.
func schemaDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv(dsnEnv)
	if base == "" {
		t.Skip(dsnEnv + " is not set; run make test-integration")
	}
	ctx := context.Background()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	schema := "sy_cp_it_" + hex.EncodeToString(b[:])
	root, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(root.Close)
	if _, err := root.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := root.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Errorf("drop schema: %v", err)
		}
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s must be a URL", dsnEnv)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// withHost returns dsn pointed at addr.
func withHost(t *testing.T, dsn, addr string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = addr
	return u.String()
}

// openStore opens a PostgresStore on dsn, closed when the test ends.
func openStore(t *testing.T, dsn string) *PostgresStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := NewPostgresStore(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPostgresStore: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPostgresStoreContract(t *testing.T) {
	t.Parallel()
	storeContract(t, openStore(t, schemaDSN(t)))
}

// TestPostgresPagingByteOrder: paging follows Go's byte order on a
// database whose default collation is linguistic (the test database's is
// en_US.utf8, the postgres image's default), because migration 0005 makes
// the id columns COLLATE "C"; the admin API's paged listing through the
// Postgres store sees every entry.
func TestPostgresPagingByteOrder(t *testing.T) {
	t.Parallel()
	dsn := schemaDSN(t)
	s := openStore(t, dsn)
	var collate string
	if err := s.pool.QueryRow(context.Background(), "SELECT datcollate FROM pg_database WHERE datname = current_database()").Scan(&collate); err != nil {
		t.Fatal(err)
	}
	var linguistic bool
	if err := s.pool.QueryRow(context.Background(), "SELECT 'ab'::text < 'a_c'::text").Scan(&linguistic); err != nil {
		t.Fatal(err)
	}
	t.Logf("database collation %s; 'ab' < 'a_c' in it: %v (Go: false)", collate, linguistic)
	rows, err := s.pool.Query(context.Background(), `SELECT table_name || '.' || column_name || '=' || coalesce(collation_name, '')
FROM information_schema.columns WHERE table_schema = current_schema() AND table_name IN ('cp_tenants', 'cp_keys') AND column_name IN ('id', 'tenant_id')`)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(cols)
	if want := []string{"cp_keys.id=C", "cp_keys.tenant_id=C", "cp_tenants.id=C"}; !slices.Equal(cols, want) {
		t.Errorf("id columns %v, want %v", cols, want)
	}
	pagingContract(t, s)

	// A linguistic collation, named explicitly whatever the test
	// database's default, orders these ids differently from Go: the
	// paging above would skip entries without COLLATE "C".
	ids := []string{"ab", "a_c", "a-b", "a_b", "a0"}
	ling := ""
	for _, coll := range []string{"und-x-icu", "en_US.utf8", "en_US"} {
		var ordered []string
		err := s.pool.QueryRow(context.Background(),
			`SELECT array_agg(x ORDER BY x COLLATE "`+coll+`") FROM unnest($1::text[]) x`, ids).Scan(&ordered)
		if err == nil {
			ling = coll
			if slices.Equal(ordered, slices.Sorted(slices.Values(ids))) {
				t.Errorf("collation %s orders %v as Go does; the test ids do not tell the orders apart", coll, ordered)
			}
			t.Logf("collation %s orders the ids %v; Go and the store: %v", coll, ordered, slices.Sorted(slices.Values(ids)))
			break
		}
	}
	if ling == "" {
		t.Log("no linguistic collation (und-x-icu, en_US) in this database; the column collation check above still guards the fix")
	}

	// Through the admin API, page by page, with valid ids (lower case) in
	// a schema of their own.
	s2 := openStore(t, schemaDSN(t))
	valid := []string{"ab", "a_c", "a-b", "a", "a_", "t_0a", "t-0b", "b", "a_b", "a0"}
	for _, id := range valid {
		if _, err := s2.CreateTenant(context.Background(), Tenant{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	admin := NewAdmin(AdminOptions{Store: s2, Config: func() *config.Config { return testConfig() }, Now: time.Now})
	var seen []string
	after := ""
	for range 20 {
		w := httptest.NewRecorder()
		admin.listTenants(w, httptest.NewRequest(http.MethodGet, "/admin/v1/tenants?limit=1&after="+url.QueryEscape(after), nil))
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
	if !slices.Equal(seen, slices.Sorted(slices.Values(valid))) {
		t.Errorf("paged through the admin API: %v", seen)
	}
}

// TestPostgresStoreRejectsBadDSN: a DSN that does not parse is an error
// that does not echo it.
func TestPostgresStoreRejectsBadDSN(t *testing.T) {
	_, err := NewPostgresStore(context.Background(), "postgres://user:s3cret@[::1")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err = %v", err)
	}
}

// TestPostgresTwoReplicas: two replicas, each with its own store and
// LISTEN connection on one database. A key created through A
// authenticates on B, and a revoked or expired one is refused on B, within
// a second, by notification; a replica without LISTEN gets every change
// within its poll interval.
func TestPostgresTwoReplicas(t *testing.T) {
	t.Parallel()
	dsn := schemaDSN(t)
	storeA, storeB, storeC := openStore(t, dsn), openStore(t, dsn), openStore(t, dsn)
	a := newReplica(t, storeA, storeA, time.Hour)
	b := newReplica(t, storeB, storeB, time.Hour)
	const poll = 300 * time.Millisecond
	c := newReplica(t, storeC, nil, poll) // LISTEN disabled: polling only
	// LISTEN connects in the background; its first ready wakes a sync.
	within(t, 5*time.Second, "B listening", func() bool {
		return testutil.ToFloat64(b.m.syncs.WithLabelValues(TriggerNotify, resultOK)) >= 1
	})

	ctx := context.Background()
	// after waits, from start, until cond holds, and returns how long that
	// took; a generous limit separates "slow" from "never".
	after := func(start time.Time, what string, cond func() bool) time.Duration {
		within(t, 10*time.Second, what, cond)
		return time.Since(start)
	}
	inRounds(t, func(n int) (bool, string) {
		id, id2 := fmt.Sprintf("k1-%d", n), fmt.Sprintf("k2-%d", n)
		start := time.Now()
		key := mustKey(t, storeA, "acme", id)
		createB := after(start, "the new key on B", func() bool { return authenticates(b.h, key) })
		createC := after(start, "the new key on C", func() bool { return authenticates(c.h, key) })

		start = time.Now()
		if _, err := storeA.RevokeKey(ctx, id, 0); err != nil {
			t.Fatal(err)
		}
		revokeB := after(start, "the revocation on B", func() bool { return !authenticates(b.h, key) })
		revokeC := after(start, "the revocation on C", func() bool { return !authenticates(c.h, key) })
		within(t, 10*time.Second, "the revocation on A", func() bool { return !authenticates(a.h, key) })

		// Expiry set through the database: refused once the time has
		// passed, on every replica.
		k2 := mustKey(t, storeA, "acme", id2)
		within(t, 10*time.Second, "k2 on B and C", func() bool { return authenticates(b.h, k2) && authenticates(c.h, k2) })
		start = time.Now()
		if _, err := storeA.UpdateKey(ctx, id2, 0, func(k *Key) error { k.ExpiresAt = time.Now().Add(-time.Second); return nil }); err != nil {
			t.Fatal(err)
		}
		expireB := after(start, "the expiry on B", func() bool { return !authenticates(b.h, k2) })
		expireC := after(start, "the expiry on C", func() bool { return !authenticates(c.h, k2) })
		ok := max(createB, revokeB, expireB) <= time.Second && max(createC, revokeC, expireC) <= 2*poll
		return ok, fmt.Sprintf("notify (B, bound 1s): create %s, revoke %s, expire %s; poll every %s (C, bound %s): create %s, revoke %s, expire %s",
			createB, revokeB, expireB, poll, 2*poll, createC, revokeC, expireC)
	})
}

// TestPostgresConcurrentWriters: many concurrent writers through two
// stores never make a replica miss a change: versions are assigned in
// commit order, so an incremental sync cannot skip one.
func TestPostgresConcurrentWriters(t *testing.T) {
	t.Parallel()
	dsn := schemaDSN(t)
	s1, s2, s3 := openStore(t, dsn), openStore(t, dsn), openStore(t, dsn)
	if _, err := s1.CreateTenant(context.Background(), Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	r := newReplica(t, s3, s3, 50*time.Millisecond)
	const writers, perWriter = 8, 25
	var keys sync.Map
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			s := s1
			if w%2 == 1 {
				s = s2
			}
			for i := range perWriter {
				key, hash := genKey(t)
				id := fmt.Sprintf("w%d-%d", w, i)
				if _, err := s.CreateKey(context.Background(), Key{ID: id, TenantID: "acme", Hash: hash}); err != nil {
					t.Error(err)
					return
				}
				keys.Store(id, key)
			}
		})
	}
	wg.Wait()
	within(t, 5*time.Second, "every key", func() bool { return r.h.Load().Len() == writers*perWriter })
	keys.Range(func(id, key any) bool {
		if !authenticates(r.h, key.(string)) {
			t.Errorf("%s does not authenticate", id)
		}
		return true
	})
}

// proxy forwards TCP connections to a target until it is taken down, which
// closes every connection and refuses new ones until it is brought up.
type proxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	down  bool
	conns map[net.Conn]bool
	wg    sync.WaitGroup
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, target: target, conns: map[net.Conn]bool{}}
	p.wg.Go(p.serve)
	t.Cleanup(func() {
		_ = ln.Close()
		p.setDown(true)
		p.wg.Wait()
	})
	return p
}

func (p *proxy) addr() string { return p.ln.Addr().String() }

func (p *proxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		down := p.down
		p.mu.Unlock()
		if down {
			_ = c.Close()
			continue
		}
		up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.conns[c], p.conns[up] = true, true
		p.mu.Unlock()
		pipe := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
			p.mu.Lock()
			delete(p.conns, dst)
			delete(p.conns, src)
			p.mu.Unlock()
		}
		p.wg.Go(func() { pipe(up, c) })
		p.wg.Go(func() { pipe(c, up) })
	}
}

func (p *proxy) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for c := range p.conns {
			_ = c.Close()
		}
	}
}

// TestPostgresSyncOutage: while its database is unreachable, a replica keeps
// its directory (keys keep working), its metrics show the failed syncs
// and the age of the last good one, and with max_staleness its database
// keys are refused once that age passes it, while the configuration's
// keys keep working; once the database is back, it syncs and serves them
// again.
func TestPostgresSyncOutage(t *testing.T) {
	t.Parallel()
	dsn := schemaDSN(t)
	writer := openStore(t, dsn)
	key := mustKey(t, writer, "acme", "k1")
	u, _ := url.Parse(dsn)
	p := newProxy(t, u.Host)
	viaProxy := openStore(t, withHost(t, dsn, p.addr()))

	cfgKey, cfgHash := genKey(t)
	const maxStale = 2 * time.Second
	r := newReplica(t, viaProxy, viaProxy, 200*time.Millisecond)
	r.mu.Lock()
	r.cfg.Config = testConfig(config.Tenant{ID: "cfg", Keys: []config.APIKey{{ID: "ck", Hash: cfgHash}}})
	r.cfg.MaxStaleness = maxStale
	r.cfg.Data, r.cfg.LastSync = r.s.Data(), r.s.LastSync()
	r.h.Store(Build(r.cfg))
	r.mu.Unlock()
	if !authenticates(r.h, key) || !authenticates(r.h, cfgKey) {
		t.Fatal("keys refused before the outage")
	}

	p.setDown(true)
	down := time.Now()
	within(t, 5*time.Second, "failed polls", func() bool {
		return testutil.ToFloat64(r.m.syncs.WithLabelValues(TriggerPoll, resultError)) >= 2
	})
	lastOK := testutil.ToFloat64(r.m.lastSync)
	if time.Since(down) < maxStale && !authenticates(r.h, key) {
		t.Error("the database key was refused before max_staleness passed")
	}
	within(t, maxStale+2*time.Second, "staleness", func() bool { return !authenticates(r.h, key) })
	t.Logf("the database key was refused %s after the outage began (max_staleness %s)", time.Since(down).Round(time.Millisecond), maxStale)
	if !authenticates(r.h, cfgKey) {
		t.Error("the config key is refused during the outage")
	}
	if testutil.ToFloat64(r.m.stale) == 0 {
		t.Error("stale rejections are not counted")
	}
	if age := time.Since(time.Unix(0, int64(lastOK*1e9))); age < maxStale {
		t.Errorf("last sync timestamp is %s old, want older than max_staleness", age)
	}

	// A change made during the outage arrives once it ends.
	k2 := mustKey(t, writer, "acme", "k2")
	p.setDown(false)
	within(t, 10*time.Second, "recovery", func() bool { return authenticates(r.h, key) && authenticates(r.h, k2) })
	if !strings.Contains(r.log(), "sync recovered") {
		t.Errorf("no recovery logged:\n%s", r.log())
	}
}

// TestPostgresSyncOutageWithoutStaleness: without max_staleness, a replica
// serves its last directory for the whole outage.
func TestPostgresSyncOutageWithoutStaleness(t *testing.T) {
	t.Parallel()
	dsn := schemaDSN(t)
	writer := openStore(t, dsn)
	key := mustKey(t, writer, "acme", "k1")
	u, _ := url.Parse(dsn)
	p := newProxy(t, u.Host)
	viaProxy := openStore(t, withHost(t, dsn, p.addr()))
	r := newReplica(t, viaProxy, viaProxy, 100*time.Millisecond)
	p.setDown(true)
	within(t, 5*time.Second, "failed polls", func() bool {
		return testutil.ToFloat64(r.m.syncs.WithLabelValues(TriggerPoll, resultError)) >= 5
	})
	if !authenticates(r.h, key) {
		t.Error("the database key was refused during the outage")
	}
	p.setDown(false)
}

// TestPostgresSync100k measures a full load and directory build of
// 100,000 keys, and an incremental sync of one change on top of them:
// each must stay within its documented bound (DESIGN §17.2), checked in up
// to five rounds, the first passing round counting.
func TestPostgresSync100k(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	dsn := schemaDSN(t)
	s := openStore(t, dsn)
	ctx := context.Background()
	const n = 100_000
	const tenants = 1000
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var v int64
	if err := pool.QueryRow(ctx, "SELECT nextval('cp_version')").Scan(&v); err != nil {
		t.Fatal(err)
	}
	trows := make([][]any, tenants)
	for i := range tenants {
		trows[i] = []any{fmt.Sprintf("t%04d", i), []byte(`{"requests_per_minute":600,"burst":100,"max_concurrent_streams":0}`),
			[]byte(`[{"scope":"key","window":"day","limit_usd":"5","on_exhausted":"block"}]`), v}
	}
	if _, err := pool.CopyFrom(ctx, pgx.Identifier{"cp_tenants"}, []string{"id", "rate_limit", "budgets", "version"}, pgx.CopyFromRows(trows)); err != nil {
		t.Fatal(err)
	}
	krows := make([][]any, n)
	for i := range n {
		_, h := genKey(t)
		krows[i] = []any{fmt.Sprintf("k%06d", i), fmt.Sprintf("t%04d", i%tenants), h, []string{"prod"}, v}
	}
	if _, err := pool.CopyFrom(ctx, pgx.Identifier{"cp_keys"}, []string{"id", "tenant_id", "hash", "tags", "version"}, pgx.CopyFromRows(krows)); err != nil {
		t.Fatal(err)
	}

	const (
		fullBound = 5 * time.Second
		incBound  = 1 * time.Second
	)
	cfg := testConfig()
	for round := 1; ; round++ {
		var holder *Holder
		m, _ := NewMetrics(prometheus.NewRegistry())
		var builds atomic.Int64
		var last atomic.Int64
		var syncer *Syncer
		syncer = NewSyncer(SyncerOptions{Source: s, PollInterval: time.Hour, Metrics: m, Publish: func(d *Data) {
			start := time.Now()
			dir := Build(BuildOptions{Config: cfg, Data: d, LastSync: syncer.LastSync()})
			last.Store(int64(time.Since(start)))
			builds.Add(1)
			if holder == nil {
				holder = NewHolder(dir)
			} else {
				holder.Store(dir)
			}
		}})
		start := time.Now()
		if err := syncer.Start(ctx); err != nil {
			t.Fatal(err)
		}
		full := time.Since(start)
		fullBuild := time.Duration(last.Load())
		if holder.Load().Len() != n {
			t.Fatalf("directory has %d keys", holder.Load().Len())
		}
		// One change on top of the 100,000: read, applied, rebuilt.
		key, hash := genKey(t)
		if _, err := s.CreateKey(ctx, Key{ID: fmt.Sprintf("new%d", round), TenantID: "t0001", Hash: hash}); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		syncer.Kick()
		for !authenticates(holder, key) {
			time.Sleep(time.Millisecond)
			if time.Since(start) > 30*time.Second {
				t.Fatal("the change never arrived")
			}
		}
		inc := time.Since(start)
		syncer.Close()
		t.Logf("round %d: full load and build of %d keys %s (build alone %s); one change on top %s (build %s)",
			round, n, full.Round(time.Millisecond), fullBuild.Round(time.Millisecond), inc.Round(time.Millisecond),
			time.Duration(last.Load()).Round(time.Millisecond))
		if full <= fullBound && inc <= incBound {
			return
		}
		if round == 5 {
			t.Fatalf("over the bounds (full load %s, one change %s) in five rounds", fullBound, incBound)
		}
	}
}
