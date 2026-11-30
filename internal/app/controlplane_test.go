package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"switchyard/internal/budget"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/usage"
	"switchyard/test/fakeupstream"
)

// The control plane through the app, with its store in memory: the
// directory, the admin API, the auth middleware, rate limits, budgets and
// policies wired as in production. The Postgres store and LISTEN are
// covered by the integration tests (controlplane and test/integration).

// newCPEnv runs the app of yaml with the control plane's store in memory.
// The configuration keeps control_plane.enabled off, since validation
// requires the Postgres ledger for it; the injected store turns the
// control plane on all the same.
func newCPEnv(t *testing.T, yaml func(baseURL string) string, store *controlplane.MemoryStore) *reloadEnv {
	t.Helper()
	restoreDefaultLogger(t)
	up := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(up.Close)
	e := &reloadEnv{t: t, path: filepath.Join(t.TempDir(), "switchyard.yaml"), up: up, logs: newLogBuffer(),
		c: &http.Client{Timeout: 10 * time.Second}}
	e.write(yaml(up.BaseURL()))
	snap, err := config.Load(e.path, config.LoadOptions{LookupEnv: fakeEnv})
	if err != nil {
		t.Fatal(err)
	}
	st := storage{ledger: usage.NewMemoryLedger(), budgets: budget.NewMemoryStore()}
	if store != nil {
		st.cp = controlPlaneStorage{store: store, listener: store}
	}
	a, err := testNewWith(snap, e.logs, st, systemClock)
	if err != nil {
		t.Fatal(err)
	}
	a.reload.load = func() (*config.Snapshot, error) {
		return config.Load(e.path, config.LoadOptions{LookupEnv: fakeEnv})
	}
	e.app, e.run = a, startBuilt(t, a, e.logs)
	return e
}

// parityYAML is the configuration of the enforcement parity cases: three
// models of rising quality and price on one fake upstream, the policies
// the cases name, and, when tenant is set, the tenant acme as YAML
// (tenantYAML holds its settings, keys its key entries).
func parityYAML(baseURL, tenantYAML string, keys []string) string {
	var b strings.Builder
	b.WriteString("version: 1\nserver:\n  listen: 127.0.0.1:0\n  admin_listen: 127.0.0.1:0\n  shutdown_grace: 5s\n")
	b.WriteString("logging: {level: info, format: json}\nproviders:\n")
	b.WriteString("  - {id: up, type: openai, base_url: \"" + baseURL + "\", api_key: \"${OPENAI_API_KEY}\"}\nmodels:\n")
	for _, m := range []struct{ id, quality, in, out string }{
		{"tier-s", "0.60", "0.10", "0.40"}, {"tier-m", "0.75", "0.50", "2.00"}, {"tier-l", "0.95", "3", "15"},
	} {
		fmt.Fprintf(&b, "  - id: %s\n    capabilities: [streaming, stream_usage]\n    quality: {general: %s}\n    deployments:\n", m.id, m.quality)
		fmt.Fprintf(&b, "      - {provider: up, upstream_model: %s-up, pricing: {input: %q, output: %q}}\n", m.id, m.in, m.out)
	}
	b.WriteString(`policies:
  - {id: default, baseline_model: tier-l}
  - {id: strict, baseline_model: tier-l, deny: ["tier-m@*"]}
  - id: tagged
    baseline_model: tier-l
    rules:
      - {name: prod-not-small, match: {key_tags: [prod]}, set: {deny: ["tier-s@*"]}}
tenants:
  - id: other
    keys: []
`)
	if tenantYAML != "" {
		b.WriteString("  - id: acme\n" + tenantYAML + "    keys:\n")
		for _, k := range keys {
			b.WriteString("      - " + k + "\n")
		}
	}
	return b.String()
}

// parityKey is a key of a parity case, as YAML and as the admin API's
// JSON (both without its hash, which the test adds).
type parityKey struct{ id, yaml, json string }

// parityStep is a request of a parity case: key is the index of the key
// it uses, extra holds JSON fields added to the body, header name and
// value pairs.
type parityStep struct {
	key    int
	model  string
	extra  string
	header []string
}

// parityCase is one set of tenant and key settings, written as YAML and
// as admin API JSON, with the requests that exercise them and the codes
// those requests must get (so the case is known to exercise them).
type parityCase struct {
	name       string
	tenantYAML string
	tenantJSON string
	keys       []parityKey
	steps      []parityStep
	wantCodes  []string
	// wantModels are served models the outcomes must include.
	wantModels []string
}

// outcome is what a request got.
type outcome struct {
	Status                       int
	Code, Model, Profile, Reason string
}

