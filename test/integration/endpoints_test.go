//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/test/conformance/harness"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakegemini"
	"switchyard/test/fakeupstream"
)

// Tenant endpoints across gateways (DESIGN §17.3): one Postgres, a local
// KMS, the operator's provider and the tenant's own endpoints on the
// three wire fakes. An endpoint (and its credential) written through
// gateway A is used by gateway B within a second; it serves its tenant
// only; a price of 0 wins and the operator's deployment takes over when
// it fails; each auth mode reaches the fake in its own header; a replace
// and a delete reach B the same way; and a gateway whose egress policy
// has no allowances refuses the loopback fakes, at create time and when
// routing. The fakes listen on loopback over plain HTTP, so A and B allow
// 127.0.0.0/8 and ::1/128, http and the fakes' ports.

const (
	epOperatorKey = "sk-ep-operator-key-0123456789abcdef"
	epTenantKey   = "sk-ep-acme-endpoint-key-0123456789"
	epAntKey      = "sk-ant-ep-acme-endpoint-key-0123456789"
	epGemKey      = "AIzaSyEpAcmeEndpointKey0123456789abcdef"
	epAzureKey    = "azure-ep-acme-endpoint-key-0123456789"
	epAdminTok    = "it-ep-operator-admin-token-0123456789-abcdef"
)

func endpointsYAML(upstream, hash string, permissive bool, ports []string) string {
	egress := ""
	if permissive {
		egress = fmt.Sprintf(`
    egress: {allow_cidrs: [127.0.0.0/8, "::1/128"], allow_http: true, allowed_ports: [%s]}`, strings.Join(ports, ", "))
	}
	return fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 10s, admin_token: "${ADMIN_TOKEN}"}
logging: {level: debug, format: json}
%s
control_plane:
  enabled: true
  poll_interval: 1h
  credentials:
    kms: {backend: local, local: {active: k1, keys: [{id: k1, key: "${KEK}"}]}}
  endpoints:
    enabled: true%s
rate_limits: {auth_failures_per_minute: -1}
routing: {fallback: {retries_per_deployment: 0}}
providers:
  - {id: up, type: openai, base_url: %q, api_key: "${OPERATOR_KEY}"}
models:
  - id: m
    capabilities: [streaming, stream_usage]
    deployments:
      - {provider: up, upstream_model: m-up, pricing: {input: "1", output: "2"}}
tenants:
  - id: cfg
    keys: [{id: ck, hash: %q}]
