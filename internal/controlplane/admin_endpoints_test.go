package controlplane

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/egress"
	"switchyard/internal/providers"
)

// The admin API of tenant endpoints (DESIGN §17.3).

// endpointAdmin is byokAdmin with endpoints on: a catalog of chat model
// m (streaming, tools) and alias fast, the default egress policy, and an
// endpoint verifier that answers as the URL's host says.
type endpointAdmin struct {
	*byokAdmin
	vmu      sync.Mutex
	verified []string // "<endpoint>:<key>"
}

func newEndpointAdmin(t *testing.T) *endpointAdmin {
	t.Helper()
	e := &endpointAdmin{}
	b := &byokAdmin{}
	b.kms = testKMS(t, "k1")
	pol, err := egress.New(egress.Config{AllowedPorts: []int{443}}, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b.adminEnv = newAdminEnvWith(t, false, func(o *AdminOptions) {
		cfg := o.Config()
		cfg.Providers = []config.Provider{{ID: "a", Type: "openai"}}
		cfg.Models = []config.Model{{ID: "m", Type: "chat", Capabilities: []string{"streaming", "tools"}, Deployments: []config.Deployment{{Provider: "a", UpstreamModel: "m"}}}}
		cfg.Aliases = map[string]string{"fast": "m"}
		cfg.ControlPlane.Endpoints = config.TenantEndpoints{
			Enabled: true, MaxPerTenant: 2, MaxModels: 3,
			MaxConcurrency: config.ConcurrencyLimit{Max: 8},
			Timeouts:       config.ProviderTimeouts{Connect: config.Duration(5 * time.Second), FirstToken: config.Duration(30 * time.Second), Idle: config.Duration(time.Minute), Total: config.Duration(10 * time.Minute)},
		}
		cfg.ControlPlane.Credentials.MaxConcurrency = config.ConcurrencyLimit{Max: 4}
		o.KMS = switchingKMS{b}
		o.Egress = pol
		o.VerifyEndpoint = func(_ context.Context, ep *Endpoint, key string) error {
			e.vmu.Lock()
			e.verified = append(e.verified, ep.ID+":"+key)
			e.vmu.Unlock()
			switch {
			case strings.Contains(ep.BaseURL, "down."):
				return &providers.Error{Kind: providers.KindTransport, Message: "dial: egress policy refused the connection (address)"}
			case key == rejectedKey:
				return &providers.Error{Kind: providers.KindAuth, Status: 401, Message: "401"}
			case key == "" && ep.Auth != AuthNone:
				return &providers.Error{Kind: providers.KindAuth, Status: 401, Message: "401"}
			}
			return nil
		}
		o.Forget = func(_, id string) {
			b.mu.Lock()
			b.forgot = append(b.forgot, id)
			b.mu.Unlock()
		}
	})
	b.expect("tenant", b.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	b.expect("tenant", b.do("POST", "/admin/v1/tenants", `{"id":"globex"}`), http.StatusCreated)
	e.byokAdmin = b
	return e
}

const endpointJSON = `{"id":"e1","wire":"openai","base_url":"https://llm.acme.example/v1","timeouts":{"total":"2m"},"max_concurrency":4,
"models":[{"serves":"m","upstream_model":"acme-m","pricing":{"input":"0","output":"0"},"capabilities":["streaming"]},
{"name":"acme-llama","upstream_model":"meta/llama-4","pricing":{"input":"0.150","output":"0.6"},"context_window":32000}]}`

func TestAdminEndpointLifecycle(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	a := e.do("POST", base, endpointJSON)
	e.expect("create", a, http.StatusCreated)
	var ep endpointObject
	a.json(t, &ep)
	if ep.ID != "e1" || ep.Auth != AuthBearer || ep.Provider != "~acme.e1" || ep.CredentialProvider != "endpoint:e1" || ep.Timeouts.Total != "2m0s" ||
		ep.MaxConcurrency != 4 || len(ep.Models) != 2 || ep.Models[1].Pricing.Input != "0.150" || ep.Version == 0 || ep.Status != "active" || ep.Verified != nil {
		t.Errorf("created %+v", ep)
	}
	if a.header.Get("ETag") != etag(ep.Version) || a.header.Get("Location") != base+"/e1" {
		t.Errorf("headers %v", a.header)
	}
	e.checkAudit(auditEndpointCreate, "ok", "tenant", "acme", "endpoint_id", "e1", "wire", "openai", "actor", "operator")
	if d := e.rep.h.Load(); len(d.Endpoints("acme")) != 1 || d.Endpoints("acme")[0].Version != ep.Version {
		t.Error("the directory does not hold the endpoint")
	}
	e.expect("get", e.do("GET", base+"/e1", ""), http.StatusOK)
	var l listObject[endpointObject]
	e.do("GET", base, "").json(t, &l)
	if len(l.Data) != 1 || l.Data[0].ID != "e1" {
		t.Errorf("list %+v", l)
	}

	// Its key: a credential of provider endpoint:e1, verified through it.
	c := e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true", `{"id":"ce1","provider":"endpoint:e1","api_key":"`+adminTenantKey+`","max_concurrency":2}`)
	e.expect("credential", c, http.StatusCreated)
	var co credentialObject
	c.json(t, &co)
	if co.Provider != "endpoint:e1" || co.MaxConcurrency != 2 || co.Verified == nil || !*co.Verified {
		t.Errorf("credential %+v", co)
	}
	e.expect("credential rejected", e.do("POST", "/admin/v1/tenants/acme/credentials?verify=true",
		`{"id":"ce2","provider":"endpoint:e1","api_key":"`+rejectedKey+`"}`), http.StatusBadRequest, codeCredentialRejected)
	e.expect("credential of an unknown endpoint", e.do("POST", "/admin/v1/tenants/acme/credentials",
		`{"id":"ce3","provider":"endpoint:nope","api_key":"`+adminTenantKey+`"}`), http.StatusBadRequest, codeInvalidValue, "provider")
	e.expect("credential of another tenant's endpoint", e.do("POST", "/admin/v1/tenants/globex/credentials",
		`{"id":"ce4","provider":"endpoint:e1","api_key":"`+adminTenantKey+`"}`), http.StatusBadRequest, codeInvalidValue, "provider")
	e.expect("credential over the cap", e.do("POST", "/admin/v1/tenants/acme/credentials",
		`{"id":"ce5","provider":"a","api_key":"`+adminTenantKey+`","max_concurrency":5}`), http.StatusBadRequest, codeInvalidValue, "max_concurrency")
	// The limit alone can be replaced, without a key.
	r := e.do("PUT", "/admin/v1/tenants/acme/credentials/ce1", `{"max_concurrency":3}`, "If-Match", etag(co.Version))
	e.expect("limit", r, http.StatusOK)
	r.json(t, &co)
	if co.MaxConcurrency != 3 || co.Hint != "cdef" {
		t.Errorf("limit replaced %+v", co)
	}

	// Replace with If-Match; a stale ETag is 412.
	put := strings.Replace(strings.Replace(endpointJSON, `"id":"e1",`, "", 1), `"max_concurrency":4`, `"max_concurrency":6`, 1)
	e.expect("stale", e.do("PUT", base+"/e1", put, "If-Match", `"v1"`), http.StatusPreconditionFailed, codePrecondition)
	r = e.do("PUT", base+"/e1", put, "If-Match", etag(ep.Version))
	e.expect("replace", r, http.StatusOK)
	var rep endpointObject
	r.json(t, &rep)
	if rep.MaxConcurrency != 6 || rep.Version <= ep.Version {
		t.Errorf("replaced %+v", rep)
	}
	e.checkAudit(auditEndpointReplace, "ok", "endpoint_id", "e1")

	// Delete: the credential goes with it, shredded, in the same write.
	d := e.do("DELETE", base+"/e1", "", "If-Match", etag(rep.Version))
	e.expect("delete", d, http.StatusOK)
	var del endpointObject
	d.json(t, &del)
	if del.Status != "deleted" {
		t.Errorf("deleted %+v", del)
	}
	row, err := e.store.GetCredential(context.Background(), "acme", "ce1")
	if err != nil || !row.Deleted() || len(row.Sealed.Ciphertext) != 0 || row.Version != del.Version {
		t.Errorf("the endpoint's credential after the delete: %+v %v", row, err)
	}
	if !strings.Contains(strings.Join(e.forgot, ","), "ce1") {
		t.Errorf("forgotten %q", e.forgot)
	}
	e.checkAudit(auditEndpointDelete, "ok", "endpoint_id", "e1")
	if d := e.rep.h.Load(); len(d.Endpoints("acme")) != 0 {
		t.Error("the directory still holds the deleted endpoint")
	}
	// The id is not reused.
	e.expect("recreate", e.do("POST", base, endpointJSON), http.StatusConflict, codeIDConflict)
	if strings.Contains(e.logText(), adminTenantKey) {
		t.Error("the logs hold a key")
	}
}

func TestAdminEndpointValidation(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	model := `"models":[{"serves":"m","upstream_model":"x"}]`
	for _, tc := range []struct {
		name, body, code, param string
		status                  int
	}{
		{"unknown field", `{"wire":"openai","base_url":"https://x.example","bogus":1,` + model + `}`, codeInvalidBody, "", 400},
		{"wire", `{"wire":"grpc","base_url":"https://x.example",` + model + `}`, codeInvalidValue, "wire", 400},
		{"auth for the wire", `{"wire":"openai","auth":"x-goog-api-key","base_url":"https://x.example",` + model + `}`, codeInvalidValue, "auth", 400},
		{"http", `{"wire":"openai","base_url":"http://x.example",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"loopback", `{"wire":"openai","base_url":"https://127.0.0.1/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"decimal ip", `{"wire":"openai","base_url":"https://2130706433/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"metadata", `{"wire":"openai","base_url":"https://169.254.169.254/latest",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"internal name", `{"wire":"openai","base_url":"https://db.internal/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"localhost", `{"wire":"openai","base_url":"https://localhost/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"userinfo", `{"wire":"openai","base_url":"https://u:p@x.example/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"port", `{"wire":"openai","base_url":"https://x.example:8443/v1",` + model + `}`, codeEgressDenied, "base_url", 400},
		{"timeout over the max", `{"wire":"openai","base_url":"https://x.example","timeouts":{"total":"1h"},` + model + `}`, codeInvalidValue, "timeouts.total", 400},
		{"concurrency over the cap", `{"wire":"openai","base_url":"https://x.example","max_concurrency":9,` + model + `}`, codeInvalidValue, "max_concurrency", 400},
		{"no models", `{"wire":"openai","base_url":"https://x.example","models":[]}`, codeInvalidValue, "models", 400},
		{"too many models", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"a1","upstream_model":"x"},{"name":"a2","upstream_model":"x"},{"name":"a3","upstream_model":"x"},{"name":"a4","upstream_model":"x"}]}`, codeInvalidValue, "models", 400},
		{"serves and name", `{"wire":"openai","base_url":"https://x.example","models":[{"serves":"m","name":"n","upstream_model":"x"}]}`, codeInvalidValue, "models[0]", 400},
		{"serves unknown", `{"wire":"openai","base_url":"https://x.example","models":[{"serves":"nope","upstream_model":"x"}]}`, codeInvalidValue, "models[0].serves", 400},
		{"serves an alias", `{"wire":"openai","base_url":"https://x.example","models":[{"serves":"fast","upstream_model":"x"}]}`, codeInvalidValue, "models[0].serves", 400},
		{"widens capabilities", `{"wire":"openai","base_url":"https://x.example","models":[{"serves":"m","upstream_model":"x","capabilities":["vision"]}]}`, codeInvalidValue, "models[0].capabilities[0]", 400},
		{"shadows a model", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"m","upstream_model":"x"}]}`, codeModelConflict, "models[0].name", 409},
		{"shadows an alias", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"fast","upstream_model":"x"}]}`, codeModelConflict, "models[0].name", 409},
		{"auto", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"auto:x","upstream_model":"x"}]}`, codeModelConflict, "models[0].name", 409},
		{"bad price", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"n","upstream_model":"x","pricing":{"input":"cheap"}}]}`, codeInvalidValue, "models[0].pricing.input", 400},
		{"duplicate", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"n","upstream_model":"x"},{"name":"n","upstream_model":"y"}]}`, codeInvalidValue, "models[1]", 400},
		{"at in name", `{"wire":"openai","base_url":"https://x.example","models":[{"name":"n@p","upstream_model":"x"}]}`, codeInvalidValue, "models[0].name", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.expect(tc.name, e.do("POST", base, tc.body), tc.status, tc.code, tc.param)
		})
	}
	// Limits: max_per_tenant is 2.
	for _, id := range []string{"x1", "x2"} {
		e.expect("create "+id, e.do("POST", base, `{"id":"`+id+`","wire":"anthropic","base_url":"https://x.example",`+model+`}`), http.StatusCreated)
	}
	e.expect("limit", e.do("POST", base, `{"id":"x3","wire":"openai","base_url":"https://x.example",`+model+`}`), http.StatusConflict, codeEndpointLimit)
}

