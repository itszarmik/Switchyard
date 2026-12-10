package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"switchyard/internal/server"
)

// Review round 2, C1: POST /admin/v1/explain explains a request on the
// live gateway, as a key or tenant of the directory in force: the operator
// gets the full trace, a tenant admin token its own tenant's keys only,
// with the explain endpoint's view.

// adminExplain calls the handler as actor with body.
func (e *policyEnv) adminExplain(actor server.AdminActor, body string) (int, string) {
	r := httptest.NewRequest(http.MethodPost, "/admin/v1/explain", strings.NewReader(body))
	r = r.WithContext(server.WithActor(r.Context(), actor))
	w := httptest.NewRecorder()
	e.g.AdminExplainHandler().ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestAdminExplain(t *testing.T) {
	e := newPolicyEnv(t)
	e.setPolicies(t, map[string]string{
		"ops": `{"extends":"gold","rules":[` +
			`{"name":"internal","when":"header(\"X-Internal-Override\") == \"letmein-7731\"","set":{"deny":[]}}]}`,
		"~dbt.loose": `{"extends":"ops","rules":[{"name":"mine","when":"header(\"X-Mine\") == \"own-secret\"","set":{"max_cost_per_request_usd":"1"}}]}`,
	})
	req := `"request":{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	operator, tenant, other := server.AdminActor{}, server.AdminActor{TenantID: "dbt", TokenID: "t"}, server.AdminActor{TenantID: "ct", TokenID: "o"}

	// The operator: the live directory's database tenant and key, and
	// every rule's condition.
	s, b := e.adminExplain(operator, `{"tenant":"dbt","key":"k2","headers":{"x-mine":"no"},`+req+`}`)
	if s != http.StatusOK || !strings.Contains(b, `"rule_trace"`) || !strings.Contains(b, "letmein-7731") || !strings.Contains(b, "own-secret") {
		t.Errorf("operator: %d %s", s, b)
	}
	// The tenant's token: its own rules' conditions, the operator's by
	// name only; its own tenant by default.
	s, b = e.adminExplain(tenant, `{"key":"k2",`+req+`}`)
	if s != http.StatusOK || strings.Contains(b, "letmein-7731") || !strings.Contains(b, `"rule": "internal"`) || !strings.Contains(b, "own-secret") {
		t.Errorf("tenant token: %d %s", s, b)
	}
	// Another tenant's keys are unknown to it.
	for _, body := range []string{`{"tenant":"dbt","key":"k2",` + req + `}`, `{"key":"k2",` + req + `}`} {
		if s, b := e.adminExplain(other, body); s != http.StatusBadRequest || !strings.Contains(b, "unknown_") {
			t.Errorf("another tenant's token, %s: %d %s", body, s, b)
		}
	}
	for _, tt := range []struct{ body, code string }{
		{`{"tenant":"nobody",` + req + `}`, "unknown_tenant"},
		{`{"tenant":"dbt","key":"nokey",` + req + `}`, "unknown_key"},
		{`{"tenant":"dbt"}`, "invalid_request"},
		{`{"tenant":"dbt","request":"x"}`, "invalid_request"},
		{`{"tenant":"dbt","extra":1,` + req + `}`, "invalid_request"},
		{`{"tenant":"dbt","request":{"model":"nope","messages":[{"role":"user","content":"hi"}]}}`, "model_not_found"},
	} {
		if s, b := e.adminExplain(operator, tt.body); s/100 != 4 || !strings.Contains(b, `"`+tt.code+`"`) {
			t.Errorf("%s: %d %s, want %s", tt.body, s, b, tt.code)
		}
	}
	// A tenant without a key: the tenant's settings, no key's.
	if s, b := e.adminExplain(operator, `{"tenant":"dbt",`+req+`}`); s != http.StatusOK {
		t.Errorf("tenant only: %d %s", s, b)
	}
}
