package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/cache"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/secrets"
)

// Tenant endpoints in the gateway (DESIGN §17.3): the overlay's
// deployments, resolution, routing, keys, payers, namespacing, health,
// concurrency, pruning and exclusions.

// Keys of the endpoint tests.
const (
	e1Key    = "sk-ta-endpoint-e1-key-0123456789"
	dbCapKey = "sk-tc-capped-key-for-a-0123456789"
)

// endpointEnv is a gateway with providers a (1/1) and b (2/2) serving m,
// endpoints on, and database tenants: ta, with endpoint e1 (openai,
// bearer, a credential) serving m at price 0 and a tenant-only model
// mine, and endpoint "a" (auth none) serving m at 5/5; tb, without
// endpoints; tc (byok required) with a credential for a capped at
// max_concurrency 1.
type endpointEnv struct {
	g    *Gateway
	a, b *keyAdapter
	mu   sync.Mutex
	eps  map[string]*keyAdapter // by endpoint id
	sink *captureSink
	logs *logBuffer
	reg  *prometheus.Registry
	dir  atomic.Pointer[controlplane.Directory]
	cfg  *config.Config
	data *controlplane.Data
	kms  secrets.KMS
}

func endpointModels() []controlplane.EndpointModel {
	return []controlplane.EndpointModel{
		{Serves: "m", UpstreamModel: "my-m", Pricing: controlplane.EndpointPricing{Input: mustPriceS("0"), Output: mustPriceS("0")}},
		{Name: "mine", UpstreamModel: "my-own", Pricing: controlplane.EndpointPricing{Input: mustPriceS("0.1"), Output: mustPriceS("0.2")}, Capabilities: []string{"streaming"}},
	}
}

func newEndpointEnv(t testing.TB, mutate func(cfg *config.Config)) *endpointEnv {
	t.Helper()
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	r.Breaker.ConsecutiveFailures, r.Breaker.MinRequests = 2, 2
	cfg := &config.Config{
		Providers: []config.Provider{
			{ID: "a", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
			{ID: "b", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		},
		Models: []config.Model{{ID: "m", Capabilities: []string{"streaming", "tools"}, Deployments: []config.Deployment{
			{Provider: "a", UpstreamModel: "m-a", Pricing: price("1", "1")},
			{Provider: "b", UpstreamModel: "m-b", Pricing: price("2", "2")},
		}}},
		Routing: r,
	}
	cfg.ControlPlane.Enabled = true
	cfg.ControlPlane.Endpoints = config.TenantEndpoints{
		Enabled: true, MaxPerTenant: 10, MaxModels: 20,
		Timeouts: config.ProviderTimeouts{Connect: config.Duration(time.Second), FirstToken: config.Duration(time.Second), Idle: config.Duration(time.Second), Total: config.Duration(5 * time.Second)},
		Egress:   config.Egress{AllowedPorts: []int{443}},
	}
	cfg.ControlPlane.Credentials.MaxConcurrency = config.ConcurrencyLimit{Max: 10}
	if mutate != nil {
		mutate(cfg)
	}
	kms := testLocalKMS(t, "k1")
	seal := func(id, tenant, provider, key string, maxConc int) *controlplane.Credential {
		c := &controlplane.Credential{ID: id, TenantID: tenant, Provider: provider, Version: 7, MaxConcurrency: maxConc}
		s, err := secrets.Seal(context.Background(), kms, []byte(key), c.Binding())
		if err != nil {
			t.Fatal(err)
		}
		c.Sealed = s
		return c
	}
	_, h1 := genTestHash(t)
	_, h2 := genTestHash(t)
	_, h3 := genTestHash(t)
	data := &controlplane.Data{
		Version: 9,
		Tenants: map[string]*controlplane.Tenant{
			"ta": {ID: "ta", Version: 1},
			"tb": {ID: "tb", Version: 1},
			"tc": {ID: "tc", BYOK: config.BYOKRequired, Version: 1},
		},
		Keys: map[string]*controlplane.Key{
			"k-ta": {ID: "k-ta", TenantID: "ta", Hash: h1, Version: 2},
			"k-tb": {ID: "k-tb", TenantID: "tb", Hash: h2, Version: 2},
			"k-tc": {ID: "k-tc", TenantID: "tc", Hash: h3, Version: 2},
		},
		Credentials: map[string]*controlplane.Credential{
			"ta/cred_e1": seal("cred_e1", "ta", controlplane.EndpointProvider("e1"), e1Key, 0),
			"tc/cred_a":  seal("cred_a", "tc", "a", dbCapKey, 1),
		},
		Endpoints: map[string]*controlplane.Endpoint{
			"ta/e1": {ID: "e1", TenantID: "ta", Wire: "openai", BaseURL: "https://llm.ta.example/v1", Auth: controlplane.AuthBearer, Models: endpointModels(), Version: 3},
			"ta/a": {ID: "a", TenantID: "ta", Wire: "openai", BaseURL: "https://other.ta.example/v1", Auth: controlplane.AuthNone, Version: 4,
				Models: []controlplane.EndpointModel{{Serves: "m", UpstreamModel: "m-x", Pricing: controlplane.EndpointPricing{Input: mustPriceS("5"), Output: mustPriceS("5")}}}},
		},
	}
	e := &endpointEnv{
		sink: &captureSink{}, logs: &logBuffer{}, reg: prometheus.NewRegistry(), a: &keyAdapter{name: "a"}, b: &keyAdapter{name: "b"},
		eps: map[string]*keyAdapter{}, cfg: cfg, data: data, kms: kms,
	}
	e.publish()
	g, err := New(Options{
		Config: cfg, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Registry: e.reg, Ledger: e.sink,
		Directory:   e.dir.Load,
		Credentials: secrets.NewCredentialResolver(secrets.ResolverOptions{KMS: kms}), CredentialRecheck: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.current().adapters["a"], g.current().adapters["b"] = e.a, e.b
	g.endpoints.newAdapter = func(ep *controlplane.Endpoint) providers.Adapter { return e.endpoint(ep.ID) }
	e.g = g
	return e
}

// publish builds the directory of e.data.
func (e *endpointEnv) publish() {
	e.dir.Store(controlplane.Build(controlplane.BuildOptions{Config: e.cfg, Data: e.data}))
}

// endpoint returns the fake adapter of endpoint id.
func (e *endpointEnv) endpoint(id string) *keyAdapter {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.eps[id]
	if a == nil {
		a = &keyAdapter{name: "ep-" + id}
		e.eps[id] = a
	}
	return a
}

func (e *endpointEnv) serve(tenant, key, body string) exchangeResult {
	ctx := reqctx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(e.logs, nil)))
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, KeyID: key})
	x := &hdrExchange{recExchange: recExchange{body: []byte(body)}}
	e.g.ChatCompletions(ctx, x)
	return x.res
}

