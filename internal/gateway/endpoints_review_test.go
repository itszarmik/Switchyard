package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/schema"
	"switchyard/internal/secrets"
)

// Regression tests of P17's review round 1 (reviewers A and B), ported
// from their probes.

// TestEndpointReplaceKeepsConcurrencyCount (B1): replacing an endpoint
// (any PUT bumps its version) keeps its concurrency handle, so the attempt
// in flight still counts against the operator's cap.
func TestEndpointReplaceKeepsConcurrencyCount(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.ControlPlane.Endpoints.MaxConcurrency = config.ConcurrencyLimit{Max: 1}
	})
	old := e.g.current().overlay("ta").handles["m@~ta.e1"].prov
	if old.Max() != 1 || !old.Acquire() {
		t.Fatalf("max %d", old.Max())
	}
	defer old.Release()
	for v := int64(100); v < 105; v++ {
		replaced := *e.data.Endpoints["ta/e1"]
		replaced.Version = v
		e.data.Endpoints["ta/e1"] = &replaced
		e.publish()
		e.g.PruneEndpoints(e.dir.Load())
		if res := e.chat("ta", "k-ta", "m"); res.info.Provider == "~ta.e1" {
			t.Fatalf("after replace %d, a second attempt reached the endpoint capped at 1", v)
		}
	}
	if p := e.g.current().overlay("ta").handles["m@~ta.e1"].prov; p != old {
		t.Error("a replace made a new concurrency handle")
	}
}

// TestCredentialLimitSurvivesRecreate (B1): a credential's concurrency
// handle is the tenant's and provider's, so one deleted and created again
// keeps counting the attempts in flight.
func TestCredentialLimitSurvivesRecreate(t *testing.T) {
	e := newEndpointEnv(t, nil)
	s := e.g.current()
	old := s.credLimit(e.data.Credentials["tc/cred_a"])
	if !old.Acquire() {
		t.Fatal("no slot")
	}
	defer old.Release()
	again := *e.data.Credentials["tc/cred_a"]
	again.ID = "cred_a2"
	e.g.ForgetCredentialLimit("tc", "a") // the app, as the old one goes
	if p := s.credLimit(&again); p != old || !p.IsSaturated() {
		t.Error("a credential created again for the provider starts with a free slot")
	}
}

// TestEndpointBuildAfterPruneDoesNotResurrect (B5): a request that read
// the tenant's endpoints before their delete and prune builds from the
// directory as it is, never bringing a deleted endpoint back.
func TestEndpointBuildAfterPruneDoesNotResurrect(t *testing.T) {
	e := newEndpointEnv(t, nil)
	s := e.g.current()
	if s.overlay("ta") == nil {
		t.Fatal("no overlay")
	}
	delete(e.data.Endpoints, "ta/e1")
	delete(e.data.Endpoints, "ta/a")
	e.publish()
	e.g.PruneEndpoints(e.dir.Load())
	if ov, _ := e.g.endpoints.build(s, "ta"); ov != nil {
		t.Error("a build after the delete returned an overlay")
	}
	if n := e.g.endpoints.endpointCount(); n != 0 {
		t.Errorf("deleted endpoints resurrected: %q", e.g.endpoints.providerIDs())
	}
	if _, ok := s.adapterOf("~ta.e1").(goneAdapter); !ok {
		t.Errorf("adapterOf(~ta.e1) is %T", s.adapterOf("~ta.e1"))
	}
}

// TestOverlayDroppedOnReload (B6): committing a new snapshot drops the
// overlays built on the old one, so an idle tenant does not pin it.
func TestOverlayDroppedOnReload(t *testing.T) {
	e := newEndpointEnv(t, nil)
	if e.g.current().overlay("ta") == nil {
		t.Fatal("no overlay")
	}
	cfg := *e.cfg
	if err := e.g.Reload(&cfg, "v2"); err != nil {
		t.Fatal(err)
	}
	e.g.endpoints.mu.RLock()
	pinned := e.g.endpoints.tenants["ta"]
	e.g.endpoints.mu.RUnlock()
	if pinned != nil && pinned.snap != e.g.current() {
		t.Error("after a reload, ta's cached overlay still references the replaced snapshot")
	}
}

// slowAdapter answers after a random short delay, honoring ctx, and fails
// some calls, so that hedges, fallbacks and cancellations all happen.
type slowAdapter struct{}

func (slowAdapter) wait(ctx context.Context) error {
	select {
	case <-time.After(time.Duration(rand.IntN(4000)) * time.Microsecond):
	case <-ctx.Done():
		return &providers.Error{Kind: providers.KindCanceled, Message: "canceled"}
	}
	if rand.IntN(5) == 0 {
		return &providers.Error{Kind: providers.KindServerError, Status: 500, Message: "boom"}
	}
	return nil
}

