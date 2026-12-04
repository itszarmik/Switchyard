package egress

import (
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// Regression tests of P17's review round 2 (reviewer A).

// TestMetadataHardDenyCoversEveryService (A20): Azure's WireServer, GCP's
// IPv6 metadata server and EKS Pod Identity are denied whatever
// allow_cidrs opens, and by the default policy.
func TestMetadataHardDenyCoversEveryService(t *testing.T) {
	def := mustPolicy(t, Config{AllowHTTP: true, AllowedPorts: []int{80, 443}})
	if r := def.CheckAddr(netip.MustParseAddr("168.63.129.16"), 80); r != ReasonAddress {
		t.Errorf("default policy: Azure WireServer allowed (%q)", r)
	}
	for _, c := range []struct{ allow, addr string }{
		{"fd20:ce::/32", "fd20:ce::254"},
		{"fd00:ec2::/32", "fd00:ec2::23"},
		{"fd00:ec2::/32", "fd00:ec2::254"},
		{"168.0.0.0/8", "168.63.129.16"},
		{"169.0.0.0/8", "169.254.170.23"},
		{"2002:a83f::/32", "2002:a83f:8110::1"}, // 6to4 embedding 168.63.129.16
	} {
		p := mustPolicy(t, Config{AllowCIDRs: []string{c.allow}})
		if r := p.CheckAddr(netip.MustParseAddr(c.addr), 443); r != ReasonAddress {
			t.Errorf("allow_cidrs %s: %s allowed (%q)", c.allow, c.addr, r)
		}
	}
}

// TestNAT64LocalUseEveryLayout (A21): inside 64:ff9b:1::/48, opened by
// allow_cidrs, an address whose IPv4 reading at any RFC 6052 layout a
// local-use translator may use (/48, /56, /64, /96) is denied (here
// 127.0.0.1 and the hard-denied 169.254.170.2), and one that reads public
// at every layout is allowed. Closed, the prefix is denied.
func TestNAT64LocalUseEveryLayout(t *testing.T) {
	enc := func(layout int, v4 [4]byte) netip.Addr {
		b := [16]byte{0, 0x64, 0xff, 0x9b, 0, 1, 8, 8} // 64:ff9b:1:808::
		switch layout {
		case 48:
			b[6], b[7], b[9], b[10] = v4[0], v4[1], v4[2], v4[3]
		case 56:
			b[7], b[9], b[10], b[11] = v4[0], v4[1], v4[2], v4[3]
		case 64:
			b[9], b[10], b[11], b[12] = v4[0], v4[1], v4[2], v4[3]
		case 96:
			b[12], b[13], b[14], b[15] = v4[0], v4[1], v4[2], v4[3]
		}
		return netip.AddrFrom16(b)
	}
	for _, allow := range []string{"64:ff9b:1::/48", "64:ff9b:1:808::/64"} {
		p := mustPolicy(t, Config{AllowCIDRs: []string{allow}})
		for _, layout := range []int{48, 56, 64, 96} {
			for _, v4 := range [][4]byte{{127, 0, 0, 1}, {169, 254, 170, 2}} {
				a := enc(layout, v4)
				if r := p.CheckAddr(a, 443); r != ReasonAddress {
					t.Errorf("allow %s, /%d %v (%s): allowed", allow, layout, v4, a)
				}
			}
		}
	}
	p := mustPolicy(t, Config{AllowCIDRs: []string{"64:ff9b:1::/48"}})
	if r := p.CheckAddr(netip.MustParseAddr("64:ff9b:1:808:8:800::"), 443); r != "" {
		t.Errorf("a /48 reading of 8.8.8.8 that reads public at every layout: %q", r)
	}
	if r := mustPolicy(t, Config{}).CheckAddr(netip.MustParseAddr("64:ff9b:1:808:8:800::"), 443); r != ReasonAddress {
		t.Errorf("the local-use prefix is not denied by default: %q", r)
	}
}

// TestCIDRListsCapped: allow_cidrs and deny_cidrs take at most 64 entries.
func TestCIDRListsCapped(t *testing.T) {
	var many []string
	for i := range MaxCIDRs + 1 {
		many = append(many, fmt.Sprintf("10.%d.0.0/16", i))
	}
	probs := Check(Config{AllowCIDRs: many, DenyCIDRs: many})
	paths := ""
	for _, p := range probs {
		paths += p.Path + " "
	}
	if !strings.Contains(paths, "allow_cidrs ") || !strings.Contains(paths, "deny_cidrs ") {
		t.Errorf("problems %v", probs)
	}
	if probs := Check(Config{AllowCIDRs: many[:MaxCIDRs]}); len(probs) != 0 {
		t.Errorf("64 entries refused: %v", probs)
	}
}

// TestDialRefusalLogRateLimited: refusals of one endpoint are logged once
// per logEvery, the next line saying how many were suppressed, while the
// counter counts each.
func TestDialRefusalLogRateLimited(t *testing.T) {
	logs := &syncBuffer{}
	p, err := New(Config{}, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	p.logs.now = func() time.Time { return now }
	attrs := []slog.Attr{slog.String("tenant", "acme"), slog.String("endpoint", "e1")}
	other := []slog.Attr{slog.String("tenant", "acme"), slog.String("endpoint", "e2")}
	for range 5 {
		p.countDial(ReasonAddress, "h.example", attrs)
	}
	p.countDial(ReasonAddress, "h.example", other)
	if n := strings.Count(logs.String(), "\n"); n != 2 {
		t.Fatalf("%d lines for 6 refusals of 2 endpoints:\n%s", n, logs.String())
	}
	now = now.Add(logEvery)
	p.countDial(ReasonAddress, "h.example", attrs)
	if !strings.Contains(logs.String(), `"suppressed":4`) {
		t.Errorf("no suppressed count:\n%s", logs.String())
	}
}