func (e *endpointEnv) chat(tenant, key, model string) exchangeResult {
	return e.serve(tenant, key, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
}

// explain returns the candidates of tenant's explanation of model, by
// deployment.
func (e *endpointEnv) explain(t *testing.T, tenant, key, model string) map[string]explained {
	t.Helper()
	data, xe := e.g.ExplainRequest(context.Background(), tenant, key, http.Header{}, []byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	if xe != nil {
		t.Fatalf("explain %s for %s: %+v", model, tenant, xe)
	}
	var exp struct{ Candidates []explained }
	if err := json.Unmarshal(data, &exp); err != nil {
		t.Fatal(err)
	}
	out := map[string]explained{}
	for _, c := range exp.Candidates {
		out[c.Deployment] = c
	}
	return out
}

type explained struct {
	Deployment string `json:"deployment"`
	Credential string `json:"credential"`
	Source     string `json:"source"`
	ExcludedBy string `json:"excluded_by"`
	Eligible   bool   `json:"eligible"`
}

func TestEndpointServesExtraCandidateForItsTenantOnly(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "auto", BaselineModel: "m"}}
	})
	e.data.Tenants["ta"].Policy = "auto"
	e.publish()
	res := e.chat("ta", "k-ta", "m")
	if res.status != 200 || res.info.Provider != "~ta.e1" || res.info.Model != "m" {
		t.Fatalf("ta: %d on %q (%q) %+v", res.status, res.info.Provider, res.info.Model, res.err)
	}
	if got := e.endpoint("e1").calls(); len(got) != 1 || got[0] != e1Key {
		t.Fatalf("e1's calls %q", got)
	}
	ev := e.sink.events()[0]
	if ev.Deployment != "m@~ta.e1" || ev.Provider != "~ta.e1" || ev.Credential != "ta/cred_e1" || !ev.CostKnown || !ev.Cost.IsZero() {
		t.Errorf("ta's event: deployment %q provider %q credential %q cost %s known %v", ev.Deployment, ev.Provider, ev.Credential, ev.Cost, ev.CostKnown)
	}
	// tb's routing and explanation are the catalog's.
	res = e.chat("tb", "k-tb", "m")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("tb: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if got := e.a.calls(); len(got) != 1 || got[0] != "" {
		t.Errorf("a's calls %q", got)
	}
	tb := e.explain(t, "tb", "k-tb", "m")
	if len(tb) != 2 || tb["m@a"].Deployment == "" || tb["m@b"].Deployment == "" {
		t.Errorf("tb's candidates %+v", tb)
	}
	ta := e.explain(t, "ta", "k-ta", "m")
	if c := ta["m@~ta.e1"]; c.Source != "tenant_endpoint" || c.Credential != "tenant" || !c.Eligible {
		t.Errorf("ta's e1 candidate %+v", c)
	}
	if c := ta["m@a"]; c.Source != "" || c.Credential != "operator" {
		t.Errorf("ta's catalog candidate %+v", c)
	}
	// auto routes across the endpoint too, for its tenant.
	if res := e.chat("ta", "k-ta", "auto"); res.status != 200 || res.info.Provider != "~ta.e1" {
		t.Errorf("ta's auto: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
}

func TestEndpointTenantOnlyModel(t *testing.T) {
	e := newEndpointEnv(t, nil)
	res := e.chat("ta", "k-ta", "mine")
	if res.status != 200 || res.info.Provider != "~ta.e1" || res.info.Model != "mine" {
		t.Fatalf("ta: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	ev := e.sink.events()[0]
	if ev.RequestedModel != "mine" || ev.Deployment != "mine@~ta.e1" || !ev.CostKnown || ev.Cost.IsZero() {
		t.Errorf("event model %q deployment %q cost %s known %v", ev.RequestedModel, ev.Deployment, ev.Cost, ev.CostKnown)
	}
	if res := e.chat("tb", "k-tb", "mine"); res.status != 404 || res.err.Code != "model_not_found" {
		t.Errorf("tb: %d %+v", res.status, res.err)
	}
	// Pinned by deployment id, for its tenant only.
	if res := e.chat("ta", "k-ta", "m@~ta.e1"); res.status != 200 || res.info.Provider != "~ta.e1" {
		t.Errorf("ta pinned: %d %+v", res.status, res.err)
	}
	if res := e.chat("tb", "k-tb", "m@~ta.e1"); res.status != 404 {
		t.Errorf("tb pinned to ta's endpoint: %d %+v", res.status, res.err)
	}
	// Metrics carry no tenant-chosen string.
	if text := gatherText(t, e.reg); strings.Contains(text, "~ta") || strings.Contains(text, "mine") || strings.Contains(text, "e1") {
		t.Errorf("the metrics carry a tenant endpoint's id or model:\n%s", grepLines(text, "ta", "mine", "e1"))
	}
}

func TestEndpointFailoverToCatalog(t *testing.T) {
	e := newEndpointEnv(t, nil)
	e.endpoint("e1").script(e1Key, &providers.Error{Kind: providers.KindServerError, Status: 500, Message: "boom"})
	res := e.chat("ta", "k-ta", "m")
	if res.status != 200 || res.info.Provider != "a" || !strings.HasPrefix(res.info.RouteReason, "fallback:") {
		t.Fatalf("%d on %q (%q) %+v", res.status, res.info.Provider, res.info.RouteReason, res.err)
	}
	if got := e.a.calls(); len(got) != 1 || got[0] != "" {
		t.Errorf("a's calls %q: the fallback must use the operator's key", got)
	}
}

func TestEndpointAuthNonePayer(t *testing.T) {
	e := newEndpointEnv(t, nil)
	res := e.chat("ta", "k-ta", "m@~ta.a")
	if res.status != 200 || res.info.Provider != "~ta.a" {
		t.Fatalf("%d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if got := e.endpoint("a").calls(); len(got) != 1 || got[0] != "" {
		t.Errorf("calls %q", got)
	}
	if ev := e.sink.events()[0]; ev.Credential != "ta/endpoint:a" {
		t.Errorf("payer %q", ev.Credential)
	}
}

func TestEndpointNamespacing(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "p", Deny: []string{"*@b"}, Prefer: []string{"*@a"}}}
	})
	e.data.Tenants["ta"].Policy = "p"
	e.publish()
	// "*@a" prefers m@a, not m@~ta.a; "*@b" denies m@b only.
	ta := e.explain(t, "ta", "k-ta", "m")
	if ta["m@b"].ExcludedBy == "" || ta["m@~ta.a"].ExcludedBy != "" || ta["m@~ta.e1"].ExcludedBy != "" {
		t.Errorf("globs %+v", ta)
	}
	// The endpoint named a fails until its breaker opens; the provider
	// a's deployment stays closed and tb keeps being served there.
	ep := e.endpoint("a")
	for range 3 {
		ep.script("", &providers.Error{Kind: providers.KindServerError, Status: 500, Message: "boom"})
		_ = e.chat("ta", "k-ta", "m@~ta.a")
	}
	ov := e.g.current().overlay("ta")
	if st := ov.handles["m@~ta.a"].health.State(); st != health.StateOpen {
		t.Fatalf("the endpoint's breaker is %s", st)
	}
	if st := e.g.current().deps["m@a"].State(); st != health.StateClosed {
		t.Errorf("provider a's breaker is %s", st)
	}
	if res := e.chat("tb", "k-tb", "m"); res.status != 200 || res.info.Provider != "a" {
		t.Errorf("tb: %d on %q", res.status, res.info.Provider)
	}
	if e.g.current().adapterOf("~ta.a") == e.g.current().adapterOf("a") {
		t.Error("the endpoint shares the provider's adapter")
	}
}

