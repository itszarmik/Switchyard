package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// scriptedResolver answers each lookup with the next of its answers (the
// last one repeating), and counts the lookups.
type scriptedResolver struct {
	mu      sync.Mutex
	answers [][]string
	err     error
	calls   int
	hosts   []string
}

func (r *scriptedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts = append(r.hosts, host)
	if r.err != nil {
		return nil, r.err
	}
	i := min(r.calls, len(r.answers)-1)
	r.calls++
	var out []net.IPAddr
	for _, s := range r.answers[i] {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

// countingListener counts accepted connections.
type countingListener struct {
	net.Listener
	accepts atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
	}
	return c, err
}

// serve serves h on l until the test ends.
func serve(t *testing.T, l net.Listener, h http.Handler) {
	t.Helper()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// listenPair listens on 127.0.0.1 and [::1] on one port, skipping the test
// when IPv6 loopback is unavailable.
func listenPair(t *testing.T) (v4, v6 *countingListener, port int) {
	t.Helper()
	for range 20 {
		l4, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port = l4.Addr().(*net.TCPAddr).Port
		l6, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port))
		if err != nil {
			_ = l4.Close()
			if strings.Contains(err.Error(), "address already in use") {
				continue
			}
			t.Skipf("no IPv6 loopback: %v", err)
		}
		v4, v6 = &countingListener{Listener: l4}, &countingListener{Listener: l6}
		t.Cleanup(func() { _ = l4.Close(); _ = l6.Close() })
		return v4, v6, port
	}
	t.Skip("no free port pair")
	return nil, nil, 0
}

func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

// get fetches url with client and returns the body, or the error.
func get(t *testing.T, client *http.Client, url string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

// loopbackPolicy is a policy under which 127.0.0.1 stands for a public
// address: opened by allow_cidrs, with plain HTTP on port.
func loopbackPolicy(t *testing.T, r Resolver, reg prometheus.Registerer, port int) *Policy {
	t.Helper()
	p, err := New(Config{AllowCIDRs: []string{"127.0.0.1/32"}, AllowHTTP: true, AllowedPorts: []int{port}},
		Options{Resolver: r, Registerer: reg})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func denied(t *testing.T, p *Policy, r Reason) float64 {
	t.Helper()
	return testutil.ToFloat64(p.denied.WithLabelValues(string(r)))
}

// TestDNSRebindingRefusedAtDialTime: the name passes the create-time check
// and first resolves to an allowed address; when it resolves to a denied
// one for the next connection (the pooled one closed), that connection is
// refused, and the denied address is never contacted.
func TestDNSRebindingRefusedAtDialTime(t *testing.T) {
	v4, v6, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(ok))
	serve(t, v6, http.HandlerFunc(ok))
	res := &scriptedResolver{answers: [][]string{{"127.0.0.1"}, {"::1"}}}
	p := loopbackPolicy(t, res, prometheus.NewRegistry(), port)
	url := "http://api.example.test:" + strconv.Itoa(port) + "/"
	if d := p.CheckURL(url); d != nil {
		t.Fatalf("CheckURL: %v", d)
	}
	client := p.Client(time.Second)
	if body, err := get(t, client, url); err != nil || body != "ok" {
		t.Fatalf("first request: %q, %v", body, err)
	}
	client.CloseIdleConnections()
	_, err := get(t, client, url)
	if r, isDenied := IsDenied(err); !isDenied || r != ReasonAddress {
		t.Fatalf("rebound request: %v", err)
	}
	if strings.Contains(err.Error(), "::1") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("the error names an address: %v", err)
	}
	if n := v6.accepts.Load(); n != 0 {
		t.Errorf("the denied address got %d connections", n)
	}
	if v4.accepts.Load() != 1 || res.calls != 2 {
		t.Errorf("accepts %d, lookups %d", v4.accepts.Load(), res.calls)
	}
	if res.hosts[0] != "api.example.test." {
		t.Errorf("resolved %q, want the rooted name", res.hosts[0])
	}
	if got := denied(t, p, ReasonAddress); got != 1 {
		t.Errorf("address denials: %v", got)
	}
}

