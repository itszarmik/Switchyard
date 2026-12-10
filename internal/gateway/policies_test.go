package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/policy"
	"switchyard/internal/router"
)

// Database policies in the gateway (DESIGN §13, §17.2).

// policyEnv is a gateway with providers a (cheaper) and b serving chat
// model m, the configuration's policy gold, and a directory that tests
// replace, with the database tenant dbt.
type policyEnv struct {
	g    *Gateway
	a, b *keyAdapter
	cfg  *config.Config
	dir  atomic.Pointer[controlplane.Directory]
	data *controlplane.Data
	// loads counts the gateway's loads of the directory.
	loads atomic.Int64
}

func newPolicyEnv(t testing.TB) *policyEnv {
	t.Helper()
	cfg := &config.Config{
		Providers: []config.Provider{
			{ID: "a", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
			{ID: "b", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		},
		Models: []config.Model{{ID: "m", Type: config.ModelTypeChat, Capabilities: []string{"streaming"}, Deployments: []config.Deployment{
			{Provider: "a", UpstreamModel: "m-a", Pricing: price("1", "1")},
			{Provider: "b", UpstreamModel: "m-b", Pricing: price("2", "2")},
		}}},
		Policies: []config.Policy{{ID: "gold", BaselineModel: "m"}, {ID: "cfgops", BaselineModel: "m", Deny: []string{"m@a"}}},
		Tenants:  []config.Tenant{{ID: "ct", Policy: "cfgops", Keys: []config.APIKey{{ID: "ck"}}}},
		Routing:  fastRouting(),
	}
	cfg.ControlPlane.Enabled, cfg.ControlPlane.Policies.Enabled = true, true
	for i := range cfg.Policies {
		config.ApplyPolicyDefaults(&cfg.Policies[i])
	}
	e := &policyEnv{cfg: cfg, a: &keyAdapter{name: "a"}, b: &keyAdapter{name: "b"}}
	_, h1 := genTestHash(t)
	_, h2 := genTestHash(t)
	e.data = &controlplane.Data{
		Version: 1,
		Tenants: map[string]*controlplane.Tenant{"dbt": {ID: "dbt", Policy: "ops", Version: 1}},
		Keys: map[string]*controlplane.Key{
			"k1": {ID: "k1", TenantID: "dbt", Hash: h1, Version: 1},
			"k2": {ID: "k2", TenantID: "dbt", Hash: h2, Policy: "~dbt.loose", Version: 1},
		},
	}
	e.setPolicies(t, map[string]string{
		"ops":        `{"extends":"gold","deny":["m@a"]}`,
		"~dbt.loose": `{"extends":"ops","deny":[],"allow":["*"],"rules":[{"name":"anything","when":"stream || !stream","set":{"allow":["*"],"deny":[]}}]}`,
	})
	g, err := New(Options{
		Config: cfg, Logger: slog.New(slog.NewJSONHandler(&logBuffer{}, nil)), Registry: prometheus.NewRegistry(), Ledger: &captureSink{},
		Directory: func() *controlplane.Directory { e.loads.Add(1); return e.dir.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	g.current().adapters["a"], g.current().adapters["b"] = e.a, e.b
	e.g = g
	return e
}

// setPolicies replaces the database policies with bodies (by id), as a
// sync would, and builds the directory.
func (e *policyEnv) setPolicies(t testing.TB, bodies map[string]string) {
	t.Helper()
	d := *e.data
	d.Version++
	d.Policies = map[string]*controlplane.Policy{}
	for id, body := range bodies {
		tenant, _, _ := config.TenantPolicyOf(id)
		b, err := config.DecodePolicyBody([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		ext := ""
		if b.Extends != nil {
			ext = *b.Extends
		}
		d.Policies[id] = &controlplane.Policy{ID: id, TenantID: tenant, Extends: ext, Body: []byte(body), Version: d.Version}
	}
	e.data = &d
	e.dir.Store(controlplane.Build(controlplane.BuildOptions{Config: e.cfg, Data: e.data, Previous: e.dir.Load()}))
}

func (e *policyEnv) chat(key, model string) exchangeResult {
	tenant := "dbt"
	if key == "ck" {
		tenant = "ct"
	}
	b := &byokEnv{g: e.g, logs: &logBuffer{}}
	return b.serveAs(tenant, key, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
}

func TestDatabasePolicyRoutes(t *testing.T) {
	e := newPolicyEnv(t)
	if res := e.chat("k1", "m"); res.status != 200 {
		t.Fatalf("status %d %s", res.status, res.body)
	}
	if got := e.b.calls(); len(got) != 1 || len(e.a.calls()) != 0 {
		t.Fatal("the operator policy's deny of m@a is not applied")
	}
	// The tenant policy's own allow and rules cannot undo the base's deny.
	if res := e.chat("k2", "m"); res.status != 200 {
		t.Fatalf("status %d %s", res.status, res.body)
	}
	if len(e.a.calls()) != 0 || len(e.b.calls()) != 1 {
		t.Fatal("a tenant policy loosened its base")
	}
	// An update changes routing on the next request: the operator lifts
	// its deny, the tenant now only allows m@a through its rule.
	e.setPolicies(t, map[string]string{
		"ops":        `{"extends":"gold"}`,
		"~dbt.loose": `{"extends":"ops","rules":[{"name":"only-a","when":"stream || !stream","set":{"allow":["m@a"]}}]}`,
	})
	if res := e.chat("k2", "m"); res.status != 200 || len(e.a.calls()) != 1 {
		t.Fatalf("the edit did not apply: status %d", res.status)
	}
	// Deleted (absent) policy: its tenant fails closed.
	e.setPolicies(t, map[string]string{"~dbt.loose": `{"extends":"gold"}`})
	if res := e.chat("k1", "m"); res.status != http.StatusUnauthorized {
		t.Fatalf("a tenant whose policy is gone: status %d", res.status)
	}
}

func TestPolicyOverlayBuiltOnce(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	first := s.engine()
	if first == s.policy {
		t.Fatal("the database policies are not in the engine")
	}
	if !first.HasPolicy("ops") || !first.HasPolicy("~dbt.loose") || !first.HasPolicy("gold") {
		t.Fatal("overlay lacks a policy")
	}
	allocs := testing.AllocsPerRun(100, func() {
		if s.engine() != first {
			t.Fatal("the overlay is rebuilt for a request")
		}
	})
	if allocs != 0 {
		t.Errorf("engine() allocates %v", allocs)
	}
	// A directory with the same policy rows keeps the set and the overlay.
	e.dir.Store(controlplane.Build(controlplane.BuildOptions{Config: e.cfg, Data: e.data, Previous: e.dir.Load()}))
	if s.engine() != first {
		t.Error("an unchanged policy set rebuilt the overlay")
	}
	e.setPolicies(t, map[string]string{"ops": `{"extends":"gold","deny":["m@b"]}`})
	if s.engine() == first {
		t.Error("a changed policy set kept the overlay")
	}
	// Without database policies, the snapshot's own engine serves.
	e.setPolicies(t, nil)
	if s.engine() != s.policy {
		t.Error("no database policies, yet an overlay serves")
	}
	// After a reload, the new snapshot builds its own overlay; the old
	// snapshot keeps its own (freed with it), never shared.
	e.setPolicies(t, map[string]string{"ops": `{"extends":"gold"}`})
	old := s.engine()
	if err := e.g.Reload(e.cfg, "v2"); err != nil {
		t.Fatal(err)
	}
	if n := e.g.current(); n == s || n.engine() == old {
		t.Error("the new snapshot shares the old one's overlay")
	}
}

// Review round 1, B5 (reviewer B): an overlay built from a policy set no
// longer in force serves its request but is never kept, and a request on
// a replaced snapshot reuses that snapshot's overlay instead of building
// one per call.
func TestPolicyOverlayOfOldSetIsNotKept(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	old := e.dir.Load().Policies()
	_ = s.engine()
	e.setPolicies(t, map[string]string{"ops": `{"extends":"gold","deny":["m@b"]}`})
	cur := e.dir.Load().Policies()
	want := s.engine() // the current set's overlay, kept
	_ = s.buildOverlay(old)
	if ov := s.policyCache.cur.Load(); ov == nil || ov.set != cur {
		t.Errorf("the overlay of a policy set no longer in force replaced the current one")
	}
	if s.engine() != want {
		t.Errorf("the current set's overlay was rebuilt after a stale request")
	}
}

func TestPolicyOverlayOldSnapshotReused(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	_ = s.engine()
	if err := e.g.Reload(e.cfg, "v2"); err != nil {
		t.Fatal(err)
	}
	if a, b := s.engine(), s.engine(); a != b {
		t.Errorf("a request on the replaced snapshot rebuilds the overlay on every call (%p != %p)", a, b)
	}
}

// TestRequestUsesOneDirectoryLoad: knownCaller and routing take the
// policy engine of the directory the request authenticated against.
func TestRequestUsesOneDirectoryLoad(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	rec := &record{tenant: "dbt", keyID: "k1", authenticated: true}
	rec.ctx = context.Background()
	if !s.knownCaller(&hdrExchange{}, rec) || rec.pol == nil {
		t.Fatal("knownCaller")
	}
	before := rec.pol
	e.setPolicies(t, map[string]string{"ops": `{"extends":"gold","deny":["m@b"]}`})
	rr := routeRequest{model: "m", caller: rec.caller, keyID: "k1", pol: rec.pol}
	rt, _, err := s.routePolicy(EndpointChatCompletions, &rr, &routed{})
	if err != nil {
		t.Fatal(err.Message)
	}
	if rt.pol != before {
		t.Error("routing took another engine than the one the request authenticated with")
	}
}

func TestPolicyEditChangesCacheKey(t *testing.T) {
	e := newPolicyEnv(t)
	tenant := func() config.Tenant { tn, _, _ := e.dir.Load().Tenant("dbt"); return *tn }
	key := func(keyID string) string {
		eff, err := e.g.current().engine().Resolve(tenant(), keyID, policy.Request{Model: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		return cacheTarget(&routed{auto: true, requested: "auto", eff: eff})
	}
	before1, before2 := key("k1"), key("k2")
	// Editing the ancestor ops changes both its key and its child's.
	e.setPolicies(t, map[string]string{
		"ops":        `{"extends":"gold","deny":["m@a"],"max_cost_per_request_usd":"1"}`,
		"~dbt.loose": `{"extends":"ops","deny":[],"allow":["*"],"rules":[{"name":"anything","when":"stream || !stream","set":{"allow":["*"],"deny":[]}}]}`,
	})
	if after := key("k1"); after == before1 {
		t.Errorf("editing ops kept its cache key %q", after)
	}
	if after := key("k2"); after == before2 {
		t.Errorf("editing the ancestor kept the tenant policy's cache key %q", after)
	}
}

func TestExplainPolicyTrace(t *testing.T) {
	e := newPolicyEnv(t)
	data, eerr := e.g.current().ExplainRequest(context.Background(), "dbt", "k2", http.Header{}, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if eerr != nil {
		t.Fatal(eerr.Message)
	}
	var exp router.Explanation
	if err := json.Unmarshal(data, &exp); err != nil {
		t.Fatal(err)
	}
	if exp.Policy != "~dbt.loose" || exp.BasePolicy != "ops" || exp.PolicyHash == "" ||
		!slices.Equal(exp.PolicyChain, []string{"~dbt.loose", "ops", "gold"}) {
		t.Errorf("explanation policy: %s", data)
	}
	if len(exp.RuleTrace) != 1 || exp.RuleTrace[0].Rule != "anything" || !exp.RuleTrace[0].Applied {
		t.Errorf("rule trace: %+v", exp.RuleTrace)
	}
	if !strings.Contains(string(data), `"rule_trace"`) {
		t.Error("no rule_trace in the JSON")
	}
}

// BenchmarkExecutePolicy is BenchmarkExecute's non-streaming request for a
// configuration tenant on the configuration's equivalent of the operator
// policy (config), a database tenant on that operator policy from the
// database (operator), and on a tenant policy over it (tenant).
func BenchmarkExecutePolicy(b *testing.B) {
	for _, tc := range []struct{ name, key string }{{"config", "ck"}, {"operator", "k1"}, {"tenant", "k2"}} {
		b.Run(tc.name, func(b *testing.B) {
			e := newPolicyEnv(b)
			e.g.ledger = nil
			b.ReportAllocs()
			for b.Loop() {
				if res := e.chat(tc.key, "m"); res.status != 200 {
					b.Fatalf("status %d", res.status)
				}
				e.a.calls()
				e.b.calls()
			}
		})
	}
}

// Review round 2 (reviewer B, N4): after a reload committed the new
// snapshot and before the new directory was in force, requests used the
// database policies flattened on the previous configuration. A reload now
// compiles the new directory's policies for the staged snapshot before
// committing it.
func TestReloadPrimesDatabasePolicies(t *testing.T) {
	e := newPolicyEnv(t)
	cfg2 := *e.cfg
	cfg2.Policies = slices.Clone(e.cfg.Policies)
	cfg2.Policies[0].Prefer = []string{"m@b"} // gold, which ops extends
	prefers := func() []string {
		eff, err := e.g.current().engine().Resolve(config.Tenant{ID: "dbt", Policy: "ops"}, "", policy.Request{Model: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		return eff.Prefer
	}
	next := controlplane.Build(controlplane.BuildOptions{Config: &cfg2, Data: e.data, Previous: e.dir.Load()})

	// Without priming, the window: the new snapshot, the old directory.
	st, err := e.g.Stage(&cfg2, "v2")
	if err != nil {
		t.Fatal(err)
	}
	st.Commit()
	if slices.Contains(prefers(), "m@b") {
		t.Fatal("the window this test shows does not exist")
	}

	st, err = e.g.Stage(&cfg2, "v3")
	if err != nil {
		t.Fatal(err)
	}
	st.PrimePolicies(next.Policies())
	st.Commit()
	if d := prefers(); !slices.Contains(d, "m@b") {
		t.Errorf("the first request on the new snapshot, before the new directory is in force, prefers %q: policies flattened on the old configuration", d)
	}
	eng := e.g.current().engine()
	e.dir.Store(next)
	if e.g.current().engine() != eng {
		t.Error("the primed overlay is rebuilt once its directory is in force")
	}
	if d := prefers(); !slices.Contains(d, "m@b") {
		t.Errorf("with the new directory: %q", d)
	}
}

// Review round 2 (reviewer B): /v1/models and the explain endpoint load
// the directory once per request, as the other endpoints do.
func TestModelsAndExplainLoadDirectoryOnce(t *testing.T) {
	e := newPolicyEnv(t)
	s := e.g.current()
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "dbt", KeyID: "k1"})
	_ = s.engine() // the overlay is built (building it checks the set is still in force)
	e.loads.Store(0)
	if len(s.ListModels(ctx)) == 0 {
		t.Fatal("no models")
	}
	if n := e.loads.Load(); n != 1 {
		t.Errorf("/v1/models loaded the directory %d times", n)
	}
	e.loads.Store(0)
	x := &hdrExchange{recExchange: recExchange{body: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)}}
	s.Explain(ctx, x)
	if x.res.status != http.StatusOK {
		t.Fatalf("explain: %d %v", x.res.status, x.res.err)
	}
	if n := e.loads.Load(); n != 1 {
		t.Errorf("the explain endpoint loaded the directory %d times", n)
	}
	e.loads.Store(0)
	if _, err := s.ExplainRequest(context.Background(), "dbt", "k1", http.Header{}, x.body); err != nil {
		t.Fatal(err.Message)
	}
	if n := e.loads.Load(); n != 1 {
		t.Errorf("ExplainRequest loaded the directory %d times", n)
	}
}
