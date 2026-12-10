package policy

import (
	"strings"
	"testing"

	"switchyard/internal/config"
)

// sharedConfig is an operator policy shared by every tenant, with a rule
// whose when expression names another tenant's key and an internal header
// value.
const sharedConfig = catalog + `
policies:
  - id: default
    baseline_model: m
    rules:
      - name: vip
        when: 'key.id in ["globex-prod", "initech-batch"] && header("X-Internal-Token") == "hunter2"'
        set: {profile: quality}
routing:
  profiles:
    cheap: {min_quality: 0.65}
    balanced: {min_quality: 0.8}
    quality: {min_quality: 0.92}
`

// Review round 1, A4: an API key's trace never shows the operator's
// expression text; the operator's trace does.
func TestTraceHidesOperatorExpressionText(t *testing.T) {
	e, _ := newEngine(t, sharedConfig)
	tn := config.Tenant{ID: "acme"}
	r := Request{Model: "auto", KeyID: "acme-prod"}
	for _, rt := range e.Trace(tn, "acme-prod", r) {
		if strings.Contains(rt.Failed, "globex") || strings.Contains(rt.Failed, "hunter2") {
			t.Errorf("acme's trace shows the operator's expression: rule %s failed %q", rt.Rule, rt.Failed)
		}
		if rt.Rule == "vip" && rt.Failed != ConditionNotMet {
			t.Errorf("vip failed %q, want %q", rt.Failed, ConditionNotMet)
		}
	}
	full := e.TraceFull(tn, "acme-prod", r)
	if len(full) != 1 || !strings.Contains(full[0].Failed, "globex-prod") {
		t.Errorf("the operator's trace = %+v", full)
	}
}
