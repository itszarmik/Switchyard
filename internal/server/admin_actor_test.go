package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestTenantAdminTokens: with tenant tokens on, an operator route
// (HandleAdmin) refuses them with 403 forbidden_scope, a tenant route
// (HandleAdminTenant) serves them with their actor in the context;
// unknown and expired tokens are 401, stale ones 503 without counting as
// failures, and the operator's token is the operator everywhere.
func TestTenantAdminTokens(t *testing.T) {
	const op = "adm-0f3c9e1d7b5a4c2e8d6f-operator"
	const tenantTok, expiredTok, staleTok = "sya_tenant-token-0123456789", "sya_expired-token-0123456789", "sya_stale-token-0123456789"
	s, logs := newTestServer(t, func(o *Options) { o.AdminToken = op })
	s.SetTenantTokens(func(token string) (string, string, TokenResult) {
		switch token {
		case tenantTok:
			return "acme", "at_1", TokenOK
		case expiredTok:
			return "", "", TokenExpired
		case staleTok:
			return "", "", TokenStale
		}
		return "", "", TokenUnknown
	})
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := ActorFrom(r.Context())
		Audit(r, "thing.do", AuditOK)
		_, _ = io.WriteString(w, a.Name()+"|"+a.TenantID)
	})
	s.HandleAdmin("POST /admin/v1/operator-thing", echo)
	s.HandleAdminTenant("POST /admin/v1/tenant-thing", echo)
	startServer(t, s)
	c := newClient(t)
	admin := "http://" + s.AdminAddr()
	call := func(path, token string) response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, admin+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return response{status: resp.StatusCode, header: resp.Header, body: string(b)}
	}
	tests := []struct {
		path, token string
		status      int
		body        string
	}{
		{"/admin/v1/operator-thing", op, 200, "operator|"},
		{"/admin/v1/tenant-thing", op, 200, "operator|"},
		{"/admin/v1/tenant-thing", tenantTok, 200, "at_1|acme"},
		{"/admin/v1/operator-thing", tenantTok, 403, `"forbidden_scope"`},
		{"/admin/v1/tenant-thing", "sya_unknown-0123456789", 401, `"invalid_admin_token"`},
		{"/admin/v1/tenant-thing", expiredTok, 401, `"invalid_admin_token"`},
		{"/admin/v1/tenant-thing", staleTok, 503, `"control_plane_stale"`},
		{"/admin/v1/operator-thing", staleTok, 503, `"control_plane_stale"`},
	}
	for _, tt := range tests {
		r := call(tt.path, tt.token)
		if r.status != tt.status || !strings.Contains(r.body, tt.body) {
			t.Errorf("%s with %.12s: %d %s, want %d %s", tt.path, tt.token, r.status, r.body, tt.status, tt.body)
		}
	}
	text := logs.String()
	if !strings.Contains(text, `"actor":"at_1"`) || !strings.Contains(text, `"actor_tenant":"acme"`) || !strings.Contains(text, `"actor":"operator"`) {
		t.Errorf("audit lines lack the actors:\n%s", text)
	}
	if !strings.Contains(text, `"reason":"forbidden_scope"`) {
		t.Error("the forbidden_scope refusal is not audited")
	}
	for _, tok := range []string{op, tenantTok, expiredTok, staleTok} {
		if strings.Contains(text, tok) {
			t.Errorf("the logs hold a token (%.8s…)", tok)
		}
	}
}

// TestTenantTokensOffByDefault: without SetTenantTokens, a tenant token
// is just a wrong token.
func TestTenantTokensOffByDefault(t *testing.T) {
	s, _ := newTestServer(t, func(o *Options) { o.AdminToken = "adm-0f3c9e1d7b5a4c2e8d6f-operator" })
	s.HandleAdminTenant("GET /admin/v1/tenant-thing", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	startServer(t, s)
	req, _ := http.NewRequest(http.MethodGet, "http://"+s.AdminAddr()+"/admin/v1/tenant-thing", nil)
	req.Header.Set("Authorization", "Bearer sya_tenant-token-0123456789")
	resp, err := newClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", resp.StatusCode)
	}
}