func TestEndpointPolicyDeny(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "noep", TenantEndpoints: config.TenantEndpointsDeny}}
	})
	e.data.Tenants["ta"].Policy = "noep"
	e.publish()
	res := e.chat("ta", "k-ta", "m")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("%d on %q %+v", res.status, res.info.Provider, res.err)
	}
	// The tenant's endpoints are out of routing entirely (P17 review B31):
	// not candidates, and their models unknown.
	if c, ok := e.explain(t, "ta", "k-ta", "m")["m@~ta.e1"]; ok {
		t.Errorf("e1 is a candidate: %+v", c)
	}
	if res := e.chat("ta", "k-ta", "mine"); res.status != 404 || res.err.Code != "model_not_found" {
		t.Errorf("mine: %d %+v", res.status, res.err)
	}
}

func TestEndpointDeletePrunesHealth(t *testing.T) {
	e := newEndpointEnv(t, nil)
	if res := e.chat("ta", "k-ta", "m"); res.status != 200 {
		t.Fatal(res.err)
	}
	l := e.g.endpoints
	if n := l.endpointCount(); n != 2 {
		t.Fatalf("%d entries", n)
	}
	ov := e.g.current().overlay("ta")
	if ov != e.g.current().overlay("ta") {
		t.Fatal("the overlay is rebuilt per request")
	}
	delete(e.data.Endpoints, "ta/e1")
	e.publish()
	e.g.PruneEndpoints(e.dir.Load())
	if got := l.providerIDs(); len(got) != 1 || got[0] != "~ta.a" {
		t.Fatalf("entries after the delete: %q", got)
	}
	if res := e.chat("ta", "k-ta", "mine"); res.status != 404 {
		t.Errorf("mine after the delete: %d", res.status)
	}
	if a := e.g.current().adapterOf("~ta.e1"); a != (goneAdapter{}) {
		t.Errorf("the deleted endpoint's adapter is %T", a)
	}
	// A replaced endpoint gets fresh state.
	old := e.g.current().overlay("ta").handles["m@~ta.a"].health
	replaced := *e.data.Endpoints["ta/a"]
	replaced.Version = 99
	e.data.Endpoints["ta/a"] = &replaced
	e.publish()
	if h := e.g.current().overlay("ta").handles["m@~ta.a"].health; h == old {
		t.Error("a replaced endpoint keeps its health handle")
	}
}

