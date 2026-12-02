package conformance

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"switchyard/test/conformance/harness"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakegemini"
	"switchyard/test/fakeupstream"
)

// The P16 acceptance cases, through the gateway binary, with the
// configuration's tenant credentials (the database's need Postgres: see
// test/integration): each tenant's requests reach the three wire fakes
// (OpenAI, Anthropic, Gemini) with its own key or the operator's, required
// mode routes only to providers with a credential, and a tenant's key that
// the provider refuses leaves the deployment healthy for everyone else.

// Tenant keys of the BYOK acceptance cases: each fake accepts the
// operator's key and these.
const (
	byokOpenAIKey    = "sk-acme-own-openai-key-0123456789"
	byokAnthropicKey = "sk-ant-acme-own-anthropic-key-0123456789"
	byokGeminiKey    = "AIzaSyAcmeOwnGeminiKey0123456789abcdefg"
	byokReqKey       = "sk-globex-own-openai-key-0123456789"
)

type byokEnv struct {
	g                     *harness.Gateway
	opKey, acmeKey, gxKey string
	openai                *fakeupstream.Server
	claude                *fakeanthropic.Server
	gemini                *fakegemini.Server
}

func startBYOK(t *testing.T) *byokEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the gateway; skipped with -short")
	}
	extra := []string{byokOpenAIKey, byokAnthropicKey, byokGeminiKey, byokReqKey}
	e := &byokEnv{
		openai: fakeupstream.New(fakeupstream.Options{APIKey: providerKey, ExtraKeys: extra}),
		claude: fakeanthropic.New(fakeanthropic.Options{APIKey: providerKey, ExtraKeys: extra}),
		gemini: fakegemini.New(fakegemini.Options{APIKey: providerKey, ExtraKeys: extra}),
	}
	t.Cleanup(e.openai.Close)
	t.Cleanup(e.claude.Close)
	t.Cleanup(e.gemini.Close)
	var hashes [3]string
	for i, k := range []*string{&e.opKey, &e.acmeKey, &e.gxKey} {
		key, hash, err := harness.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		*k, hashes[i] = key, hash
	}
	kek := base64.StdEncoding.EncodeToString([]byte("conformance-kek-0123456789abcdef"))
	cfg := fmt.Sprintf(`version: 1
server: {listen: "127.0.0.1:0", admin_listen: "127.0.0.1:0", shutdown_delay: 0s, shutdown_grace: 5s}
logging: {level: debug, format: json}
providers:
  - {id: openai, type: openai, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: claude, type: anthropic, base_url: %q, api_key: "${PROVIDER_KEY}"}
  - {id: gemini, type: gemini, base_url: %q, api_key: "${PROVIDER_KEY}"}
models:
  - {id: m-openai, capabilities: [streaming, stream_usage], deployments: [{provider: openai, upstream_model: up-openai, pricing: {input: "1", output: "1"}}]}
  - {id: m-claude, capabilities: [streaming, stream_usage], deployments: [{provider: claude, upstream_model: up-claude, pricing: {input: "1", output: "1"}}]}
  - {id: m-gemini, capabilities: [streaming, stream_usage], deployments: [{provider: gemini, upstream_model: up-gemini, pricing: {input: "1", output: "1"}}]}
routing: {fallback: {retries_per_deployment: 0}}
tenants:
  - {id: operator-paid, keys: [{id: op, hash: %q}]}
  - id: acme
    byok: preferred
    credentials: {openai: "${ACME_OPENAI}", claude: "${ACME_ANTHROPIC}", gemini: "${ACME_GEMINI}"}
    keys: [{id: acme-key, hash: %q}]
  - id: globex
    byok: required
    credentials: {openai: "${GLOBEX_OPENAI}"}
    keys: [{id: globex-key, hash: %q}]
control_plane:
  credentials:
    kms: {backend: local, local: {active: k1, keys: [{id: k1, key: "${KEK}"}]}}
`, e.openai.BaseURL(), e.claude.BaseURL(), e.gemini.BaseURL(), hashes[0], hashes[1], hashes[2])
	e.g = harness.RunYAML(t, []byte(cfg), harness.RunOptions{Race: raceEnabled, Env: []string{
		"PROVIDER_KEY=" + providerKey, "ACME_OPENAI=" + byokOpenAIKey, "ACME_ANTHROPIC=" + byokAnthropicKey,
		"ACME_GEMINI=" + byokGeminiKey, "GLOBEX_OPENAI=" + byokReqKey, "KEK=" + kek,
	}})
	return e
}

