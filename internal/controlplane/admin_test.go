package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"switchyard/internal/config"
	"switchyard/internal/reqctx"
	"switchyard/internal/server"
)

// adminEnv is the admin API over a MemoryStore, with a replica that syncs
// from it, as the app wires them.
type adminEnv struct {
	t     *testing.T
	store *MemoryStore
	rep   *replica
	cfg   *config.Config
	mux   *http.ServeMux
	reg   *prometheus.Registry
	// logs holds every line the handlers logged, audit lines included.
	logsMu sync.Mutex
	logs   bytes.Buffer
	// cfgKey is the plaintext of the configuration's key ck.
	cfgKey string
	clock  *fixedClock
}

// newAdminEnv returns the admin API; with disabled, the control plane is
// off (no store).
func newAdminEnv(t *testing.T, disabled bool) *adminEnv {
	t.Helper()
	return newAdminEnvWith(t, disabled, nil)
}

// newAdminEnvWith is newAdminEnv with the options edited by edit. A
// request's X-Test-Actor header, "tenant/token", makes it act as that
// tenant's admin token, as server.HandleAdminTenant would.
func newAdminEnvWith(t *testing.T, disabled bool, edit func(*AdminOptions)) *adminEnv {
	t.Helper()
	clk := newClock(time.Now())
	e := &adminEnv{t: t, store: NewMemoryStore(clk.now), mux: http.NewServeMux(), reg: prometheus.NewRegistry(), clock: clk}
	var hc string
	e.cfgKey, hc = genKey(t)
	e.cfg = testConfig(config.Tenant{ID: "cfg", Policy: "gold", RateLimit: config.RateLimit{RequestsPerMinute: 60, Burst: 10},
		Keys: []config.APIKey{{ID: "ck", Hash: hc, Tags: []string{"ops"}}}})
	e.cfg.Tenants = append(e.cfg.Tenants, config.Tenant{ID: "zeta"})
	// As the app does: writes resolve ids against the configuration in
	// force (a test may change e.cfg).
	e.store.SetConfigPolicies(func(id string) bool { return configPolicy(e.cfg, id) != nil })
	o := AdminOptions{Config: func() *config.Config { return e.cfg }, Now: e.clock.now}
	if !disabled {
		e.rep = newReplica(t, e.store, e.store, time.Hour)
		e.rep.mu.Lock()
		e.rep.cfg.Config, e.rep.cfg.Now = e.cfg, clk.now
		e.rep.h.Store(Build(e.rep.cfg))
		e.rep.mu.Unlock()
		if err := e.reg.Register(e.rep.m.syncs); err != nil {
			t.Fatal(err)
		}
		o.Store, o.Syncer, o.Directory = e.store, e.rep.s, e.rep.h.Load
	}
	if edit != nil {
		edit(&o)
	}
	log := slog.New(slog.NewJSONHandler(lockedWriter{&e.logsMu, &e.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, r := range NewAdmin(o).Routes() {
		h := r.Handler
		e.mux.Handle(r.Pattern, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := reqctx.WithLogger(req.Context(), log)
			if a := req.Header.Get("X-Test-Actor"); a != "" {
				tenant, tok, _ := strings.Cut(a, "/")
				ctx = server.WithActor(ctx, server.AdminActor{TenantID: tenant, TokenID: tok})
			}
			h.ServeHTTP(w, req.WithContext(ctx))
		}))
	}
	return e
}

// answer is a response.
type answer struct {
	status int
	header http.Header
	body   string
}

// json decodes the body into v.
func (a answer) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(a.body), v); err != nil {
		t.Fatalf("decode %s: %v", a.body, err)
	}
}

// errCode returns the error envelope's code and param.
func (a answer) errCode(t *testing.T) (code, param string) {
	t.Helper()
	var env struct {
		Error struct {
			Type    string  `json:"type"`
			Code    *string `json:"code"`
			Param   *string `json:"param"`
			Message string  `json:"message"`
		} `json:"error"`
	}
	a.json(t, &env)
	if env.Error.Code == nil || env.Error.Message == "" || env.Error.Type == "" {
		t.Fatalf("not an error envelope: %s", a.body)
	}
	if env.Error.Param != nil {
		param = *env.Error.Param
	}
	return *env.Error.Code, param
}