// TestMultiAnswerSkipsDeniedAddresses: an answer with a denied and an
// allowed address reaches only the allowed one.
func TestMultiAnswerSkipsDeniedAddresses(t *testing.T) {
	v4, v6, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(ok))
	serve(t, v6, http.HandlerFunc(ok))
	res := &scriptedResolver{answers: [][]string{{"::1", "169.254.169.254", "127.0.0.1"}}}
	p := loopbackPolicy(t, res, nil, port)
	if body, err := get(t, p.Client(time.Second), "http://api.example.test:"+strconv.Itoa(port)+"/"); err != nil || body != "ok" {
		t.Fatalf("request: %q, %v", body, err)
	}
	if v6.accepts.Load() != 0 || v4.accepts.Load() != 1 {
		t.Errorf("accepts: v6 %d, v4 %d", v6.accepts.Load(), v4.accepts.Load())
	}
	if got := denied(t, p, ReasonAddress); got != 2 {
		t.Errorf("address denials: %v, want 2 (one per denied answer)", got)
	}
}

func TestDialRefusals(t *testing.T) {
	_, _, port := listenPair(t)
	ps := strconv.Itoa(port)
	dial := func(p *Policy, network, addr string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, err := p.DialContext(&net.Dialer{Timeout: time.Second})(ctx, network, addr)
		if c != nil {
			_ = c.Close()
		}
		return err
	}
	cases := []struct {
		name     string
		resolver *scriptedResolver
		network  string
		addr     string
		want     Reason
	}{
		{"only denied answers", &scriptedResolver{answers: [][]string{{"10.0.0.1", "169.254.169.254", "fd00:ec2::254"}}}, "tcp", "api.example.test:" + ps, ReasonAddress},
		{"no answer", &scriptedResolver{answers: [][]string{{}}}, "tcp", "api.example.test:" + ps, ReasonResolve},
		{"lookup error", &scriptedResolver{err: &net.DNSError{Err: "no such host", IsNotFound: true}}, "tcp", "api.example.test:" + ps, ReasonResolve},
		{"no address of the network", &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, "tcp6", "api.example.test:" + ps, ReasonResolve},
		{"port", nil, "tcp", "api.example.test:1", ReasonPort},
		{"localhost", nil, "tcp", "localhost:" + ps, ReasonHost},
		{"internal name", nil, "tcp", "metadata.google.internal:" + ps, ReasonHost},
		{"single label", nil, "tcp", "redis:" + ps, ReasonHost},
		{"decimal literal", nil, "tcp", "2130706433:" + ps, ReasonLiteralIP},
		{"short literal", nil, "tcp", "127.1:" + ps, ReasonLiteralIP},
		{"denied literal", nil, "tcp", "10.1.1.1:" + ps, ReasonLiteralIP},
		{"zone", nil, "tcp", "[fe80::1%lo0]:" + ps, ReasonLiteralIP},
		{"loopback v6 literal", nil, "tcp", "[::1]:" + ps, ReasonLiteralIP},
		{"mapped literal", nil, "tcp", "[::ffff:10.0.0.1]:" + ps, ReasonLiteralIP},
		{"udp", nil, "udp", "api.example.test:" + ps, ReasonAddress},
		{"malformed", nil, "tcp", "api.example.test", ReasonURL},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var r Resolver = noResolver{t}
			if c.resolver != nil {
				r = c.resolver
			}
			p := loopbackPolicy(t, r, nil, port)
			before := denied(t, p, c.want)
			err := dial(p, c.network, c.addr)
			got, ok := IsDenied(err)
			if !ok || got != c.want {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			var op *net.OpError
			if !errors.As(err, &op) {
				t.Errorf("not a *net.OpError: %T", err)
			}
			if denied(t, p, c.want) <= before {
				t.Errorf("reason %q not counted", c.want)
			}
		})
	}
	// An allowed literal is dialed without resolution.
	p := loopbackPolicy(t, noResolver{t}, nil, port)
	if err := dial(p, "tcp", "127.0.0.1:"+ps); err != nil {
		t.Fatalf("allowed literal: %v", err)
	}
	if err := dial(p, "tcp4", "[::ffff:127.0.0.1]:"+ps); err != nil {
		t.Fatalf("mapped allowed literal: %v", err)
	}
}