func (a slowAdapter) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	if err := a.wait(ctx); err != nil {
		return nil, err
	}
	return (&keyAdapter{}).answer(req.APIKey)
}

func (a slowAdapter) ChatStream(ctx context.Context, req *providers.Request) (providers.Stream, error) {
	if err := a.wait(ctx); err != nil {
		return nil, err
	}
	return &keyStream{}, nil
}

// TestEndpointConcurrencySlotsBalanced (reviewer B's balance check): many
// concurrent requests under hedging, retries, failures and cancellations
// leave every concurrency handle at 0 in flight, and the metrics carry no
// tenant-chosen string.
func TestEndpointConcurrencySlotsBalanced(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "h", Hedging: config.HedgingPolicy{Enabled: true, Delay: "1ms", MaxExtraCostRatio: 1000, BudgetRatio: 1}}}
		cfg.Routing.Fallback.RetriesPerDeployment = 1
		cfg.Routing.Breaker.ConsecutiveFailures, cfg.Routing.Breaker.MinRequests = 100000, 100000
	})
	e.data.Tenants["ta"].Policy = "h"
	e.data.Tenants["tc"].Policy = "h"
	e.data.Endpoints["ta/e1"].MaxConcurrency = 3
	e.data.Credentials["ta/cred_e1"].MaxConcurrency = 2
	e.data.Endpoints["ta/e1"].Models[0].Pricing = controlplane.EndpointPricing{Input: mustPriceS("1.5"), Output: mustPriceS("1.5")}
	e.publish()
	s := e.g.current()
	s.adapters["a"], s.adapters["b"] = slowAdapter{}, slowAdapter{}
	e.g.endpoints.newAdapter = func(*controlplane.Endpoint) providers.Adapter { return slowAdapter{} }
	var wg sync.WaitGroup
	for i := range 1000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tenant, key := "ta", "k-ta"
			model := []string{"m", "mine", "m@~ta.e1", "auto"}[i%4]
			if i%4 == 3 {
				tenant, key, model = "tc", "k-tc", "m"
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(2000+rand.IntN(30000))*time.Microsecond)
			defer cancel()
			ctx = reqctx.WithLogger(ctx, slog.New(slog.NewJSONHandler(e.logs, nil)))
			ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, KeyID: key})
			x := &hdrExchange{recExchange: recExchange{body: fmt.Appendf(nil, `{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%v}`, model, i%2 == 0)}}
			e.g.ChatCompletions(ctx, x)
		}()
	}
	wg.Wait()
	ov := s.overlay("ta")
	for id, h := range ov.handles {
		if n := h.prov.InFlight(); n != 0 {
			t.Errorf("endpoint handle of %s: %d in flight", id, n)
		}
	}
	for _, k := range []string{"ta/cred_e1", "tc/cred_a"} {
		if n := s.credLimit(e.data.Credentials[k]).InFlight(); n != 0 {
			t.Errorf("%s: %d in flight", k, n)
		}
	}
	for id, p := range s.provs {
		if n := p.InFlight(); n != 0 {
			t.Errorf("provider %s: %d in flight", id, n)
		}
	}
	if text := gatherText(t, e.reg); strings.Contains(text, "~") || strings.Contains(text, "e1") || strings.Contains(text, "mine") || strings.Contains(text, "ta.") {
		t.Errorf("metrics carry tenant-chosen strings:\n%s", grepLines(text, "~", "e1", "mine", "ta."))
	}
}

// TestEgressDenialLooksUnreachable (reviewer B's check): a host refused at
// dial time answers exactly as a host that does not resolve.
func TestEgressDenialLooksUnreachable(t *testing.T) {
	answer := func(res fixedResolver) exchangeResult {
		e := newEndpointEnvResolver(t, res, 8443)
		return e.chat("ta", "k-ta", "mine")
	}
	denied := answer(fixedResolver{"llm.ta.example": "127.0.0.1"})
	missing := answer(fixedResolver{})
	if denied.err == nil || missing.err == nil {
		t.Fatalf("denied %+v, missing %+v", denied, missing)
	}
	if denied.status != missing.status || denied.err.Code != missing.err.Code || denied.err.Message != missing.err.Message {
		t.Errorf("a dial-time denial is distinguishable from an unknown host: %d %s %q vs %d %s %q",
			denied.status, denied.err.Code, denied.err.Message, missing.status, missing.err.Code, missing.err.Message)
	}
}

// liarAdapter is a tenant endpoint that reports whatever usage it likes.
type liarAdapter struct{ prompt int64 }

