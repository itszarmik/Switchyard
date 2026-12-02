package controlplane

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/secrets"
)

// The admin API of bring your own key (DESIGN §16.2): credentials and
// tenant admin tokens.

const (
	adminTenantKey = "sk-tenant-own-key-0123456789abcdef"
	rejectedKey    = "sk-the-provider-refuses-this-0123"
	unreachableKey = "sk-the-provider-is-down-0123456"
)

// byokAdmin is an admin env with a local KMS whose active key the test
// can change, and a verifier that refuses rejectedKey.
type byokAdmin struct {
	*adminEnv
	mu       sync.Mutex
	kms      secrets.KMS
	verified []string
	forgot   []string
}

// switchingKMS is a KMS whose implementation the test replaces, as a
// restart with another active key would.
type switchingKMS struct{ b *byokAdmin }

func (s switchingKMS) cur() secrets.KMS {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.kms
}
func (s switchingKMS) Name() string        { return s.cur().Name() }
func (s switchingKMS) ActiveKeyID() string { return s.cur().ActiveKeyID() }
func (s switchingKMS) Wrap(ctx context.Context, dek []byte, b secrets.Binding) ([]byte, string, error) {
	return s.cur().Wrap(ctx, dek, b)
}
func (s switchingKMS) Unwrap(ctx context.Context, w []byte, id string, b secrets.Binding) ([]byte, error) {
	return s.cur().Unwrap(ctx, w, id, b)
}

func newByokAdmin(t *testing.T) *byokAdmin {
	t.Helper()
	b := &byokAdmin{}
	b.kms = testKMS(t, "k1")
	b.adminEnv = newAdminEnvWith(t, false, func(o *AdminOptions) {
		cfg := o.Config()
		cfg.Providers = []config.Provider{{ID: "a", Type: "openai"}, {ID: "b", Type: "anthropic"}}
		o.KMS = switchingKMS{b}
		o.Verify = func(_ context.Context, provider, key string) error {
			b.mu.Lock()
			b.verified = append(b.verified, provider)
			b.mu.Unlock()
			switch key {
			case rejectedKey:
				return &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: provider, Message: "upstream returned HTTP 401"}
			case unreachableKey:
				return &providers.Error{Kind: providers.KindTransport, Provider: provider, Message: "unreachable"}
			}
			return nil
		}
		o.CredentialHealth = func(_, id string, _ int64) string {
			if id == "sick" {
				return credentialRejected
			}
			return ""
		}
		o.Forget = func(_, id string) {
			b.mu.Lock()
			b.forgot = append(b.forgot, id)
			b.mu.Unlock()
		}
	})
	b.expect("tenant", b.do("POST", "/admin/v1/tenants", `{"id":"acme","byok":"preferred"}`), http.StatusCreated)
	b.expect("tenant", b.do("POST", "/admin/v1/tenants", `{"id":"globex"}`), http.StatusCreated)
	return b
}