// TestControlHookRefusesDeniedAddress: the dialer's Control hook refuses a
// denied remote address even when the resolution-time check is bypassed,
// before the socket connects.
func TestControlHookRefusesDeniedAddress(t *testing.T) {
	v4, _, port := listenPair(t)
	p, err := New(Config{AllowedPorts: []int{port}}, Options{Resolver: noResolver{t}})
	if err != nil {
		t.Fatal(err)
	}
	var chained atomic.Int64
	base := &net.Dialer{Timeout: time.Second, Control: func(string, string, syscall.RawConn) error {
		chained.Add(1)
		return nil
	}}
	d := p.guardedDialer(base, nil)
	if base.ControlContext != nil || base.Control == nil {
		t.Fatal("the caller's dialer was modified")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if r, ok := IsDenied(err); !ok || r != ReasonAddress {
		t.Fatalf("direct dial: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if v4.accepts.Load() != 0 || chained.Load() != 0 {
		t.Fatalf("accepts %d, chained hook calls %d", v4.accepts.Load(), chained.Load())
	}
	// The check itself.
	for addr, want := range map[string]Reason{
		"127.0.0.1:" + strconv.Itoa(port):       ReasonAddress,
		"[::1]:" + strconv.Itoa(port):           ReasonAddress,
		"169.254.169.254:" + strconv.Itoa(port): ReasonAddress,
		"8.8.8.8:" + strconv.Itoa(port):         "",
		"8.8.8.8:443":                           ReasonPort,
		"garbage":                               ReasonAddress,
	} {
		got := Reason("")
		if err := p.control("tcp", addr, nil); err != nil {
			got, _ = IsDenied(err)
		}
		if got != want {
			t.Errorf("control(%s): got %q, want %q", addr, got, want)
		}
	}
	if err := p.control("udp", "8.8.8.8:"+strconv.Itoa(port), nil); err == nil {
		t.Error("control allowed udp")
	}
	// With the address opened, the caller's hook runs after the policy's.
	q := loopbackPolicy(t, noResolver{t}, nil, port)
	c, err := q.guardedDialer(base, nil).DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if chained.Load() != 1 {
		t.Fatalf("chained hook calls: %d", chained.Load())
	}
}

// TestTransportIgnoresProxyFromEnvironment: the proxy variables are never
// used, so the guard sees the address it connects to.
func TestTransportIgnoresProxyFromEnvironment(t *testing.T) {
	v4, _, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(ok))
	proxy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl := &countingListener{Listener: proxy}
	serve(t, pl, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "proxy") }))
	for _, v := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(v, "http://"+proxy.Addr().String())
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	tr := p.Transport(time.Second)
	if tr.Proxy != nil {
		t.Fatal("the transport has a proxy function")
	}
	body, err := get(t, &http.Client{Transport: tr}, "http://api.example.test:"+strconv.Itoa(port)+"/")
	if err != nil || body != "ok" {
		t.Fatalf("request: %q, %v", body, err)
	}
	if pl.accepts.Load() != 0 {
		t.Fatalf("the proxy got %d connections", pl.accepts.Load())
	}
}