func TestEndpointConcurrency(t *testing.T) {
	e := newEndpointEnv(t, nil)
	e.data.Endpoints["ta/e1"].MaxConcurrency = 1
	e.publish()
	ov := e.g.current().overlay("ta")
	p := ov.handles["m@~ta.e1"].prov
	if p.Max() != 1 || !p.Acquire() {
		t.Fatalf("max %d", p.Max())
	}
	res := e.chat("ta", "k-ta", "m")
	p.Release()
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("saturated endpoint: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if c := e.explainHeld(t, p, "ta", "k-ta", "m")["m@~ta.e1"]; c.ExcludedBy != reasonCredentialSaturated {
		t.Errorf("explained %+v", c)
	}
	if res := e.chat("ta", "k-ta", "m"); res.info.Provider != "~ta.e1" {
		t.Errorf("released: %q", res.info.Provider)
	}

	e.a.calls()
	// tc's credential for a is capped at 1; byok required: saturated, the
	// answer is 429 tenant_credential_saturated, and nothing is sent.
	c := e.g.current().credLimit(e.data.Credentials["tc/cred_a"])
	if c == nil || c.Max() != 1 || !c.Acquire() {
		t.Fatal("no credential limit")
	}
	res = e.chat("tc", "k-tc", "m")
	c.Release()
	if res.status != http.StatusTooManyRequests || res.err.Code != codeTenantCredentialSaturated || res.err.RetryAfter <= 0 {
		t.Fatalf("saturated credential: %d %+v", res.status, res.err)
	}
	if got := e.a.calls(); len(got) != 0 {
		t.Errorf("a's calls %q", got)
	}
	if res := e.chat("tc", "k-tc", "m"); res.status != 200 || c.InFlight() != 0 {
		t.Errorf("released: %d, %d in flight", res.status, c.InFlight())
	}
	if got := e.a.calls(); len(got) != 1 || got[0] != dbCapKey {
		t.Errorf("a's calls %q", got)
	}
}