// parityRun sends the case's steps with keys (plaintexts, by index).
func parityRun(e *reloadEnv, c parityCase, keys []string) []outcome {
	var out []outcome
	for i, s := range c.steps {
		body := fmt.Sprintf(`{"model":%q,%s"messages":[{"role":"user","content":"request %d"}]}`, s.model, s.extra, i)
		req, _ := http.NewRequest(http.MethodPost, e.run.public+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+keys[s.key])
		req.Header.Set("Content-Type", "application/json")
		for j := 0; j+1 < len(s.header); j += 2 {
			req.Header.Set(s.header[j], s.header[j+1])
		}
		resp, err := e.c.Do(req)
		if err != nil {
			e.t.Fatal(err)
		}
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&env)
		_ = resp.Body.Close()
		h := resp.Header
		out = append(out, outcome{resp.StatusCode, env.Error.Code, h.Get("X-Switchyard-Model"), h.Get("X-Switchyard-Profile"), h.Get("X-Switchyard-Route-Reason")})
	}
	return out
}

// tierL is a request of tier-l small enough for the tiny budgets below:
// about 0.0002 USD admitted, 0.00016 USD charged.
const tierL = `"max_tokens":10,`

// parityCases cover what a tenant and its keys can set: the tenant's
// policy, rate limit and budget; a rule matching key_tags; a key-scope
// budget; a soft-profile downgrade; a key's policy override; and a key's
// rate-limit override next to the tenant's rate limit.
var parityCases = []parityCase{
	{
		name:       "tenant policy, rate limit and budget",
		tenantYAML: "    policy: strict\n    rate_limit: {requests_per_minute: 6, burst: 5}\n    budgets:\n      - {scope: tenant, window: day, limit_usd: \"0.0005\"}\n",
		tenantJSON: `{"id":"acme","policy":"strict","rate_limit":{"requests_per_minute":6,"burst":5},"budgets":[{"scope":"tenant","window":"day","limit_usd":"0.0005"}]}`,
		keys:       []parityKey{{"k1", "", ""}},
		steps: []parityStep{{0, "tier-m", tierL, nil}, {0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil},
			{0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil}},
		wantCodes: []string{"", "no_eligible_model", "budget_exceeded", "rate_limit_exceeded"},
	},
	{
		name:       "a rule matching key_tags",
		tenantYAML: "    policy: tagged\n",
		tenantJSON: `{"id":"acme","policy":"tagged"}`,
		keys:       []parityKey{{"k1", ", tags: [prod]", `,"tags":["prod"]`}, {"k2", ", tags: [dev]", `,"tags":["dev"]`}},
		steps:      []parityStep{{0, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}, {0, "tier-m", tierL, nil}},
		wantCodes:  []string{"", "no_eligible_model"},
		wantModels: []string{"tier-s", "tier-m"},
	},
	{
		name:       "a key-scope budget",
		tenantYAML: "    budgets:\n      - {scope: key, window: day, limit_usd: \"0.0005\"}\n",
		tenantJSON: `{"id":"acme","budgets":[{"scope":"key","window":"day","limit_usd":"0.0005"}]}`,
		keys:       []parityKey{{"k1", "", ""}, {"k2", "", ""}},
		steps: []parityStep{{0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil}, {0, "tier-l", tierL, nil},
			{1, "tier-l", tierL, nil}, {1, "tier-l", tierL, nil}, {1, "tier-l", tierL, nil}},
		wantCodes: []string{"", "budget_exceeded"},
	},
	{
		name:       "a soft-profile downgrade",
		tenantYAML: "    budgets:\n      - {scope: tenant, window: day, limit_usd: \"1\", soft_at: 0.5, soft_profile: cheap}\n",
		tenantJSON: `{"id":"acme","budgets":[{"scope":"tenant","window":"day","limit_usd":"1","soft_at":0.5,"soft_profile":"cheap"}]}`,
		keys:       []parityKey{{"k1", "", ""}},
		// d = 0.6: balanced needs tier-m, cheap takes tier-s; the second
		// request's admission (40,000 output tokens of tier-l, 0.6 USD)
		// crosses the soft threshold.
		steps: []parityStep{{0, "auto", "", []string{"X-Switchyard-Difficulty", "0.6"}}, {0, "tier-l", `"max_tokens":40000,`, nil},
			{0, "auto", "", []string{"X-Switchyard-Difficulty", "0.6"}}},
		wantCodes:  []string{""},
		wantModels: []string{"tier-m", "tier-s"},
	},
	{
		name:       "a key policy override",
		tenantYAML: "",
		tenantJSON: `{"id":"acme"}`,
		keys:       []parityKey{{"k1", ", policy: strict", `,"policy":"strict"`}, {"k2", "", ""}},
		steps:      []parityStep{{0, "tier-m", tierL, nil}, {1, "tier-m", tierL, nil}},
		wantCodes:  []string{"", "no_eligible_model"},
	},
	{
		name:       "a tenant rate limit and a key rate-limit override",
		tenantYAML: "    rate_limit: {requests_per_minute: 6, burst: 3}\n",
		tenantJSON: `{"id":"acme","rate_limit":{"requests_per_minute":6,"burst":3}}`,
		keys:       []parityKey{{"k1", ", rate_limit: {requests_per_minute: 6, burst: 1}", `,"rate_limit":{"requests_per_minute":6,"burst":1}`}, {"k2", "", ""}},
		steps: []parityStep{{0, "tier-s", tierL, nil}, {0, "tier-s", tierL, nil}, {0, "tier-s", tierL, nil}, {0, "tier-s", tierL, nil},
			{1, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}, {1, "tier-s", tierL, nil}},
		wantCodes: []string{"", "rate_limit_exceeded"},
	},
}