func TestAdminCredentialLifecycle(t *testing.T) {
	e := newByokAdmin(t)
	base := "/admin/v1/tenants/acme/credentials"
	a := e.do("POST", base, `{"id":"c1","provider":"a","api_key":"`+adminTenantKey+`"}`)
	e.expect("create", a, http.StatusCreated)
	var c credentialObject
	a.json(t, &c)
	if c.ID != "c1" || c.Tenant != "acme" || c.Provider != "a" || c.Hint != "cdef" || c.KMS.Backend != "local" || c.KMS.KeyID != "k1" ||
		c.Status != credentialActive || c.Version == 0 || c.Verified != nil {
		t.Errorf("created %+v", c)
	}
	if a.header.Get("ETag") != etag(c.Version) || a.header.Get("Location") != base+"/c1" || a.header.Get(HeaderApplied) != "true" {
		t.Errorf("headers %v", a.header)
	}
	e.checkAudit(auditCredentialCreate, "ok", "tenant", "acme", "credential_id", "c1", "provider", "a", "actor", "operator")
	// The store holds it sealed, and it opens to the key.
	row, err := e.store.GetCredential(context.Background(), "acme", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := secrets.Open(context.Background(), e.kms, &row.Sealed, row.Binding()); err != nil || string(pt) != adminTenantKey {
		t.Fatalf("the stored credential: %v", err)
	}
	// The replica's directory has it, sealed.
	if d := e.rep.h.Load(); d.Credentials("acme")["a"] == nil || d.Credentials("acme")["a"].Version != c.Version {
		t.Error("the directory does not hold the credential")
	}

	e.expect("get", e.do("GET", base+"/c1", ""), http.StatusOK)
	var l listObject[credentialObject]
	e.do("GET", base, "").json(t, &l)
	if len(l.Data) != 1 || l.Data[0].ID != "c1" {
		t.Errorf("list %+v", l)
	}
	e.expect("second for the provider", e.do("POST", base, `{"provider":"a","api_key":"sk-another-0123456789"}`), http.StatusConflict, codeCredentialConflict, "provider")
	e.expect("unknown provider", e.do("POST", base, `{"provider":"nope","api_key":"sk-another-0123456789"}`), http.StatusBadRequest, codeInvalidValue, "provider")
	e.expect("short key", e.do("POST", base, `{"provider":"b","api_key":"abc"}`), http.StatusBadRequest, codeInvalidValue, "api_key")
	e.expect("key with a newline", e.do("POST", base, `{"provider":"b","api_key":"sk-a\nb-0123456789"}`), http.StatusBadRequest, codeInvalidValue, "api_key")
	e.expect("unknown field", e.do("POST", base, `{"provider":"b","api_key":"sk-another-0123456789","key":"x"}`), http.StatusBadRequest, codeInvalidBody)
	e.expect("trailing data", e.do("POST", base, `{"provider":"b","api_key":"sk-another-0123456789"} {}`), http.StatusBadRequest, codeInvalidBody)
	e.expect("bad id", e.do("POST", base, `{"id":"Bad Id","provider":"b","api_key":"sk-another-0123456789"}`), http.StatusBadRequest, codeInvalidValue, "id")
	e.expect("config tenant", e.do("POST", "/admin/v1/tenants/cfg/credentials", `{"provider":"a","api_key":"sk-another-0123456789"}`), http.StatusConflict, codeReadOnly)
	e.expect("unknown tenant", e.do("POST", "/admin/v1/tenants/nope/credentials", `{"provider":"a","api_key":"sk-another-0123456789"}`), http.StatusNotFound, codeTenantMissing)
	e.expect("another tenant's credential", e.do("GET", "/admin/v1/tenants/globex/credentials/c1", ""), http.StatusNotFound, codeCredentialMissing)

	// Replace with If-Match: a new version, the same id.
	e.expect("stale If-Match", e.do("PUT", base+"/c1", `{"api_key":"sk-replaced-0123456789"}`, "If-Match", `"v1"`), http.StatusPreconditionFailed, codePrecondition)
	e.expect("PUT takes api_key only", e.do("PUT", base+"/c1", `{"api_key":"sk-replaced-0123456789","provider":"b"}`), http.StatusBadRequest, codeInvalidBody)
	a = e.do("PUT", base+"/c1", `{"api_key":"sk-replaced-0123456789"}`, "If-Match", etag(c.Version))
	e.expect("replace", a, http.StatusOK)
	var r credentialObject
	a.json(t, &r)
	if r.Version <= c.Version || r.Hint != "6789" || r.Provider != "a" {
		t.Errorf("replaced %+v", r)
	}
	e.checkAudit(auditCredentialReplace, "ok", "credential_id", "c1")

	// Delete: soft, shredded, forgotten on this replica, out of the
	// directory.
	e.expect("stale delete", e.do("DELETE", base+"/c1", "", "If-Match", etag(c.Version)), http.StatusPreconditionFailed, codePrecondition)
	a = e.do("DELETE", base+"/c1", "", "If-Match", etag(r.Version))
	e.expect("delete", a, http.StatusOK)
	var d credentialObject
	a.json(t, &d)
	if d.Status != credentialDeleted || d.DeletedAt == nil || d.KMS.Backend != "" {
		t.Errorf("deleted %+v", d)
	}
	if e.rep.h.Load().Credentials("acme")["a"] != nil {
		t.Error("the directory still holds the deleted credential")
	}
	if len(e.forgot) != 1 || e.forgot[0] != "c1" {
		t.Errorf("forgot %v", e.forgot)
	}
	e.expect("replace deleted", e.do("PUT", base+"/c1", `{"api_key":"sk-replaced-0123456789"}`), http.StatusConflict, codeDeleted)
	e.do("GET", base+"?include_revoked=true", "").json(t, &l)
	if len(l.Data) != 1 || l.Data[0].Status != credentialDeleted {
		t.Errorf("with deleted %+v", l)
	}

	// Nothing logs or returns a key.
	for _, k := range []string{adminTenantKey, "sk-replaced-0123456789", "sk-another-0123456789"} {
		if strings.Contains(e.logText(), k) {
			t.Errorf("the logs hold %s", k[:8])
		}
	}
}

func TestAdminCredentialVerify(t *testing.T) {
	e := newByokAdmin(t)
	base := "/admin/v1/tenants/acme/credentials"
	a := e.do("POST", base+"?verify=true", `{"id":"good","provider":"a","api_key":"`+adminTenantKey+`"}`)
	e.expect("verified", a, http.StatusCreated)
	var c credentialObject
	a.json(t, &c)
	if c.Verified == nil || !*c.Verified {
		t.Errorf("created %+v", c)
	}
	e.checkAudit(auditCredentialCreate, "ok", "verified", "true")
	a = e.do("POST", base+"?verify=true", `{"id":"bad","provider":"b","api_key":"`+rejectedKey+`"}`)
	e.expect("rejected", a, http.StatusBadRequest, codeCredentialRejected, "api_key")
	if strings.Contains(a.body, rejectedKey) {
		t.Error("the answer echoes the key")
	}
	e.checkAudit(auditCredentialCreate, "rejected", "reason", codeCredentialRejected)
	e.expect("unreachable", e.do("POST", base+"?verify=true", `{"id":"bad","provider":"b","api_key":"`+unreachableKey+`"}`),
		http.StatusBadGateway, codeVerificationFailed)
	if _, err := e.store.GetCredential(context.Background(), "acme", "bad"); err == nil {
		t.Error("a key that failed verification was stored")
	}
	e.expect("bad verify", e.do("POST", base+"?verify=maybe", `{"provider":"b","api_key":"`+adminTenantKey+`"}`), http.StatusBadRequest, codeInvalidVerify, "verify")
	e.expect("replace rejected", e.do("PUT", base+"/good?verify=true", `{"api_key":"`+rejectedKey+`"}`), http.StatusBadRequest, codeCredentialRejected)
	if got, _ := e.store.GetCredential(context.Background(), "acme", "good"); got.Version != c.Version {
		t.Error("a replace that failed verification was stored")
	}
	if len(e.verified) != 4 {
		t.Errorf("verified %v", e.verified)
	}
}

func TestAdminCredentialStatus(t *testing.T) {
	e := newByokAdmin(t)
	e.expect("create", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"sick","provider":"a","api_key":"`+adminTenantKey+`"}`), http.StatusCreated)
	var c credentialObject
	e.do("GET", "/admin/v1/tenants/acme/credentials/sick", "").json(t, &c)
	if c.Status != credentialRejected {
		t.Errorf("status %q", c.Status)
	}
}

func TestAdminRewrap(t *testing.T) {
	e := newByokAdmin(t)
	for _, tenant := range []string{"acme", "globex"} {
		for _, p := range []string{"a", "b"} {
			id := tenant + "-" + p
			e.expect("create", e.do("POST", "/admin/v1/tenants/"+tenant+"/credentials",
				`{"id":"`+id+`","provider":"`+p+`","api_key":"sk-key-`+id+`-0123456789"}`), http.StatusCreated)
		}
	}
	// Under the active key already: nothing to move.
	var r rewrapObject
	a := e.do("POST", "/admin/v1/credentials/rewrap", "")
	e.expect("noop", a, http.StatusOK)
	a.json(t, &r)
	if r.Examined != 4 || r.Unchanged != 4 || r.Rewrapped != 0 || r.HasMore {
		t.Errorf("noop %+v", r)
	}
	// k2 becomes active (a restart with a new active key); k1 stays
	// readable until the rewrap.
	e.mu.Lock()
	e.kms = testKMS(t, "k2")
	e.mu.Unlock()
	a = e.do("POST", "/admin/v1/credentials/rewrap", `{"limit":3}`)
	e.expect("page 1", a, http.StatusOK)
	a.json(t, &r)
	if r.Examined != 3 || r.Rewrapped != 3 || !r.HasMore || r.NextAfter != "globex/globex-a" || r.KMS.KeyID != "k2" {
		t.Errorf("page 1 %+v", r)
	}
	e.checkAudit(auditCredentialRewrap, "ok", "rewrapped", "3", "kms_key_id", "k2")
	a = e.do("POST", "/admin/v1/credentials/rewrap", `{"after":"`+r.NextAfter+`","limit":3}`)
	a.json(t, &r)
	if r.Examined != 1 || r.Rewrapped != 1 || r.HasMore {
		t.Errorf("page 2 %+v", r)
	}
	// Every credential is under k2 and opens; a second run moves nothing.
	rows, _ := e.store.ListCredentials(context.Background(), "", Page{Limit: 10})
	for _, c := range rows {
		pt, err := secrets.Open(context.Background(), e.kms, &c.Sealed, c.Binding())
		if c.Sealed.KeyID != "k2" || err != nil || !strings.HasPrefix(string(pt), "sk-key-") {
			t.Errorf("%s: key %s, %v", c.ID, c.Sealed.KeyID, err)
		}
	}
	e.do("POST", "/admin/v1/credentials/rewrap", "").json(t, &r)
	if r.Unchanged != 4 || r.Rewrapped != 0 {
		t.Errorf("second run %+v", r)
	}
	e.expect("bad limit", e.do("POST", "/admin/v1/credentials/rewrap", `{"limit":5000}`), http.StatusBadRequest, codeInvalidLimit, "limit")
	e.expect("bad cursor", e.do("POST", "/admin/v1/credentials/rewrap", `{"after":"Not An Id"}`), http.StatusBadRequest, codeInvalidCursor, "after")
}

// A credential whose key-encryption key is gone fails its rewrap, which
// says which one, and the others move.
func TestAdminRewrapReportsFailures(t *testing.T) {
	e := newByokAdmin(t)
	e.expect("create", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"id":"ok1","provider":"a","api_key":"sk-key-ok1-0123456789"}`), http.StatusCreated)
	// A credential sealed under a key this KMS does not have.
	lost := sealedCredential(t, testKMS(t, "k2"), "lost1", "globex", "a", "sk-lost-0123456789")
	lost.Sealed.KeyID = "k9"
	if _, err := e.store.CreateCredential(context.Background(), lost); err != nil {
		t.Fatal(err)
	}
	var r rewrapObject
	e.do("POST", "/admin/v1/credentials/rewrap", "").json(t, &r)
	if r.Failed != 1 || len(r.FailedIDs) != 1 || r.FailedIDs[0] != "globex/lost1" || r.Unchanged != 1 {
		t.Errorf("rewrap %+v", r)
	}
}

