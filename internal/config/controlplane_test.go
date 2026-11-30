package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestControlPlaneValidation(t *testing.T) {
	const pg = "storage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	env := map[string]string{"DSN": "postgres://db/switchyard"}
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{name: "off by default", yaml: ""},
		{name: "on with postgres", yaml: pg + "control_plane: {enabled: true}\n"},
		{
			name:  "on without postgres",
			yaml:  "control_plane: {enabled: true}\n",
			wants: []want{errAt("control_plane.enabled", "requires storage.ledger.driver postgres")},
		},
		{
			name:  "poll interval too short",
			yaml:  pg + "control_plane: {enabled: true, poll_interval: 50ms}\n",
			wants: []want{errAt("control_plane.poll_interval", "must be at least 100ms, got 50ms")},
		},
		{name: "staleness at three intervals", yaml: pg + "control_plane: {enabled: true, poll_interval: 1s, max_staleness: 3s}\n"},
		{
			name:  "staleness under three intervals",
			yaml:  pg + "control_plane: {enabled: true, poll_interval: 1s, max_staleness: 2999ms}\n",
			wants: []want{errAt("control_plane.max_staleness", "at least 3 × control_plane.poll_interval (3s)")},
		},
		{
			name:  "staleness under three default intervals",
			yaml:  pg + "control_plane: {enabled: true, max_staleness: 10s}\n",
			wants: []want{errAt("control_plane.max_staleness", "(15s)")},
		},
		{
			name:  "staleness under a second",
			yaml:  pg + "control_plane: {enabled: true, poll_interval: 100ms, max_staleness: 900ms}\n",
			wants: []want{errAt("control_plane.max_staleness", "must be at least 1s")},
		},
		{name: "staleness at a second", yaml: pg + "control_plane: {enabled: true, poll_interval: 100ms, max_staleness: 1s}\n"},
		{
			name:  "negative staleness",
			yaml:  pg + "control_plane: {max_staleness: -1s}\n",
			wants: []want{errAt("control_plane.max_staleness", "must not be negative")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := problemsOf(t, "version: 1\n"+tc.yaml, env, nil)
			checkProblems(t, got, tc.wants...)
		})
	}
}

// TestControlPlaneNoTenantsWarning: without config tenants, the warning
// that every request will be refused is left out when the control plane,
// which adds tenants of its own, is on.
func TestControlPlaneNoTenantsWarning(t *testing.T) {
	env := map[string]string{"DSN": "postgres://db/switchyard"}
	const pg = "version: 1\nstorage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	for yaml, want := range map[string]bool{pg: true, pg + "control_plane: {enabled: true}\n": false} {
		got := slices.ContainsFunc(problemsOf(t, yaml, env, nil), isNoTenantsWarning)
		if got != want {
			t.Errorf("%q: no-tenants warning %v, want %v", yaml, got, want)
		}
	}
}

func TestControlPlaneDefaults(t *testing.T) {
	c := mustLoad(t, "version: 1\n", nil, nil).Config()
	if got := c.ControlPlane; got.Enabled || got.PollInterval.Std() != 5*time.Second || got.MaxStaleness != 0 {
		t.Errorf("control_plane = %+v, want off, poll_interval 5s, max_staleness 0", got)
	}
	found := false
	for _, p := range RestartOnly() {
		found = found || p == "control_plane.enabled"
	}
	if !found {
		t.Error("control_plane.enabled is not restart-only")
	}
}

// checkTenantConfig is the configuration CheckTenant resolves tenants
// against: one policy and the built-in profiles.
func checkTenantConfig(t *testing.T) *Config {
	t.Helper()
	return mustLoad(t, `version: 1
policies:
  - {id: gold, allowed_profiles: [cheap]}
`, nil, nil).Config()
}