// usageByKey returns acme's requests and errors by key in e's ledger.
func usageByKey(t *testing.T, e *reloadEnv) []string {
	t.Helper()
	rep, err := e.app.ledger.Report(t.Context(), usage.Query{Tenant: "acme", From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour),
		GroupBy: []string{usage.GroupByKey}})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, g := range rep.Groups {
		out = append(out, fmt.Sprintf("%s:%d/%d", g.Key[usage.GroupByKey], g.Totals.Requests, g.Totals.Errors))
	}
	slices.Sort(out)
	return out
}

// TestEnforcementSameFromBothSources: every parity case gives the same
// outcome for every request (status, error code, served model, profile
// and route reason), and the same usage attribution, whether the tenant
// and its keys come from the configuration file or from the control
// plane's database, through the admin API.
func TestEnforcementSameFromBothSources(t *testing.T) {
	for _, c := range parityCases {
		t.Run(c.name, func(t *testing.T) {
			var plain, yamlKeys []string
			var hashes []string
			for _, k := range c.keys {
				key, hash := genKey(t)
				plain, hashes = append(plain, key), append(hashes, hash)
				yamlKeys = append(yamlKeys, "{id: "+k.id+", hash: "+hash+k.yaml+"}")
			}
			tenantYAML := c.tenantYAML
			if tenantYAML == "" {
				tenantYAML = "    policy: default\n"
			}
			fromConfig := newCPEnv(t, func(u string) string { return parityYAML(u, tenantYAML, yamlKeys) }, nil)
			want := parityRun(fromConfig, c, plain)

			fromDB := newCPEnv(t, func(u string) string { return parityYAML(u, "", nil) }, controlplane.NewMemoryStore(nil))
			if s, b := fromDB.do(http.MethodPost, fromDB.run.admin+"/admin/v1/tenants", "", c.tenantJSON); s != http.StatusCreated {
				t.Fatalf("create the tenant: %d %s", s, b)
			}
			for i, k := range c.keys {
				body := `{"id":"` + k.id + `","hash":"` + hashes[i] + `"` + k.json + `}`
				if s, b := fromDB.do(http.MethodPost, fromDB.run.admin+"/admin/v1/tenants/acme/keys", "", body); s != http.StatusCreated {
					t.Fatalf("create key %s: %d %s", k.id, s, b)
				}
			}
			got := parityRun(fromDB, c, plain)

			t.Logf("outcomes: %+v", want)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("from the database: %+v\nfrom the config:   %+v", got, want)
			}
			codes, models := map[string]bool{}, map[string]bool{}
			for _, o := range want {
				codes[o.Code], models[o.Model] = true, true
			}
			for _, code := range c.wantCodes {
				if !codes[code] {
					t.Errorf("no request got %q; the case does not exercise its settings: %+v", code, want)
				}
			}
			for _, m := range c.wantModels {
				if !models[m] {
					t.Errorf("no request was served by %s: %+v", m, want)
				}
			}
			if a, b := usageByKey(t, fromConfig), usageByKey(t, fromDB); !slices.Equal(a, b) {
				t.Errorf("usage by key from the config %v, from the database %v", a, b)
			}
		})
	}
}