// do sends a request; headers are name, value pairs.
func (e *adminEnv) do(method, path, body string, headers ...string) answer {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "192.0.2.7:1234"
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return answer{status: w.Code, header: w.Header(), body: w.Body.String()}
}

// expect fails unless a has status, and, for an error, code (and param
// when given).
func (e *adminEnv) expect(what string, a answer, status int, codeParam ...string) {
	e.t.Helper()
	if a.status != status {
		e.t.Fatalf("%s: status %d %s, want %d", what, a.status, a.body, status)
	}
	if len(codeParam) == 0 {
		return
	}
	code, param := a.errCode(e.t)
	if code != codeParam[0] || len(codeParam) > 1 && param != codeParam[1] {
		e.t.Errorf("%s: code %q param %q, want %v (%s)", what, code, param, codeParam, a.body)
	}
}

func (e *adminEnv) logText() string {
	e.logsMu.Lock()
	defer e.logsMu.Unlock()
	return e.logs.String()
}

// audits returns the audit lines logged, decoded.
func (e *adminEnv) audits() []map[string]any {
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(e.logText()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "audit" {
			out = append(out, m)
		}
	}
	return out
}

// lastAudit returns the last audit line.
func (e *adminEnv) lastAudit() map[string]any {
	e.t.Helper()
	a := e.audits()
	if len(a) == 0 {
		e.t.Fatal("no audit line")
	}
	return a[len(a)-1]
}

// checkAudit fails unless the last audit line has the action, result and
// attributes.
func (e *adminEnv) checkAudit(action, result string, attrs ...string) {
	e.t.Helper()
	a := e.lastAudit()
	if a["action"] != action || a["result"] != result || a["remote_ip"] != "192.0.2.7" {
		e.t.Errorf("audit %v, want action %s result %s", a, action, result)
	}
	for i := 0; i+1 < len(attrs); i += 2 {
		if fmt.Sprint(a[attrs[i]]) != attrs[i+1] {
			e.t.Errorf("audit %s = %v, want %s (%v)", attrs[i], a[attrs[i]], attrs[i+1], a)
		}
	}
}

