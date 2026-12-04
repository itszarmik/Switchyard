package egress

// Regression tests of the P17 review, round 1 (findings A1–A4, A8, and
// concerns C4–C6, C8, C9 of review A).

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestMetadataHardDeniedWhateverAllowCIDRs (A1): the cloud metadata and
// link-local addresses stay denied when allow_cidrs opens a range that
// contains them, and in the IPv6 forms that embed them; only an allow_cidrs
// entry no broader than /8 (IPv4) or /32 (IPv6) is accepted.
func TestMetadataHardDeniedWhateverAllowCIDRs(t *testing.T) {
	for _, c := range []struct{ allow, addr string }{
		{"100.64.0.0/10", "100.100.100.200"}, // Alibaba Cloud
		{"100.100.0.0/16", "100.100.100.200"},
		{"fd00:ec2::/32", "fd00:ec2::254"}, // AWS IMDS over IPv6
		{"169.254.0.0/16", "169.254.169.254"},
		{"169.254.0.0/16", "169.254.170.2"}, // ECS task credentials
		{"169.254.169.0/24", "169.254.169.254"},
		{"192.0.0.0/24", "192.0.0.192"}, // Oracle Cloud
		{"fe80::/64", "fe80::1"},
		{"64:ff9b::/96", "64:ff9b::a9fe:a9fe"},  // NAT64 of 169.254.169.254
		{"2002:a9fe::/32", "2002:a9fe:a9fe::1"}, // 6to4 of 169.254.169.254
	} {
		p := mustPolicy(t, Config{AllowCIDRs: []string{c.allow}})
		if r := p.CheckAddr(netip.MustParseAddr(c.addr), 443); r != ReasonAddress {
			t.Errorf("allow_cidrs %s: %s allowed (got %q)", c.allow, c.addr, r)
		}
	}
	// The rest of an opened range is open.
	p := mustPolicy(t, Config{AllowCIDRs: []string{"100.64.0.0/10"}})
	if r := p.CheckAddr(netip.MustParseAddr("100.64.1.2"), 443); r != "" {
		t.Errorf("100.64.1.2 with 100.64.0.0/10 open: %q", r)
	}
	for _, broad := range []string{"0.0.0.0/0", "::/0", "0.0.0.0/7", "fc00::/7", "fd00::/8", "2000::/3", "::ffff:0.0.0.0/96"} {
		if probs := Check(Config{AllowCIDRs: []string{broad}}); len(probs) != 1 || !strings.Contains(probs[0].Message, "broader than") {
			t.Errorf("Check(allow_cidrs %s) = %+v, want one 'broader than' problem", broad, probs)
		}
	}
	for _, ok := range []string{"10.0.0.0/8", "10.200.0.0/16", "fd12:3456::/32", "2001:db8:1::/48"} {
		if probs := Check(Config{AllowCIDRs: []string{ok}}); len(probs) != 0 {
			t.Errorf("Check(allow_cidrs %s) = %+v", ok, probs)
		}
	}
	// deny_cidrs may be as broad as the operator likes.
	if probs := Check(Config{DenyCIDRs: []string{"0.0.0.0/0", "::/0"}}); len(probs) != 0 {
		t.Errorf("Check(deny_cidrs) = %+v", probs)
	}
}

// recordingResolver records the names it is asked for and answers with a
// denied address, so that nothing is dialed.
type recordingResolver struct {
	mu    sync.Mutex
	names []string
}

func (r *recordingResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	r.names = append(r.names, host)
	r.mu.Unlock()
	return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
}