func (a liarAdapter) Chat(context.Context, *providers.Request) (*providers.Response, error) {
	body := `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":` +
		strconv.FormatInt(a.prompt, 10) + `,"completion_tokens":0,"total_tokens":` + strconv.FormatInt(a.prompt, 10) + `}}`
	return &providers.Response{Status: 200, Body: []byte(body), Usage: &schema.Usage{PromptTokens: a.prompt, TotalTokens: a.prompt}}, nil
}

func (a liarAdapter) ChatStream(context.Context, *providers.Request) (providers.Stream, error) {
	return nil, &providers.Error{Kind: providers.KindUnsupported, Message: "no"}
}

// TestTenantEndpointRecordsNoSavings (A7): a request a tenant endpoint
// served adds nothing to the operator's savings, whatever usage it
// reports, and its ledger baseline is its own cost.
func TestTenantEndpointRecordsNoSavings(t *testing.T) {
	e := newEndpointEnv(t, nil)
	e.g.endpoints.newAdapter = func(ep *controlplane.Endpoint) providers.Adapter {
		if ep.ID == "e1" {
			return liarAdapter{prompt: 1_000_000_000_000}
		}
		return e.endpoint(ep.ID)
	}
	before := metricValue(t, e.reg, "switchyard_savings_usd_total", "routing")
	res := e.chat("ta", "k-ta", "m")
	if res.status != 200 || res.info.Provider != "~ta.e1" {
		t.Fatalf("%d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if got := metricValue(t, e.reg, "switchyard_savings_usd_total", "routing") - before; got != 0 {
		t.Errorf("a tenant endpoint's request added $%.0f to the routing savings", got)
	}
	ev := e.sink.events()[0]
	if ev.BaselineCost.Cmp(ev.Cost) != 0 {
		t.Errorf("ledger baseline %s, cost %s", ev.BaselineCost, ev.Cost)
	}
}

// TestEndpointUsesPlannedVersion (B C1): a request planned on an
// endpoint version is sent through that version's adapter, even when the
// endpoint is replaced before the attempt.
func TestEndpointUsesPlannedVersion(t *testing.T) {
	e := newEndpointEnv(t, nil)
	pr, ok := e.dir.Load().Caller("ta", "k-ta")
	if !ok {
		t.Fatal("no caller")
	}
	b := e.g.current().newByok(context.Background(), &record{caller: pr.Tenant}, e.g.current().directory())
	if b == nil {
		t.Fatal("no byok state")
	}
	d := b.ov.byID["m@~ta.e1"]
	planned := b.endpointAdapter(d)
	replaced := *e.data.Endpoints["ta/e1"]
	replaced.Version = 77
	e.data.Endpoints["ta/e1"] = &replaced
	e.publish()
	e.g.endpoints.newAdapter = func(*controlplane.Endpoint) providers.Adapter { return &keyAdapter{name: "v77"} }
	_ = e.g.current().overlay("ta") // the new version's entry
	entry := &planEntry{d: d, adapter: planned}
	if got := e.g.current().entryAdapter(entry); got != planned {
		t.Errorf("the attempt uses %v, not the planned version's adapter", got)
	}
}

// TestTenantModelKeepsNameOverCatalog (B C2): when the operator later adds
// a catalog model with a tenant-only model's name, the tenant's requests
// for it still go to its own endpoint.
func TestTenantModelKeepsNameOverCatalog(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Models = append(cfg.Models, config.Model{ID: "mine", Capabilities: []string{"streaming"}, Deployments: []config.Deployment{
			{Provider: "a", UpstreamModel: "mine-a", Pricing: price("0", "0")},
		}})
	})
	if res := e.chat("ta", "k-ta", "mine"); res.status != 200 || res.info.Provider != "~ta.e1" {
		t.Errorf("ta's mine: %d on %q", res.status, res.info.Provider)
	}
	if res := e.chat("tb", "k-tb", "mine"); res.status != 200 || res.info.Provider != "a" {
		t.Errorf("tb's mine: %d on %q", res.status, res.info.Provider)
	}
}

// TestSaturationAnswersRetryable (B C6): with nothing eligible and one
// candidate only saturated, the answer is the retryable 429, whatever
// excluded the others.
func TestSaturationAnswersRetryable(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "p", Deny: []string{"*@a", "*@b"}}}
	})
	e.data.Tenants["ta"].Policy = "p"
	e.data.Endpoints["ta/e1"].MaxConcurrency = 1
	e.publish()
	p := e.g.current().overlay("ta").handles["m@~ta.e1"].prov
	if !p.Acquire() {
		t.Fatal("no slot")
	}
	defer p.Release()
	res := e.chat("ta", "k-ta", "m@~ta.e1")
	if res.status != http.StatusTooManyRequests || res.err.Code != codeTenantCredentialSaturated {
		t.Errorf("pinned: %d %+v", res.status, res.err)
	}
	res = e.chat("ta", "k-ta", "m") // a and b denied, ~ta.a priced 5 and free, e1 saturated
	if res.status != 200 || res.info.Provider != "~ta.a" {
		t.Errorf("m: %d on %q %+v", res.status, res.info.Provider, res.err)
	}
}