func TestAdminTenantLifecycle(t *testing.T) {
	e := newAdminEnv(t, false)
	// Create, with defaults applied and every field echoed.
	a := e.do("POST", "/admin/v1/tenants", `{"id":"acme","policy":"gold","rate_limit":{"requests_per_minute":600},
"budgets":[{"scope":"tenant","window":"month","limit_usd":"100","soft_at":0.8,"soft_profile":"cheap"}]}`)
	e.expect("create", a, http.StatusCreated)
	var tn tenantObject
	a.json(t, &tn)
	if tn.ID != "acme" || tn.Source != "database" || tn.Policy != "gold" || *tn.RateLimit.Burst != 100 ||
		len(tn.Budgets) != 1 || tn.Budgets[0].OnExhausted != "block" || tn.Budgets[0].LimitUSD != "100" || tn.Version == 0 || tn.CreatedAt == nil {
		t.Errorf("created %+v", tn)
	}
	if a.header.Get("ETag") != etag(tn.Version) || a.header.Get("Location") != "/admin/v1/tenants/acme" {
		t.Errorf("headers %v", a.header)
	}
	e.checkAudit(auditTenantCreate, "ok", "tenant", "acme")

	get := e.do("GET", "/admin/v1/tenants/acme", "")
	e.expect("get", get, http.StatusOK)
	if get.header.Get("ETag") != etag(tn.Version) {
		t.Errorf("get ETag %q", get.header.Get("ETag"))
	}
	cfgGet := e.do("GET", "/admin/v1/tenants/cfg", "")
	e.expect("get config tenant", cfgGet, http.StatusOK)
	var ct tenantObject
	cfgGet.json(t, &ct)
	if ct.Source != "config" || ct.Policy != "gold" || ct.Version != 0 || cfgGet.header.Get("ETag") != "" {
		t.Errorf("config tenant %+v %v", ct, cfgGet.header)
	}

	// A generated id.
	gen := e.do("POST", "/admin/v1/tenants", `{}`)
	e.expect("create with no id", gen, http.StatusCreated)
	var g tenantObject
	gen.json(t, &g)
	if !strings.HasPrefix(g.ID, "t_") || !config.ValidID(g.ID) || len(g.ID) != 22 {
		t.Errorf("generated id %q", g.ID)
	}

	// Patch: merge semantics, If-Match.
	stale := etag(tn.Version)
	p := e.do("PATCH", "/admin/v1/tenants/acme", `{"rate_limit":{"requests_per_minute":60,"burst":0},"policy":null}`, "If-Match", stale)
	e.expect("patch", p, http.StatusOK)
	var pt tenantObject
	p.json(t, &pt)
	if pt.Policy != "" || *pt.RateLimit.Burst != 0 || pt.RateLimit.RequestsPerMinute != 60 || len(pt.Budgets) != 1 || pt.Version <= tn.Version {
		t.Errorf("patched %+v", pt)
	}
	e.checkAudit(auditTenantUpdate, "ok", "tenant", "acme")
	e.expect("patch with a stale If-Match", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"gold"}`, "If-Match", stale),
		http.StatusPreconditionFailed, codePrecondition)
	e.checkAudit(auditTenantUpdate, "rejected", "reason", codePrecondition)
	e.expect("malformed If-Match", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"gold"}`, "If-Match", "v3"),
		http.StatusPreconditionFailed, codePrecondition)
	e.expect("If-Match *", e.do("PATCH", "/admin/v1/tenants/acme", `{"budgets":null}`, "If-Match", "*"), http.StatusOK)
	e.expect("immutable id", e.do("PATCH", "/admin/v1/tenants/acme", `{"id":"x"}`), http.StatusBadRequest, codeImmutable, "id")
	e.expect("unknown field", e.do("PATCH", "/admin/v1/tenants/acme", `{"color":"red"}`), http.StatusBadRequest, codeInvalidBody, "color")
	e.expect("wrong type", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":7}`), http.StatusBadRequest, codeInvalidBody, "policy")
	e.expect("unknown policy", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"silver"}`), http.StatusBadRequest, codeInvalidValue, "policy")
	e.expect("patch an unknown tenant", e.do("PATCH", "/admin/v1/tenants/nope", `{"policy":"gold"}`), http.StatusNotFound, codeTenantMissing)

	// Delete revokes the keys.
	created := e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"ak"}`)
	e.expect("create a key", created, http.StatusCreated)
	var ck createdKey
	created.json(t, &ck)
	if !authenticates(e.rep.h, ck.Key) {
		t.Fatal("the new key does not authenticate on the writer's replica")
	}
	cur := e.do("GET", "/admin/v1/tenants/acme", "")
	del := e.do("DELETE", "/admin/v1/tenants/acme", "", "If-Match", cur.header.Get("ETag"))
	e.expect("delete", del, http.StatusOK)
	var dt tenantObject
	del.json(t, &dt)
	if dt.DeletedAt == nil {
		t.Errorf("deleted %+v", dt)
	}
	e.checkAudit(auditTenantDelete, "ok", "tenant", "acme")
	if authenticates(e.rep.h, ck.Key) {
		t.Error("a deleted tenant's key still authenticates")
	}
	k := e.do("GET", "/admin/v1/keys/ak", "")
	var ko keyObject
	k.json(t, &ko)
	if ko.Status != statusRevoked || ko.RevokedAt == nil {
		t.Errorf("the tenant's key after the deletion: %+v", ko)
	}
	e.expect("delete again", e.do("DELETE", "/admin/v1/tenants/acme", ""), http.StatusOK)
	e.expect("patch a deleted tenant", e.do("PATCH", "/admin/v1/tenants/acme", `{"policy":"gold"}`), http.StatusConflict, codeDeleted)
	e.expect("a key for a deleted tenant", e.do("POST", "/admin/v1/tenants/acme/keys", `{}`), http.StatusConflict, codeDeleted)
	e.expect("create it again", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusConflict, codeIDConflict, "id")
}