// TestControlPlaneThroughApp: a key created through the admin API
// authenticates on the public API at once, a revocation refuses it at
// once, the configuration's keys keep working, and /readyz reports the
// control plane loaded.
func TestControlPlaneThroughApp(t *testing.T) {
	cfgKey, cfgHash := genKey(t)
	store := controlplane.NewMemoryStore(nil)
	e := newCPEnv(t, func(u string) string { return reloadYAML(u, []string{"m1"}, []string{cfgHash}, "") }, store)

	if s, b := e.chat(cfgKey, "m1", false); s != http.StatusOK {
		t.Fatalf("the config key: %d %s", s, b)
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/readyz", "", ""); s != http.StatusOK {
		t.Errorf("/readyz: %d %s", s, b)
	}
	if s, b := e.do(http.MethodPost, e.run.admin+"/admin/v1/tenants", "", `{"id":"newco"}`); s != http.StatusCreated {
		t.Fatalf("create the tenant: %d %s", s, b)
	}
	s, b := e.do(http.MethodPost, e.run.admin+"/admin/v1/tenants/newco/keys", "", `{"id":"nk"}`)
	if s != http.StatusCreated {
		t.Fatalf("create the key: %d %s", s, b)
	}
	var created struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(b), &created); err != nil || created.Key == "" {
		t.Fatalf("created %s", b)
	}
	if s, b := e.chat(created.Key, "m1", false); s != http.StatusOK {
		t.Fatalf("the new key right after its creation: %d %s", s, b)
	}
	if s, b := e.do(http.MethodDelete, e.run.admin+"/admin/v1/keys/nk", "", ""); s != http.StatusOK {
		t.Fatalf("revoke: %d %s", s, b)
	}
	if s, _ := e.chat(created.Key, "m1", false); s != http.StatusUnauthorized {
		t.Errorf("the revoked key right after its revocation: %d, want 401", s)
	}
	if s, b := e.chat(cfgKey, "m1", false); s != http.StatusOK {
		t.Errorf("the config key with the control plane on: %d %s", s, b)
	}
	if strings.Contains(e.logs.String(), created.Key) {
		t.Error("the logs contain the plaintext key")
	}
	for _, want := range []string{
		`switchyard_control_plane_principals{kind="keys",source="config"} 1`,
		`switchyard_control_plane_principals{kind="tenants",source="database"} 1`,
		`switchyard_control_plane_syncs_total{result="ok",trigger="start"} 1`,
	} {
		if _, m := e.do(http.MethodGet, e.run.admin+"/metrics", "", ""); !strings.Contains(m, want) {
			t.Errorf("/metrics has no %s", want)
		}
	}
}

// TestControlPlaneReloadCollision: a reload that adds a tenant the
// database already has keeps the configuration's, skips the database's
// with its keys, and counts and logs the skip; the database's keys of
// other tenants are untouched.
func TestControlPlaneReloadCollision(t *testing.T) {
	_, cfgHash := genKey(t)
	newKey, newHash := genKey(t)
	store := controlplane.NewMemoryStore(nil)
	base := func(u string) string { return reloadYAML(u, []string{"m1"}, []string{cfgHash}, "") }
	e := newCPEnv(t, base, store)
	for _, c := range []struct{ path, body string }{
		{"/admin/v1/tenants", `{"id":"newco"}`},
		{"/admin/v1/tenants/newco/keys", `{"id":"nk","hash":"` + newHash + `"}`},
	} {
		if s, b := e.do(http.MethodPost, e.run.admin+c.path, "", c.body); s != http.StatusCreated {
			t.Fatalf("%s: %d %s", c.path, s, b)
		}
	}
	if s, _ := e.chat(newKey, "m1", false); s != http.StatusOK {
		t.Fatalf("the database key before the reload: %d", s)
	}
	// The configuration now defines newco too (with no keys).
	e.write(base(e.up.BaseURL()) + "  - id: newco\n    keys: []\n")
	if s, r := e.reload(""); s != http.StatusOK {
		t.Fatalf("reload: %d %+v", s, r)
	}
	if s, _ := e.chat(newKey, "m1", false); s != http.StatusUnauthorized {
		t.Errorf("the skipped tenant's key: %d, want 401", s)
	}
	if _, m := e.do(http.MethodGet, e.run.admin+"/metrics", "", ""); !strings.Contains(m, `switchyard_control_plane_skipped_total{reason="id_collision"} 1`) {
		t.Error("the skip is not counted")
	}
	if !strings.Contains(e.logs.String(), "a database tenant is skipped") {
		t.Error("the skip is not logged")
	}
	var tn struct {
		Data []struct {
			ID, Source, Skipped string
		} `json:"data"`
	}
	_, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants", "", "")
	if err := json.Unmarshal([]byte(b), &tn); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(tn.Data); got != "[{newco config } {newco database id_collision} {test config }]" {
		t.Errorf("listing %s", got)
	}
	// The colliding id addresses the configuration's tenant, for reads
	// and writes alike; the skipped database row is addressed with
	// ?source=database.
	if s, _ := e.do(http.MethodPost, e.run.admin+"/admin/v1/tenants", "", `{"id":"newco"}`); s != http.StatusConflict {
		t.Errorf("create a colliding tenant: %d, want 409", s)
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants/newco", "", ""); s != http.StatusOK || !strings.Contains(b, `"source":"config"`) {
		t.Errorf("GET the colliding id: %d %s, want the config tenant", s, b)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPatch, "/admin/v1/tenants/newco", `{"policy":null}`},
		{http.MethodDelete, "/admin/v1/tenants/newco", ""},
		{http.MethodPost, "/admin/v1/tenants/newco/keys", `{}`},
	} {
		if s, b := e.do(c.method, e.run.admin+c.path, "", c.body); s != http.StatusConflict || !strings.Contains(b, "read_only_source") {
			t.Errorf("%s %s: %d %s, want 409 read_only_source", c.method, c.path, s, b)
		}
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants/newco?source=database", "", ""); s != http.StatusOK ||
		!strings.Contains(b, `"source":"database"`) || !strings.Contains(b, `"skipped":"id_collision"`) {
		t.Errorf("GET ?source=database: %d %s", s, b)
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants/newco/keys", "", ""); s != http.StatusOK || !strings.Contains(b, `"skipped":"id_collision"`) {
		t.Errorf("the skipped tenant's key is not marked skipped: %d %s", s, b)
	}
	if s, b := e.do(http.MethodGet, e.run.admin+"/admin/v1/tenants/newco?source=nope", "", ""); s != http.StatusBadRequest || !strings.Contains(b, "invalid_source") {
		t.Errorf("?source=nope: %d %s", s, b)
	}
	if s, b := e.do(http.MethodDelete, e.run.admin+"/admin/v1/tenants/newco?source=database", "", ""); s != http.StatusOK || !strings.Contains(b, `"deleted_at":"`) {
		t.Errorf("delete the skipped database tenant: %d %s", s, b)
	}
}

