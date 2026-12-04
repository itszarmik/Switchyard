package egress

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCheckURLDefaultPolicy(t *testing.T) {
	p := mustPolicy(t, Config{})
	cases := []struct {
		url  string
		want Reason
	}{
		// Allowed.
		{"https://api.example.com/v1", ""},
		{"https://my-resource.openai.azure.com/openai/v1/", ""},
		{"https://API.Example.COM/v1", ""},  // case is ignored
		{"https://api.example.com./v1", ""}, // one trailing dot
		{"https://api.example.com:443/v1", ""},
		{"https://8.8.8.8/v1", ""},                // a public literal IPv4 address
		{"https://[2606:4700:4700::1111]/v1", ""}, // a public literal IPv6 address
		{"https://my_host.example.com", ""},       // underscores occur in real names
		// Scheme.
		{"http://api.example.com/v1", ReasonScheme},
		{"ftp://api.example.com/", ReasonScheme},
		{"file:///etc/passwd", ReasonURL},
		{"gopher://api.example.com:443/", ReasonScheme},
		{"HTTPS://api.example.com/", ""}, // the parser lowercases the scheme
		// Shape.
		{"", ReasonURL},
		{"api.example.com/v1", ReasonURL},
		{"//api.example.com/v1", ReasonScheme},
		{"https:api.example.com", ReasonURL},
		{"https:///v1", ReasonURL},
		{"https://api.example.com/v1?x=1", ReasonURL},
		{"https://api.example.com/v1?", ReasonURL},
		{"https://api.example.com/v1#frag", ReasonURL},
		{"https://api.example.com/v1#", ReasonURL},
		{"https://api.example.com/ v1", ReasonURL},
		{"https://api.example.com\\@127.0.0.1/", ReasonURL},
		{"https://api.example.com/\x00", ReasonURL},
		// Credentials.
		{"https://user:pass@api.example.com/", ReasonUserinfo},
		{"https://user@api.example.com/", ReasonUserinfo},
		{"https://@api.example.com/", ReasonUserinfo},
		{"https://api.example.com@127.0.0.1/", ReasonUserinfo},
		// Port.
		{"https://api.example.com:8443/", ReasonPort},
		{"https://api.example.com:0/", ReasonPort},
		{"https://api.example.com:65536/", ReasonPort},
		{"https://api.example.com:/", ReasonPort},
		{"https://api.example.com:abc/", ReasonURL},
		{"https://api.example.com:-1/", ReasonURL},
		// Host names.
		{"https://localhost/", ReasonHost},
		{"https://localhost./", ReasonHost},
		{"https://LOCALHOST/", ReasonHost},
		{"https://api.localhost/", ReasonHost},
		{"https://metadata/", ReasonHost},
		{"https://metadata.google.internal/", ReasonHost},
		{"https://metadata.example.com/", ReasonHost},
		{"https://foo.internal/", ReasonHost},
		{"https://ip-10-0-0-1.ec2.internal/", ReasonHost},
		{"https://x.local/", ReasonHost},
		{"https://postgres.default.svc.cluster.local/", ReasonHost},
		{"https://postgres.default.svc/", ReasonHost},
		{"https://router.home.arpa/", ReasonHost},
		{"https://box.localdomain/", ReasonHost},
		{"https://intranet/", ReasonHost},
		{"https://redis/", ReasonHost}, // a single label: search domains
		{"https://api..example.com/", ReasonHost},
		{"https://api.example.com../", ReasonLiteralIP},
		{"https://-api.example.com/", ReasonHost},
		{"https://api-.example.com/", ReasonHost},
		{"https://ex%61mple.com/", ReasonURL},
		{"https://bücher.example/", ReasonHost}, // send IDNs as punycode
		{"https://xn--bcher-kva.example/", ""},
		// Literal IPv4 addresses, canonical and not.
		{"https://127.0.0.1/", ReasonLiteralIP},
		{"https://10.0.0.1/", ReasonLiteralIP},
		{"https://169.254.169.254/latest/meta-data", ReasonLiteralIP},
		{"https://0.0.0.0/", ReasonLiteralIP},
		{"https://2130706433/", ReasonLiteralIP}, // 127.0.0.1 in decimal
		{"https://134744072/", ReasonLiteralIP},  // 8.8.8.8 in decimal: refused too
		{"https://0x7f000001/", ReasonLiteralIP},
		{"https://0x7f.1/", ReasonLiteralIP},
		{"https://0177.0.0.1/", ReasonLiteralIP},
		{"https://127.1/", ReasonLiteralIP},
		{"https://127.0.1/", ReasonLiteralIP},
		{"https://08.08.08.08/", ReasonLiteralIP},
		{"https://1.2.3.999/", ReasonLiteralIP},
		{"https://8.8.8.8./", ""},
		{"https://example.123/", ReasonLiteralIP},
		// Literal IPv6 addresses.
		{"https://[::1]/", ReasonLiteralIP},
		{"https://[::]/", ReasonLiteralIP},
		{"https://[fe80::1%25en0]/", ReasonLiteralIP},
		{"https://[fe80::1]/", ReasonLiteralIP},
		{"https://[2606:4700:4700::1111%25en0]/", ReasonLiteralIP}, // a zone, even on a public address
		{"https://[::ffff:127.0.0.1]/", ReasonLiteralIP},
		{"https://[::ffff:7f00:1]/", ReasonLiteralIP},
		{"https://[64:ff9b::a9fe:a9fe]/", ReasonLiteralIP},
		{"https://[2002:a9fe:a9fe::1]/", ReasonLiteralIP},
		{"https://[fd00:ec2::254]/", ReasonLiteralIP},
		{"https://[127.0.0.1]/", ReasonURL},
		{"https://[::1]:443/", ReasonLiteralIP},
		{"https://::1/", ReasonURL},
	}
	for _, c := range cases {
		got := Reason("")
		if d := p.CheckURL(c.url); d != nil {
			got = d.Reason
		}
		if got != c.want {
			t.Errorf("%q: got %q, want %q", c.url, got, c.want)
		}
	}
}