func TestAdminTenantValidation(t *testing.T) {
	e := newAdminEnv(t, false)
	for _, c := range []struct {
		name, body string
		status     int
		code       string
		param      string
	}{
		{"not json", `nope`, 400, codeInvalidBody, ""},
		{"two objects", `{} {}`, 400, codeInvalidBody, ""},
		{"unknown field", `{"name":"x"}`, 400, codeInvalidBody, ""},
		{"bad id", `{"id":"Acme!"}`, 400, codeInvalidValue, "id"},
		{"unknown policy", `{"id":"a","policy":"silver"}`, 400, codeInvalidValue, "policy"},
		{"budget limit not a decimal", `{"id":"a","budgets":[{"scope":"tenant","window":"day","limit_usd":"lots"}]}`, 400, codeInvalidValue, "budgets[0].limit_usd"},
		{"budget limit missing", `{"id":"a","budgets":[{"scope":"tenant","window":"day"}]}`, 400, codeInvalidValue, "budgets[0].limit_usd"},
		{"budget scope", `{"id":"a","budgets":[{"scope":"team","window":"day","limit_usd":"1"}]}`, 400, codeInvalidValue, "budgets[0].scope"},
		{"soft profile without soft_at", `{"id":"a","budgets":[{"scope":"tenant","window":"day","limit_usd":"1","soft_profile":"cheap"}]}`, 400, codeInvalidValue, "budgets[0].soft_profile"},
		{"duplicate budget", `{"id":"a","budgets":[{"scope":"tenant","window":"day","limit_usd":"1"},{"scope":"tenant","window":"day","limit_usd":"2"}]}`, 400, codeInvalidValue, "budgets[1]"},
		{"negative rate", `{"id":"a","rate_limit":{"requests_per_minute":-1}}`, 400, codeInvalidValue, "rate_limit.requests_per_minute"},
		{"config id", `{"id":"cfg"}`, 409, codeIDConflict, "id"},
		{"too large", `{"id":"a","policy":"` + strings.Repeat("x", maxBody) + `"}`, 400, codeInvalidBody, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := e.do("POST", "/admin/v1/tenants", c.body)
			e.expect(c.name, a, c.status, c.code, c.param)
			e.checkAudit(auditTenantCreate, "rejected", "reason", c.code)
		})
	}
}

