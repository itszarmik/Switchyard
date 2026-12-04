package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
)

// Regression tests of P17's review round 2 (reviewer B), ported from the
// probes.

// TestVerifyEndpointLeavesLiveStateAlone (B20): verifying a body that may
// never be stored changes no live endpoint's limit and registers no
// handle.
func TestVerifyEndpointLeavesLiveStateAlone(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.ControlPlane.Endpoints.MaxConcurrency = config.ConcurrencyLimit{Max: 8}
	})
	e.data.Endpoints["ta/e1"].MaxConcurrency = 1
	e.publish()
	live := e.g.current().overlay("ta").handles["m@~ta.e1"].prov
	proposed := *e.data.Endpoints["ta/e1"]
	proposed.MaxConcurrency = 8
	if err := e.g.VerifyEndpoint(context.Background(), &proposed, ""); err == nil {
		t.Fatal("verifying an unreachable endpoint succeeded")
	}
	if live.Max() != 1 {
		t.Errorf("verification changed the live endpoint's max_concurrency to %d", live.Max())
	}
	ghost := proposed
	ghost.ID = "never-stored"
	_ = e.g.VerifyEndpoint(context.Background(), &ghost, "")
	e.g.endpoints.mu.RLock()
	_, kept := e.g.endpoints.provs[ghost.ProviderID()]
	n := len(e.g.endpoints.eps)
	e.g.endpoints.mu.RUnlock()
	if kept || n != 2 {
		t.Errorf("verification registered state (handle %v, %d entries)", kept, n)
	}
}

// TestVerifyEndpointRacesBuilds (B20): verifications concurrent with
// overlay builds and prunes share no state (run with -race; without it,
// the old code could crash the process with a concurrent map write).
func TestVerifyEndpointRacesBuilds(t *testing.T) {
	e := newEndpointEnv(t, nil)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	base := *e.data.Endpoints["ta/e1"]
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ep := base
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				ep.ID = []string{"v1", "v2", "e1"}[i%3]
				_ = e.g.VerifyEndpoint(context.Background(), &ep, "")
			}
		}()
	}
	for i := range 300 {
		rep := *e.data.Endpoints["ta/a"]
		rep.Version = int64(100 + i)
		e.data.Endpoints["ta/a"] = &rep
		e.publish()
		e.g.PruneEndpoints(e.dir.Load())
		_ = e.g.current().overlay("ta")
	}
	close(stop)
	wg.Wait()
}

// TestTenantModelKeepsNameOverAutoAlias (B21): an operator alias of a
// tenant-only model's name to auto never takes the name over for the
// tenant, even when nothing of the tenant's could serve auto.
func TestTenantModelKeepsNameOverAutoAlias(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "p", BaselineModel: "m"}}
		cfg.Aliases = map[string]string{"mine": "auto"}
	})
	e.data.Tenants["ta"].Policy = "p"
	e.data.Tenants["tb"].Policy = "p"
	e.publish()
	if res := e.chat("ta", "k-ta", "mine"); res.status != 200 || res.info.Model != "mine" || res.info.Provider != "~ta.e1" {
		t.Errorf("ta's mine: model %q on %q (%d %+v)", res.info.Model, res.info.Provider, res.status, res.err)
	}
	e.data.Endpoints["ta/e1"].Models = e.data.Endpoints["ta/e1"].Models[1:]
	e.data.Endpoints["ta/e1"].Version = 50
	delete(e.data.Endpoints, "ta/a")
	e.publish()
	if res := e.chat("ta", "k-ta", "mine"); res.info.Provider != "~ta.e1" {
		t.Errorf("ta's mine went to %q", res.info.Provider)
	}
	// Other tenants get the operator's alias.
	if res := e.chat("tb", "k-tb", "mine"); res.status != 200 || res.info.Provider == "~ta.e1" {
		t.Errorf("tb's mine: %d on %q", res.status, res.info.Provider)
	}
}

// TestModelsListScopedAndPolicyAware (B C8 and the round-2 concern):
// tenant-only models are listed for their tenant only, never for an
// anonymous caller, and not under a policy with tenant_endpoints: deny.
func TestModelsListScopedAndPolicyAware(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "noep", TenantEndpoints: config.TenantEndpointsDeny}}
	})
	ids := func(tenant, key string) []string {
		ctx := context.Background()
		if tenant != "" {
			ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, KeyID: key})
		}
		var out []string
		for _, m := range e.g.ListModels(ctx) {
			out = append(out, m.ID)
		}
		return out
	}
	if got := ids("ta", "k-ta"); !slices.Contains(got, "mine") {
		t.Errorf("ta's list %q", got)
	}
	if got := ids("tb", "k-tb"); slices.Contains(got, "mine") {
		t.Errorf("tb's list %q", got)
	}
	if got := ids("", ""); slices.Contains(got, "mine") {
		t.Errorf("anonymous list %q", got)
	}
	e.data.Tenants["ta"].Policy = "noep"
	e.publish()
	if got := ids("ta", "k-ta"); slices.Contains(got, "mine") {
		t.Errorf("under tenant_endpoints: deny, ta's list %q", got)
	}
}