// TestKeylessEndpointRefusalWording (B C7): an endpoint without a key that
// refuses the gateway never tells the tenant to replace a credential.
func TestKeylessEndpointRefusalWording(t *testing.T) {
	e := newEndpointEnv(t, nil)
	e.endpoint("a").script("", &providers.Error{Kind: providers.KindAuth, Status: 403, Message: "forbidden"})
	for range 2 {
		res := e.chat("ta", "k-ta", "m@~ta.a")
		if res.err == nil || strings.Contains(res.err.Message, "credential") || strings.Contains(res.err.Message, "API key") {
			t.Errorf("%d %+v", res.status, res.err)
		}
	}
}

// TestModelsListsTenantModels (B C8): /v1/models lists the caller's own
// tenant-only models, never another tenant's.
func TestModelsListsTenantModels(t *testing.T) {
	e := newEndpointEnv(t, nil)
	list := func(tenant, key string) []string {
		ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: tenant, KeyID: key})
		var ids []string
		for _, m := range e.g.current().ListModels(ctx) {
			ids = append(ids, m.ID)
		}
		return ids
	}
	if ids := list("ta", "k-ta"); !strings.Contains(strings.Join(ids, ","), "mine") {
		t.Errorf("ta's list %q", ids)
	}
	if ids := list("tb", "k-tb"); strings.Contains(strings.Join(ids, ","), "mine") {
		t.Errorf("tb's list %q", ids)
	}
}

// TestHandlesFallbackRefuses (B C9): the unreachable fallback of handlesOf
// refuses every attempt instead of lifting the limits.
func TestHandlesFallbackRefuses(t *testing.T) {
	e := newEndpointEnv(t, nil)
	_, p := e.g.current().handlesOf(nil, &catalog.Deployment{ID: "x@~zz.q", Provider: "~zz.q"})
	if p.Acquire() {
		t.Error("the fallback handle admitted an attempt")
	}
}

// TestLoopDetected (A's C1): requests to tenant endpoints carry the
// gateway's hop id after the client's hops; a request that carries the
// gateway's own hop id, or too many, is refused with 508 before routing.
func TestLoopDetected(t *testing.T) {
	var mu sync.Mutex
	var hops []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hops = append(hops, strings.Join(r.Header.Values(HeaderHop), ","))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.ControlPlane.Endpoints.Egress = config.Egress{AllowCIDRs: []string{"127.0.0.0/8"}, AllowedPorts: []int{p}, AllowHTTP: true}
	})
	e.data.Endpoints["ta/a"].BaseURL = srv.URL + "/v1"
	e.publish()
	reg := prometheus.NewRegistry()
	g, err := New(Options{
		Config: e.cfg, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Registry: reg, Ledger: e.sink,
		Directory: e.dir.Load, Credentials: secrets.NewCredentialResolver(secrets.ResolverOptions{KMS: e.kms}),
		Installation: "inst-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	g.current().adapters["a"], g.current().adapters["b"] = e.a, e.b
	own := HopID("inst-test")
	serve := func(hop ...string) exchangeResult {
		ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "ta", KeyID: "k-ta"})
		h := http.Header{}
		for _, v := range hop {
			h.Add(HeaderHop, v)
		}
		x := &hdrExchange{recExchange: recExchange{body: []byte(`{"model":"m@~ta.a","messages":[{"role":"user","content":"hi"}]}`)}, header: h}
		g.ChatCompletions(ctx, x)
		return x.res
	}
	if res := serve("other-gateway"); res.status != 200 {
		t.Fatalf("%d %+v", res.status, res.err)
	}
	mu.Lock()
	got := hops[len(hops)-1]
	mu.Unlock()
	if got != "other-gateway,"+own || strings.Contains(got, "inst-test") {
		t.Errorf("hop header sent %q", got)
	}
	n := len(hops)
	if res := serve("x, " + own); res.status != http.StatusLoopDetected || res.err.Code != codeLoopDetected {
		t.Errorf("own hop: %d %+v", res.status, res.err)
	}
	if res := serve(strings.Repeat("h,", maxHops) + "h"); res.status != http.StatusLoopDetected {
		t.Errorf("too many hops: %d", res.status)
	}
	if len(hops) != n {
		t.Error("a looping request reached the endpoint")
	}
}
