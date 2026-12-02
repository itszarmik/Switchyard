//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/test/conformance/harness"
	"switchyard/test/fakekms"
	"switchyard/test/fakeupstream"
)

// Bring your own key across two gateways (DESIGN §16.2, §17.2): one
// Postgres, the KMS a fake Vault Transit engine. A credential and a
// tenant admin token written through gateway A are used by gateway B
// within a second (LISTEN/NOTIFY; the poll interval is an hour); a
// revoked token stops on B at once; a KMS outage keeps cached credentials
// working on both, makes an uncached one's provider ineligible (never the
// operator's key) and is counted; and the database row, the synced data,
// the logs, the admin answers and the metrics never hold a key, a token
// or the KMS's token.

const (
	itOperatorKey  = "sk-operator-key-0123456789abcdef"
	itTenantKey    = "sk-tenant-acme-own-key-0123456789"
	itTenantKey2   = "sk-tenant-globex-own-key-0123456789"
	itVaultToken   = "hvs.it-fake-vault-token-0123456789abcdef"
	itOperatorTok  = "it-operator-admin-token-0123456789-abcdef"
	itTransitMount = "transit"
)

func byokYAML(upstream, vault, hash string) string {
	return fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 10s, admin_token: "${ADMIN_TOKEN}"}
logging: {level: debug, format: json}
%s
control_plane:
  enabled: true
  poll_interval: 1h
  credentials:
    cache_ttl: 1h
    kms: {backend: vault, timeout: 2s, vault: {address: %q, token: "${VAULT_TOKEN}", key: switchyard}}
rate_limits: {auth_failures_per_minute: -1}
providers:
  - {id: up, type: openai, base_url: %q, api_key: "${OPERATOR_KEY}"}
models:
  - id: m
    deployments:
      - {provider: up, upstream_model: m-up, pricing: {input: "1", output: "2"}}
tenants:
  - id: cfg
    keys: [{id: ck, hash: %q}]
