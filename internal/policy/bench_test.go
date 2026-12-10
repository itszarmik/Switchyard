package policy

import (
	"net/http"
	"testing"

	"switchyard/internal/config"
)

// benchRequest is a typical request: headers without policy headers, a
// key with tags, request tags.
func benchRequest() Request {
	return Request{
		Model: "auto", Task: "coding", Difficulty: 0.4, KeyID: "acme-prod", KeyTags: []string{"prod"},
		Headers: http.Header{"Content-Type": {"application/json"}, "X-Team": {"search"}},
		Tags:    map[string]string{"feature": "chat"}, Stream: true, EstInputTokens: 1200,
	}
}

// benchBodies are the database policies of BenchmarkResolve: an operator
// policy equal to the config's default, a tenant policy over it, and a
// policy with when rules.
var benchBodies = map[string]string{
	"ops-default": `{"baseline_model":"m","max_cost_per_request_usd":"0.50","allow":["m@*"],"deny":["m@b"],"prefer":["m@a"],
		"rules":[{"name":"staging-is-cheap","match":{"header":{"x-env":"staging"}},"set":{"profile":"cheap"}},
			{"name":"eu-keys-stay-in-eu","match":{"key_tags":["eu"]},"set":{"require_tags":["region_eu"]}},
			{"name":"code-needs-quality","match":{"task":"coding","difficulty_gte":0.5},"set":{"min_quality":0.85}}]}`,
	"~acme.mine": `{"extends":"ops-default","max_cost_per_request_usd":"0.10","deny":["m@c"]}`,
	"ops-when": `{"extends":"default","rules":[
		{"name":"search-team","when":"header(\"x-team\") == \"search\" && \"prod\" in key.tags && stream","set":{"profile":"cheap"}},
		{"name":"big","when":"est_input_tokens > 100000 || glob(model, \"gpt-*\")","set":{"min_quality":0.9}}]}`,
}

// BenchmarkResolve measures Resolve for a config policy, the same policy
// from the database, a tenant policy over it, and a policy with when
// rules (DESIGN §13). Allocations are the figure to watch: the overlay is
// built once, never per request.
func BenchmarkResolve(b *testing.B) {
	e, cfg := newEngine(&testing.T{}, mainConfig)
	o := overlay(b, e, cfg, benchBodies)
	r := benchRequest()
	cases := []struct {
		name   string
		eng    *Engine
		tenant config.Tenant
	}{
		{"config", e, cfg.Tenants[0]},
		{"database", o, config.Tenant{ID: "acme", Policy: "ops-default"}},
		{"tenant", o, config.Tenant{ID: "acme", Policy: "ops-default", Keys: []config.APIKey{{ID: "acme-prod", Policy: "~acme.mine"}}}},
		{"when", o, config.Tenant{ID: "acme", Policy: "ops-when"}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.eng.Resolve(c.tenant, "acme-prod", r); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestResolveAllocations pins the allocations of Resolve: a database
// operator policy costs what a config one does, and when rules add none.
func TestResolveAllocations(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, benchBodies)
	r := benchRequest()
	allocs := func(eng *Engine, tn config.Tenant) float64 {
		return testing.AllocsPerRun(200, func() {
			if _, err := eng.Resolve(tn, "acme-prod", r); err != nil {
				t.Fatal(err)
			}
		})
	}
	cfgAllocs := allocs(e, cfg.Tenants[0])
	if db := allocs(o, config.Tenant{ID: "acme", Policy: "ops-default"}); db != cfgAllocs {
		t.Errorf("database policy: %v allocations, config policy %v", db, cfgAllocs)
	}
	if w := allocs(o, config.Tenant{ID: "acme", Policy: "ops-when"}); w > cfgAllocs {
		t.Errorf("when policy: %v allocations, config policy %v", w, cfgAllocs)
	}
}
