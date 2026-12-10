package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"switchyard/internal/controlplane"
)

// Bring your own key through the app (DESIGN §16.2, §17.2): credentials
// sealed under the local KMS, the tenants' keys reaching the provider,
// the ledger's credential column, tenant admin tokens and their
// authorization on every admin route.

const (
	byokAdminToken = "operator-admin-token-0123456789-abcdefgh"
	byokTenantKey  = "sk-newco-own-provider-key-0123456789"
	byokCfgKey     = "sk-cfgtenant-own-key-0123456789abcd"
)

// byokKEK is the local KMS's key-encryption key.
var byokKEK = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// byokYAML is the configuration of the BYOK tests: provider up at baseURL,
// model m1, the configuration tenant test (no byok) with the key hash,
// the configuration tenant cfgbyok (required, with its own key for up)
// with hash2, an admin token, the local KMS, and no limit on failed
// authentications (the matrix fails many on purpose).
func byokYAML(baseURL, hash, hash2 string) string {
	return reloadYAML(baseURL, []string{"m1"}, []string{hash}, "  admin_token: "+byokAdminToken+"\n") +
		"  - id: cfgbyok\n    byok: required\n    credentials: {up: " + byokCfgKey + "}\n    keys: [{id: cfg-byok-key, hash: " + hash2 + "}]\n" +
		"rate_limits: {auth_failures_per_minute: -1}\n" +
		"control_plane:\n  credentials:\n    kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"" + byokKEK + "\"}]}}\n"
}

// byokEnv runs the app of byokYAML with the control plane in memory.
type byokEnv struct {
	*reloadEnv
	cfgKey, cfgByokKey string
}

func newByokEnv(t *testing.T) *byokEnv {
	t.Helper()
	k1, h1 := genKey(t)
	k2, h2 := genKey(t)
	e := newCPEnv(t, func(u string) string { return byokYAML(u, h1, h2) }, controlplane.NewMemoryStore(nil))
	return &byokEnv{reloadEnv: e, cfgKey: k1, cfgByokKey: k2}
}

// admin calls the admin API with bearer.
func (e *byokEnv) admin(method, path, bearer, body string) (int, string) {
	e.t.Helper()
	return e.do(method, e.run.admin+path, bearer, body)
}

// mustAdmin calls the admin API as the operator and fails unless the
// status is want; it returns the body.
func (e *byokEnv) mustAdmin(method, path, body string, want int) string {
	e.t.Helper()
	s, b := e.admin(method, path, byokAdminToken, body)
	if s != want {
		e.t.Fatalf("%s %s: %d %s, want %d", method, path, s, b, want)
	}
	return b
}

// field returns a top-level string field of a JSON body.
func field(t *testing.T, body, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	s, _ := m[name].(string)
	return s
}

// lastAuthorization returns the Authorization header of the upstream's
// last chat request.
func (e *byokEnv) lastAuthorization() string {
	reqs := e.up.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Path == "/v1/chat/completions" {
			return reqs[i].Header.Get("Authorization")
		}
	}
	return ""
}