`, postgresStorage(10_000), vault, upstream, hash)
}

// lastBearer returns the Authorization of the upstream's last chat call.
func lastBearer(up *fakeupstream.Server) string {
	reqs := up.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Path == "/v1/chat/completions" {
			return strings.TrimPrefix(reqs[i].Header.Get("Authorization"), "Bearer ")
		}
	}
	return ""
}

func TestBYOKTwoGateways(t *testing.T) {
	s := newSchema(t)
	vault := fakekms.NewVault(itVaultToken, itTransitMount)
	t.Cleanup(vault.Close)
	up := fakeupstream.New(fakeupstream.Options{APIKey: itOperatorKey, ExtraKeys: []string{itTenantKey, itTenantKey2}})
	t.Cleanup(up.Close)
	cfgKey, cfgHash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := []byte(byokYAML(up.BaseURL(), vault.URL, cfgHash))
	opts := harness.RunOptions{Race: raceEnabled, Env: []string{
		"DATABASE_URL=" + s.dsn, "VAULT_TOKEN=" + itVaultToken, "OPERATOR_KEY=" + itOperatorKey, "ADMIN_TOKEN=" + itOperatorTok,
	}}
	a := harness.RunYAML(t, cfg, opts)
	b := harness.RunYAML(t, cfg, opts)
	surfaces := map[string]string{}
	record := func(label, body string) { surfaces[label] += body + "\n" }
	admin := func(g *harness.Gateway, method, path, bearer, body string) (int, string) {
		t.Helper()
		st, out := call(t, method, g.AdminURL+path, bearer, body)
		record("admin answers", out)
		return st, out
	}
	mustAdmin := func(g *harness.Gateway, method, path, body string, want int) string {
		t.Helper()
		st, out := admin(g, method, path, itOperatorTok, body)
		if st != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, st, out, want)
		}
		return out
	}

	// On A: a tenant that requires its own keys, its key, its credential
	// (verified against the provider) and an admin token.
	mustAdmin(a, http.MethodPost, "/admin/v1/tenants", `{"id":"acme","byok":"required"}`, http.StatusCreated)
	var created struct {
		Key   string `json:"key"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(mustAdmin(a, http.MethodPost, "/admin/v1/tenants/acme/keys", `{"id":"ak"}`, http.StatusCreated)), &created)
	acmeKey := created.Key
	if st, out := admin(a, http.MethodPost, "/admin/v1/tenants/acme/credentials?verify=true",
		itOperatorTok, `{"id":"acme_up","provider":"up","api_key":"`+itTenantKey+`"}`); st != http.StatusCreated ||
		!strings.Contains(out, `"verified":true`) || !strings.Contains(out, `"backend":"vault"`) || !strings.Contains(out, `"key_id":"switchyard:v1"`) {
		t.Fatalf("create the credential: %d %s", st, out)
	}
	// The token is in its create answer, by design, and nowhere else: that
	// answer is not scanned.
	if st, out := call(t, http.MethodPost, a.AdminURL+"/admin/v1/tenants/acme/admin-tokens", itOperatorTok, `{"id":"acme-ops"}`); st != http.StatusCreated {
		t.Fatalf("create the admin token: %d %s", st, out)
	} else {
		_ = json.Unmarshal([]byte(out), &created)
	}
	acmeTok := created.Token

	// B uses them within a second.
	took := until(t, 5*time.Second, "the credential on B", func() bool {
		return chatStatus(t, b, acmeKey) == http.StatusOK && lastBearer(up) == itTenantKey
	})
	t.Logf("the credential reached B in %s", took)
	if took > time.Second {
		t.Errorf("the credential reached B in %s, more than a second", took)
	}
	if st := chatStatus(t, a, acmeKey); st != http.StatusOK || lastBearer(up) != itTenantKey {
		t.Errorf("on A: %d with %.12s", st, lastBearer(up))
	}
	if st := chatStatus(t, b, cfgKey); st != http.StatusOK || lastBearer(up) != itOperatorKey {
		t.Errorf("the config tenant on B: %d with %.12s", st, lastBearer(up))
	}
	took = until(t, 5*time.Second, "the admin token on B", func() bool {
		st, _ := admin(b, http.MethodGet, "/admin/v1/tenants/acme/credentials", acmeTok, "")
		return st == http.StatusOK
	})
	if took > time.Second {
		t.Errorf("the admin token reached B in %s", took)
	}
	if st, out := admin(b, http.MethodGet, "/admin/v1/providers", acmeTok, ""); st != http.StatusForbidden || !strings.Contains(out, "forbidden_scope") {
		t.Errorf("the tenant token on an operator route of B: %d %s", st, out)
	}

	// The tenant revokes its token through A: B refuses it at once.
	if st, out := admin(a, http.MethodDelete, "/admin/v1/tenants/acme/admin-tokens/acme-ops", acmeTok, ""); st != http.StatusOK {
		t.Fatalf("revoke: %d %s", st, out)
	}
	took = until(t, 5*time.Second, "the revocation on B", func() bool {
		st, _ := admin(b, http.MethodGet, "/admin/v1/tenants/acme", acmeTok, "")
		return st == http.StatusUnauthorized
	})
	if took > time.Second {
		t.Errorf("the revocation reached B in %s", took)
	}

	// A KMS outage: the cached credential keeps working on both; a new
	// tenant's uncached credential makes its provider ineligible (503,
	// no upstream call, never the operator's key); the failures are
	// counted.
	mustAdmin(a, http.MethodPost, "/admin/v1/tenants", `{"id":"globex","byok":"required"}`, http.StatusCreated)
	_ = json.Unmarshal([]byte(mustAdmin(a, http.MethodPost, "/admin/v1/tenants/globex/keys", `{"id":"gk"}`, http.StatusCreated)), &created)
	globexKey := created.Key
	mustAdmin(a, http.MethodPost, "/admin/v1/tenants/globex/credentials", `{"id":"globex_up","provider":"up","api_key":"`+itTenantKey2+`"}`, http.StatusCreated)
	// B applies globex's rows (without decrypting anything) before the
	// outage starts.
	version := func(g *harness.Gateway) int64 {
		_, out := call(t, http.MethodGet, g.AdminURL+"/admin/v1/control-plane", itOperatorTok, "")
		var v struct {
			Version int64 `json:"version"`
		}
		_ = json.Unmarshal([]byte(out), &v)
		return v.Version
	}
	head := version(a)
	until(t, 5*time.Second, "globex on B", func() bool { return version(b) >= head })
	vault.SetStatus(http.StatusServiceUnavailable)
	for _, g := range []*harness.Gateway{a, b} {
		if st := chatStatus(t, g, acmeKey); st != http.StatusOK || lastBearer(up) != itTenantKey {
			t.Errorf("a cached credential during the outage: %d", st)
		}
	}
	n := len(up.Requests())
	st, body := call(t, http.MethodPost, b.PublicURL+"/v1/chat/completions", globexKey, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	record("public answers", body)
	if st != http.StatusServiceUnavailable || !strings.Contains(body, "credential_unavailable") {
		t.Errorf("an uncached credential during the outage: %d %s", st, body)
	}
	if len(up.Requests()) != n {
		t.Error("a request whose credential cannot be decrypted reached the upstream")
	}
	_, metrics := call(t, http.MethodGet, b.AdminURL+"/metrics", "", "")
	for _, want := range []string{
		`switchyard_kms_requests_total{backend="vault",op="unwrap",result="error"}`,
		`switchyard_credential_resolutions_total{result="failed"}`,
		`switchyard_credential_ineligible_total{provider="up",reason="credential_unavailable"}`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("B's metrics lack %s", want)
		}
	}
	vault.SetStatus(0)
	until(t, 15*time.Second, "globex after the outage", func() bool {
		return chatStatus(t, b, globexKey) == http.StatusOK && lastBearer(up) == itTenantKey2
	})

	// Rewrap after a Transit key rotation: every credential moves to v2,
	// and stays usable.
	vault.Rotate()
	var rw struct {
		Rewrapped int `json:"rewrapped"`
	}
	_ = json.Unmarshal([]byte(mustAdmin(a, http.MethodPost, "/admin/v1/credentials/rewrap", "", http.StatusOK)), &rw)
	if rw.Rewrapped != 2 {
		t.Errorf("rewrapped %d, want 2", rw.Rewrapped)
	}
	until(t, 5*time.Second, "the rewrapped credential on B", func() bool {
		return chatStatus(t, b, acmeKey) == http.StatusOK && lastBearer(up) == itTenantKey
	})

	// Nothing holds a secret: the database rows, the logs, the admin and
	// public answers, the metrics.
	var rows string
	if err := s.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(row_to_json(c)::text, ','), '') FROM cp_credentials c`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	surfaces["cp_credentials rows"] = rows
	var tokRows string
	if err := s.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(row_to_json(t)::text, ','), '') FROM cp_admin_tokens t`).Scan(&tokRows); err != nil {
		t.Fatal(err)
	}
	surfaces["cp_admin_tokens rows"] = tokRows
	for name, g := range map[string]*harness.Gateway{"A": a, "B": b} {
		surfaces[name+" logs"] = strings.Join(g.Logs(), "\n") + g.Stderr()
		_, surfaces[name+" metrics"] = call(t, http.MethodGet, g.AdminURL+"/metrics", "", "")
	}
	for label, text := range surfaces {
		for name, secret := range map[string]string{
			"tenant key": itTenantKey, "second tenant key": itTenantKey2, "Vault token": itVaultToken,
			"tenant admin token": acmeTok, "operator admin token": itOperatorTok, "operator provider key": itOperatorKey,
		} {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("%s holds the %s", label, name)
			}
		}
	}
	if !strings.Contains(rows, `"kms_backend":"vault"`) || !strings.Contains(rows, `"hint":"6789"`) {
		t.Errorf("the credential rows lack their metadata: %.300s", rows)
	}
}
