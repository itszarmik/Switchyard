package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/schema"
	"switchyard/internal/secrets"
)

// Bring your own key in the gateway (DESIGN §16.2): whose key each
// attempt carries, eligibility, per-credential health and accounting.

// keyAdapter is an adapter that records the key of each call and answers
// with the error scripted for that key, or 200.
type keyAdapter struct {
	name string
	mu   sync.Mutex
	keys []string
	errs map[string]error
}

func (a *keyAdapter) answer(key string) (*providers.Response, error) {
	a.mu.Lock()
	a.keys = append(a.keys, key)
	err := a.errs[key]
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	body := `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	return &providers.Response{Status: 200, Body: []byte(body), UpstreamRequestID: a.name + "-rid",
		Usage: &schema.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}}, nil
}

func (a *keyAdapter) Chat(_ context.Context, req *providers.Request) (*providers.Response, error) {
	return a.answer(req.APIKey)
}

func (a *keyAdapter) ChatStream(_ context.Context, req *providers.Request) (providers.Stream, error) {
	if _, err := a.answer(req.APIKey); err != nil {
		return nil, err
	}
	return &keyStream{}, nil
}

// keyStream is a stream of one chunk.
type keyStream struct{ sent bool }

func (s *keyStream) Next() (*schema.ChatChunk, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return schema.ParseChatChunk([]byte(`{"id":"x","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`))
}
func (s *keyStream) Usage() *schema.Usage {
	return &schema.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
}
func (s *keyStream) UpstreamRequestID() string { return "rid-s" }
func (s *keyStream) TTFT() time.Duration       { return time.Millisecond }
func (s *keyStream) Close() error              { return nil }

// script makes calls with key fail with err (nil: succeed).
func (a *keyAdapter) script(key string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.errs == nil {
		a.errs = map[string]error{}
	}
	if err == nil {
		delete(a.errs, key)
		return
	}
	a.errs[key] = err
}

// calls returns the keys of the calls so far and forgets them.
func (a *keyAdapter) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.keys
	a.keys = nil
	return out
}

// byokEnv is a gateway with providers a (cheaper) and b serving model m,
// and these tenants: op (byok off), pref (preferred, its own key for a in
// the configuration), req (required, its own key for b), and, in the
// database, dbt (required, a sealed credential for a) and broken
// (required, a credential for a that does not decrypt).
type byokEnv struct {
	g    *Gateway
	a, b *keyAdapter
	sink *captureSink
	now  *byokClock
	logs *logBuffer
	reg  *prometheus.Registry
}

type byokClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *byokClock) get() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *byokClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Keys of the BYOK tests.
const (
	prefKey = "sk-pref-own-key-for-a-0123456789"
	reqKey  = "sk-req-own-key-for-b-0123456789"
	dbtKey  = "sk-dbt-sealed-key-for-a-0123456789"
)