func TestCheckURLAllowances(t *testing.T) {
	p := mustPolicy(t, Config{
		AllowHTTP:    true,
		AllowedPorts: []int{443, 80, 8000},
		AllowCIDRs:   []string{"127.0.0.0/8", "::1/128"},
	})
	for _, u := range []string{
		"http://api.example.com/",
		"http://api.example.com:8000/v1",
		"https://api.example.com/",
		"http://127.0.0.1:8000/v1",
		"http://[::1]:8000/v1",
	} {
		if d := p.CheckURL(u); d != nil {
			t.Errorf("%q: %v", u, d)
		}
	}
	for u, want := range map[string]Reason{
		"http://api.example.com:8443/": ReasonPort,
		"http://10.0.0.1:8000/":        ReasonLiteralIP,
		"http://localhost:8000/":       ReasonHost, // names stay refused: the dial checks the address
		"http://2130706433:8000/":      ReasonLiteralIP,
	} {
		if d := p.CheckURL(u); d == nil || d.Reason != want {
			t.Errorf("%q: got %v, want %q", u, d, want)
		}
	}
}

func TestCheckURLAllowHosts(t *testing.T) {
	p := mustPolicy(t, Config{AllowHosts: []string{"*.openai.azure.com", "models.example.com", "api.*.example.org"}})
	cases := map[string]Reason{
		"https://my.openai.azure.com/":         "",
		"https://a.b.openai.azure.com/":        "", // * is one label or more
		"https://openai.azure.com/":            ReasonHost,
		"https://my.openai.azure.com.evil.io/": ReasonHost,
		"https://evilopenai.azure.com/":        ReasonHost,
		"https://models.example.com/":          "",
		"https://MODELS.example.com./":         "",
		"https://x.models.example.com/":        ReasonHost,
		"https://api.eu.example.org/":          "",
		"https://api.example.org/":             ReasonHost,
		"https://8.8.8.8/":                     ReasonHost, // no address matches a host glob
		"https://[2606:4700:4700::1111]/":      ReasonHost,
		"https://127.0.0.1/":                   ReasonLiteralIP,
		"https://metadata.openai.azure.com/":   ReasonHost, // metadata.* stays refused
	}
	for u, want := range cases {
		got := Reason("")
		if d := p.CheckURL(u); d != nil {
			got = d.Reason
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", u, got, want)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		glob, host string
		want       bool
	}{
		{"*", "a", true},
		{"*", "a.b.c", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "a.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"a.*.c", "a.b.c", true},
		{"a.*.c", "a.c", false},
		{"a.*.c", "a.x.y.c", true},
		{"a.*.*.d", "a.b.c.d", true},
		{"a.*.*.d", "a.b.d", false},
		{"example.com", "example.com", true},
		{"example.com", "www.example.com", false},
	}
	for _, c := range cases {
		if got := globMatch(splitLabels(c.glob), splitLabels(c.host)); got != c.want {
			t.Errorf("%s ~ %s: got %v", c.glob, c.host, got)
		}
	}
}

func splitLabels(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}

func TestCheckURLCountsRefusals(t *testing.T) {
	reg := prometheus.NewRegistry()
	p, err := New(Config{}, Options{Registerer: reg})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.CheckURL("http://api.example.com/")
	_ = p.CheckURL("https://127.0.0.1/")
	_ = p.CheckURL("https://127.0.0.1/")
	_ = p.CheckURL("https://api.example.com/") // allowed: not counted
	if got := testutil.ToFloat64(p.denied.WithLabelValues("scheme")); got != 1 {
		t.Errorf("scheme: %v", got)
	}
	if got := testutil.ToFloat64(p.denied.WithLabelValues("literal_ip")); got != 2 {
		t.Errorf("literal_ip: %v", got)
	}
	// Every reason is exported at 0 from the start.
	if n := testutil.CollectAndCount(reg, metricName); n != len(Reasons()) {
		t.Errorf("series: %d, want %d", n, len(Reasons()))
	}
	// A second policy on the same registry shares the counter.
	q, err := New(Config{}, Options{Registerer: reg})
	if err != nil {
		t.Fatalf("second New: %v", err)
	}
	_ = q.CheckURL("ftp://x.example.com/")
	if got := testutil.ToFloat64(p.denied.WithLabelValues("scheme")); got != 2 {
		t.Errorf("shared scheme: %v", got)
	}
	// Another collector under the name is an error.
	other := prometheus.NewRegistry()
	other.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: metricName, Help: "x"}))
	if _, err := New(Config{}, Options{Registerer: other}); err == nil {
		t.Fatal("New accepted a conflicting collector")
	}
}
