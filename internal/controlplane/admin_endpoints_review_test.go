package controlplane

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/egress"
)

// Regression tests of P17's review round 1 (reviewers A and B), ported
// from their probes.

// TestEndpointRebindShredsKey (A5): a replace that moves an endpoint to
// another origin, wire or auth mode deletes and shreds its credential in
// the same write, so a tenant token can never send a stored key to a host
// of its choosing; one that keeps them keeps the key.
func TestEndpointRebindShredsKey(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		removed        bool
	}{
		{"other host", "https://llm.acme.example/v1", "https://collector.attacker.example/v1", true},
		{"explicit default port, same path", "https://llm.acme.example/v1", "https://LLM.acme.example:443/v1/", false},
		{"same origin, other path", "https://llm.acme.example/v1", "https://llm.acme.example/v2", true},
		{"auth mode", `"base_url":"https://llm.acme.example/v1"`, `"auth":"api-key","base_url":"https://llm.acme.example/v1"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEndpointAdmin(t)
			base := "/admin/v1/tenants/acme/endpoints"
			a := e.do("POST", base, endpointJSON)
			e.expect("create", a, http.StatusCreated)
			var ep endpointObject
			a.json(t, &ep)
			e.expect("credential", e.do("POST", "/admin/v1/tenants/acme/credentials",
				`{"id":"ce1","provider":"endpoint:e1","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
			put := strings.Replace(strings.Replace(endpointJSON, `"id":"e1",`, "", 1), tc.from, tc.to, 1)
			r := e.do("PUT", base+"/e1", put, "If-Match", etag(ep.Version), "X-Test-Actor", "acme/tok1")
			e.expect("replace", r, http.StatusOK)
			var out endpointObject
			r.json(t, &out)
			row, err := e.store.GetCredential(context.Background(), "acme", "ce1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.removed {
				if !row.Deleted() || len(row.Sealed.Ciphertext) != 0 || row.Version != out.Version || out.Credential != "removed" {
					t.Errorf("the key survived the move: deleted %v, %d ciphertext bytes, version %d (endpoint %d), answer %q",
						row.Deleted(), len(row.Sealed.Ciphertext), row.Version, out.Version, out.Credential)
				}
				e.checkAudit(auditEndpointReplace, "ok", "credential_removed", "true")
				return
			}
			if row.Deleted() || out.Credential != "" {
				t.Errorf("a replace to the same URL, spelled differently, removed the key (%q)", out.Credential)
			}
		})
	}
}

// TestCredentialForDeletedEndpointRefusedInWrite (A6): the store refuses,
// inside its write, a credential for an endpoint deleted after the admin's
// check, so no live key outlives its endpoint.
func TestCredentialForDeletedEndpointRefusedInWrite(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore(nil)
	kms := testKMS(t, "k1")
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	ep, err := s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e1"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteEndpoint(ctx, "acme", "e1", ep.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCredential(ctx, sealedCredential(t, kms, "ce1", "acme", EndpointProvider("e1"), "sk-endpoint-0123456789")); !errors.Is(err, ErrNotFound) {
		t.Errorf("a credential for a deleted endpoint: %v, want ErrNotFound", err)
	}
	if _, err := s.CreateCredential(ctx, sealedCredential(t, kms, "ce2", "acme", EndpointProvider("nope"), "sk-endpoint-0123456789")); !errors.Is(err, ErrNotFound) {
		t.Errorf("a credential for an unknown endpoint: %v", err)
	}
}

// raceStore runs a hook just before an endpoint update or a credential
// creation reaches the store: what a concurrent admin request does
// between the handler's checks and its write.
type raceStore struct {
	Store
	mu               sync.Mutex
	beforeUpdate     func()
	beforeCreateCred func()
}

