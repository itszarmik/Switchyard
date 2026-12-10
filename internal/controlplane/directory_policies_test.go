package controlplane

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/config"
)

// policyConfig is testConfig with gold's defaults applied, as loading
// gives them.
func policyConfig() *config.Config {
	cfg := testConfig()
	cfg.ControlPlane.Enabled, cfg.ControlPlane.Policies.Enabled = true, true
	for i := range cfg.Policies {
		config.ApplyPolicyDefaults(&cfg.Policies[i])
	}
	return cfg
}

// policyData returns Data with the tenants acme (base ops) and globex,
// keys and the database policies rows.
func policyData(t *testing.T, rows ...Policy) (*Data, map[string]string) {
	t.Helper()
	_, h1 := genKey(t)
	_, h2 := genKey(t)
	_, h3 := genKey(t)
	_, h4 := genKey(t)
	d := data(
		[]Tenant{{ID: "acme", Policy: "ops"}, {ID: "globex"}, {ID: "lost", Policy: "broken"}},
		[]Key{
			{ID: "k-own", TenantID: "acme", Hash: h1, Policy: "~acme.mine"},
			{ID: "k-other", TenantID: "globex", Hash: h2, Policy: "~acme.mine"},
			{ID: "k-ops", TenantID: "globex", Hash: h3, Policy: "ops"},
			{ID: "k-bad", TenantID: "globex", Hash: h4, Policy: "~globex.bad"},
		})
	d.Policies = map[string]*Policy{}
	for i := range rows {
		rows[i].Version = 1
		d.Policies[rows[i].ID] = &rows[i]
	}
	return d, nil
}