func testLocalKMS(t testing.TB, ids ...string) *secrets.Local {
	t.Helper()
	var keys []config.LocalKEK
	for i, id := range ids {
		keys = append(keys, config.LocalKEK{ID: id, Key: config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{byte(i + 1)}, 32)))})
	}
	l, err := secrets.NewLocal(config.LocalKMS{Keys: keys, Active: ids[0]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func newByokEnv(t testing.TB) *byokEnv {
	t.Helper()
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	r.Breaker.ConsecutiveFailures, r.Breaker.MinRequests = 2, 2
	cfg := &config.Config{
		Providers: []config.Provider{
			{ID: "a", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
			{ID: "b", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		},
		Models: []config.Model{{ID: "m", Capabilities: []string{"streaming"}, Deployments: []config.Deployment{
			{Provider: "a", UpstreamModel: "m-a", Pricing: price("1", "1")},
			{Provider: "b", UpstreamModel: "m-b", Pricing: price("2", "2")},
		}}},
		Tenants: []config.Tenant{
			{ID: "op", Keys: []config.APIKey{{ID: "k-op"}}},
			{ID: "pref", BYOK: config.BYOKPreferred, Credentials: map[string]config.Secret{"a": config.NewSecret(prefKey)}, Keys: []config.APIKey{{ID: "k-pref"}}},
			{ID: "req", BYOK: config.BYOKRequired, Credentials: map[string]config.Secret{"b": config.NewSecret(reqKey)}, Keys: []config.APIKey{{ID: "k-req"}}},
		},
		Routing: r,
	}
	kms := testLocalKMS(t, "k1")
	seal := func(id, tenant, provider, key string, with secrets.KMS) *controlplane.Credential {
		c := &controlplane.Credential{ID: id, TenantID: tenant, Provider: provider, Version: 7}
		s, err := secrets.Seal(context.Background(), with, []byte(key), c.Binding())
		if err != nil {
			t.Fatal(err)
		}
		c.Sealed = s
		return c
	}
	_, h1 := genTestHash(t)
	_, h2 := genTestHash(t)
	_, h3 := genTestHash(t)
	data := &controlplane.Data{
		Version: 7,
		Tenants: map[string]*controlplane.Tenant{
			"dbt":        {ID: "dbt", BYOK: config.BYOKRequired, Version: 1},
			"broken":     {ID: "broken", BYOK: config.BYOKRequired, Version: 2},
			"brokenpref": {ID: "brokenpref", BYOK: config.BYOKPreferred, Version: 2},
		},
		Keys: map[string]*controlplane.Key{
			"k-dbt":        {ID: "k-dbt", TenantID: "dbt", Hash: h1, Version: 3},
			"k-broken":     {ID: "k-broken", TenantID: "broken", Hash: h2, Version: 4},
			"k-brokenpref": {ID: "k-brokenpref", TenantID: "brokenpref", Hash: h3, Version: 5},
		},
		Credentials: map[string]*controlplane.Credential{
			"cred_dbt":        seal("cred_dbt", "dbt", "a", dbtKey, kms),
			"cred_broken":     seal("cred_broken", "broken", "a", "sk-sealed-under-a-lost-kek", testLocalKMS(t, "lost")),
			"cred_brokenpref": seal("cred_brokenpref", "brokenpref", "a", "sk-sealed-under-a-lost-kek", testLocalKMS(t, "lost")),
		},
	}
	dir := controlplane.Build(controlplane.BuildOptions{Config: cfg, Data: data})
	clk := &byokClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	e := &byokEnv{sink: &captureSink{}, now: clk, logs: &logBuffer{}, reg: prometheus.NewRegistry(), a: &keyAdapter{name: "a"}, b: &keyAdapter{name: "b"}}
	g, err := New(Options{
		Config: cfg, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Registry: e.reg, Ledger: e.sink, Clock: clk.get,
		Directory:   func() *controlplane.Directory { return dir },
		Credentials: secrets.NewCredentialResolver(secrets.ResolverOptions{KMS: kms, Now: clk.get}), CredentialRecheck: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.current().adapters["a"], g.current().adapters["b"] = e.a, e.b
	e.g = g
	return e
}

// genTestHash returns a gateway key's hash.
func genTestHash(t testing.TB) (string, string) {
	t.Helper()
	k, h, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k, h
}

// chatAs serves a chat request as tenant's key.
func (e *byokEnv) chatAs(tenant, key string) exchangeResult {
	return e.serveAs(tenant, key, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
}

// streamAs serves a streaming chat request as tenant's key.
func (e *byokEnv) streamAs(tenant, key string) exchangeResult {
	return e.serveAs(tenant, key, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
}

func (e *byokEnv) serveAs(tenant, key, body string) exchangeResult {
	ctx := reqctx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(e.logs, nil)))
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, KeyID: key})
	x := &hdrExchange{recExchange: recExchange{body: []byte(body)}}
	e.g.ChatCompletions(ctx, x)
	return x.res
}

func TestBYOKKeyPerTenant(t *testing.T) {
	e := newByokEnv(t)
	tests := []struct {
		tenant, key      string
		provider, sent   string
		credential, code string
	}{
		{tenant: "op", key: "k-op", provider: "a", sent: "", credential: "operator"},
		{tenant: "pref", key: "k-pref", provider: "a", sent: prefKey, credential: "pref/config:a"},
		{tenant: "req", key: "k-req", provider: "b", sent: reqKey, credential: "req/config:b"},
		{tenant: "dbt", key: "k-dbt", provider: "a", sent: dbtKey, credential: "dbt/cred_dbt"},
		// A credential that does not decrypt makes its provider
		// ineligible; required, nothing else is: 503, no upstream call,
		// never the operator's key.
		{tenant: "broken", key: "k-broken", code: codeCredentialUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.tenant, func(t *testing.T) {
			res := e.chatAs(tt.tenant, tt.key)
			calls := append(e.a.calls(), e.b.calls()...)
			if tt.code != "" {
				if res.err == nil || res.err.Code != tt.code || len(calls) != 0 {
					t.Fatalf("status %d err %+v calls %q", res.status, res.err, calls)
				}
				return
			}
			if res.status != 200 || res.info.Provider != tt.provider {
				t.Fatalf("status %d provider %q err %+v", res.status, res.info.Provider, res.err)
			}
			if len(calls) != 1 || calls[0] != tt.sent {
				t.Errorf("keys sent %q, want [%q]", calls, tt.sent)
			}
			evs := e.sink.events()
			if ev := evs[len(evs)-1]; ev.Credential != tt.credential || ev.Tenant != tt.tenant {
				t.Errorf("event credential %q tenant %q, want %q", ev.Credential, ev.Tenant, tt.credential)
			}
		})
	}
	if strings.Contains(e.logs.text(), dbtKey) || strings.Contains(e.logs.text(), prefKey) {
		t.Error("the logs hold a tenant key")
	}
}

// TestBYOKPreferredUndecryptableFallsBackToAnotherProvider: in preferred
// mode a credential that does not decrypt makes only its own provider
// ineligible; the request goes to another provider with the operator's
// key there, never to that provider with the operator's.
func TestBYOKPreferredUndecryptable(t *testing.T) {
	e := newByokEnv(t)
	res := e.chatAs("brokenpref", "k-brokenpref")
	if res.status != 200 || res.info.Provider != "b" {
		t.Fatalf("%d on %q %+v", res.status, res.info.Provider, res.err)
	}
	if a, b := e.a.calls(), e.b.calls(); len(a) != 0 || len(b) != 1 || b[0] != "" {
		t.Errorf("a's calls %q, b's %q", a, b)
	}
	if !strings.Contains(e.logs.text(), `"credential_id":"cred_brokenpref"`) {
		t.Error("the unusable credential is not logged")
	}
}

// TestBYOKHealthIsolation: a tenant's key that the provider refuses (401)
// or rate-limits (429) leaves the deployment's shared breaker and cooldown
// alone, so the other tenants keep being served there; the tenant's own
// later requests skip that credential until its recheck or cooldown ends.
func TestBYOKHealthIsolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
		wait   time.Duration
	}{
		{"rejected", &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "a", Message: "upstream returned HTTP 401"}, reasonCredentialRejected, time.Minute},
		{"rate limited", &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: 2 * time.Second, Provider: "a", Message: "429"}, reasonCredentialLimited, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newByokEnv(t)
			e.a.script(prefKey, tc.err)
			// pref's first request fails on a with its key, and falls back
			// to b with the operator's key.
			res := e.chatAs("pref", "k-pref")
			if res.status != 200 || res.info.Provider != "b" {
				t.Fatalf("pref's first request: %d on %q %+v", res.status, res.info.Provider, res.err)
			}
			if got := e.a.calls(); len(got) != 1 || got[0] != prefKey {
				t.Fatalf("a's calls %q", got)
			}
			if got := e.b.calls(); len(got) != 1 || got[0] != "" {
				t.Fatalf("b's calls %q, want the operator's key", got)
			}
			// More failures than the breaker's threshold would take: none
			// reach the shared breaker. op is still served on a.
			for range 3 {
				e.g.current().credHealth.reject("x", 1, "") // unrelated noise
				if res := e.chatAs("op", "k-op"); res.status != 200 || res.info.Provider != "a" {
					t.Fatalf("op: %d on %q %+v", res.status, res.info.Provider, res.err)
				}
			}
			// pref's later requests skip its credential's deployment.
			for range 3 {
				res := e.chatAs("pref", "k-pref")
				if res.status != 200 || res.info.Provider != "b" {
					t.Fatalf("pref later: %d on %q", res.status, res.info.Provider)
				}
			}
			if got := e.a.calls(); len(got) != 3 {
				t.Errorf("a's calls %q: only op's", got)
			}
			if st := e.g.credHealth.Status("pref/config:a", keyVersion(prefKey)); st == "" {
				t.Error("the credential's status is clear")
			}
			// Once the recheck or the cooldown ends, the key is tried
			// again, and a success clears it.
			e.a.script(prefKey, nil)
			e.now.add(tc.wait + time.Second)
			e.b.calls()
			if res := e.chatAs("pref", "k-pref"); res.status != 200 || res.info.Provider != "a" {
				t.Fatalf("after the wait: %d on %q", res.status, res.info.Provider)
			}
			if got := e.a.calls(); len(got) != 1 || got[0] != prefKey {
				t.Errorf("the probe's calls %q", got)
			}
			if st := e.g.credHealth.Status("pref/config:a", keyVersion(prefKey)); st != "" {
				t.Errorf("status %q after a success", st)
			}
		})
	}
}