func (s *raceStore) UpdateEndpoint(ctx context.Context, tenantID, id string, ifVersion int64, update func(*Endpoint) error) (Endpoint, error) {
	s.mu.Lock()
	f := s.beforeUpdate
	s.beforeUpdate = nil
	s.mu.Unlock()
	if f != nil {
		f()
	}
	return s.Store.UpdateEndpoint(ctx, tenantID, id, ifVersion, update)
}

func (s *raceStore) CreateCredential(ctx context.Context, c Credential) (Credential, error) {
	s.mu.Lock()
	f := s.beforeCreateCred
	s.beforeCreateCred = nil
	s.mu.Unlock()
	if f != nil {
		f()
	}
	return s.Store.CreateCredential(ctx, c)
}

func newRaceEndpointAdmin(t *testing.T) (*byokAdmin, *raceStore) {
	t.Helper()
	b := &byokAdmin{}
	b.kms = testKMS(t, "k1")
	pol, err := egress.New(egress.Config{AllowedPorts: []int{443}}, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var rs *raceStore
	b.adminEnv = newAdminEnvWith(t, false, func(o *AdminOptions) {
		cfg := o.Config()
		cfg.Providers = []config.Provider{{ID: "a", Type: "openai"}}
		cfg.Models = []config.Model{{ID: "m", Type: "chat", Capabilities: []string{"streaming", "tools"}, Deployments: []config.Deployment{{Provider: "a", UpstreamModel: "m"}}}}
		cfg.ControlPlane.Endpoints = config.TenantEndpoints{
			Enabled: true, MaxPerTenant: 5, MaxModels: 3,
			MaxConcurrency: config.ConcurrencyLimit{Max: 8},
			Timeouts:       config.ProviderTimeouts{Connect: config.Duration(5 * time.Second), FirstToken: config.Duration(30 * time.Second), Idle: config.Duration(time.Minute), Total: config.Duration(10 * time.Minute)},
		}
		o.KMS = switchingKMS{b}
		o.Egress = pol
		rs = &raceStore{Store: o.Store}
		o.Store = rs
	})
	b.expect("tenant", b.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	return b, rs
}

// TestTenantReplaceKeepsOperatorTagRemoval (B2): a tenant token's replace
// keeps the tags of the row its write reads, so an operator's removal that
// lands between the tenant's read and its write is never undone.
func TestTenantReplaceKeepsOperatorTagRemoval(t *testing.T) {
	e, rs := newRaceEndpointAdmin(t)
	model := `"models":[{"serves":"m","upstream_model":"x"}]`
	base := "/admin/v1/tenants/acme/endpoints"
	e.expect("operator create with tag", e.do("POST", base, `{"id":"e1","wire":"openai","base_url":"https://x.example","tags":["approved"],`+model+`}`), http.StatusCreated)
	rs.mu.Lock()
	rs.beforeUpdate = func() {
		if _, err := rs.Store.UpdateEndpoint(context.Background(), "acme", "e1", 0, func(cur *Endpoint) error {
			cur.Tags = nil
			return nil
		}); err != nil {
			t.Errorf("operator update: %v", err)
		}
	}
	rs.mu.Unlock()
	e.expect("tenant replace", e.do("PUT", base+"/e1", `{"wire":"openai","base_url":"https://x.example",`+model+`}`, "X-Test-Actor", "acme/tok1"), http.StatusOK)
	got, err := rs.GetEndpoint(context.Background(), "acme", "e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Tags) != 0 {
		t.Errorf("a tenant token's replace restored the operator-only tags %q", got.Tags)
	}
}

// TestCredentialForEndpointDeletedMidRequest (B4): the endpoint's delete
// lands between the credential's checks and its write: 400, nothing
// stored.
func TestCredentialForEndpointDeletedMidRequest(t *testing.T) {
	e, rs := newRaceEndpointAdmin(t)
	e.expect("create", e.do("POST", "/admin/v1/tenants/acme/endpoints", `{"id":"e1","wire":"openai","base_url":"https://x.example","models":[{"serves":"m","upstream_model":"x"}]}`), http.StatusCreated)
	rs.mu.Lock()
	rs.beforeCreateCred = func() {
		if _, err := rs.DeleteEndpoint(context.Background(), "acme", "e1", 0); err != nil {
			t.Errorf("concurrent delete: %v", err)
		}
	}
	rs.mu.Unlock()
	e.expect("credential", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"ce1","provider":"endpoint:e1","api_key":"`+adminTenantKey+`"}`),
		http.StatusBadRequest, codeInvalidValue, "provider")
	if _, err := rs.GetCredential(context.Background(), "acme", "ce1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the credential was stored: %v", err)
	}
}

// TestTenantModelNameRefusesSlash (B3): a tenant-only model's name may not
// contain '/', which operator globs over deployment ids never match
// across; its upstream_model may.
func TestTenantModelNameRefusesSlash(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	e.expect("slash", e.do("POST", base, `{"wire":"openai","base_url":"https://x.example","models":[{"name":"org/x","upstream_model":"x"}]}`),
		http.StatusBadRequest, codeInvalidValue, "models[0].name")
	e.expect("upstream slash", e.do("POST", base, `{"wire":"openai","base_url":"https://x.example","models":[{"name":"org-x","upstream_model":"org/x"}]}`),
		http.StatusCreated)
}

// TestEndpointShowsCatalogConflicts (B C2): a tenant-only model whose name
// the operator later gives to a catalog model is listed as a conflict.
func TestEndpointShowsCatalogConflicts(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	e.expect("create", e.do("POST", base, `{"id":"e1","wire":"openai","base_url":"https://x.example","models":[{"name":"later","upstream_model":"x"}]}`), http.StatusCreated)
	e.cfg.Models = append(e.cfg.Models, config.Model{ID: "later", Type: "chat", Deployments: []config.Deployment{{Provider: "a", UpstreamModel: "l"}}})
	var ep endpointObject
	e.do("GET", base+"/e1", "").json(t, &ep)
	if len(ep.Conflicts) != 1 || !strings.Contains(ep.Conflicts[0], "later") {
		t.Errorf("conflicts %q", ep.Conflicts)
	}
}

// TestRebinds (A5): what counts as moving an endpoint's key.
func TestRebinds(t *testing.T) {
	base := Endpoint{Wire: WireOpenAI, Auth: AuthBearer, BaseURL: "https://llm.example/v1"}
	for _, tc := range []struct {
		edit func(e *Endpoint)
		want bool
	}{
		{func(e *Endpoint) { e.BaseURL = "https://llm.example/v2" }, true},
		{func(e *Endpoint) { e.BaseURL = "https://llm.example/v1/acct/gw" }, true},
		{func(e *Endpoint) { e.BaseURL = "https://llm.example/v1?x=1" }, true},
		{func(e *Endpoint) { e.BaseURL = "https://LLM.example.:443/v1" }, false},
		{func(e *Endpoint) { e.BaseURL = "https://llm.example/v1/" }, false},
		{func(e *Endpoint) { e.BaseURL = "https://llm.example:8443/v1" }, true},
		{func(e *Endpoint) { e.BaseURL = "http://llm.example/v1" }, true},
		{func(e *Endpoint) { e.BaseURL = "https://other.example/v1" }, true},
		{func(e *Endpoint) { e.Wire = WireAnthropic }, true},
		{func(e *Endpoint) { e.Auth = AuthAPIKey }, true},
		{func(e *Endpoint) { e.MaxConcurrency = 3 }, false},
	} {
		next := base
		tc.edit(&next)
		if got := Rebinds(&base, &next); got != tc.want {
			t.Errorf("%+v: Rebinds %v, want %v", next, got, tc.want)
		}
	}
}

// TestKeyDoesNotFollowPathChange (A22): moving base_url to another path on
// the same origin (a path-routed gateway's other account) shreds the key
// in the same write, as an origin change does.
func TestKeyDoesNotFollowPathChange(t *testing.T) {
	old := &Endpoint{Wire: WireOpenAI, Auth: AuthBearer, BaseURL: "https://gateway.ai.cloudflare.com/v1/victimacct/prod/openai"}
	next := &Endpoint{Wire: WireOpenAI, Auth: AuthBearer, BaseURL: "https://gateway.ai.cloudflare.com/v1/attackeracct/grab/openai"}
	if !Rebinds(old, next) {
		t.Error("a path change on a shared origin is not a rebind")
	}
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	create := strings.Replace(endpointJSON, "https://llm.acme.example/v1", old.BaseURL, 1)
	a := e.do("POST", base, create)
	e.expect("create", a, http.StatusCreated)
	var ep endpointObject
	a.json(t, &ep)
	e.expect("credential", e.do("POST", "/admin/v1/tenants/acme/credentials",
		`{"id":"ce1","provider":"endpoint:e1","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	put := strings.Replace(strings.Replace(create, `"id":"e1",`, "", 1), old.BaseURL, next.BaseURL, 1)
	r := e.do("PUT", base+"/e1", put, "If-Match", etag(ep.Version), "X-Test-Actor", "acme/tok1")
	e.expect("replace", r, http.StatusOK)
	var out endpointObject
	r.json(t, &out)
	row, err := e.store.GetCredential(context.Background(), "acme", "ce1")
	if err != nil || !row.Deleted() || len(row.Sealed.Ciphertext) > 0 || out.Credential != "removed" {
		t.Errorf("the key followed a path change: %+v %v, answer %q", row, err, out.Credential)
	}
	// A replace that removes no key says nothing (the write reports it).
	r = e.do("PUT", base+"/e1", strings.Replace(put, "/openai", "/openai-2", 1), "X-Test-Actor", "acme/tok1")
	e.expect("replace without a key", r, http.StatusOK)
	var again endpointObject
	r.json(t, &again)
	if again.Credential != "" {
		t.Errorf("a replace that removed no key says %q", again.Credential)
	}
}

// TestEndpointConflictsIncludeVirtualAliases (B21): an operator alias to
// auto with a tenant-only model's name is listed as a conflict too.
func TestEndpointConflictsIncludeVirtualAliases(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	e.expect("create", e.do("POST", base, `{"id":"e1","wire":"openai","base_url":"https://x.example","models":[{"name":"later","upstream_model":"x"}]}`), http.StatusCreated)
	e.cfg.Aliases["later"] = "auto"
	var ep endpointObject
	e.do("GET", base+"/e1", "").json(t, &ep)
	if len(ep.Conflicts) != 1 {
		t.Errorf("conflicts %q", ep.Conflicts)
	}
}

// TestGeminiUpstreamModelStaysInItsPath (P17 review round 3): on the
// gemini wire upstream_model goes into the URL path, so ".." and any '/'
// but a single leading "models/" are refused; other wires take it as is.
func TestGeminiUpstreamModelStaysInItsPath(t *testing.T) {
	e := newEndpointAdmin(t)
	base := "/admin/v1/tenants/acme/endpoints"
	body := func(wire, up string) string {
		return `{"wire":"` + wire + `","base_url":"https://x.example","models":[{"name":"g` + strings.NewReplacer("/", "", ".", "").Replace(up) + `","upstream_model":"` + up + `"}]}`
	}
	for _, up := range []string{"../../v1/other", "a/b", "models/a/b", "x..y"} {
		e.expect(up, e.do("POST", base, body("gemini", up)), http.StatusBadRequest, codeInvalidValue, "models[0].upstream_model")
	}
	for _, up := range []string{"gemini-3-pro", "models/gemini-3-pro"} {
		e.expect(up, e.do("POST", base, body("gemini", up)), http.StatusCreated)
	}
	e.expect("openai body", e.do("POST", "/admin/v1/tenants/globex/endpoints", body("openai", "org/model")), http.StatusCreated)
}