func TestAdminKeyLifecycle(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme","rate_limit":{"requests_per_minute":60}}`), http.StatusCreated)

	exp := e.clock.now().Add(time.Hour).UTC().Format(time.RFC3339)
	a := e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1","tags":["prod"],"policy":"gold","rate_limit":{"requests_per_minute":6},"expires_at":"`+exp+`"}`)
	e.expect("create", a, http.StatusCreated)
	var k createdKey
	a.json(t, &k)
	if !strings.HasPrefix(k.Key, "sy_") || k.Hint != k.Key[len(k.Key)-4:] || k.ID != "k1" || k.TenantID != "acme" || k.Status != statusActive ||
		k.Policy != "gold" || *k.RateLimit.Burst != 1 || k.ExpiresAt == nil || strings.Contains(a.body, "sha256:") {
		t.Errorf("created %+v\n%s", k, a.body)
	}
	if a.header.Get("Cache-Control") != "no-store" || a.header.Get("ETag") != etag(k.Version) {
		t.Errorf("headers %v", a.header)
	}
	e.checkAudit(auditKeyCreate, "ok", "tenant", "acme", "key_id", "k1", "generated", "true")
	p, ok := e.rep.h.Authenticate(k.Key)
	if !ok || p.KeyID != "k1" || p.RateLimit.RequestsPerMinute != 6 || p.Tenant.Keys[0].Policy != "gold" {
		t.Fatalf("the key on the writer's replica: %+v, %v", p, ok)
	}

	get := e.do("GET", "/admin/v1/keys/k1", "")
	e.expect("get", get, http.StatusOK)
	if strings.Contains(get.body, k.Key) || strings.Contains(get.body, `"key":`) || strings.Contains(get.body, "sha256:") {
		t.Errorf("get shows secrets: %s", get.body)
	}

	// A key from a hash: no plaintext.
	_, hash := genKey(t)
	h := e.do("POST", "/admin/v1/tenants/acme/keys", `{"hash":"`+hash+`"}`)
	e.expect("create from a hash", h, http.StatusCreated)
	var hk createdKey
	h.json(t, &hk)
	if hk.Key != "" || hk.Hint != "" || !strings.HasPrefix(hk.ID, "k_") {
		t.Errorf("from a hash: %+v", hk)
	}
	e.checkAudit(auditKeyCreate, "ok", "generated", "false")
	for _, c := range []struct {
		name, body  string
		status      int
		code, param string
	}{
		{"same hash", `{"hash":"` + hash + `"}`, 409, codeHashConflict, "hash"},
		{"config hash", `{"hash":"` + e.cfg.Tenants[0].Keys[0].Hash + `"}`, 409, codeHashConflict, "hash"},
		{"plaintext as hash", `{"hash":"sy_abcdefghijklmnopqrstuvwxyz0123456789"}`, 400, codeInvalidValue, "hash"},
		{"same id", `{"id":"k1"}`, 409, codeIDConflict, "id"},
		{"config key id", `{"id":"ck"}`, 409, codeIDConflict, "id"},
		{"expired", `{"expires_at":"2020-01-01T00:00:00Z"}`, 400, codeInvalidValue, "expires_at"},
		{"bad tag", `{"tags":["Prod"]}`, 400, codeInvalidValue, "tags[0]"},
		{"unknown policy", `{"policy":"silver"}`, 400, codeInvalidValue, "policy"},
		{"bad time", `{"expires_at":"tomorrow"}`, 400, codeInvalidBody, ""},
	} {
		a := e.do("POST", "/admin/v1/tenants/acme/keys", c.body)
		e.expect(c.name, a, c.status, c.code, c.param)
		e.checkAudit(auditKeyCreate, "rejected", "reason", c.code)
		if strings.Contains(a.body, "sy_abcdefghijklmnopqrstuvwxyz") {
			t.Errorf("%s echoes the plaintext: %s", c.name, a.body)
		}
	}
	e.expect("unknown tenant", e.do("POST", "/admin/v1/tenants/nope/keys", `{}`), http.StatusNotFound, codeTenantMissing)

	// Patch.
	pa := e.do("PATCH", "/admin/v1/keys/k1", `{"tags":["eu","prod"],"rate_limit":null,"expires_at":null}`, "If-Match", etag(k.Version))
	e.expect("patch", pa, http.StatusOK)
	var pk keyObject
	pa.json(t, &pk)
	if len(pk.Tags) != 2 || pk.RateLimit != nil || pk.ExpiresAt != nil || pk.Hint != k.Hint {
		t.Errorf("patched %+v", pk)
	}
	if p, _ := e.rep.h.Authenticate(k.Key); p.RateLimit.RequestsPerMinute != 60 || len(p.Tags) != 2 {
		t.Errorf("after the patch the key authenticates as %+v; want the tenant's rate limit and two tags", p)
	}
	for _, f := range []string{"id", "hash", "tenant_id"} {
		e.expect("immutable "+f, e.do("PATCH", "/admin/v1/keys/k1", `{"`+f+`":"x"}`), http.StatusBadRequest, codeImmutable, f)
	}
	e.expect("stale", e.do("PATCH", "/admin/v1/keys/k1", `{"tags":[]}`, "If-Match", etag(k.Version)), http.StatusPreconditionFailed, codePrecondition)
	e.expect("patch an unknown key", e.do("PATCH", "/admin/v1/keys/nope", `{"tags":[]}`), http.StatusNotFound, codeKeyMissing)

	// Expiry through a patch takes effect at once.
	past := e.clock.now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	e.expect("expire", e.do("PATCH", "/admin/v1/keys/k1", `{"expires_at":"`+past+`"}`), http.StatusOK)
	if authenticates(e.rep.h, k.Key) {
		t.Error("an expired key authenticates")
	}
	var ek keyObject
	e.do("GET", "/admin/v1/keys/k1", "").json(t, &ek)
	if ek.Status != statusExpired {
		t.Errorf("status %q, want expired", ek.Status)
	}
	e.expect("unexpire", e.do("PATCH", "/admin/v1/keys/k1", `{"expires_at":null}`), http.StatusOK)

	// Rotate with a grace period: both work, then the old one expires.
	r := e.do("POST", "/admin/v1/keys/k1/rotate", `{"grace":"1h"}`)
	e.expect("rotate", r, http.StatusCreated)
	var rk createdKey
	r.json(t, &rk)
	if rk.Key == "" || rk.Key == k.Key || rk.Previous == nil || rk.Previous.ID != "k1" || rk.Previous.GraceUntil == nil || rk.Previous.ExpiresAt != nil ||
		len(rk.Tags) != 2 || rk.Policy != "gold" || rk.TenantID != "acme" {
		t.Fatalf("rotated %s", r.body)
	}
	e.checkAudit(auditKeyRotate, "ok", "key_id", "k1", "new_key_id", rk.ID, "grace", "1h0m0s")
	if !authenticates(e.rep.h, k.Key) || !authenticates(e.rep.h, rk.Key) {
		t.Error("during the grace period both keys must work")
	}
	e.clock.add(time.Hour)
	if authenticates(e.rep.h, k.Key) || !authenticates(e.rep.h, rk.Key) {
		t.Error("after the grace period only the new key must work")
	}
	// Rotate without one: the old key is revoked at once.
	r2 := e.do("POST", "/admin/v1/keys/"+rk.ID+"/rotate", "")
	e.expect("rotate without grace", r2, http.StatusCreated)
	var rk2 createdKey
	r2.json(t, &rk2)
	if authenticates(e.rep.h, rk.Key) || !authenticates(e.rep.h, rk2.Key) || rk2.Previous.Status != statusRevoked {
		t.Error("rotation without a grace period must revoke the old key at once")
	}
	e.expect("rotate a revoked key", e.do("POST", "/admin/v1/keys/"+rk.ID+"/rotate", ""), http.StatusConflict, codeInactive)
	e.expect("bad grace", e.do("POST", "/admin/v1/keys/"+rk2.ID+"/rotate", `{"grace":"-1h"}`), http.StatusBadRequest, codeInvalidValue, "grace")

	// Revoke.
	rv := e.do("DELETE", "/admin/v1/keys/"+rk2.ID, "")
	e.expect("revoke", rv, http.StatusOK)
	e.checkAudit(auditKeyRevoke, "ok", "key_id", rk2.ID, "tenant", "acme")
	if authenticates(e.rep.h, rk2.Key) {
		t.Error("a revoked key authenticates")
	}
	e.expect("revoke again", e.do("DELETE", "/admin/v1/keys/"+rk2.ID, ""), http.StatusOK)
	e.expect("patch a revoked key", e.do("PATCH", "/admin/v1/keys/"+rk2.ID, `{"tags":[]}`), http.StatusConflict, codeDeleted)
	e.expect("revoke an unknown key", e.do("DELETE", "/admin/v1/keys/nope", ""), http.StatusNotFound, codeKeyMissing)
}