func TestAdminCredentialsUnavailable(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	e.expect("no KMS", e.do("POST", "/admin/v1/tenants/acme/credentials", `{"provider":"a","api_key":"`+adminTenantKey+`"}`),
		http.StatusServiceUnavailable, codeCredentialsOff)
	e.expect("no KMS rewrap", e.do("POST", "/admin/v1/credentials/rewrap", ""), http.StatusServiceUnavailable, codeCredentialsOff)
	off := newAdminEnv(t, true)
	off.expect("disabled", off.do("GET", "/admin/v1/tenants/acme/credentials", ""), http.StatusNotFound, codeDisabled)
}

func TestAdminTokens(t *testing.T) {
	e := newByokAdmin(t)
	base := "/admin/v1/tenants/acme/admin-tokens"
	exp := e.clock.now().Add(time.Hour).UTC().Format(time.RFC3339)
	a := e.do("POST", base, `{"id":"ops","expires_at":"`+exp+`"}`)
	e.expect("create", a, http.StatusCreated)
	var c createdAdminToken
	a.json(t, &c)
	if !strings.HasPrefix(c.Token, AdminTokenPrefix) || len(c.Token) != 47 || c.ID != "ops" || c.Hint != c.Token[len(c.Token)-4:] ||
		c.Status != statusActive || c.ExpiresAt == nil {
		t.Errorf("created %+v", c.adminTokenObject)
	}
	e.checkAudit(auditAdminTokenCreate, "ok", "admin_token_id", "ops", "tenant", "acme")
	if strings.Contains(e.logText(), c.Token) {
		t.Fatal("the logs hold the token")
	}
	// The directory authenticates it at once.
	if tenant, id, res := e.rep.h.Load().CheckAdminToken(c.Token); tenant != "acme" || id != "ops" || res != auth.OK {
		t.Errorf("CheckAdminToken = %s %s %v", tenant, id, res)
	}
	e.expect("empty body", e.do("POST", base, ""), http.StatusCreated)
	e.expect("past expiry", e.do("POST", base, `{"expires_at":"2001-01-01T00:00:00Z"}`), http.StatusBadRequest, codeInvalidValue, "expires_at")
	e.expect("config tenant", e.do("POST", "/admin/v1/tenants/cfg/admin-tokens", ""), http.StatusConflict, codeReadOnly)
	var l listObject[adminTokenObject]
	e.do("GET", base, "").json(t, &l)
	if len(l.Data) != 2 || strings.Contains(e.do("GET", base, "").body, "sha256:") {
		t.Errorf("list %+v", l)
	}
	// A tenant token lists and revokes its own tenant's tokens, and no
	// other tenant's; it cannot create one.
	e.expect("other tenant's list", e.do("GET", "/admin/v1/tenants/globex/admin-tokens", "", "X-Test-Actor", "acme/ops"), http.StatusNotFound, codeTenantMissing)
	e.expect("revoke another's", e.do("DELETE", "/admin/v1/tenants/globex/admin-tokens/ops", "", "X-Test-Actor", "globex/g1"), http.StatusNotFound, codeAdminTokenMissing)
	a = e.do("DELETE", base+"/ops", "", "X-Test-Actor", "acme/ops", "If-Match", etag(c.Version))
	e.expect("revoke", a, http.StatusOK)
	e.checkAudit(auditAdminTokenRevoke, "ok", "actor", "ops", "actor_tenant", "acme")
	if _, _, res := e.rep.h.Load().CheckAdminToken(c.Token); res == auth.OK {
		t.Error("a revoked token authenticates")
	}
	e.expect("revoke again", e.do("DELETE", base+"/ops", ""), http.StatusOK)
	e.expect("unknown", e.do("DELETE", base+"/nope", ""), http.StatusNotFound, codeAdminTokenMissing)
}