// explainHeld explains while p's one slot is held.
func (e *endpointEnv) explainHeld(t *testing.T, p *health.Provider, tenant, key, model string) map[string]explained {
	t.Helper()
	if !p.Acquire() {
		t.Fatal("slot taken")
	}
	defer p.Release()
	return e.explain(t, tenant, key, model)
}

func TestEndpointCacheValidation(t *testing.T) {
	e := newEndpointEnv(t, nil)
	s := e.g.current()
	ta, tb := s.overlay("ta"), &tenantOverlay{}
	rt := &routed{auto: true, ov: ta}
	if !s.entryAllowed(rt, &cache.Entry{Deployment: "m@~ta.e1"}) {
		t.Error("ta's own endpoint's entry is refused")
	}
	rt.ov = tb
	if s.entryAllowed(rt, &cache.Entry{Deployment: "m@~ta.e1"}) {
		t.Error("another overlay validates ta's endpoint's entry")
	}
	rt.ov = nil
	if s.entryAllowed(rt, &cache.Entry{Deployment: "m@~ta.e1"}) {
		t.Error("no overlay validates ta's endpoint's entry")
	}
}

func TestEndpointNoCredential(t *testing.T) {
	e := newEndpointEnv(t, nil)
	delete(e.data.Credentials, "ta/cred_e1")
	e.publish()
	res := e.chat("ta", "k-ta", "mine")
	if res.status != http.StatusServiceUnavailable || res.err.Code != codeCredentialUnavailable || !strings.Contains(res.err.Message, "endpoint:<id>") {
		t.Fatalf("%d %+v", res.status, res.err)
	}
	if got := e.endpoint("e1").calls(); len(got) != 0 {
		t.Errorf("calls %q", got)
	}
}

// TestEndpointEgressRebinding: a host name that passed the URL check
// resolves, at request time, to a loopback address: the dial is refused
// (counted as an egress denial), nothing reaches the listener, and the
// request falls back to the operator's deployment.
func TestEndpointEgressRebinding(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	e := newEndpointEnvResolver(t, fixedResolver{"llm.ta.example": "127.0.0.1"}, port)
	res := e.chat("ta", "k-ta", "m")
	if res.status != 200 || res.info.Provider != "a" {
		t.Fatalf("%d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if accepted.Load() != 0 {
		t.Error("a connection reached the loopback listener")
	}
	if n := metricValue(t, e.reg, "switchyard_egress_denied_total", "address"); n < 1 {
		t.Errorf("egress denials %v", n)
	}
}

// fixedResolver answers each host with one address.
type fixedResolver map[string]string

func (r fixedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	host = strings.TrimSuffix(host, ".") // the policy resolves rooted names
	if ip, ok := r[host]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// newEndpointEnvResolver is newEndpointEnv with the real adapters, the
// egress policy resolving through res, and e1 on port.
func newEndpointEnvResolver(t *testing.T, res fixedResolver, port int) *endpointEnv {
	t.Helper()
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.ControlPlane.Endpoints.Egress.AllowedPorts = []int{port}
	})
	reg := prometheus.NewRegistry()
	g, err := New(Options{
		Config: e.cfg, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Registry: reg, Ledger: e.sink,
		Directory: e.dir.Load, Credentials: secrets.NewCredentialResolver(secrets.ResolverOptions{KMS: e.kms}),
		EgressResolver: res,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.current().adapters["a"], g.current().adapters["b"] = e.a, e.b
	e.data.Endpoints["ta/e1"].BaseURL = "https://llm.ta.example:" + strconv.Itoa(port) + "/v1"
	e.publish()
	e.g, e.reg = g, reg
	return e
}

// gatherText returns every metric of reg as "name{label=value,...} value"
// lines.
func gatherText(t *testing.T, reg *prometheus.Registry) string {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			b.WriteString(mf.GetName() + "{")
			for _, l := range m.GetLabel() {
				b.WriteString(l.GetName() + "=" + l.GetValue() + ",")
			}
			b.WriteString("}\n")
		}
	}
	return b.String()
}