// TestAdminRefusesCrossSiteThroughApp (H1, the review's probe): through
// the real admin listener without an admin token, a browser page's
// cross-site "simple" POST cannot mint a gateway key, reload or purge;
// a curl-like request still works.
func TestAdminRefusesCrossSiteThroughApp(t *testing.T) {
	_, cfgHash := genKey(t)
	store := controlplane.NewMemoryStore(nil)
	e := newCPEnv(t, func(u string) string { return reloadYAML(u, []string{"m1"}, []string{cfgHash}, "") }, store)
	send := func(path, body string, header ...string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, e.run.admin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := e.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var env struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&env)
		return resp.StatusCode, env.Error.Code
	}
	if s, _ := send("/admin/v1/tenants", `{"id":"acme"}`, "Content-Type", "application/json"); s != http.StatusCreated {
		t.Fatalf("curl-like create: %d", s)
	}
	attackerKey, attackerHash := genKey(t)
	browser := []string{"Content-Type", "text/plain;charset=UTF-8", "Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"}
	for _, c := range []struct{ path, body string }{
		{"/admin/v1/tenants/acme/keys", `{"hash":"` + attackerHash + `"}`},
		{"/admin/v1/tenants", `{"id":"evil"}`},
		{"/admin/v1/reload", ""},
		{"/admin/v1/cache/purge", `{"tenant":"acme"}`},
	} {
		if s, code := send(c.path, c.body, browser...); s != http.StatusForbidden || code != "cross_site_request" {
			t.Errorf("cross-site POST %s: %d %s, want 403 cross_site_request", c.path, s, code)
		}
	}
	// Without Origin, a text/plain body is refused too (415).
	if s, code := send("/admin/v1/tenants/acme/keys", `{"hash":"`+attackerHash+`"}`, "Content-Type", "text/plain"); s != http.StatusUnsupportedMediaType || code != "unsupported_media_type" {
		t.Errorf("text/plain without Origin: %d %s, want 415", s, code)
	}
	if s, _ := e.chat(attackerKey, "m1", false); s != http.StatusUnauthorized {
		t.Errorf("the attacker's key: %d, want 401", s)
	}
	if !strings.Contains(e.logs.String(), `"action":"admin.request","result":"rejected"`) {
		t.Error("no audit line for the refusals")
	}
	// Rotate and reload need no body, and no content type.
	if s, _ := send("/admin/v1/reload", ""); s != http.StatusOK {
		t.Errorf("curl-like reload: %d", s)
	}
}