// TestAdminReadOnlyConfig: the configuration's tenants and keys are listed
// and readable, and every write to them is 409 read_only_source.
func TestAdminReadOnlyConfig(t *testing.T) {
	e := newAdminEnv(t, false)
	for _, c := range []struct{ method, path, body, action string }{
		{"PATCH", "/admin/v1/tenants/cfg", `{"policy":"gold"}`, auditTenantUpdate},
		{"DELETE", "/admin/v1/tenants/cfg", "", auditTenantDelete},
		{"POST", "/admin/v1/tenants/cfg/keys", `{}`, auditKeyCreate},
		{"PATCH", "/admin/v1/keys/ck", `{"tags":[]}`, auditKeyUpdate},
		{"DELETE", "/admin/v1/keys/ck", "", auditKeyRevoke},
		{"POST", "/admin/v1/keys/ck/rotate", "", auditKeyRotate},
	} {
		e.expect(c.method+" "+c.path, e.do(c.method, c.path, c.body), http.StatusConflict, codeReadOnly)
		e.checkAudit(c.action, "rejected", "reason", codeReadOnly)
	}
	var k keyObject
	g := e.do("GET", "/admin/v1/keys/ck", "")
	e.expect("get config key", g, http.StatusOK)
	g.json(t, &k)
	if k.Source != "config" || k.TenantID != "cfg" || len(k.Tags) != 1 || strings.Contains(g.body, "sha256") {
		t.Errorf("config key %s", g.body)
	}
	var l listObject[keyObject]
	e.do("GET", "/admin/v1/tenants/cfg/keys", "").json(t, &l)
	if len(l.Data) != 1 || l.Data[0].ID != "ck" {
		t.Errorf("config tenant's keys %+v", l)
	}
}