func TestAdminEndpointVerify(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints?verify=true"
	model := `"models":[{"serves":"m","upstream_model":"x"}]`
	// Reachable: an authentication refusal (no key yet) still proves it.
	a := e.do("POST", base, `{"id":"ok","wire":"openai","base_url":"https://up.example/v1",`+model+`}`)
	e.expect("reachable", a, http.StatusCreated)
	var ep endpointObject
	a.json(t, &ep)
	if ep.Verified == nil || !*ep.Verified {
		t.Errorf("verified %+v", ep.Verified)
	}
	// Unreachable, whatever the cause (here a dial-time egress refusal):
	// 502 endpoint_unreachable, nothing stored, nothing of the cause said.
	a = e.do("POST", base, `{"id":"down","wire":"openai","base_url":"https://down.example/v1",`+model+`}`)
	e.expect("unreachable", a, http.StatusBadGateway, codeEndpointUnusable)
	if strings.Contains(a.body, "egress") || strings.Contains(a.body, "address") {
		t.Errorf("the answer tells why: %s", a.body)
	}
	if _, err := e.store.GetEndpoint(context.Background(), "acme", "down"); err == nil {
		t.Error("an unreachable endpoint was stored")
	}
	// The shared verification limit: 5 a minute per tenant.
	for range 3 {
		_ = e.do("POST", base, `{"id":"down","wire":"openai","base_url":"https://down.example/v1",`+model+`}`)
	}
	e.expect("limited", e.do("POST", base, `{"id":"down","wire":"openai","base_url":"https://down.example/v1",`+model+`}`), http.StatusTooManyRequests, codeVerifyLimit)
}