func TestRedirectsRefused(t *testing.T) {
	v4, _, port := listenPair(t)
	var other atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	mux.HandleFunc("/other", func(w http.ResponseWriter, _ *http.Request) {
		other.Add(1)
		_, _ = io.WriteString(w, "other")
	})
	serve(t, v4, mux)
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.example.test:"+strconv.Itoa(port)+"/", nil)
	resp, err := p.Client(time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || other.Load() != 0 {
		t.Fatalf("status %d, target hits %d", resp.StatusCode, other.Load())
	}
	if got := denied(t, p, ReasonRedirect); got != 1 {
		t.Fatalf("redirect denials: %v", got)
	}
	if !errors.Is(CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatal("package CheckRedirect follows redirects")
	}
}

// TestDefaultPolicyRefusesLoopbackHTTP: a plain HTTP server on loopback, as
// the wire fakes are, is refused by the default policy for its scheme,
// port and address, and is reachable only once all three are allowed.
func TestDefaultPolicyRefusesLoopbackHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(ok))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	def := mustPolicy(t, Config{})
	if d := def.CheckURL(srv.URL); d == nil || d.Reason != ReasonScheme {
		t.Fatalf("CheckURL under the default policy: %v", d)
	}
	if _, err := get(t, def.Client(time.Second), srv.URL); err == nil {
		t.Fatal("the default policy reached loopback")
	} else if r, _ := IsDenied(err); r != ReasonPort {
		t.Fatalf("default policy: %v", err)
	}
	// HTTP and the port allowed, the address still denied.
	half := mustPolicy(t, Config{AllowHTTP: true, AllowedPorts: []int{port}})
	if d := half.CheckURL(srv.URL); d == nil || d.Reason != ReasonLiteralIP {
		t.Fatalf("CheckURL without allow_cidrs: %v", d)
	}
	if _, err := get(t, half.Client(time.Second), srv.URL); err == nil {
		t.Fatal("loopback reached without allow_cidrs")
	} else if r, _ := IsDenied(err); r != ReasonLiteralIP {
		t.Fatalf("without allow_cidrs: %v", err)
	}
	// Everything the fakes need.
	open := mustPolicy(t, Config{AllowHTTP: true, AllowedPorts: []int{port}, AllowCIDRs: []string{"127.0.0.0/8", "::1/128"}})
	if d := open.CheckURL(srv.URL); d != nil {
		t.Fatalf("CheckURL with the allowances: %v", d)
	}
	if body, err := get(t, open.Client(time.Second), srv.URL); err != nil || body != "ok" {
		t.Fatalf("with the allowances: %q, %v", body, err)
	}
}

// TestCertificatesVerified: a server whose certificate the system does not
// trust is refused; nothing turns verification off.
func TestCertificatesVerified(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(ok))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	p := mustPolicy(t, Config{AllowedPorts: []int{port}, AllowCIDRs: []string{"127.0.0.0/8"}})
	tr := p.Transport(time.Second)
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("TLS config: %+v", tr.TLSClientConfig)
	}
	if tr.MaxResponseHeaderBytes != MaxResponseHeaderBytes || tr.TLSHandshakeTimeout != time.Second {
		t.Fatalf("transport: header cap %d, handshake %s", tr.MaxResponseHeaderBytes, tr.TLSHandshakeTimeout)
	}
	_, err := get(t, &http.Client{Transport: tr}, srv.URL)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("untrusted certificate: %v", err)
	}
	if _, isDenied := IsDenied(err); isDenied {
		t.Fatalf("a certificate error counted as an egress denial: %v", err)
	}
}

func TestResponseHeadersCapped(t *testing.T) {
	v4, _, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Big", strings.Repeat("a", MaxResponseHeaderBytes+1024))
		_, _ = io.WriteString(w, "ok")
	}))
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	if _, err := get(t, p.Client(time.Second), "http://api.example.test:"+strconv.Itoa(port)+"/"); err == nil {
		t.Fatal("an oversized header block was accepted")
	}
}

func TestDialHonorsContext(t *testing.T) {
	_, _, port := listenPair(t)
	block := make(chan struct{})
	r := resolverFunc(func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-block:
			return nil, nil
		}
	})
	defer close(block)
	p := loopbackPolicy(t, r, nil, port)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := p.DialContext(nil)(ctx, "tcp", "api.example.test:"+strconv.Itoa(port))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if _, isDenied := IsDenied(err); isDenied {
		t.Fatal("a canceled lookup counted as a denial")
	}
}

type resolverFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

func (f resolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

// TestNetworkHas covers the address-family filter.
func TestNetworkHas(t *testing.T) {
	v4, v6 := netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700::1")
	mapped := netip.MustParseAddr("::ffff:8.8.8.8")
	if !networkHas("tcp4", v4) || networkHas("tcp4", v6) || !networkHas("tcp4", mapped) ||
		networkHas("tcp6", v4) || !networkHas("tcp6", v6) || !networkHas("tcp", v4) || !networkHas("tcp", v6) {
		t.Fatal("networkHas")
	}
}
