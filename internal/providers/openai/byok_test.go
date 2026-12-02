package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"switchyard/internal/providers"
)

const tenantKey = "sk-tenant-own-key-0123456789abcdefgh"

// A request with a tenant's key sends that key, and never the configured
// one; what the provider echoes of either is scrubbed.
func TestTenantKeyIsSentAndScrubbed(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("X-Request-Id", "req-"+tenantKey)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key ` + tenantKey + ` and ` + providerKey + `","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()
	a := newAdapter(t, testProvider(srv.URL))
	req := chatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil)
	req.APIKey = tenantKey
	_, err := a.Chat(context.Background(), req)
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Kind != providers.KindAuth {
		t.Fatalf("error %v, want KindAuth", err)
	}
	for _, s := range []string{pe.Error(), pe.Message, string(pe.Body), pe.UpstreamRequestID} {
		if strings.Contains(s, tenantKey) || strings.Contains(s, providerKey) {
			t.Errorf("the error holds a key: %q", s)
		}
	}
	// Without a tenant key, the configured key goes out.
	_, _ = a.Chat(context.Background(), chatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil))
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "Bearer "+tenantKey || strings.Contains(got[0], providerKey) || !strings.Contains(got[1], providerKey) {
		t.Errorf("keys sent %q", got)
	}
}

func TestWithKeyWithoutKeyIsTheAdapter(t *testing.T) {
	a := newAdapter(t, testProvider("http://127.0.0.1:1"))
	if a.withKey("") != a {
		t.Error("withKey(\"\") made a copy")
	}
	if n := testing.AllocsPerRun(100, func() { _ = a.withKey("") }); n != 0 {
		t.Errorf("withKey(\"\") allocates %v", n)
	}
	if v := a.withKey(tenantKey); v.apiKey != tenantKey || v.operatorKey != providerKey || v.client != a.client {
		t.Error("withKey does not share the client or swap the key")
	}
}

func TestVerifyKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), tenantKey) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	a := newAdapter(t, testProvider(srv.URL))
	if err := a.VerifyKey(context.Background(), tenantKey); err != nil {
		t.Errorf("a good key: %v", err)
	}
	err := a.VerifyKey(context.Background(), "wrong-key-0123456789")
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Kind != providers.KindAuth {
		t.Errorf("a refused key: %v", err)
	}
}
