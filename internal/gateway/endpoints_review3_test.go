package gateway

// Regression tests of P17's review round 3 (reviewer B), ported from the
// probes.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
)

// TestVerifyEndpointLeavesNoConnections: repeated verifications
// through the throwaway adapter leave no open connection to the endpoint
// and no lingering transport goroutines (confirmation).
func TestVerifyEndpointLeavesNoConnections(t *testing.T) {
	var open atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.ControlPlane.Endpoints.Egress = config.Egress{AllowCIDRs: []string{"127.0.0.0/8"}, AllowHTTP: true, AllowedPorts: []int{port}}
	})
	ep := *e.data.Endpoints["ta/e1"]
	ep.BaseURL = "http://127.0.0.1:" + strconv.Itoa(port) + "/v1"
	before := runtime.NumGoroutine()
	for range 50 {
		if err := e.g.VerifyEndpoint(context.Background(), &ep, "k"); err != nil {
			t.Fatalf("verify: %v", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Errorf("%d connections to the endpoint left open after 50 verifications", n)
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+5 {
		t.Errorf("goroutines %d -> %d after 50 verifications", before, after)
	}
	_ = controlplane.AuthNone
}

// TestRetiredHandleReusedNotDropped (B30): a credential's handle retired
// by forget while an attempt holds it is taken back when the tenant
// creates a credential for the provider again, which cancels the pending
// drop: a request that planned with it and the later ones share one
// handle, never more attempts at once than the limit.
func TestRetiredHandleReusedNotDropped(t *testing.T) {
	e := newEndpointEnv(t, nil)
	c := *e.data.Credentials["tc/cred_a"]
	c.MaxConcurrency = 2
	s := e.g.current()
	h := s.credLimit(&c)
	if !h.Acquire() { // attempt A in flight
		t.Fatal("acquire")
	}
	e.g.ForgetCredentialLimit(c.TenantID, c.Provider) // its credential is deleted...
	again := c                                        // ...and created again for the provider
	again.ID = "cred_a2"
	planned := s.credLimit(&again) // request T1 plans with the shared handle
	if planned != h {
		t.Fatalf("the re-created credential got a fresh handle while A is in flight")
	}
	h.Release() // A ends: the armed OnIdle drops h from credLimits
	if !planned.Acquire() {
		t.Fatal("T1 acquire")
	}
	n := planned.InFlight()
	for range 2 { // T2, T3 plan and acquire
		if p := s.credLimit(&again); p.Acquire() {
			if p != planned {
				n += 1
			}
		}
	}
	if n > 2 {
		t.Errorf("the re-created credential (max_concurrency 2) has %d attempts in flight across a dropped and a fresh handle", n)
	}
}

// TestTenantModelAliasOnOtherPaths: with an operator alias mine->auto,
// ta's explain and legacy completions for its own model mine stay on its
// endpoint, while tb gets the alias (confirmation of B21 beyond chat).
func TestTenantModelAliasOnOtherPaths(t *testing.T) {
	e := newEndpointEnv(t, func(cfg *config.Config) {
		cfg.Policies = []config.Policy{{ID: "p", BaselineModel: "m"}}
		cfg.Aliases = map[string]string{"mine": "auto"}
	})
	e.data.Tenants["ta"].Policy = "p"
	e.data.Tenants["tb"].Policy = "p"
	e.data.Endpoints["ta/e1"].Models = e.data.Endpoints["ta/e1"].Models[1:]
	e.data.Endpoints["ta/e1"].Version = 50
	delete(e.data.Endpoints, "ta/a")
	e.publish()
	ta := e.explain(t, "ta", "k-ta", "mine")
	if _, ok := ta["mine@~ta.e1"]; !ok || len(ta) != 1 {
		t.Errorf("ta's explain of mine: %v", ta)
	}
	tb := e.explain(t, "tb", "k-tb", "mine")
	if _, ok := tb["mine@~ta.e1"]; ok || len(tb) == 0 {
		t.Errorf("tb's explain of mine: %v", tb)
	}
	if res := e.chat("tb", "k-tb", "mine"); res.info.Provider == "~ta.e1" {
		t.Errorf("tb served on ta's endpoint")
	}
}

// TestDeniedTenantModelCapturesNothing (B31): under tenant_endpoints:
// deny the tenant's endpoints are out of routing entirely, so its own
// model's name never hides the operator's catalog model or alias of that
// name from it.
func TestDeniedTenantModelCapturesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(cfg *config.Config)
	}{
		{"catalog model", func(cfg *config.Config) {
			cfg.Models = append(cfg.Models, config.Model{ID: "mine", Capabilities: []string{"streaming"}, Deployments: []config.Deployment{
				{Provider: "b", UpstreamModel: "mine-b", Pricing: price("1", "1")},
			}})
		}},
		{"alias", func(cfg *config.Config) { cfg.Aliases = map[string]string{"mine": "m"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEndpointEnv(t, func(cfg *config.Config) {
				tc.mutate(cfg)
				cfg.Policies = []config.Policy{{ID: "noep", TenantEndpoints: config.TenantEndpointsDeny}}
			})
			e.data.Tenants["ta"].Policy = "noep"
			e.publish()
			if res := e.chat("ta", "k-ta", "mine"); res.status != 200 {
				t.Errorf("ta (tenant_endpoints: deny) asking for the operator's %s mine: %d %+v", tc.name, res.status, res.err)
			}
		})
	}
}