func TestBYOKThroughApp(t *testing.T) {
	e := newByokEnv(t)
	e.mustAdmin(http.MethodPost, "/admin/v1/tenants", `{"id":"newco","byok":"preferred"}`, http.StatusCreated)
	key := field(t, e.mustAdmin(http.MethodPost, "/admin/v1/tenants/newco/keys", `{"id":"nk"}`, http.StatusCreated), "key")
	created := e.mustAdmin(http.MethodPost, "/admin/v1/tenants/newco/credentials?verify=true",
		`{"id":"cred_newco_up","provider":"up","api_key":"`+byokTenantKey+`"}`, http.StatusCreated)
	var cred struct {
		ID, Hint, Status string
		Verified         *bool
		KMS              struct {
			Backend string `json:"backend"`
			KeyID   string `json:"key_id"`
		} `json:"kms"`
	}
	if err := json.Unmarshal([]byte(created), &cred); err != nil {
		t.Fatal(err)
	}
	if cred.ID != "cred_newco_up" || cred.Hint != "6789" || cred.Verified == nil || !*cred.Verified || cred.KMS.Backend != "local" || cred.KMS.KeyID != "k1" {
		t.Errorf("created %s", created)
	}
	if strings.Contains(created, byokTenantKey) {
		t.Fatal("the answer holds the key")
	}

	// Each tenant's requests carry whose key it pays with.
	for _, c := range []struct{ name, key, want string }{
		{"database tenant with its credential", key, "Bearer " + byokTenantKey},
		{"configuration tenant without byok", e.cfgKey, "Bearer " + openAIKey},
		{"configuration tenant with its credential", e.cfgByokKey, "Bearer " + byokCfgKey},
	} {
		if s, b := e.chat(c.key, "m1", false); s != http.StatusOK {
			t.Fatalf("%s: %d %s", c.name, s, b)
		}
		if got := e.lastAuthorization(); got != c.want {
			t.Errorf("%s: the upstream got %q, want %q", c.name, got[:min(len(got), 12)], c.want[:12])
		}
	}

	// The ledger records who paid; the report groups by it.
	var report struct {
		Groups []struct {
			Credential string `json:"credential"`
			Requests   int    `json:"requests"`
		} `json:"groups"`
	}
	deadline := time.Now().Add(5 * time.Second)
	paid := map[string]int{}
	for time.Now().Before(deadline) {
		body := e.mustAdmin(http.MethodGet, "/admin/v1/usage?group_by=credential", "", http.StatusOK)
		if err := json.Unmarshal([]byte(body), &report); err != nil {
			t.Fatal(err)
		}
		paid = map[string]int{}
		for _, g := range report.Groups {
			paid[g.Credential] += g.Requests
		}
		if paid["operator"] == 1 && paid["newco/cred_newco_up"] == 1 && paid["cfgbyok/config:up"] == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if paid["operator"] != 1 || paid["newco/cred_newco_up"] != 1 || paid["cfgbyok/config:up"] != 1 {
		t.Errorf("usage by credential %v", paid)
	}

	// A replaced credential is used at once; a deleted one falls back to
	// the operator's key in preferred mode.
	b := e.mustAdmin(http.MethodGet, "/admin/v1/tenants/newco/credentials/cred_newco_up", "", http.StatusOK)
	var v struct{ Version int64 }
	_ = json.Unmarshal([]byte(b), &v)
	s, rb := e.do(http.MethodPut, e.run.admin+"/admin/v1/tenants/newco/credentials/cred_newco_up", byokAdminToken, `{"api_key":"sk-newco-replaced-key-0123456789"}`)
	if s != http.StatusOK {
		t.Fatalf("replace: %d %s", s, rb)
	}
	if s, _ := e.chat(key, "m1", false); s != http.StatusOK || e.lastAuthorization() != "Bearer sk-newco-replaced-key-0123456789" {
		t.Errorf("after the replace: %d, %q", s, e.lastAuthorization()[:14])
	}
	e.mustAdmin(http.MethodDelete, "/admin/v1/tenants/newco/credentials/cred_newco_up", "", http.StatusOK)
	if s, _ := e.chat(key, "m1", false); s != http.StatusOK || e.lastAuthorization() != "Bearer "+openAIKey {
		t.Errorf("after the delete: %d", s)
	}

	// Required mode without a credential for the model's provider: not
	// routed, and never with the operator's key.
	e.mustAdmin(http.MethodPatch, "/admin/v1/tenants/newco", `{"byok":"required"}`, http.StatusOK)
	n := len(e.up.Requests())
	if s, b := e.chat(key, "m1", false); s != http.StatusBadRequest || !strings.Contains(b, "byok_required") {
		t.Errorf("required without a credential: %d %s", s, b)
	}
	if len(e.up.Requests()) != n {
		t.Error("a required tenant without a credential reached the upstream")
	}

	for _, secret := range []string{byokTenantKey, byokCfgKey, "sk-newco-replaced-key", byokKEK, byokAdminToken, key} {
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("the logs hold a secret (%s…)", secret[:8])
		}
	}
}

// adminRoute is one admin route of the authorization matrix, with the
// status a tenant token of the route's tenant gets (own) and a token of
// another tenant gets (other). 0 means the route's success status.
type adminRoute struct {
	method, path, body string
	own, other         int
}