// TestBYOKRejectedRequiredAnswer: a required tenant whose only credential
// the provider refused gets the tenant's own error, never the gateway's,
// and while it is out of routing, 400 tenant_credential_rejected with no
// upstream call.
func TestBYOKRejectedRequiredAnswer(t *testing.T) {
	e := newByokEnv(t)
	e.b.script(reqKey, &providers.Error{Kind: providers.KindAuth, Status: 401, Provider: "b", Message: "upstream returned HTTP 401"})
	res := e.chatAs("req", "k-req")
	if res.err == nil || res.err.Code != codeTenantCredentialRejected || res.err.Status != http.StatusBadRequest ||
		strings.Contains(res.err.Message, reqKey) {
		t.Fatalf("first: %d %+v", res.status, res.err)
	}
	if strings.Contains(res.err.Message, "the gateway") {
		t.Errorf("the message blames the gateway: %s", res.err.Message)
	}
	e.b.calls()
	res = e.chatAs("req", "k-req")
	if res.err == nil || res.err.Code != codeTenantCredentialRejected || len(e.b.calls()) != 0 {
		t.Fatalf("second: %d %+v", res.status, res.err)
	}
	// The operator's other tenants are served on b as before.
	e.a.script("", &providers.Error{Kind: providers.KindServerError, Status: 500, Message: "a is down"})
	if res := e.chatAs("op", "k-op"); res.status != 200 || res.info.Provider != "b" {
		t.Errorf("op on b: %d %q", res.status, res.info.Provider)
	}
}

