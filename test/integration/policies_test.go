//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/test/conformance/harness"
	"switchyard/test/fakeupstream"
)

// policiesYAML is a gateway with the control plane and database policies
// on, two providers serving model m (pa on upstream a, cheaper; pb on
// upstream b) and the configuration's policy gold.
func policiesYAML(upA, upB, hash string) string {
	return fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 10s, admin_token: "${ADMIN_TOKEN}"}
logging: {level: debug, format: json}
%s
control_plane: {enabled: true, poll_interval: 1h, policies: {enabled: true}}
rate_limits: {auth_failures_per_minute: -1}
providers:
  - {id: pa, type: openai, base_url: %q}
  - {id: pb, type: openai, base_url: %q}
models:
  - id: m
    deployments:
      - {provider: pa, upstream_model: m-a, pricing: {input: "1", output: "2"}}
      - {provider: pb, upstream_model: m-b, pricing: {input: "2", output: "4"}}
policies:
  - {id: gold, baseline_model: m}
tenants:
  - id: cfg
    keys: [{id: ck, hash: %q}]
`, postgresStorage(10_000), upA, upB, hash)
}

// chatCalls returns how many chat calls up has received.
func chatCalls(up *fakeupstream.Server) int {
	n := 0
	for _, r := range up.Requests() {
		if r.Path == "/v1/chat/completions" {
			n++
		}
	}
	return n
}

// TestPoliciesTwoGateways: policies stored through gateway A's admin API
// route a tenant's requests on gateway B within the sync (LISTEN/NOTIFY;
// the poll interval is an hour); an update changes routing on B's next
// request after the sync; a delete of a policy in use is refused; a tenant
// token manages its own policies and assigns them to its own keys, and
// gets 403 on operator policies and 404 on another tenant's.
func TestPoliciesTwoGateways(t *testing.T) {
	s := newSchema(t)
	upA := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(upA.Close)
	upB := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(upB.Close)
	_, cfgHash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := []byte(policiesYAML(upA.BaseURL(), upB.BaseURL(), cfgHash))
	opts := harness.RunOptions{Race: raceEnabled, Env: []string{"DATABASE_URL=" + s.dsn, "ADMIN_TOKEN=" + itOperatorTok}}
	a := harness.RunYAML(t, cfg, opts)
	b := harness.RunYAML(t, cfg, opts)
	admin := func(g *harness.Gateway, method, path, bearer, body string, want int) string {
		t.Helper()
		st, out := call(t, method, g.AdminURL+path, bearer, body)
		if st != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, st, out, want)
		}
		return out
	}

	// An operator policy that keeps the tenant off pa, its tenant and key.
	out := admin(a, http.MethodPost, "/admin/v1/policies", itOperatorTok, `{"id":"no-pa","extends":"gold","deny":["m@pa"]}`, http.StatusCreated)
	var pol struct {
		Version int64  `json:"version"`
		Hash    string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(out), &pol); err != nil || pol.Hash == "" {
		t.Fatalf("created %s", out)
	}
	admin(a, http.MethodPost, "/admin/v1/tenants", itOperatorTok, `{"id":"acme","policy":"no-pa"}`, http.StatusCreated)
	var created struct {
		Key   string `json:"key"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(admin(a, http.MethodPost, "/admin/v1/tenants/acme/keys", itOperatorTok, `{"id":"ak"}`, http.StatusCreated)), &created)
	key := created.Key

	routedTo := func(g *harness.Gateway, up *fakeupstream.Server) bool {
		before := chatCalls(up)
		return chatStatus(t, g, key) == http.StatusOK && chatCalls(up) == before+1
	}
	took := until(t, 10*time.Second, "the policy on B", func() bool { return routedTo(b, upB) })
	t.Logf("a policy created on A routed the tenant's request on B after %s", took)
	for range 3 {
		if !routedTo(b, upB) {
			t.Fatal("B routed the tenant to pa, which its policy denies")
		}
	}

	// An update: deny pb instead. B follows after the sync.
	put := fmt.Sprintf(`"v%d"`, pol.Version)
	req, _ := http.NewRequest(http.MethodPut, a.AdminURL+"/admin/v1/policies/no-pa", strings.NewReader(`{"extends":"gold","deny":["m@pb"]}`))
	req.Header.Set("Authorization", "Bearer "+itOperatorTok)
	req.Header.Set("If-Match", put)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update: %d", resp.StatusCode)
	}
	took = until(t, 10*time.Second, "the update on B", func() bool { return routedTo(b, upA) })
	t.Logf("the update routed B's request to pa after %s", took)

	// In use by acme: the delete is refused, naming it.
	if out := admin(a, http.MethodDelete, "/admin/v1/policies/no-pa", itOperatorTok, "", http.StatusConflict); !strings.Contains(out, "policy_in_use") || !strings.Contains(out, "acme") {
		t.Errorf("delete in use: %s", out)
	}

	// A tenant token: its own policies, on its own keys.
	_ = json.Unmarshal([]byte(admin(a, http.MethodPost, "/admin/v1/tenants/acme/admin-tokens", itOperatorTok, `{"id":"acme-ops"}`, http.StatusCreated)), &created)
	tok := created.Token
	admin(a, http.MethodPost, "/admin/v1/policies", tok, `{"id":"mine"}`, http.StatusForbidden)
	admin(a, http.MethodPost, "/admin/v1/tenants/acme/policies", tok, `{"name":"strict","extends":"no-pa","routing_mode":"observe"}`, http.StatusBadRequest)
	admin(a, http.MethodPost, "/admin/v1/tenants/acme/policies", tok, `{"name":"strict","extends":"no-pa","deny":["m@pa"]}`, http.StatusCreated)
	admin(a, http.MethodPatch, "/admin/v1/keys/ak", tok, `{"policy":"~acme.strict"}`, http.StatusOK)
	admin(a, http.MethodPatch, "/admin/v1/tenants/acme", tok, `{"policy":"gold"}`, http.StatusForbidden)
	admin(a, http.MethodGet, "/admin/v1/tenants/cfg/policies", tok, "", http.StatusNotFound)
	// The tenant's policy denies pa and its base denies pb: nothing can
	// serve, on B too, once synced; its own allow cannot loosen the base.
	until(t, 10*time.Second, "the tenant policy on B", func() bool { return chatStatus(t, b, key) == http.StatusBadRequest })
	admin(a, http.MethodPatch, "/admin/v1/keys/ak", tok, `{"policy":null}`, http.StatusOK)
	admin(a, http.MethodDelete, "/admin/v1/tenants/acme/policies/strict", tok, "", http.StatusOK)

	// Nothing tenant-chosen reaches the metrics.
	_, metrics := call(t, http.MethodGet, b.AdminURL+"/metrics", "", "")
	if strings.Contains(metrics, "~acme") || strings.Contains(metrics, "strict") {
		t.Error("B's metrics carry a tenant policy's name")
	}
	if !strings.Contains(strings.Join(a.Logs(), "\n"), `"action":"policy.create"`) {
		t.Error("A logged no audit line for the policy's creation")
	}
}