// grepLines returns the lines of text that contain any of subs.
func grepLines(text string, subs ...string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		for _, s := range subs {
			if strings.Contains(l, s) {
				out = append(out, l)
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

// TestEndpointNeverShadowedOrBaseline: a request served by a tenant
// endpoint is never offered to the shadow runner (whose judge is the
// operator's), and observe mode serves the catalog's deployments, never
// the tenant's endpoint, as its baseline.
func TestEndpointNeverShadowedOrBaseline(t *testing.T) {
	for _, mode := range []string{"enforce", "observe"} {
		t.Run(mode, func(t *testing.T) {
			e := newEndpointEnv(t, func(cfg *config.Config) {
				cfg.Models = append(cfg.Models, config.Model{ID: "m2", Capabilities: []string{"streaming"}, Deployments: []config.Deployment{
					{Provider: "b", UpstreamModel: "m2-b", Pricing: price("3", "3")},
				}})
				cfg.Policies = []config.Policy{{ID: "p", BaselineModel: "m2", RoutingMode: mode, Shadow: config.ShadowPolicy{SampleRate: 1}}}
			})
			e.data.Tenants["ta"].Policy = "p"
			e.publish()
			sh := &captureShadow{}
			e.g.SetShadow(sh)
			res := e.chat("ta", "k-ta", "auto")
			if res.status != 200 {
				t.Fatalf("%d %+v", res.status, res.err)
			}
			want := "~ta.e1"
			if mode == "observe" {
				want = "b" // the baseline m2, served from the catalog
			}
			if res.info.Provider != want {
				t.Errorf("served on %q, want %q", res.info.Provider, want)
			}
			for _, s := range sh.all() {
				if strings.Contains(s.Served.Deployment, "~") || s.Comparison.TenantOwned() {
					t.Errorf("offered %s against %s", s.Served.Deployment, s.Comparison.ID)
				}
			}
			if mode == "enforce" && len(sh.all()) != 0 {
				t.Errorf("%d samples of a request a tenant endpoint served", len(sh.all()))
			}
			// observe mode serving "m" serves the catalog's m@a.
			if mode == "observe" {
				if res := e.chat("ta", "k-ta", "m"); res.info.Provider != "a" {
					t.Errorf("observe m served on %q", res.info.Provider)
				}
			}
		})
	}
}

// BenchmarkExecuteEndpoint is BenchmarkExecuteBYOK's request for a tenant
// with endpoints whose overlay is cached: on the endpoint (with its
// credential, from the resolver's cache) and on the operator's catalog
// deployment of a tenant with endpoints.
func BenchmarkExecuteEndpoint(b *testing.B) {
	for _, tc := range []struct{ name, model, provider string }{{"endpoint", "m", "~ta.e1"}, {"catalog", "m@a", "a"}} {
		b.Run(tc.name, func(b *testing.B) {
			e := newEndpointEnv(b, nil)
			e.g.ledger = nil
			b.ReportAllocs()
			for b.Loop() {
				if res := e.chat("ta", "k-ta", tc.model); res.status != 200 || res.info.Provider != tc.provider {
					b.Fatalf("status %d on %q", res.status, res.info.Provider)
				}
				e.endpoint("e1").calls()
				e.a.calls()
			}
		})
	}
}
