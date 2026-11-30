package server

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestAdminRefusesBrowsers: an /admin/v1/* request that carries Origin or
// a cross-site Sec-Fetch-Site gets 403 cross_site_request, and one with a
// body that is not JSON gets 415, both audited and before the handler
// runs; curl-like requests (no Origin, no Sec-Fetch-Site, JSON or no
// body) and the routes outside /admin/v1/ are unaffected.
func TestAdminRefusesBrowsers(t *testing.T) {
	s, logs := newTestServer(t, nil)
	reached := 0
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		w.WriteHeader(http.StatusNoContent)
	})
	s.HandleAdmin("POST /admin/v1/thing", ok)
	s.HandleAdmin("GET /admin/v1/thing", ok)
	s.HandleAdmin("POST /other", ok)
	startServer(t, s)
	c := newClient(t)
	admin := "http://" + s.AdminAddr()
	tests := []struct {
		name, method, path, body string
		header                   []string
		status                   int
		code                     string
	}{
		{"curl, JSON", "POST", "/admin/v1/thing", `{}`, []string{"Content-Type", "application/json"}, 204, ""},
		{"JSON with charset", "POST", "/admin/v1/thing", `{}`, []string{"Content-Type", "application/json; charset=utf-8"}, 204, ""},
		{"no body, no type (rotate, reload)", "POST", "/admin/v1/thing", "", nil, 204, ""},
		{"GET", "GET", "/admin/v1/thing", "", nil, 204, ""},
		{"user-initiated fetch", "GET", "/admin/v1/thing", "", []string{"Sec-Fetch-Site", "none"}, 204, ""},
		{"same-origin fetch", "POST", "/admin/v1/thing", `{}`, []string{"Sec-Fetch-Site", "same-origin", "Content-Type", "application/json"}, 204, ""},
		{"curl's default form type", "POST", "/admin/v1/thing", `{}`, []string{"Content-Type", "application/x-www-form-urlencoded"}, 415, "unsupported_media_type"},
		{"text/plain simple request", "POST", "/admin/v1/thing", `{}`, []string{"Content-Type", "text/plain;charset=UTF-8"}, 415, "unsupported_media_type"},
		{"a body without a type", "POST", "/admin/v1/thing", `{}`, nil, 415, "unsupported_media_type"},
		{"Origin", "POST", "/admin/v1/thing", `{}`, []string{"Origin", "https://evil.example", "Content-Type", "application/json"}, 403, "cross_site_request"},
		{"null Origin", "GET", "/admin/v1/thing", "", []string{"Origin", "null"}, 403, "cross_site_request"},
		{"cross-site", "GET", "/admin/v1/thing", "", []string{"Sec-Fetch-Site", "cross-site"}, 403, "cross_site_request"},
		{"same-site", "GET", "/admin/v1/thing", "", []string{"Sec-Fetch-Site", "same-site"}, 403, "cross_site_request"},
		{"outside /admin/v1/", "POST", "/other", `x`, []string{"Origin", "https://evil.example"}, 204, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := reached
			var body io.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			}
			req, err := http.NewRequest(tt.method, admin+tt.path, body)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i+1 < len(tt.header); i += 2 {
				req.Header.Set(tt.header[i], tt.header[i+1])
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tt.status {
				t.Fatalf("status %d %s, want %d", resp.StatusCode, b, tt.status)
			}
			if tt.code == "" {
				return
			}
			var env struct{ Error struct{ Code, Type string } }
			if json.Unmarshal(b, &env) != nil || env.Error.Code != tt.code || env.Error.Type != "invalid_request_error" {
				t.Errorf("body %s, want code %s", b, tt.code)
			}
			if reached != before {
				t.Error("the handler ran")
			}
			if !strings.Contains(logs.String(), `"action":"admin.request","result":"rejected"`) || !strings.Contains(logs.String(), `"reason":"`+tt.code+`"`) {
				t.Errorf("no audit line for the refusal:\n%s", logs.String())
			}
		})
	}
}

// countingGuard counts the admin authentications reported to it.
type countingGuard struct{ failed, ok int }

func (g *countingGuard) Check(_ http.ResponseWriter, _ *http.Request, authenticated bool) bool {
	if authenticated {
		g.ok++
	} else {
		g.failed++
	}
	return true
}

// TestAdminGuardSecondRound (the review's N4): the Host check on a
// loopback admin listener refuses rebound names; the browser checks run
// before the token's, so a page never charges the failed-token guard; a
// chunked empty body needs no content type, and a chunked body keeps its
// first byte; the refusal's audit line names the route, never the path.
func TestAdminGuardSecondRound(t *testing.T) {
	const token = "adm-0f3c9e1d7b5a4c2e8d6f"
	guard := &countingGuard{}
	s, logs := newTestServer(t, func(o *Options) { o.AdminToken = token })
	s.SetAdminGuard(guard)
	var got []string
	s.HandleAdmin("POST /admin/v1/things/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	startServer(t, s)
	c := newClient(t)
	admin := "http://" + s.AdminAddr()
	_, port, _ := strings.Cut(s.AdminAddr(), ":")
	send := func(host, path string, body io.Reader, chunked bool, header ...string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, admin+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		if chunked {
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var env struct{ Error struct{ Code string } }
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &env)
		return resp.StatusCode, env.Error.Code
	}
	for _, c := range []struct {
		host string
		want int
	}{
		{"", 204}, {"localhost:" + port, 204}, {"LOCALHOST", 204}, {"127.0.0.1", 204}, {"[::1]:" + port, 204},
		{"evil.example:" + port, 403}, {"evil.example", 403}, {"127.0.0.2:" + port, 403}, {"localhost.evil.example", 403},
	} {
		if st, code := send(c.host, "/admin/v1/things/x", nil, false); st != c.want || (c.want == 403 && code != "invalid_host") {
			t.Errorf("Host %q: %d %s, want %d", c.host, st, code, c.want)
		}
	}
	// A cross-site request with a wrong token: refused before the token
	// check, so the guard sees nothing.
	before := *guard
	req, _ := http.NewRequest(http.MethodPost, admin+"/admin/v1/things/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || *guard != before {
		t.Errorf("cross-site with a wrong token: %d, guard %+v -> %+v; want 403 and no guard call", resp.StatusCode, before, *guard)
	}
	// Chunked bodies.
	if st, _ := send("", "/admin/v1/things/x", io.MultiReader(), true); st != http.StatusNoContent {
		t.Errorf("chunked empty body without a type: %d, want 204", st)
	}
	if st, code := send("", "/admin/v1/things/x", io.MultiReader(strings.NewReader("{}")), true); st != http.StatusUnsupportedMediaType || code != "unsupported_media_type" {
		t.Errorf("chunked body without a type: %d %s, want 415", st, code)
	}
	got = nil
	if st, _ := send("", "/admin/v1/things/x", io.MultiReader(strings.NewReader(`{"a":1}`)), true, "Content-Type", "application/json"); st != http.StatusNoContent || len(got) != 1 || got[0] != `{"a":1}` {
		t.Errorf("chunked JSON body: %d, handler read %q", st, got)
	}
	// The audit line names the route, not the raw path.
	send("", "/admin/v1/things/secret-looking%0Apath", nil, false, "Origin", "null")
	var audits []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, `"msg":"audit"`) {
			audits = append(audits, line)
		}
	}
	all := strings.Join(audits, "\n")
	if !strings.Contains(all, `"route":"POST /admin/v1/things/{id}"`) || strings.Contains(all, "secret-looking") || strings.Contains(all, `"path"`) {
		t.Errorf("audit lines:\n%s", all)
	}
}

// TestAdminHostCheckOnlyOnLoopback: a listener on every interface (which
// needs the admin token) does not check Host: operators reach it by name.
func TestAdminHostCheckOnlyOnLoopback(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:9090": true, "localhost:9090": true, "[::1]:9090": true, ":9090": false, "0.0.0.0:9090": false, "10.0.0.5:9090": false} {
		if got := loopbackAdminHosts(addr) != nil; got != want {
			t.Errorf("%s: host check %v, want %v", addr, got, want)
		}
	}
}

// rawAdmin sends a raw HTTP/1.1 request head to the admin listener and
// returns the status line it gets within wait, or the error.
func rawAdmin(t *testing.T, s *Server, head string, wait time.Duration) (string, error) {
	t.Helper()
	conn, err := net.Dial("tcp", s.AdminAddr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	return bufio.NewReader(conn).ReadString('\n')
}

// TestUnauthenticatedChunkedNotRead (the review's N6 probe): an
// unauthenticated client that sends chunked headers and then nothing gets
// its 401 at once: the media-type check, which may read a byte of the
// body, runs only after the admin token's. An authenticated one that
// stalls is cut off by the peek's read deadline instead of holding the
// handler.
func TestUnauthenticatedChunkedNotRead(t *testing.T) {
	const token = "probe-admin-token-0123456789abcdef"
	prev := peekTimeout
	peekTimeout = 200 * time.Millisecond
	t.Cleanup(func() { peekTimeout = prev })
	s, _ := newTestServer(t, nil)
	s.SetAdminToken(token)
	s.HandleAdmin("POST /admin/v1/thing", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	startServer(t, s)
	head := "POST /admin/v1/thing HTTP/1.1\r\nHost: " + s.AdminAddr() + "\r\nTransfer-Encoding: chunked\r\nContent-Type: application/json\r\n"
	start := time.Now()
	line, err := rawAdmin(t, s, head+"\r\n", 2*time.Second)
	if err != nil || !strings.Contains(line, "401") || time.Since(start) > time.Second {
		t.Errorf("unauthenticated, chunked, no body sent: %q (%v) after %s; want an immediate 401", line, err, time.Since(start))
	}
	// With the token, the stall ends at the peek's deadline: the handler
	// meets the broken body (400 here) instead of waiting forever.
	start = time.Now()
	line, err = rawAdmin(t, s, head+"Authorization: Bearer "+token+"\r\n\r\n", 5*time.Second)
	if err != nil || strings.Contains(line, "204") {
		t.Errorf("authenticated stalled chunked request: %q (%v) after %s; want an answer once the peek times out", line, err, time.Since(start))
	}
	t.Logf("authenticated stall answered %q after %s (peek timeout %s)", strings.TrimSpace(line), time.Since(start).Round(time.Millisecond), peekTimeout)
}