func TestBYOKRateLimitedRequiredAnswer(t *testing.T) {
	e := newByokEnv(t)
	e.b.script(reqKey, &providers.Error{Kind: providers.KindRateLimited, Status: 429, RetryAfter: time.Second, Provider: "b", Message: "429"})
	if res := e.chatAs("req", "k-req"); res.status != http.StatusTooManyRequests {
		t.Fatalf("first: %d %+v", res.status, res.err)
	}
	res := e.chatAs("req", "k-req")
	if res.err == nil || res.err.Code != codeTenantCredentialLimited || res.err.RetryAfter <= 0 {
		t.Fatalf("in the cooldown: %d %+v", res.status, res.err)
	}
}

func TestBYOKExplainShowsCredentialSource(t *testing.T) {
	e := newByokEnv(t)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	for _, tc := range []struct {
		tenant, key string
		want        map[string]string // deployment -> credential, or the exclusion
	}{
		{"op", "k-op", map[string]string{"m@a": "operator", "m@b": "operator"}},
		{"pref", "k-pref", map[string]string{"m@a": "tenant", "m@b": "operator"}},
		{"req", "k-req", map[string]string{"m@a": "operator/byok_required", "m@b": "tenant"}},
		{"dbt", "k-dbt", map[string]string{"m@a": "tenant", "m@b": "operator/byok_required"}},
	} {
		data, xe := e.g.ExplainRequest(context.Background(), tc.tenant, tc.key, http.Header{}, body)
		if xe != nil {
			t.Fatalf("%s: %+v", tc.tenant, xe)
		}
		var exp struct {
			Candidates []struct {
				Deployment string `json:"deployment"`
				Credential string `json:"credential"`
				ExcludedBy string `json:"excluded_by"`
			}
		}
		if err := json.Unmarshal(data, &exp); err != nil {
			t.Fatal(err)
		}
		for _, c := range exp.Candidates {
			got := c.Credential
			if c.ExcludedBy != "" {
				got += "/" + c.ExcludedBy
			}
			if got != tc.want[c.Deployment] {
				t.Errorf("%s: %s is %q, want %q", tc.tenant, c.Deployment, got, tc.want[c.Deployment])
			}
		}
		if bytes.Contains(data, []byte(dbtKey)) || bytes.Contains(data, []byte(prefKey)) || bytes.Contains(data, []byte("cred_dbt")) {
			t.Errorf("%s: the explanation holds a key or a credential id", tc.tenant)
		}
	}
}

// BenchmarkExecuteBYOK is BenchmarkExecute's non-streaming request for a
// tenant whose credential is cached: from the configuration (pref) and
// from the database (dbt, through the resolver's cache).
func BenchmarkExecuteBYOK(b *testing.B) {
	for _, tc := range []struct{ name, tenant, key string }{{"operator", "op", "k-op"}, {"config", "pref", "k-pref"}, {"database", "dbt", "k-dbt"}} {
		b.Run(tc.name, func(b *testing.B) {
			e := newByokEnv(b)
			e.g.ledger = nil
			b.ReportAllocs()
			for b.Loop() {
				if res := e.chatAs(tc.tenant, tc.key); res.status != 200 {
					b.Fatalf("status %d", res.status)
				}
				e.a.calls()
			}
		})
	}
}

// text returns everything logged so far.
func (b *logBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
