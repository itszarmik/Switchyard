package config

import (
	"slices"
	"strconv"
	"testing"
)

// Tenant endpoints' configuration (DESIGN §17.3).

func TestEndpointsDefaults(t *testing.T) {
	c := mustLoad(t, catalogYAML(chatModel("", ""), "policies: [{id: p}]\n"), nil, nil).Config()
	e := c.ControlPlane.Endpoints
	if e.Enabled || e.MaxPerTenant != DefaultEndpointsPerTenant || e.MaxModels != DefaultEndpointModels ||
		e.Timeouts.Total != Duration(defaultTotalTimeout) || !slices.Equal(e.Egress.AllowedPorts, []int{443}) || e.Egress.AllowHTTP {
		t.Errorf("defaults %+v", e)
	}
	if c.Policies[0].TenantEndpoints != TenantEndpointsAllow {
		t.Errorf("policy default %q", c.Policies[0].TenantEndpoints)
	}
}

func TestEndpointsValidation(t *testing.T) {
	const pg = "version: 1\nstorage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	env := map[string]string{"DSN": "postgres://db/switchyard"}
	cp := func(ep string) string { return pg + "control_plane: {enabled: true, endpoints: " + ep + "}\n" }
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"on", cp("{enabled: true, egress: {allow_cidrs: [10.200.0.0/16], allow_hosts: [\"*.openai.azure.com\"]}}"), nil},
		{"without the control plane", "version: 1\ncontrol_plane: {endpoints: {enabled: true}}\n",
			[]want{errAt("control_plane.endpoints.enabled", "requires control_plane.enabled")}},
		{"limits", cp("{max_per_tenant: 1000, max_models: -1}"),
			[]want{errAt("control_plane.endpoints.max_per_tenant", "between 1 and 100"), errAt("control_plane.endpoints.max_models", "between 1 and 200")}},
		{"concurrency", cp("{max_concurrency: {default: 9, max: 8}}"),
			[]want{errAt("control_plane.endpoints.max_concurrency.default", "at most max (8)")}},
		{"negative concurrency", pg + "control_plane: {enabled: true, credentials: {max_concurrency: {max: -1}}}\n",
			[]want{errAt("control_plane.credentials.max_concurrency.max", "must not be negative")}},
		{"bad cidr", cp("{egress: {allow_cidrs: [10.0.0.1/8], deny_cidrs: [nope]}}"),
			[]want{errAt("control_plane.endpoints.egress.allow_cidrs[0]", ""), errAt("control_plane.endpoints.egress.deny_cidrs[0]", "")}},
		{"bad port", cp("{egress: {allowed_ports: [0]}}"),
			[]want{errAt("control_plane.endpoints.egress.allowed_ports[0]", "")}},
		{"http warns", cp("{egress: {allow_http: true}}"),
			[]want{warnAt("control_plane.endpoints.egress.allow_http", "unencrypted")}},
		{"policy value", catalogYAML(chatModel("", ""), "policies: [{id: p, tenant_endpoints: maybe}]\n"),
			[]want{errAt("policies[0].tenant_endpoints", "")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, tt.yaml, env, nil), tt.wants...)
		})
	}
}

func TestConcurrencyLimitEffective(t *testing.T) {
	for _, tc := range []struct {
		l       ConcurrencyLimit
		v, want int
	}{
		{ConcurrencyLimit{}, 0, 0}, {ConcurrencyLimit{}, 5, 5},
		{ConcurrencyLimit{Default: 3}, 0, 3}, {ConcurrencyLimit{Default: 3}, 7, 7},
		{ConcurrencyLimit{Max: 4}, 0, 4}, {ConcurrencyLimit{Max: 4}, 9, 4}, {ConcurrencyLimit{Default: 2, Max: 4}, 0, 2},
	} {
		if got := tc.l.Effective(tc.v); got != tc.want {
			t.Errorf("%+v.Effective(%d) = %d, want %d", tc.l, tc.v, got, tc.want)
		}
	}
}

// TestReservedMetricLabels (P17 review B7): a provider or model may not
// take an id the metrics use for every tenant endpoint, model or
// credential.
func TestReservedMetricLabels(t *testing.T) {
	root := `version: 1
providers:
  - {id: tenant_endpoint, type: openai, base_url: "https://api.example.com/v1", api_key: k}
  - {id: tenant_credential, type: openai, base_url: "https://api.example.com/v1", api_key: k}
models:
  - id: tenant_model
    deployments:
      - {provider: tenant_endpoint, upstream_model: x, pricing: {input: 1, output: 1}}
`
	got := problemsOf(t, root, nil, nil)
	for _, path := range []string{"providers[0].id", "providers[1].id", "models[0].id"} {
		if !slices.ContainsFunc(got, func(p Problem) bool { return p.Path == path && p.Severity == SeverityError }) {
			t.Errorf("no error at %s: %v", path, got)
		}
	}
}

// TestEndpointsAllowCIDRBreadth (P17 review A1): allow_cidrs broader than
// /8 (IPv4) or /32 (IPv6) is refused.
func TestEndpointsAllowCIDRBreadth(t *testing.T) {
	const cp = "version: 1\nstorage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\ncontrol_plane: {enabled: true, endpoints: {enabled: true, egress: {allow_cidrs: [0.0.0.0/0, \"::/0\", 10.0.0.0/7, \"fc00::/7\"]}}}\n"
	got := problemsOf(t, cp, map[string]string{"DSN": "postgres://db/x"}, nil)
	for i := range 4 {
		path := "control_plane.endpoints.egress.allow_cidrs[" + strconv.Itoa(i) + "]"
		if !slices.ContainsFunc(got, func(p Problem) bool { return p.Path == path && p.Severity == SeverityError }) {
			t.Errorf("no error at %s: %v", path, got)
		}
	}
}