func TestDirectoryPolicies(t *testing.T) {
	cfg := policyConfig()
	d, _ := policyData(t,
		policyRow("ops", "", "gold", `{"extends":"gold","profile":"cheap"}`),
		policyRow("broken", "", "", `{"profile":"turbo"}`),
		policyRow("gold", "", "", `{}`),
		policyRow("~acme.mine", "acme", "ops", `{"extends":"ops","max_cost_per_request_usd":"0.01"}`),
		policyRow("~globex.bad", "globex", "~acme.mine", `{"extends":"~acme.mine"}`),
		policyRow("~nobody.x", "nobody", "", `{}`),
		policyRow("loop-a", "", "loop-b", `{"extends":"loop-b"}`),
		policyRow("loop-b", "", "loop-a", `{"extends":"loop-a"}`),
	)
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	dir := Build(BuildOptions{Config: cfg, Data: d, Metrics: m, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	set := dir.Policies()
	if set.Get("ops") == nil || set.Get("~acme.mine") == nil || set.Len() != 2 {
		t.Fatalf("valid policies: %v", set.Policies())
	}
	if f := set.Get("~acme.mine"); f.Profile != "cheap" || len(f.Chain()) != 3 {
		t.Errorf("flattened = %+v chain %v", f, f.Chain())
	}
	for id, want := range map[string]string{
		"broken": ReasonPolicyInvalid, "gold": ReasonIDCollision, "~globex.bad": ReasonPolicyExtends,
		"~nobody.x": ReasonPolicyTenant, "loop-a": ReasonPolicyExtends, "loop-b": ReasonPolicyExtends,
	} {
		if got := set.Skipped(id); got != want {
			t.Errorf("%s skipped for %q, want %q", id, got, want)
		}
	}
	// Tenants and keys that name a missing, skipped or foreign policy
	// fail closed.
	for kind, ids := range map[string][]string{"tenant": {"lost"}, "key": {"k-other", "k-bad"}} {
		for _, id := range ids {
			if dir.Skipped(kind, id) != ReasonDanglingPolicy {
				t.Errorf("%s %s is not skipped", kind, id)
			}
		}
	}
	if _, ok := dir.Caller("acme", "k-own"); !ok {
		t.Error("a key on its tenant's policy is skipped")
	}
	if _, ok := dir.Caller("globex", "k-ops"); !ok {
		t.Error("a key on an operator policy is skipped")
	}
	// Metrics never carry a tenant's policy name.
	if got := testutil.ToFloat64(m.policySkipped.WithLabelValues(config.LabelTenantPolicy, ReasonPolicyExtends)); got != 1 {
		t.Errorf("tenant_policy bad_extends = %v", got)
	}
	if got := testutil.ToFloat64(m.policySkipped.WithLabelValues("broken", ReasonPolicyInvalid)); got != 1 {
		t.Errorf("broken invalid_policy = %v", got)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		for _, mt := range mf.GetMetric() {
			for _, l := range mt.GetLabel() {
				if strings.Contains(l.GetValue(), "~") || strings.Contains(l.GetValue(), "globex") || strings.Contains(l.GetValue(), "nobody") {
					t.Errorf("%s carries a tenant string: %s", mf.GetName(), l.GetValue())
				}
			}
		}
	}
	if !strings.Contains(logs.String(), "policy=broken reason=invalid_policy") || !strings.Contains(logs.String(), "profile") {
		t.Errorf("log = %s", logs.String())
	}

	// Unchanged rows and configuration keep the set; a reload rebuilds it.
	again := Build(BuildOptions{Config: cfg, Data: d, Metrics: m, Previous: dir, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if again.Policies() != set {
		t.Error("an unchanged directory rebuilt its policies")
	}
	cfg2 := policyConfig()
	cfg2.Routing.Profiles = map[string]config.Profile{"best": {}}
	reloaded := Build(BuildOptions{Config: cfg2, Data: d, Metrics: m, Previous: again})
	if reloaded.Policies() == set || reloaded.Policies().Skipped("ops") != ReasonPolicyInvalid ||
		reloaded.Policies().Skipped("~acme.mine") != ReasonPolicyExtends {
		t.Errorf("after a reload that removes profile cheap: ops %q, mine %q",
			reloaded.Policies().Skipped("ops"), reloaded.Policies().Skipped("~acme.mine"))
	}
	if reloaded.Skipped("tenant", "acme") != ReasonDanglingPolicy {
		t.Error("a tenant on a policy a reload invalidated does not fail closed")
	}
}

// TestDirectoryDegradesUnavailableFeatures: a database policy that turns
// on a feature this replica does not run is compiled with it off and
// counted, never skipped (review round 1).
func TestDirectoryDegradesUnavailableFeatures(t *testing.T) {
	cfg := policyConfig()
	d, _ := policyData(t,
		policyRow("ops", "", "gold", `{"extends":"gold","cache":{"exact":{"enabled":true}},"prompt_cache":{"affinity":true}}`))
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	feats := &Features{ExactCache: false, SemanticCache: true, Shadow: true, PromptCacheAffinity: true}
	dir := Build(BuildOptions{Config: cfg, Data: d, Metrics: m, Features: feats, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	f := dir.Policies().Get("ops")
	if f == nil || f.Cache.Exact.Enabled || !f.PromptCache.AffinityOn() {
		t.Fatalf("ops = %+v", f)
	}
	if got := dir.Policies().Degraded("ops"); len(got) != 1 || got[0] != "exact_cache" {
		t.Errorf("degraded = %v", got)
	}
	if _, ok := dir.Caller("globex", "k-ops"); !ok {
		t.Error("a key on a degraded policy is skipped")
	}
	if got := testutil.ToFloat64(m.policyDegraded.WithLabelValues("ops", ReasonFeatureNotEnabled)); got != 1 {
		t.Errorf("switchyard_policy_degraded = %v", got)
	}
	if !strings.Contains(logs.String(), "features=exact_cache") {
		t.Errorf("log: %s", logs.String())
	}
	// With every feature, nothing is degraded and the series goes.
	all := &Features{ExactCache: true, SemanticCache: true, Shadow: true, PromptCacheAffinity: true}
	dir = Build(BuildOptions{Config: cfg, Data: d, Metrics: m, Features: all, Previous: dir})
	if !dir.Policies().Get("ops").Cache.Exact.Enabled || testutil.CollectAndCount(m.policyDegraded) != 0 {
		t.Error("the feature stays off, or its series stays")
	}
}

// TestPolicySkippedGaugeNeverEmpties: an update sets the new series and
// deletes only the stale ones; an unchanged skip keeps its series.
func TestPolicySkippedGaugeNeverEmpties(t *testing.T) {
	m, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	m.policiesSkipped(map[string]string{"a": ReasonPolicyInvalid, "~t.x": ReasonPolicyExtends})
	m.policiesSkipped(map[string]string{"a": ReasonPolicyInvalid, "b": ReasonPolicyInvalid})
	if got := testutil.ToFloat64(m.policySkipped.WithLabelValues("a", ReasonPolicyInvalid)); got != 1 {
		t.Errorf("a = %v", got)
	}
	if n := testutil.CollectAndCount(m.policySkipped); n != 2 {
		t.Errorf("%d series, want a and b", n)
	}
}