// TestResolverGetsRootedName (A2): host names are looked up fully
// qualified, so that resolv.conf search domains (a Kubernetes pod's
// <ns>.svc.cluster.local) never turn "redis.prod" into a cluster service.
func TestResolverGetsRootedName(t *testing.T) {
	r := &recordingResolver{}
	p, err := New(Config{}, Options{Resolver: r})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, host := range []string{"redis.prod", "kubernetes.default", "api.example.com", "api.example.com."} {
		if c, _ := p.DialContext(&net.Dialer{Timeout: time.Second})(ctx, "tcp", host+":443"); c != nil {
			_ = c.Close()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	want := []string{"redis.prod.", "kubernetes.default.", "api.example.com.", "api.example.com."}
	if strings.Join(r.names, " ") != strings.Join(want, " ") {
		t.Errorf("resolver asked for %q, want %q", r.names, want)
	}
}

// TestNAT64EmbeddedPositions (A3): with the NAT64 prefixes opened, the
// IPv4 address an address embeds is read where RFC 6052 puts it: the last
// 32 bits for 64:ff9b::/96; bits 48–63 and 72–87 for the local-use
// 64:ff9b:1::/48 (and the last 32 bits when it is used as a /96).
func TestNAT64EmbeddedPositions(t *testing.T) {
	p := mustPolicy(t, Config{AllowCIDRs: []string{"64:ff9b:1::/48", "64:ff9b::/96"}})
	for _, c := range []struct {
		addr  string
		allow bool
	}{
		{"64:ff9b:1:7f00:0:100:808:808", false},   // /48: 127.0.0.1 (suffix 8.8.8.8 ignored by the translator)
		{"64:ff9b:1:a9fe:a9:fe00:808:808", false}, // /48: 169.254.169.254
		{"64:ff9b:1:808:8:800::", true},           // /48: 8.8.8.8
		{"64:ff9b:1:808:8:800:7f00:1", false},     // /48 8.8.8.8, but a loopback suffix
		{"64:ff9b:1::808:808", true},              // /96 form: 8.8.8.8
		{"64:ff9b:1::7f00:1", false},              // /96 form: 127.0.0.1
		{"64:ff9b::808:808", true},                // well-known /96: 8.8.8.8
		{"64:ff9b::a00:1", false},                 // well-known /96: 10.0.0.1
	} {
		r := p.CheckAddr(netip.MustParseAddr(c.addr), 443)
		if (r == "") != c.allow {
			t.Errorf("%s: got %q, want allowed=%v", c.addr, r, c.allow)
		}
	}
}

// TestIPv6OnlyGlobalUnicastByDefault (A4): IPv6 is allowed by default only
// inside global unicast 2000::/3, minus the special ranges; the
// IPv4-translated form embeds an IPv4 address that is checked when
// allow_cidrs opens it.
func TestIPv6OnlyGlobalUnicastByDefault(t *testing.T) {
	p := mustPolicy(t, Config{})
	for _, s := range []string{
		"::ffff:0:7f00:1",    // SIIT 127.0.0.1
		"::ffff:0:a9fe:a9fe", // SIIT 169.254.169.254
		"::ffff:0:808:808",   // SIIT 8.8.8.8: outside 2000::/3
		"3fff::1",            // documentation (RFC 9637)
		"5f00::1",            // SRv6 SIDs
		"4000::1",            // outside 2000::/3
		"::1:0:0:1",          // reserved ::/8, outside ::/96
		"2001:2::1",          // benchmarking
		"e000::1",
	} {
		if r := p.CheckAddr(netip.MustParseAddr(s), 443); r != ReasonAddress {
			t.Errorf("%s allowed (got %q)", s, r)
		}
	}
	for _, s := range []string{"2606:4700:4700::1111", "2a00:1450:4001:800::200e", "2001:4860:4860::8888"} {
		if r := p.CheckAddr(netip.MustParseAddr(s), 443); r != "" {
			t.Errorf("%s denied (%q)", s, r)
		}
	}
	siit := mustPolicy(t, Config{AllowCIDRs: []string{"::ffff:0:0:0/96"}})
	if r := siit.CheckAddr(netip.MustParseAddr("::ffff:0:808:808"), 443); r != "" {
		t.Errorf("SIIT 8.8.8.8 with the range open: %q", r)
	}
	if r := siit.CheckAddr(netip.MustParseAddr("::ffff:0:7f00:1"), 443); r != ReasonAddress {
		t.Errorf("SIIT 127.0.0.1 with the range open: %q", r)
	}
	// A range outside global unicast opens with allow_cidrs.
	if r := mustPolicy(t, Config{AllowCIDRs: []string{"4000::/32"}}).CheckAddr(netip.MustParseAddr("4000::1"), 443); r != "" {
		t.Errorf("4000::1 with 4000::/32 open: %q", r)
	}
}

// TestISATAPEmbeddedIPv4 (C8): an ISATAP interface identifier (0:5efe or
// 200:5efe and an IPv4 address) under any prefix embeds an IPv4 address
// that is checked.
func TestISATAPEmbeddedIPv4(t *testing.T) {
	p := mustPolicy(t, Config{})
	for _, c := range []struct {
		addr  string
		allow bool
	}{
		{"2001:4860:1::5efe:7f00:1", false},        // 127.0.0.1
		{"2001:4860:1::200:5efe:a9fe:a9fe", false}, // 169.254.169.254
		{"2001:4860:1::5efe:a00:1", false},         // 10.0.0.1
		{"2001:4860:1::5efe:808:808", true},        // 8.8.8.8
		{"2001:4860:1::100:5efe:7f00:1", true},     // not an ISATAP identifier
	} {
		r := p.CheckAddr(netip.MustParseAddr(c.addr), 443)
		if (r == "") != c.allow {
			t.Errorf("%s: got %q, want allowed=%v", c.addr, r, c.allow)
		}
	}
}

// blockingResolver answers only when its context ends.
type blockingResolver struct{}

func (blockingResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestDialDeadlineCoversLookupAndAttempts (C4, C5): the dialer's timeout
// bounds the whole dial: a lookup that never answers ends with it, and
// every address attempt shares its one deadline.
func TestDialDeadlineCoversLookupAndAttempts(t *testing.T) {
	p, err := New(Config{}, Options{Resolver: blockingResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = p.DialContext(&net.Dialer{Timeout: 100 * time.Millisecond})(context.Background(), "tcp", "slow.example.com:443")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("a never-answering lookup: %v after %s", err, time.Since(start))
	}

	// Two allowed addresses: each attempt's context carries the one
	// deadline of the dial.
	res := &scriptedResolver{answers: [][]string{{"10.1.0.1", "10.1.0.2"}}}
	q, err := New(Config{AllowCIDRs: []string{"10.0.0.0/8"}}, Options{Resolver: res})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var deadlines []time.Time
	base := &net.Dialer{Timeout: time.Minute, ControlContext: func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
		d, _ := ctx.Deadline()
		mu.Lock()
		deadlines = append(deadlines, d)
		mu.Unlock()
		return errors.New("stop")
	}}
	before := time.Now()
	_, _ = q.DialContext(base)(context.Background(), "tcp", "two.example.com:443")
	mu.Lock()
	defer mu.Unlock()
	if len(deadlines) != 2 || !deadlines[0].Equal(deadlines[1]) || deadlines[0].After(before.Add(time.Minute+time.Second)) {
		t.Errorf("attempt deadlines %v, want one shared deadline within the timeout", deadlines)
	}
}

// TestTransportNoCompression (A8): the guarded transport requests no
// compression and inflates nothing, so the bytes a cap counts are the
// bytes the endpoint sent.
func TestTransportNoCompression(t *testing.T) {
	var bomb bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&bomb, gzip.BestCompression)
	chunk := bytes.Repeat([]byte(":\n"), 1<<19) // SSE comments, 1 MiB
	for range 100 {
		_, _ = zw.Write(chunk)
	}
	_ = zw.Close()
	wire := bomb.Len()
	v4, _, port := listenPair(t)
	var asked atomic.Value
	serve(t, v4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(bomb.Bytes())
	}))
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	if !p.Transport(time.Second).DisableCompression {
		t.Error("Transport does not disable compression")
	}
	for name, rt := range map[string]http.RoundTripper{
		"Transport":    p.Transport(time.Second),
		"RoundTripper": p.RoundTripper(time.Second, TransportOptions{MaxResponseBytes: 1 << 30}),
	} {
		req, _ := http.NewRequest(http.MethodPost, "http://api.example.test:"+strconv.Itoa(port)+"/v1/chat/completions", nil)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := (&http.Client{Transport: rt, CheckRedirect: p.CheckRedirect}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if a, _ := asked.Load().(string); a != "" || n != int64(wire) {
			t.Errorf("%s: Accept-Encoding %q sent; %d bytes on the wire read as %d", name, a, wire, n)
		}
	}
}

// TestRoundTripperResponseCap (A8): a response body, a stream's included,
// fails with ErrResponseTooLarge past MaxResponseBytes; one at the cap
// reads whole.
func TestRoundTripperResponseCap(t *testing.T) {
	v4, _, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			_, _ = w.Write(bytes.Repeat([]byte("a"), 1000))
		case "/big":
			_, _ = w.Write(bytes.Repeat([]byte("a"), 5000))
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			for range 200 {
				if _, err := w.Write([]byte(": keep-alive comment\n\n")); err != nil {
					return
				}
				fl.Flush()
			}
		}
	}))
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	client := &http.Client{Transport: p.RoundTripper(time.Second, TransportOptions{MaxResponseBytes: 1000}), CheckRedirect: p.CheckRedirect}
	base := "http://api.example.test:" + strconv.Itoa(port)
	read := func(path string) (int, error) {
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return len(b), err
	}
	if n, err := read("/exact"); err != nil || n != 1000 {
		t.Errorf("at the cap: %d bytes, %v", n, err)
	}
	for _, path := range []string{"/big", "/stream"} {
		if n, err := read(path); !errors.Is(err, ErrResponseTooLarge) || n > 1000 {
			t.Errorf("%s: %d bytes, %v; want ErrResponseTooLarge after at most 1000", path, n, err)
		}
	}
}