func TestAdminEndpointScope(t *testing.T) {
	e := newEndpointAdmin(t)
	model := `"models":[{"serves":"m","upstream_model":"x"}]`
	asAcme := []string{"X-Test-Actor", "acme/tok1"}
	e.expect("own create", e.do("POST", "/admin/v1/tenants/acme/endpoints", `{"id":"e1","wire":"openai","base_url":"https://x.example",`+model+`}`, asAcme...), http.StatusCreated)
	e.checkAudit(auditEndpointCreate, "ok", "actor", "tok1", "actor_tenant", "acme")
	e.expect("tags", e.do("POST", "/admin/v1/tenants/acme/endpoints", `{"id":"e2","wire":"openai","base_url":"https://x.example","tags":["eu"],`+model+`}`, asAcme...),
		http.StatusForbidden, codeForbiddenScope, "tags")
	e.expect("other tenant list", e.do("GET", "/admin/v1/tenants/globex/endpoints", "", asAcme...), http.StatusNotFound, codeTenantMissing)
	e.expect("operator creates for globex", e.do("POST", "/admin/v1/tenants/globex/endpoints", `{"id":"g1","wire":"openai","base_url":"https://x.example","tags":["eu"],`+model+`}`), http.StatusCreated)
	e.expect("other tenant get", e.do("GET", "/admin/v1/tenants/globex/endpoints/g1", "", asAcme...), http.StatusNotFound, codeTenantMissing)
	e.expect("other tenant delete", e.do("DELETE", "/admin/v1/tenants/globex/endpoints/g1", "", asAcme...), http.StatusNotFound, codeTenantMissing)
	// A tenant token's replace keeps the operator's tags.
	r := e.do("PUT", "/admin/v1/tenants/globex/endpoints/g1", `{"wire":"openai","base_url":"https://y.example",`+model+`}`, "X-Test-Actor", "globex/tok2")
	e.expect("own replace", r, http.StatusOK)
	var ep endpointObject
	r.json(t, &ep)
	if len(ep.Tags) != 1 || ep.Tags[0] != "eu" || ep.BaseURL != "https://y.example" {
		t.Errorf("replaced %+v", ep)
	}
	// A configuration tenant's endpoints are the file's.
	e.expect("config tenant", e.do("POST", "/admin/v1/tenants/cfg/endpoints", `{"id":"c","wire":"openai","base_url":"https://x.example",`+model+`}`), http.StatusConflict, codeReadOnly)
}

func TestAdminEndpointsDisabled(t *testing.T) {
	e := newEndpointAdmin(t)
	e.cfg.ControlPlane.Endpoints.Enabled = false
	e.expect("off", e.do("POST", "/admin/v1/tenants/acme/endpoints", `{"wire":"openai","base_url":"https://x.example","models":[{"serves":"m","upstream_model":"x"}]}`), http.StatusNotFound, codeEndpointsOff)
	e.expect("credential off", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"provider":"endpoint:e1","api_key":"`+adminTenantKey+`"}`), http.StatusNotFound, codeEndpointsOff)
}