// TestAdminDisabled: with the control plane off, writes are 404
// control_plane_disabled and the listings show the configuration.
func TestAdminDisabled(t *testing.T) {
	e := newAdminEnv(t, true)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/admin/v1/tenants", `{"id":"a"}`},
		{"PATCH", "/admin/v1/tenants/cfg", `{}`},
		{"DELETE", "/admin/v1/tenants/cfg", ""},
		{"POST", "/admin/v1/tenants/cfg/keys", `{}`},
		{"PATCH", "/admin/v1/keys/ck", `{}`},
		{"DELETE", "/admin/v1/keys/ck", ""},
		{"POST", "/admin/v1/keys/ck/rotate", ""},
	} {
		e.expect(c.method+" "+c.path, e.do(c.method, c.path, c.body), http.StatusNotFound, codeDisabled)
		if a := e.lastAudit(); a["result"] != "rejected" || a["reason"] != codeDisabled {
			t.Errorf("audit %v", a)
		}
	}
	var l listObject[tenantObject]
	e.do("GET", "/admin/v1/tenants", "").json(t, &l)
	if len(l.Data) != 2 || l.Data[0].ID != "cfg" || l.Data[1].ID != "zeta" || l.HasMore {
		t.Errorf("tenants %+v", l)
	}
	e.expect("config tenant", e.do("GET", "/admin/v1/tenants/cfg", ""), http.StatusOK)
	e.expect("unknown tenant", e.do("GET", "/admin/v1/tenants/nope", ""), http.StatusNotFound, codeTenantMissing)
	e.expect("unknown tenant's keys", e.do("GET", "/admin/v1/tenants/nope/keys", ""), http.StatusNotFound, codeTenantMissing)
	e.expect("config key", e.do("GET", "/admin/v1/keys/ck", ""), http.StatusOK)
	e.expect("unknown key", e.do("GET", "/admin/v1/keys/nope", ""), http.StatusNotFound, codeKeyMissing)
}

// TestAdminPagination: listings merge both sources in id order, page by
// cursor, and validate their parameters.
func TestAdminPagination(t *testing.T) {
	e := newAdminEnv(t, false)
	for _, id := range []string{"b", "d", "f", "x"} {
		e.expect("create "+id, e.do("POST", "/admin/v1/tenants", `{"id":"`+id+`"}`), http.StatusCreated)
	}
	e.expect("delete x", e.do("DELETE", "/admin/v1/tenants/x", ""), http.StatusOK)
	var ids []string
	after := ""
	pages := 0
	for {
		var l listObject[tenantObject]
		a := e.do("GET", "/admin/v1/tenants?limit=2&after="+after, "")
		e.expect("page", a, http.StatusOK)
		a.json(t, &l)
		pages++
		for _, tn := range l.Data {
			ids = append(ids, tn.ID+":"+tn.Source)
		}
		if !l.HasMore {
			if l.NextAfter != "" {
				t.Errorf("last page has next_after %q", l.NextAfter)
			}
			break
		}
		after = l.NextAfter
	}
	if want := "b:database,cfg:config,d:database,f:database,zeta:config"; strings.Join(ids, ",") != want || pages != 3 {
		t.Errorf("pages %d: %v, want %s", pages, ids, want)
	}
	var all listObject[tenantObject]
	e.do("GET", "/admin/v1/tenants?include_revoked=true", "").json(t, &all)
	if len(all.Data) != 6 || all.Data[4].ID != "x" || all.Data[4].DeletedAt == nil {
		t.Errorf("with deleted: %+v", all.Data)
	}
	for _, q := range []string{"limit=0", "limit=1001", "limit=x", "after=Bad!", "include_revoked=maybe"} {
		a := e.do("GET", "/admin/v1/tenants?"+q, "")
		if a.status != 400 {
			t.Errorf("?%s: %d %s", q, a.status, a.body)
		}
		a.errCode(t)
	}
	e.expect("limit 1000", e.do("GET", "/admin/v1/tenants?limit=1000", ""), http.StatusOK)

	for i := range 5 {
		e.expect("key", e.do("POST", "/admin/v1/tenants/b/keys", fmt.Sprintf(`{"id":"k%d"}`, i)), http.StatusCreated)
	}
	e.expect("revoke k0", e.do("DELETE", "/admin/v1/keys/k0", ""), http.StatusOK)
	var kl listObject[keyObject]
	e.do("GET", "/admin/v1/tenants/b/keys?limit=3", "").json(t, &kl)
	if len(kl.Data) != 3 || kl.Data[0].ID != "k1" || !kl.HasMore || kl.NextAfter != "k3" {
		t.Errorf("keys page %+v", kl)
	}
	e.do("GET", "/admin/v1/tenants/b/keys?limit=3&after=k3&include_revoked=1", "").json(t, &kl)
	if len(kl.Data) != 1 || kl.Data[0].ID != "k4" || kl.HasMore {
		t.Errorf("keys page 2 %+v", kl)
	}
	e.expect("unknown tenant's keys", e.do("GET", "/admin/v1/tenants/nope/keys", ""), http.StatusNotFound, codeTenantMissing)
}