`, postgresStorage(10_000), egress, upstream, hash)
}

func portOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Port()
}

// lastHeaders returns the headers of the last request of reqs on a path
// that is not the model list.
func lastHeaders(reqs []fakeupstream.Request) http.Header {
	for i := len(reqs) - 1; i >= 0; i-- {
		if !strings.HasSuffix(reqs[i].Path, "/models") {
			return reqs[i].Header
		}
	}
	return nil
}

func TestEndpointsTwoGateways(t *testing.T) {
	s := newSchema(t)
	up := fakeupstream.New(fakeupstream.Options{APIKey: epOperatorKey})
	t.Cleanup(up.Close)
	own := fakeupstream.New(fakeupstream.Options{APIKey: epTenantKey})
	t.Cleanup(own.Close)
	plain := fakeupstream.New(fakeupstream.Options{}) // auth none, api-key
	t.Cleanup(plain.Close)
	ant := fakeanthropic.New(fakeanthropic.Options{APIKey: epAntKey})
	t.Cleanup(ant.Close)
	gem := fakegemini.New(fakegemini.Options{APIKey: epGemKey})
	t.Cleanup(gem.Close)
	ports := []string{portOf(t, own.BaseURL()), portOf(t, plain.BaseURL()), portOf(t, ant.BaseURL()), portOf(t, gem.BaseURL())}

	cfgKey, cfgHash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	opts := harness.RunOptions{Race: raceEnabled, Env: []string{
		"DATABASE_URL=" + s.dsn, "OPERATOR_KEY=" + epOperatorKey, "ADMIN_TOKEN=" + epAdminTok,
		"KEK=" + base64.StdEncoding.EncodeToString([]byte("integration-kek-0123456789abcdef")),
	}}
	a := harness.RunYAML(t, []byte(endpointsYAML(up.BaseURL(), cfgHash, true, ports)), opts)
	b := harness.RunYAML(t, []byte(endpointsYAML(up.BaseURL(), cfgHash, true, ports)), opts)

	surfaces := map[string]string{}
	admin := func(g *harness.Gateway, method, path, bearer, body string) (int, string) {
		t.Helper()
		st, out := call(t, method, g.AdminURL+path, bearer, body)
		surfaces["admin answers"] += out + "\n"
		return st, out
	}
	must := func(g *harness.Gateway, method, path, body string, want int) string {
		t.Helper()
		st, out := admin(g, method, path, epAdminTok, body)
		if st != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, st, out, want)
		}
		return out
	}
	chat := func(g *harness.Gateway, key, model string) (int, string) {
		t.Helper()
		st, out := call(t, http.MethodPost, g.PublicURL+"/v1/chat/completions", key, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
		surfaces["public answers"] += out + "\n"
		return st, out
	}
	var created struct {
		Key string `json:"key"`
	}
	for _, tn := range []string{"acme", "globex"} {
		must(a, http.MethodPost, "/admin/v1/tenants", `{"id":"`+tn+`"}`, http.StatusCreated)
	}
	_ = json.Unmarshal([]byte(must(a, http.MethodPost, "/admin/v1/tenants/acme/keys", `{"id":"ak"}`, http.StatusCreated)), &created)
	acmeKey := created.Key
	_ = json.Unmarshal([]byte(must(a, http.MethodPost, "/admin/v1/tenants/globex/keys", `{"id":"gk"}`, http.StatusCreated)), &created)
	globexKey := created.Key

	// On A: acme's endpoint e1, on its own OpenAI-wire host, serves m at
	// price 0 and a model of its own; its key, verified through it.
	e1 := fmt.Sprintf(`{"id":"e1","wire":"openai","base_url":%q,"models":[
{"serves":"m","upstream_model":"own-m","pricing":{"input":"0","output":"0"}},
{"name":"acme-llama","upstream_model":"own-llama","pricing":{"input":"0.1","output":"0.1"}}]}`, own.BaseURL())
	must(a, http.MethodPost, "/admin/v1/tenants/acme/endpoints?verify=true", e1, http.StatusCreated)
	if out := must(a, http.MethodPost, "/admin/v1/tenants/acme/credentials?verify=true",
		`{"id":"e1key","provider":"endpoint:e1","api_key":"`+epTenantKey+`"}`, http.StatusCreated); !strings.Contains(out, `"verified":true`) {
		t.Fatalf("the endpoint's credential: %s", out)
	}

	// B uses it within a second, for acme only.
	took := until(t, 5*time.Second, "the endpoint on B", func() bool {
		st, _ := chat(b, acmeKey, "m")
		return st == http.StatusOK && lastHeaders(own.Requests()).Get("Authorization") == "Bearer "+epTenantKey
	})
	t.Logf("the endpoint reached B in %s", took)
	if took > time.Second {
		t.Errorf("the endpoint reached B in %s, more than a second", took)
	}
	if st, out := chat(b, acmeKey, "acme-llama"); st != http.StatusOK || !strings.Contains(string(own.Requests()[len(own.Requests())-1].Body), "own-llama") {
		t.Errorf("acme's own model on B: %d %s", st, out)
	}
	n := len(own.Requests())
	if st, _ := chat(b, globexKey, "m"); st != http.StatusOK || lastHeaders(up.Requests()).Get("Authorization") != "Bearer "+epOperatorKey {
		t.Errorf("globex's m on B: %d", st)
	}
	if st, out := chat(b, globexKey, "acme-llama"); st != http.StatusNotFound || !strings.Contains(out, "model_not_found") {
		t.Errorf("globex's acme-llama on B: %d %s", st, out)
	}
	if st, _ := chat(b, cfgKey, "m"); st != http.StatusOK {
		t.Errorf("the config tenant on B: %d", st)
	}
	if len(own.Requests()) != n {
		t.Error("another tenant's request reached acme's endpoint")
	}

	// Failover: acme's endpoint fails; the operator's deployment serves,
	// with the operator's key.
	own.Script(fakeupstream.Behavior{Status: http.StatusInternalServerError})
	if st, out := chat(b, acmeKey, "m"); st != http.StatusOK || lastHeaders(up.Requests()).Get("Authorization") != "Bearer "+epOperatorKey {
		t.Errorf("the failover: %d %s", st, out)
	}
	own.Script(fakeupstream.Behavior{})

	// Auth modes: each endpoint's model reaches its fake with the key in
	// its header, or none.
	type mode struct {
		id, wire, auth, base, key, header, want string
		reqs                                    func() []fakeupstream.Request
	}
	for _, m := range []mode{
		{"azure", "openai", "api-key", plain.BaseURL(), epAzureKey, "Api-Key", epAzureKey, plain.Requests},
		{"vllm", "openai", "none", plain.BaseURL(), "", "Authorization", "", plain.Requests},
		{"claude", "anthropic", "", ant.BaseURL(), epAntKey, "X-Api-Key", epAntKey, ant.Requests},
		{"gem", "gemini", "", gem.BaseURL(), epGemKey, "X-Goog-Api-Key", epGemKey, gem.Requests},
	} {
		must(a, http.MethodPost, "/admin/v1/tenants/acme/endpoints", fmt.Sprintf(`{"id":%q,"wire":%q,"auth":%q,"base_url":%q,
"models":[{"name":"acme-%s","upstream_model":"x-%s","pricing":{"input":"0","output":"0"}}]}`, m.id, m.wire, m.auth, m.base, m.id, m.id), http.StatusCreated)
		if m.key != "" {
			must(a, http.MethodPost, "/admin/v1/tenants/acme/credentials", `{"id":"`+m.id+`key","provider":"endpoint:`+m.id+`","api_key":"`+m.key+`"}`, http.StatusCreated)
		}
		until(t, 5*time.Second, m.id+" on B", func() bool {
			st, _ := chat(b, acmeKey, "acme-"+m.id)
			return st == http.StatusOK
		})
		h := lastHeaders(m.reqs())
		if got := h.Get(m.header); got != m.want {
			t.Errorf("%s: %s is %.12q, want %.12q", m.id, m.header, got, m.want)
		}
		if m.auth == "none" && (h.Get("Api-Key") != "" || h.Get("X-Api-Key") != "") {
			t.Errorf("%s: a key was sent: %v", m.id, h)
		}
	}

	// A replace reaches B: e1's own model is renamed.
	var ep struct {
		Version int64 `json:"version"`
	}
	_ = json.Unmarshal([]byte(must(a, http.MethodGet, "/admin/v1/tenants/acme/endpoints/e1", "", http.StatusOK)), &ep)
	put := strings.Replace(strings.Replace(e1, `"id":"e1",`, "", 1), "acme-llama", "acme-llama-2", 1)
	st, out := call(t, http.MethodPut, a.AdminURL+"/admin/v1/tenants/acme/endpoints/e1", epAdminTok, put)
	if st != http.StatusOK {
		t.Fatalf("replace: %d %s", st, out)
	}
	until(t, 5*time.Second, "the replace on B", func() bool {
		st1, _ := chat(b, acmeKey, "acme-llama-2")
		st2, _ := chat(b, acmeKey, "acme-llama")
		return st1 == http.StatusOK && st2 == http.StatusNotFound
	})
	_ = ep

	// The default egress policy refuses the loopback fakes: a create on C
	// is 400 egress_denied, and C never routes to acme's stored ones.
	c := harness.RunYAML(t, []byte(endpointsYAML(up.BaseURL(), cfgHash, false, nil)), opts)
	if st, out := admin(c, http.MethodPost, "/admin/v1/tenants/acme/endpoints", epAdminTok, strings.Replace(e1, `"e1"`, `"e9"`, 1)); st != http.StatusBadRequest || !strings.Contains(out, "egress_denied") {
		t.Errorf("a loopback endpoint on C: %d %s", st, out)
	}
	n = len(own.Requests())
	if st, out := chat(c, acmeKey, "m"); st != http.StatusOK || lastHeaders(up.Requests()).Get("Authorization") != "Bearer "+epOperatorKey {
		t.Errorf("acme's m on C: %d %s", st, out)
	}
	if st, out := chat(c, acmeKey, "acme-llama-2"); st != http.StatusBadRequest || !strings.Contains(out, "no_eligible_model") {
		t.Errorf("acme's own model on C: %d %s", st, out)
	}
	if len(own.Requests()) != n {
		t.Error("C reached a loopback endpoint")
	}

	// A delete reaches B: acme's m goes to the operator's deployment, its
	// own model is gone, and the credential is shredded.
	must(a, http.MethodDelete, "/admin/v1/tenants/acme/endpoints/e1", "", http.StatusOK)
	until(t, 5*time.Second, "the delete on B", func() bool {
		st, _ := chat(b, acmeKey, "acme-llama-2")
		return st == http.StatusNotFound
	})
	n = len(own.Requests())
	if st, _ := chat(b, acmeKey, "m"); st != http.StatusOK || len(own.Requests()) != n {
		t.Errorf("acme's m after the delete: %d", st)
	}
	var shredded int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM cp_credentials WHERE provider = 'endpoint:e1' AND deleted_at IS NOT NULL AND length(ciphertext) = 0`).Scan(&shredded); err != nil {
		t.Fatal(err)
	}
	if shredded != 1 {
		t.Errorf("%d shredded credentials of e1", shredded)
	}

	// Nothing holds a key; the metrics carry no tenant-chosen string.
	for name, g := range map[string]*harness.Gateway{"A": a, "B": b, "C": c} {
		surfaces[name+" logs"] = strings.Join(g.Logs(), "\n") + g.Stderr()
		_, surfaces[name+" metrics"] = call(t, http.MethodGet, g.AdminURL+"/metrics", "", "")
		for _, bad := range []string{"acme", "~", "e1", "llama"} {
			if strings.Contains(stripHelp(surfaces[name+" metrics"]), bad) {
				t.Errorf("%s's metrics carry %q", name, bad)
			}
		}
		if !strings.Contains(surfaces[name+" metrics"], `provider="tenant_endpoint"`) && name == "B" {
			t.Errorf("B's metrics do not bucket the tenant endpoints")
		}
	}
	for label, text := range surfaces {
		for kname, secret := range map[string]string{"endpoint key": epTenantKey, "anthropic key": epAntKey, "gemini key": epGemKey, "azure key": epAzureKey, "admin token": epAdminTok, "operator key": epOperatorKey} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds the %s", label, kname)
			}
		}
	}
}

// stripHelp drops the # HELP and # TYPE lines of a metrics page.
func stripHelp(page string) string {
	var out []string
	for _, l := range strings.Split(page, "\n") {
		if !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
