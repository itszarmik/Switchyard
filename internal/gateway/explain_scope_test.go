package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"switchyard/internal/auth"
)

// Review round 1, A4/B3: the explain endpoint, open to every API key,
// shows the failing condition or sub-expression of the caller's own
// tenant's rules only; the operator's rules show their name and "condition
// not met". The operator's explanation (switchyard route explain) shows
// everything.

// explainAs serves POST /switchyard/v1/route/explain as tenant's key.
func (e *policyEnv) explainAs(tenant, key string) string {
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: tenant, KeyID: key})
	x := &hdrExchange{recExchange: recExchange{body: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)}}
	e.g.Explain(ctx, x)
	return x.res.body
}

func TestExplainHidesOperatorRuleLiterals(t *testing.T) {
	e := newPolicyEnv(t)
	e.setPolicies(t, map[string]string{
		"ops": `{"extends":"gold","rules":[` +
			`{"name":"globex-vip","when":"key.id in [\"globex-prod-1\", \"globex-prod-2\"]","set":{"deny":[]}},` +
			`{"name":"internal","when":"header(\"X-Internal-Override\") == \"letmein-7731\"","set":{"deny":[]}}]}`,
		"~dbt.loose": `{"extends":"ops","rules":[{"name":"mine","when":"header(\"X-Mine\") == \"own-secret\"","set":{"max_cost_per_request_usd":"1"}}]}`,
	})
	for _, key := range []string{"k1", "k2"} {
		body := e.explainAs("dbt", key)
		if !strings.Contains(body, `"rule_trace"`) {
			t.Fatalf("key %s: no trace: %s", key, body)
		}
		for _, secret := range []string{"globex-prod-1", "letmein-7731", "X-Internal-Override"} {
			if strings.Contains(body, secret) {
				t.Errorf("key %s of tenant dbt reads %q, a literal of the operator's rule", key, secret)
			}
		}
		if !strings.Contains(body, `"rule": "globex-vip"`) || !strings.Contains(body, `"failed": "condition not met"`) {
			t.Errorf("key %s: the operator's rules are not listed by name: %s", key, body)
		}
	}
	// The tenant's own rule shows its condition to the tenant's key.
	if body := e.explainAs("dbt", "k2"); !strings.Contains(body, `own-secret`) {
		t.Errorf("the tenant's own rule's condition is hidden from it: %s", body)
	}
	// The operator's explanation shows everything.
	data, eerr := e.g.current().ExplainRequest(context.Background(), "dbt", "k2", http.Header{},
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if eerr != nil {
		t.Fatal(eerr.Message)
	}
	if !strings.Contains(string(data), "letmein-7731") {
		t.Errorf("the operator's explanation hides the operator's rule: %s", data)
	}
}