// TestAdminStoreDown: a store that fails answers 503
// control_plane_unavailable, audited as an error, and changes nothing.
func TestAdminStoreDown(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	e.store.SetFailure(errors.New("connection refused to secret-host"))
	t.Cleanup(func() { e.store.SetFailure(nil) })
	a := e.do("POST", "/admin/v1/tenants", `{"id":"beta"}`)
	e.expect("create a tenant", a, http.StatusServiceUnavailable, codeUnavailable)
	if strings.Contains(a.body, "secret-host") {
		t.Errorf("the answer leaks the error: %s", a.body)
	}
	e.checkAudit(auditTenantCreate, "error", "reason", codeUnavailable)
	e.expect("create a key", e.do("POST", "/admin/v1/tenants/acme/keys", `{}`), http.StatusServiceUnavailable, codeUnavailable)
	e.checkAudit(auditKeyCreate, "error", "reason", codeUnavailable)
	e.expect("list", e.do("GET", "/admin/v1/tenants", ""), http.StatusServiceUnavailable, codeUnavailable)
}

// TestAdminSecretsNeverLeak: the plaintext keys appear in the create and
// rotate answers only: never in logs, audit lines, listings, reads, the
// store or metrics.
func TestAdminSecretsNeverLeak(t *testing.T) {
	e := newAdminEnv(t, false)
	e.expect("tenant", e.do("POST", "/admin/v1/tenants", `{"id":"acme"}`), http.StatusCreated)
	var plaintexts []string
	var c createdKey
	e.do("POST", "/admin/v1/tenants/acme/keys", `{"id":"k1"}`).json(t, &c)
	plaintexts = append(plaintexts, c.Key)
	var r createdKey
	e.do("POST", "/admin/v1/keys/k1/rotate", `{"grace":"5m"}`).json(t, &r)
	plaintexts = append(plaintexts, r.Key)
	e.do("PATCH", "/admin/v1/keys/"+r.ID, `{"tags":["x"]}`)
	e.do("DELETE", "/admin/v1/keys/k1", "")
	e.do("POST", "/admin/v1/tenants/acme/keys", `{"hash":"`+plaintexts[0]+`"}`) // a plaintext pasted as a hash

	var surfaces []string
	for _, path := range []string{"/admin/v1/tenants", "/admin/v1/tenants/acme", "/admin/v1/tenants/acme/keys?include_revoked=true",
		"/admin/v1/keys/k1", "/admin/v1/keys/" + r.ID} {
		surfaces = append(surfaces, e.do("GET", path, "").body)
	}
	surfaces = append(surfaces, e.logText())
	ch, _ := e.store.Changes(context.Background(), 0)
	stored, _ := json.Marshal(ch)
	surfaces = append(surfaces, string(stored))
	mw := httptest.NewRecorder()
	promhttp.HandlerFor(e.reg, promhttp.HandlerOpts{}).ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	surfaces = append(surfaces, mw.Body.String())
	for _, p := range plaintexts {
		if len(p) < 40 {
			t.Fatalf("plaintext %q", p)
		}
		for i, s := range surfaces {
			if strings.Contains(s, p) || strings.Contains(s, p[3:20]) {
				t.Errorf("surface %d contains a plaintext key:\n%s", i, s)
			}
		}
	}
	if len(e.audits()) < 5 {
		t.Errorf("audit lines: %v", e.audits())
	}
	for _, a := range e.audits() {
		for k, v := range a {
			if s, ok := v.(string); ok && (strings.HasPrefix(s, "sy_") || strings.HasPrefix(s, "sha256:")) {
				t.Errorf("audit %s = %s", k, s)
			}
		}
	}
}