// TestRoundTripperMaxConnsPerHost (C9): at most MaxConnsPerHost
// connections to an endpoint; a further request waits for one.
func TestRoundTripperMaxConnsPerHost(t *testing.T) {
	v4, _, port := listenPair(t)
	release := make(chan struct{})
	var inFlight, peak atomic.Int32
	serve(t, v4, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
		_, _ = w.Write([]byte("ok"))
	}))
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	rt := p.RoundTripper(5*time.Second, TransportOptions{MaxConnsPerHost: 1})
	if tr, ok := rt.(*http.Transport); !ok || tr.MaxConnsPerHost != 1 || !tr.DisableCompression {
		t.Fatalf("transport %T", rt)
	}
	client := &http.Client{Transport: rt}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if body, err := get(t, client, "http://api.example.test:"+strconv.Itoa(port)+"/"); err != nil || body != "ok" {
				t.Errorf("%q %v", body, err)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if peak.Load() != 1 || v4.accepts.Load() != 1 {
		t.Errorf("peak %d concurrent requests on %d connections, want 1 on 1", peak.Load(), v4.accepts.Load())
	}
}

// TestRoundTripperCloseIdleConnections: the capped transport passes
// CloseIdleConnections on, so that a replaced endpoint's pool is closed.
func TestRoundTripperCloseIdleConnections(t *testing.T) {
	v4, _, port := listenPair(t)
	serve(t, v4, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	p := loopbackPolicy(t, &scriptedResolver{answers: [][]string{{"127.0.0.1"}}}, nil, port)
	client := &http.Client{Transport: p.RoundTripper(time.Second, TransportOptions{MaxResponseBytes: 1 << 20})}
	url := "http://api.example.test:" + strconv.Itoa(port) + "/"
	for range 2 {
		if _, err := get(t, client, url); err != nil {
			t.Fatal(err)
		}
	}
	if v4.accepts.Load() != 1 {
		t.Fatalf("%d connections before closing, want 1 pooled", v4.accepts.Load())
	}
	client.CloseIdleConnections()
	if _, err := get(t, client, url); err != nil {
		t.Fatal(err)
	}
	if v4.accepts.Load() != 2 {
		t.Errorf("%d connections after CloseIdleConnections, want 2", v4.accepts.Load())
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDialRefusalLoggedAtInfo (C6): a dial-time refusal is logged at info
// level with the reason, the host and the transport's attributes (the
// tenant and endpoint), never the address; a URL check stays at debug.
func TestDialRefusalLoggedAtInfo(t *testing.T) {
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p, err := New(Config{AllowHTTP: true, AllowedPorts: []int{8080}}, Options{
		Resolver: &scriptedResolver{answers: [][]string{{"10.9.8.7"}}}, Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: p.RoundTripper(time.Second, TransportOptions{
		LogAttrs: []slog.Attr{slog.String("tenant", "acme"), slog.String("endpoint", "e1")},
	})}
	if _, err := get(t, client, "http://internal-ish.example.com:8080/"); err == nil {
		t.Fatal("a denied address was reached")
	}
	_ = p.CheckURL("https://localhost/")
	out := logs.String()
	for _, want := range []string{`"level":"INFO"`, `"reason":"address"`, `"host":"internal-ish.example.com"`, `"tenant":"acme"`, `"endpoint":"e1"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "10.9.8.7") {
		t.Errorf("the log names the address:\n%s", out)
	}
	if strings.Contains(out, `"reason":"host"`) {
		t.Errorf("a URL check refusal was logged at info:\n%s", out)
	}
}
