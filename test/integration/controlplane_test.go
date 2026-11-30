//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/test/conformance/harness"
	"switchyard/test/fakeupstream"
)

// controlPlaneYAML is a gateway with the control plane on, its ledger and
// control plane in the Postgres schema at $DATABASE_URL, and the config
// tenant cfg with the key hash.
func controlPlaneYAML(upstream, hash string) string {
	return fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 10s}
logging: {level: debug, format: json}
%s
control_plane: {enabled: true, poll_interval: 1h}
# Polling B with a key not there yet counts as failed authentications;
# the limit would turn a slow propagation into 429s for every key.
rate_limits: {auth_failures_per_minute: -1}
providers:
  - {id: up, type: openai, base_url: %q}
models:
  - id: m
    deployments:
      - {provider: up, upstream_model: m-up, pricing: {input: "1", output: "2"}}
tenants:
  - id: cfg
    keys: [{id: ck, hash: %q}]
`, postgresStorage(10_000), upstream, hash)
}

// call sends a request and returns its status and body.
func call(t *testing.T, method, url, bearer, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// chatStatus sends a chat completion with key to g.
func chatStatus(t *testing.T, g *harness.Gateway, key string) int {
	t.Helper()
	s, _ := call(t, http.MethodPost, g.PublicURL+"/v1/chat/completions", key, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	return s
}

// until polls cond every 5ms until it holds, and returns how long that
// took, or fails the test after limit.
func until(t *testing.T, limit time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > limit {
			t.Fatalf("%s: not within %s", what, limit)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(start)
}

// TestControlPlaneTwoGateways: two gateway binaries on one Postgres. A key
// created through A's admin API authenticates on B, and once revoked
// through A it is refused on B, each within a second (LISTEN/NOTIFY; the
// poll interval is an hour). The plaintext key is in the create answer
// only: not in the database, either gateway's logs, a listing or the
// metrics. The configuration's key works on both throughout.
func TestControlPlaneTwoGateways(t *testing.T) {
	s := newSchema(t)
	up := fakeupstream.New(fakeupstream.Options{DisableRecording: true})
	t.Cleanup(up.Close)
	cfgKey, cfgHash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := []byte(controlPlaneYAML(up.BaseURL(), cfgHash))
	opts := harness.RunOptions{Race: raceEnabled, Env: []string{"DATABASE_URL=" + s.dsn}}
	a := harness.RunYAML(t, cfg, opts)
	b := harness.RunYAML(t, cfg, opts)
	for _, g := range []*harness.Gateway{a, b} {
		if st := chatStatus(t, g, cfgKey); st != http.StatusOK {
			t.Fatalf("the config key: %d", st)
		}
		if st, body := call(t, http.MethodGet, g.AdminURL+"/readyz", "", ""); st != http.StatusOK {
			t.Fatalf("/readyz: %d %s", st, body)
		}
	}

	if st, body := call(t, http.MethodPost, a.AdminURL+"/admin/v1/tenants", "", `{"id":"acme","rate_limit":{"requests_per_minute":600}}`); st != http.StatusCreated {
		t.Fatalf("create the tenant: %d %s", st, body)
	}
	type createdKey struct {
		Key  string `json:"key"`
		Hint string `json:"hint"`
	}
	var keys []createdKey
	// The bounds are wall-clock: up to five rounds, the first passing
	// round counts.
	for n := 1; ; n++ {
		id := fmt.Sprintf("k%d", n)
		st, body := call(t, http.MethodPost, a.AdminURL+"/admin/v1/tenants/acme/keys", "", `{"id":"`+id+`","tags":["prod"]}`)
		if st != http.StatusCreated {
			t.Fatalf("create the key: %d %s", st, body)
		}
		var created createdKey
		if err := json.Unmarshal([]byte(body), &created); err != nil || created.Key == "" {
			t.Fatalf("created %s", body)
		}
		keys = append(keys, created)
		key := created.Key
		if got := chatStatus(t, a, key); got != http.StatusOK {
			t.Fatalf("the new key on A right after its creation: %d", got)
		}
		create := until(t, 10*time.Second, "the new key on B", func() bool { return chatStatus(t, b, key) == http.StatusOK })
		if st, body := call(t, http.MethodDelete, a.AdminURL+"/admin/v1/keys/"+id, "", ""); st != http.StatusOK {
			t.Fatalf("revoke: %d %s", st, body)
		}
		if got := chatStatus(t, a, key); got != http.StatusUnauthorized {
			t.Errorf("the revoked key on A right after its revocation: %d", got)
		}
		revoke := until(t, 10*time.Second, "the revocation on B", func() bool { return chatStatus(t, b, key) == http.StatusUnauthorized })
		t.Logf("round %d: a key created on A authenticated on B after %s; revoked on A, refused on B after %s (bound 1s)", n, create, revoke)
		if create <= time.Second && revoke <= time.Second {
			break
		}
		if n == 5 {
			t.Fatal("propagation over 1s in five rounds")
		}
	}
	if got := chatStatus(t, b, cfgKey); got != http.StatusOK {
		t.Errorf("the config key on B: %d", got)
	}

	// The plaintext appears nowhere else.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var rows string
	if err := s.pool.QueryRow(ctx, "SELECT string_agg(row_to_json(k)::text, ',') FROM cp_keys k").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if !strings.Contains(rows, auth.HashKey(k.Key)) || !strings.Contains(rows, `"hint":"`+k.Hint+`"`) {
			t.Errorf("the key's row lacks its hash or hint: %s", rows)
		}
	}
	surfaces := map[string]string{"cp_keys": rows}
	for name, g := range map[string]*harness.Gateway{"A": a, "B": b} {
		surfaces[name+" logs"] = strings.Join(g.Logs(), "\n") + g.Stderr()
		_, surfaces[name+" metrics"] = call(t, http.MethodGet, g.AdminURL+"/metrics", "", "")
		_, surfaces[name+" listing"] = call(t, http.MethodGet, g.AdminURL+"/admin/v1/tenants/acme/keys?include_revoked=true", "", "")
		_, surfaces[name+" key"] = call(t, http.MethodGet, g.AdminURL+"/admin/v1/keys/k1", "", "")
	}
	for name, text := range surfaces {
		for _, k := range keys {
			if strings.Contains(text, k.Key) || strings.Contains(text, k.Key[3:24]) {
				t.Errorf("%s contains a plaintext key", name)
			}
		}
	}
	if !strings.Contains(strings.Join(a.Logs(), "\n"), `"action":"key.create"`) {
		t.Error("A logged no audit line for the key's creation")
	}
	for _, want := range []string{"switchyard_control_plane_version ", `switchyard_control_plane_syncs_total{result="ok",trigger="notify"}`} {
		if !strings.Contains(surfaces["B metrics"], want) {
			t.Errorf("B's metrics lack %s", want)
		}
	}
}
