package openai

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"switchyard/internal/config"
	"switchyard/internal/egress"
	"switchyard/internal/providers"
)

// A tenant endpoint's adapter (DESIGN §17.3): the key goes in the header
// of its auth mode, or not at all; every connection passes the egress
// policy, and the environment's proxy is never used.
func TestEndpointAuthModesAndEgress(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the environment's proxy was used")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)

	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	open, err := egress.New(egress.Config{AllowCIDRs: []string{"127.0.0.0/8"}, AllowedPorts: []int{p}, AllowHTTP: true}, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := egress.New(egress.Config{}, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := config.Provider{ID: "~t.e", Type: "openai", BaseURL: srv.URL + "/v1", Timeouts: testProvider("").Timeouts}
	for _, tc := range []struct {
		auth, header, want string
	}{
		{providers.AuthBearer, "Authorization", "Bearer " + tenantKey},
		{providers.AuthAPIKey, "Api-Key", tenantKey},
		{providers.AuthNone, "Authorization", ""},
	} {
		a, err := New(endpoint, providers.Options{Egress: open, Auth: tc.auth})
		if err != nil {
			t.Fatal(err)
		}
		req := chatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil)
		req.APIKey = tenantKey
		if tc.auth == providers.AuthNone {
			req.APIKey = ""
		}
		if _, err := a.Chat(context.Background(), req); err != nil {
			t.Fatalf("%s: %v", tc.auth, err)
		}
		a.CloseIdleConnections()
		mu.Lock()
		h := seen[len(seen)-1]
		mu.Unlock()
		if got := h.Get(tc.header); got != tc.want {
			t.Errorf("%s: %s = %q, want %q", tc.auth, tc.header, got, tc.want)
		}
		if tc.auth != providers.AuthBearer && h.Get("Authorization") != "" {
			t.Errorf("%s: Authorization sent too", tc.auth)
		}
	}
	// The default policy refuses the loopback server at dial time: an
	// unreachable host, as any transport failure.
	a, err := New(endpoint, providers.Options{Egress: closed, Auth: providers.AuthBearer})
	if err != nil {
		t.Fatal(err)
	}
	n := len(seen)
	_, err = a.Chat(context.Background(), chatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil))
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Kind != providers.KindTransport {
		t.Errorf("refused dial: %v", err)
	}
	if len(seen) != n {
		t.Error("the refused endpoint was reached")
	}
}

// TestEndpointResponseCap (P17 review A8): a tenant endpoint's response is
// read uncompressed and cut at the operator's cap, a stream included,
// failing as an upstream error; nothing asks for gzip.
func TestEndpointResponseCap(t *testing.T) {
	var gotEncoding []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotEncoding = append(gotEncoding, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for range 2000 {
			if _, err := w.Write([]byte(": padding padding padding padding padding padding\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	pol, err := egress.New(egress.Config{AllowCIDRs: []string{"127.0.0.0/8"}, AllowedPorts: []int{p}, AllowHTTP: true}, egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := config.Provider{ID: "~t.e", Type: "openai", BaseURL: srv.URL + "/v1", Timeouts: testProvider("").Timeouts}
	a, err := New(endpoint, providers.Options{Egress: pol, Auth: providers.AuthNone, EgressOptions: egress.TransportOptions{MaxResponseBytes: 16 << 10}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.CloseIdleConnections()
	req := chatRequest(t, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	st, err := a.ChatStream(context.Background(), req)
	if err == nil {
		defer st.Close()
		for {
			if _, err = st.Next(); err != nil {
				break
			}
		}
	}
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Kind == "" {
		t.Errorf("a stream past the cap ended with %v, want an upstream error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotEncoding) == 0 || gotEncoding[0] != "" {
		t.Errorf("Accept-Encoding %q", gotEncoding)
	}
}