// TestSlotsBalancedAcrossReplaces (B1 under load): 2,000 requests while
// the endpoint is replaced every 50 (limit alternating 3 and 2) and the
// app prunes: one handle throughout, never more than 3 in flight, 0 at the
// end.
func TestSlotsBalancedAcrossReplaces(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "h", Hedging: config.HedgingPolicy{Enabled: true, Delay: "1ms", MaxExtraCostRatio: 1000, BudgetRatio: 1}}}
		cfg.Routing.Fallback.RetriesPerDeployment = 1
		cfg.Routing.Breaker.ConsecutiveFailures, cfg.Routing.Breaker.MinRequests = 100000, 100000
	})
	e.data.Tenants["ta"].Policy = "h"
	e.data.Endpoints["ta/e1"].MaxConcurrency = 3
	e.data.Credentials["ta/cred_e1"].MaxConcurrency = 2
	e.publish()
	s := e.g.current()
	s.adapters["a"], s.adapters["b"] = slowAdapter{}, slowAdapter{}
	e.g.endpoints.newAdapter = func(*controlplane.Endpoint) providers.Adapter { return slowAdapter{} }
	prov := s.overlay("ta").handles["m@~ta.e1"].prov
	var peak atomic.Int64
	stopWatch := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			if n := prov.InFlight(); n > peak.Load() {
				peak.Store(n)
			}
		}
	}()
	var wg sync.WaitGroup
	for i := range 2000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			model := []string{"m", "mine", "m@~ta.e1", "auto"}[i%4]
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(2000+rand.IntN(30000))*time.Microsecond)
			defer cancel()
			ctx = reqctx.WithLogger(ctx, slog.New(slog.NewJSONHandler(e.logs, nil)))
			ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "ta", KeyID: "k-ta"})
			x := &hdrExchange{recExchange: recExchange{body: fmt.Appendf(nil, `{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%v}`, model, i%2 == 0)}}
			e.g.ChatCompletions(ctx, x)
		}()
		if i%50 == 0 {
			rep := *e.data.Endpoints["ta/e1"]
			rep.Version = int64(1000 + i)
			rep.MaxConcurrency = 2 + (i/50)%2
			e.data.Endpoints["ta/e1"] = &rep
			e.publish()
			e.g.PruneEndpoints(e.dir.Load())
		}
	}
	wg.Wait()
	close(stopWatch)
	if p := e.g.current().overlay("ta").handles["m@~ta.e1"].prov; p != prov || p.InFlight() != 0 {
		t.Errorf("handle replaced (%v) or %d in flight", p != prov, p.InFlight())
	}
	if peak.Load() > 3 {
		t.Errorf("%d attempts in flight, above the cap of 3", peak.Load())
	}
}

// TestCredentialLimitFreedAfterLastAttempt (B23): a credential's handle
// forgotten while an attempt holds it is dropped when that attempt ends.
func TestCredentialLimitFreedAfterLastAttempt(t *testing.T) {
	e := newEndpointEnv(t, nil)
	c := e.data.Credentials["tc/cred_a"]
	h := e.g.current().credLimit(c)
	if h == nil || !h.Acquire() {
		t.Fatal("no handle")
	}
	e.g.ForgetCredentialLimit(c.TenantID, c.Provider)
	e.g.credLimits.mu.RLock()
	_, during := e.g.credLimits.m[c.TenantID+"/"+c.Provider]
	e.g.credLimits.mu.RUnlock()
	if !during {
		t.Error("the handle was dropped with an attempt in flight")
	}
	h.Release()
	e.g.credLimits.mu.RLock()
	_, after := e.g.credLimits.m[c.TenantID+"/"+c.Provider]
	e.g.credLimits.mu.RUnlock()
	if after {
		t.Error("the handle stays after its last attempt ended")
	}
}

// TestOldSnapshotOverlayNotCached (B24): a request still on the replaced
// snapshot gets an overlay for it, which is not cached.
func TestOldSnapshotOverlayNotCached(t *testing.T) {
	e := newEndpointEnv(t, nil)
	old := e.g.current()
	cfg := *e.cfg
	if err := e.g.Reload(&cfg, "v2"); err != nil {
		t.Fatal(err)
	}
	if ov := old.overlay("ta"); ov == nil || ov.snap != old {
		t.Fatal("the old snapshot's request got no overlay of its own")
	}
	e.g.endpoints.mu.RLock()
	pinned := e.g.endpoints.tenants["ta"]
	e.g.endpoints.mu.RUnlock()
	if pinned != nil && pinned.snap != e.g.current() {
		t.Error("an overlay of the replaced snapshot was cached")
	}
}