// TestTenantTokenAuthorizationMatrix: every admin route, called with the
// operator's token, a token of the tenant the route addresses, a token of
// another tenant, a revoked token and an expired one. Tenant tokens reach
// only their own tenant's keys, credentials, tokens, usage and cache;
// every operator route is 403 forbidden_scope; another tenant's objects
// are 404 (400 unknown_tenant for the cache purge, as for any unknown
// tenant); revoked and expired tokens are 401 everywhere, at once.
func TestTenantTokenAuthorizationMatrix(t *testing.T) {
	e := newByokEnv(t)
	for _, id := range []string{"acme", "globex"} {
		e.mustAdmin(http.MethodPost, "/admin/v1/tenants", `{"id":"`+id+`","byok":"preferred"}`, http.StatusCreated)
	}
	e.mustAdmin(http.MethodPost, "/admin/v1/tenants/acme/keys", `{"id":"ak1"}`, http.StatusCreated)
	e.mustAdmin(http.MethodPost, "/admin/v1/tenants/acme/keys", `{"id":"ak2"}`, http.StatusCreated)
	e.mustAdmin(http.MethodPost, "/admin/v1/tenants/acme/credentials", `{"id":"ac1","provider":"up","api_key":"sk-acme-key-0123456789"}`, http.StatusCreated)
	token := func(tenant, body string) (string, string) {
		b := e.mustAdmin(http.MethodPost, "/admin/v1/tenants/"+tenant+"/admin-tokens", body, http.StatusCreated)
		return field(t, b, "token"), field(t, b, "id")
	}
	acmeTok, _ := token("acme", `{"id":"acme-admin"}`)
	_, spareID := token("acme", `{"id":"acme-spare"}`)
	globexTok, _ := token("globex", `{"id":"globex-admin"}`)
	revokedTok, revokedID := token("acme", `{"id":"acme-revoked"}`)
	e.mustAdmin(http.MethodDelete, "/admin/v1/tenants/acme/admin-tokens/"+revokedID, "", http.StatusOK)
	expiresAt := time.Now().Add(1500 * time.Millisecond)
	expiredTok, _ := token("acme", `{"id":"acme-expiring","expires_at":"`+expiresAt.UTC().Format(time.RFC3339Nano)+`"}`)
	if !strings.HasPrefix(acmeTok, "sya_") || len(acmeTok) != 47 {
		t.Fatalf("token %q is not sya_ and 43 characters", acmeTok[:4])
	}

	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	routes := []adminRoute{
		{method: "GET", path: "/admin/v1/providers", own: 403, other: 403},
		{method: "POST", path: "/admin/v1/reload", own: 403, other: 403},
		{method: "GET", path: "/admin/v1/control-plane", own: 403, other: 403},
		{method: "POST", path: "/admin/v1/tenants", body: `{"id":"evil"}`, own: 403, other: 403},
		{method: "PATCH", path: "/admin/v1/tenants/acme", body: `{"byok":"off"}`, own: 403, other: 403},
		{method: "DELETE", path: "/admin/v1/tenants/acme", own: 403, other: 403},
		{method: "POST", path: "/admin/v1/credentials/rewrap", own: 403, other: 403},
		{method: "POST", path: "/admin/v1/tenants/acme/admin-tokens", own: 403, other: 403},
		{method: "GET", path: "/admin/v1/usage?tenant=acme", own: 200, other: 404},
		{method: "POST", path: "/admin/v1/cache/purge", body: `{"tenant":"acme"}`, own: 200, other: 400},
		{method: "POST", path: "/admin/v1/explain", body: `{"tenant":"acme","key":"ak1","request":{"model":"m1","messages":[{"role":"user","content":"hi"}]}}`, own: 200, other: 400},
		{method: "GET", path: "/admin/v1/tenants/acme", own: 200, other: 404},
		{method: "GET", path: "/admin/v1/tenants/acme/keys", own: 200, other: 404},
		{method: "POST", path: "/admin/v1/tenants/acme/keys", body: `{"id":"tk1"}`, own: 201, other: 404},
		{method: "POST", path: "/admin/v1/tenants/acme/keys", body: `{"id":"tk2","policy":"default"}`, own: 403, other: 404},
		{method: "POST", path: "/admin/v1/tenants/acme/keys", body: `{"id":"tk3","tags":["vip"]}`, own: 403, other: 404},
		{method: "GET", path: "/admin/v1/keys/ak1", own: 200, other: 404},
		{method: "PATCH", path: "/admin/v1/keys/ak1", body: `{"expires_at":"` + future + `"}`, own: 200, other: 404},
		{method: "PATCH", path: "/admin/v1/keys/ak1", body: `{"rate_limit":{"requests_per_minute":1000}}`, own: 403, other: 404},
		{method: "POST", path: "/admin/v1/keys/ak1/rotate", own: 201, other: 404},
		{method: "DELETE", path: "/admin/v1/keys/ak2", own: 200, other: 404},
		{method: "GET", path: "/admin/v1/tenants/acme/credentials", own: 200, other: 404},
		{method: "POST", path: "/admin/v1/tenants/acme/credentials", body: `{"id":"tc1","provider":"up","api_key":"sk-acme-second-0123456789"}`, own: 409, other: 404},
		{method: "GET", path: "/admin/v1/tenants/acme/credentials/ac1", own: 200, other: 404},
		{method: "PUT", path: "/admin/v1/tenants/acme/credentials/ac1", body: `{"api_key":"sk-acme-new-0123456789"}`, own: 200, other: 404},
		{method: "DELETE", path: "/admin/v1/tenants/acme/credentials/ac1", own: 200, other: 404},
		{method: "GET", path: "/admin/v1/tenants/acme/admin-tokens", own: 200, other: 404},
		{method: "DELETE", path: "/admin/v1/tenants/acme/admin-tokens/" + spareID, own: 200, other: 404},
	}
	run := func(who, tok string, want func(adminRoute) int) {
		for _, r := range routes {
			s, b := e.admin(r.method, r.path, tok, r.body)
			if w := want(r); s != w {
				t.Errorf("%s: %s %s: %d %s, want %d", who, r.method, r.path, s, b, w)
			}
			if s == http.StatusForbidden && !strings.Contains(b, `"forbidden_scope"`) {
				t.Errorf("%s: %s %s: 403 without forbidden_scope: %s", who, r.method, r.path, b)
			}
		}
	}
	// Another tenant's token first: it changes nothing.
	run("globex's token", globexTok, func(r adminRoute) int { return r.other })
	run("a revoked token", revokedTok, func(adminRoute) int { return http.StatusUnauthorized })
	time.Sleep(time.Until(expiresAt) + 50*time.Millisecond)
	run("an expired token", expiredTok, func(adminRoute) int { return http.StatusUnauthorized })
	run("acme's token", acmeTok, func(r adminRoute) int { return r.own })

	// The tenant listing shows the token's own tenant only.
	_, b := e.admin(http.MethodGet, "/admin/v1/tenants", acmeTok, "")
	var tenants struct{ Data []struct{ ID string } }
	_ = json.Unmarshal([]byte(b), &tenants)
	if len(tenants.Data) != 1 || tenants.Data[0].ID != "acme" {
		t.Errorf("acme's token lists %s", b)
	}
	// Audit lines name the actor: the token's id, never the token.
	actors := map[string]bool{}
	for _, a := range e.audits() {
		if s, _ := a["actor"].(string); s != "" {
			actors[s] = true
		}
	}
	if !actors["operator"] || !actors["acme-admin"] || !actors["globex-admin"] {
		t.Errorf("audit actors %v", actors)
	}
	// A tenant token revoking itself stops working at once.
	if s, b := e.admin(http.MethodDelete, "/admin/v1/tenants/acme/admin-tokens/acme-admin", acmeTok, ""); s != http.StatusOK {
		t.Fatalf("self-revoke: %d %s", s, b)
	}
	if s, _ := e.admin(http.MethodGet, "/admin/v1/tenants/acme", acmeTok, ""); s != http.StatusUnauthorized {
		t.Errorf("a token right after its revocation: %d, want 401", s)
	}
	for _, secret := range []string{acmeTok, globexTok, revokedTok, expiredTok, byokAdminToken} {
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("the logs hold a token (%s…)", secret[:8])
		}
	}
}

// TestCredentialsWithoutKMS: without a KMS, credential writes are 503
// credentials_unavailable, and reads still work.
func TestCredentialsWithoutKMS(t *testing.T) {
	_, h := genKey(t)
	e := newCPEnv(t, func(u string) string {
		return reloadYAML(u, []string{"m1"}, []string{h}, "")
	}, controlplane.NewMemoryStore(nil))
	if s, b := e.do(http.MethodPost, e.run.admin+"/admin/v1/tenants", "", `{"id":"newco"}`); s != http.StatusCreated {
		t.Fatalf("%d %s", s, b)
	}
	s, b := e.do(http.MethodPost, e.run.admin+"/admin/v1/tenants/newco/credentials", "", `{"provider":"up","api_key":"sk-x-0123456789"}`)
	if s != http.StatusServiceUnavailable || !strings.Contains(b, "credentials_unavailable") {
		t.Errorf("create without a KMS: %d %s", s, b)
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants/newco/credentials", "", ""); s != http.StatusOK {
		t.Errorf("list without a KMS: %d %s", s, b)
	}
}