func TestCheckTenant(t *testing.T) {
	c := checkTenantConfig(t)
	price := func(s string) Price { return mustPrice(t, s) }
	tests := []struct {
		name   string
		tenant Tenant
		want   []string // "path: message substring"
	}{
		{name: "minimal", tenant: Tenant{ID: "acme"}},
		{
			name: "everything valid",
			tenant: Tenant{
				ID: "acme", Policy: "gold", RateLimit: RateLimit{RequestsPerMinute: 60},
				Budgets: []Budget{
					{Scope: "tenant", Window: "month", LimitUSD: price("100"), SoftAt: 0.8, SoftProfile: "cheap"},
					{Scope: "key", Window: "day", LimitUSD: price("5"), OnExhausted: "notify"},
				},
				Keys: []APIKey{{ID: "k1", Hash: keyHash("a"), Tags: []string{"prod"}, Policy: "gold", RateLimit: &RateLimit{RequestsPerMinute: 10}}},
			},
		},
		{name: "bad id", tenant: Tenant{ID: "Acme!"}, want: []string{"id: must match"}},
		{name: "missing id", tenant: Tenant{}, want: []string{"id: required"}},
		{name: "unknown policy", tenant: Tenant{ID: "acme", Policy: "silver"}, want: []string{`policy: unknown policy "silver"`}},
		{
			name: "budget rules",
			tenant: Tenant{ID: "acme", Budgets: []Budget{
				{Scope: "team", Window: "week", LimitUSD: price("0")},
				{Scope: "tenant", Window: "day", LimitUSD: price("1"), SoftAt: 1.5},
				{Scope: "tenant", Window: "day", LimitUSD: price("2")},
				{Scope: "tenant", Window: "month", LimitUSD: price("2"), SoftProfile: "nope"},
			}},
			want: []string{
				`budgets[0].limit_usd: must be greater than 0`,
				`budgets[0].on_exhausted: `,
				`budgets[0].scope: `,
				`budgets[0].window: `,
				`budgets[1].on_exhausted: `,
				`budgets[1].soft_at: must be greater than 0 and less than 1`,
				`budgets[2]: duplicate budget`,
				`budgets[2].on_exhausted: `,
				`budgets[3].on_exhausted: `,
				`budgets[3].soft_profile: requires soft_at`,
				`budgets[3].soft_profile: unknown profile "nope"`,
			},
		},
		{
			name:   "rate limit out of range",
			tenant: Tenant{ID: "acme", RateLimit: RateLimit{RequestsPerMinute: -1}},
			want:   []string{"rate_limit.requests_per_minute: must be between 0 and"},
		},
		{
			name: "key rules",
			tenant: Tenant{ID: "acme", Keys: []APIKey{
				{ID: "k1", Hash: "sy_plaintext", Tags: []string{"Prod"}, Policy: "silver", RateLimit: &RateLimit{Burst: -2}},
			}},
			want: []string{
				"keys[0].hash: must be sha256: followed by 64 lowercase hex characters; this looks like a plaintext API key",
				`keys[0].policy: unknown policy "silver"`,
				"keys[0].rate_limit.burst: must be between 0 and",
				"keys[0].tags[0]: must match",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tenant := tc.tenant
			// on_exhausted is left unset on purpose in the budget rules
			// case, which checks that CheckTenant reports a missing one.
			if tc.name != "budget rules" {
				ApplyTenantDefaults(&tenant, nil)
			}
			got := CheckTenant(c, &tenant)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d problems, want %d:\n%s", len(got), len(tc.want), formatProblems(got))
			}
			for i, p := range got {
				path, msg, _ := strings.Cut(tc.want[i], ": ")
				if p.Path != path || !strings.Contains(p.Message, msg) || p.Severity != SeverityError || p.File != "" {
					t.Errorf("problem %d = %s, want %s", i, p, tc.want[i])
				}
			}
		})
	}
}

func TestApplyTenantDefaults(t *testing.T) {
	tenant := Tenant{
		ID: "acme", RateLimit: RateLimit{RequestsPerMinute: 600},
		Budgets: []Budget{{Scope: "tenant", Window: "day"}},
		Keys: []APIKey{
			{ID: "k1", RateLimit: &RateLimit{RequestsPerMinute: 60, Burst: 0}},
			{ID: "k2", RateLimit: &RateLimit{RequestsPerMinute: 60, Burst: 0}},
		},
	}
	ApplyTenantDefaults(&tenant, func(path string) bool { return path == "keys[1].rate_limit.burst" })
	if tenant.RateLimit.Burst != 100 || tenant.Budgets[0].OnExhausted != BudgetBlock ||
		tenant.Keys[0].RateLimit.Burst != 10 || tenant.Keys[1].RateLimit.Burst != 0 {
		t.Errorf("defaults: rate %+v, budget %+v, keys %+v %+v; want burst 100, on_exhausted block, key bursts 10 and 0 (explicit)",
			tenant.RateLimit, tenant.Budgets[0], *tenant.Keys[0].RateLimit, *tenant.Keys[1].RateLimit)
	}
}