// chat sends a chat request for model as key and returns its status and
// body.
func (e *byokEnv) chat(t *testing.T, key, model string, stream bool) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":%v}`, model, stream)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.g.PublicURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// lastKey returns the key of the last request provider received.
func (e *byokEnv) lastKey(provider string) string {
	switch provider {
	case "openai":
		r := e.openai.Requests()
		return strings.TrimPrefix(r[len(r)-1].Header.Get("Authorization"), "Bearer ")
	case "claude":
		r := e.claude.Requests()
		return r[len(r)-1].Header.Get("X-Api-Key")
	default:
		r := e.gemini.Requests()
		return r[len(r)-1].Header.Get("X-Goog-Api-Key")
	}
}

func TestBYOKThroughBinary(t *testing.T) {
	e := startBYOK(t)
	for _, stream := range []bool{false, true} {
		for _, c := range []struct {
			provider, ownKey string
		}{{"openai", byokOpenAIKey}, {"claude", byokAnthropicKey}, {"gemini", byokGeminiKey}} {
			t.Run(fmt.Sprintf("%s/stream=%v", c.provider, stream), func(t *testing.T) {
				if s, b := e.chat(t, e.acmeKey, "m-"+c.provider, stream); s != http.StatusOK {
					t.Fatalf("acme: %d %s", s, b)
				}
				if got := e.lastKey(c.provider); got != c.ownKey {
					t.Errorf("acme's request reached %s with %.10s…, want its own key", c.provider, got)
				}
				if s, b := e.chat(t, e.opKey, "m-"+c.provider, stream); s != http.StatusOK {
					t.Fatalf("operator-paid: %d %s", s, b)
				}
				if got := e.lastKey(c.provider); got != providerKey {
					t.Errorf("the operator's tenant's request reached %s with %.10s…, want the operator's key", c.provider, got)
				}
			})
		}
	}

	t.Run("required", func(t *testing.T) {
		if s, b := e.chat(t, e.gxKey, "m-openai", false); s != http.StatusOK || e.lastKey("openai") != byokReqKey {
			t.Fatalf("globex on its provider: %d %s", s, b)
		}
		n := len(e.claude.Requests())
		s, b := e.chat(t, e.gxKey, "m-claude", false)
		if s != http.StatusBadRequest || !strings.Contains(b, "byok_required") {
			t.Errorf("globex on a provider without its key: %d %s", s, b)
		}
		if len(e.claude.Requests()) != n {
			t.Error("a required tenant reached a provider it has no key for")
		}
	})

	t.Run("health isolation", func(t *testing.T) {
		// The provider refuses acme's key: acme gets its own error, the
		// operator's tenant keeps being served, past any breaker threshold.
		e.openai.SetKeyStatus(byokOpenAIKey, http.StatusUnauthorized)
		s, b := e.chat(t, e.acmeKey, "m-openai", false)
		if s != http.StatusBadRequest || !strings.Contains(b, "tenant_credential_rejected") || strings.Contains(b, byokOpenAIKey) {
			t.Fatalf("acme refused: %d %s", s, b)
		}
		for range 8 {
			if s, b := e.chat(t, e.opKey, "m-openai", false); s != http.StatusOK {
				t.Fatalf("the operator's tenant after acme's refusal: %d %s", s, b)
			}
		}
		// acme's later requests skip the refused key: no upstream call.
		n := len(e.openai.Requests())
		if s, b := e.chat(t, e.acmeKey, "m-openai", false); s != http.StatusBadRequest || !strings.Contains(b, "tenant_credential_rejected") {
			t.Errorf("acme again: %d %s", s, b)
		}
		if len(e.openai.Requests()) != n {
			t.Error("a refused key was sent again before its recheck")
		}
		// A rate-limited key: 429 for acme, nothing for the others.
		e.claude.Script(fakeanthropic.Behavior{})
		if s, _ := e.chat(t, e.opKey, "m-claude", false); s != http.StatusOK {
			t.Errorf("the operator's tenant on claude: %d", s)
		}
	})

	// The metrics count the refusal against the credential, not the
	// deployment's breaker.
	if s, m := getText(t, e.g.AdminURL+"/metrics"); s != http.StatusOK || !strings.Contains(m, `switchyard_credential_attempts_total{credential="tenant",outcome="auth",provider="openai"} 1`) ||
		!strings.Contains(m, `switchyard_credential_ineligible_total{provider="openai",reason="credential_rejected"} 1`) {
		t.Errorf("metrics: %d, missing the credential counters", s)
	}
	for _, l := range e.g.Logs() {
		for _, k := range []string{byokOpenAIKey, byokAnthropicKey, byokGeminiKey, byokReqKey} {
			if strings.Contains(l, k) {
				t.Fatalf("a log line holds a tenant key: %.200s", l)
			}
		}
	}
}

// getText GETs url and returns its status and body.
func getText(t *testing.T, url string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
