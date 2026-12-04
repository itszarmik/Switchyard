package egress

import (
	"context"
	"net"
	"net/netip"
	"testing"
)

// noResolver fails a test that resolves anything.
type noResolver struct{ t *testing.T }

func (r noResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.t.Helper()
	r.t.Error("unexpected DNS resolution")
	return nil, &net.DNSError{Err: "no resolution in this test", IsNotFound: true}
}

func mustPolicy(t *testing.T, cfg Config) *Policy {
	t.Helper()
	p, err := New(cfg, Options{Resolver: noResolver{t}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// lastOf returns the last address of prefix.
func lastOf(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr()
	b := a.AsSlice()
	host := a.BitLen() - p.Bits()
	for i := len(b) - 1; i >= 0 && host > 0; i-- {
		n := min(host, 8)
		b[i] |= byte(1<<n - 1)
		host -= n
	}
	out, _ := netip.AddrFromSlice(b)
	return out
}

// midOf returns an address in the middle of prefix: its first host bit set.
func midOf(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr()
	if p.Bits() == a.BitLen() {
		return a
	}
	b := a.AsSlice()
	bit := p.Bits()
	b[bit/8] |= 0x80 >> (bit % 8)
	out, _ := netip.AddrFromSlice(b)
	return out
}

func TestBuiltinRangesDeniedFirstMidLast(t *testing.T) {
	p := mustPolicy(t, Config{})
	for _, pr := range builtin {
		for _, ip := range []netip.Addr{pr.Masked().Addr(), midOf(pr), lastOf(pr)} {
			if r := p.CheckAddr(ip, 443); r != ReasonAddress {
				t.Errorf("%s (in %s): got %q, want address", ip, pr, r)
			}
		}
	}
}

func TestBuiltinRangesOpenedByAllowCIDRs(t *testing.T) {
	// Every built-in range can be opened by an allow_cidrs entry for it,
	// except the IPv4 inside an IPv6 form, which its own IPv4 range
	// decides.
	for _, pr := range builtin {
		if validateAllowCIDR(pr.String()) != nil {
			// Broader than allow_cidrs may be: refused by Check.
			if _, err := New(Config{AllowCIDRs: []string{pr.String()}}, Options{}); err == nil {
				t.Errorf("allow_cidrs %s accepted", pr)
			}
			continue
		}
		p := mustPolicy(t, Config{AllowCIDRs: []string{pr.String()}})
		ip := midOf(pr)
		if ip.Is6() {
			var buf [4]netip.Addr
			if len(embedded(ip, buf[:0])) > 0 {
				continue
			}
		}
		if containsAny(hardDeny, ip) {
			if r := p.CheckAddr(ip, 443); r != ReasonAddress {
				t.Errorf("%s (hard-denied) with allow_cidrs %s: got %q, want address", ip, pr, r)
			}
			continue
		}
		if r := p.CheckAddr(ip, 443); r != "" {
			t.Errorf("%s with allow_cidrs %s: got %q, want allowed", ip, pr, r)
		}
		// A deny_cidrs entry for the same range wins.
		p = mustPolicy(t, Config{AllowCIDRs: []string{pr.String()}, DenyCIDRs: []string{pr.String()}})
		if r := p.CheckAddr(ip, 443); r != ReasonAddress {
			t.Errorf("%s with allow and deny %s: got %q, want address", ip, pr, r)
		}
	}
}

func TestNamedAddresses(t *testing.T) {
	p := mustPolicy(t, Config{})
	cases := []struct {
		ip    string
		allow bool
	}{
		// Public.
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"9.9.9.9", true},
		{"2606:4700:4700::1111", true},
		{"2001:4860:4860::8888", true},
		{"100.63.255.255", true},  // just below shared space
		{"100.128.0.0", true},     // just above it
		{"172.15.255.255", true},  // just below 172.16/12
		{"172.32.0.0", true},      // just above it
		{"192.0.1.1", true},       // between 192.0.0/24 and 192.0.2/24
		{"198.17.255.255", true},  // below benchmarking
		{"198.20.0.0", true},      // above it
		{"223.255.255.255", true}, // below multicast
		{"1.0.0.0", true},         // just above 0/8
		{"11.0.0.0", true},        // just above 10/8
		{"126.255.255.255", true}, // just below loopback
		{"128.0.0.0", true},       // just above it
		// Denied.
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"127.0.0.1", false},
		{"127.255.255.254", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"172.31.255.255", false},
		{"192.168.1.1", false},
		{"100.64.0.1", false},
		{"169.254.169.254", false}, // AWS, GCP and Azure metadata
		{"169.254.170.2", false},   // ECS task metadata
		{"192.0.0.192", false},     // Oracle Cloud metadata
		{"255.255.255.255", false}, // broadcast
		{"240.0.0.1", false},
		{"224.0.0.251", false},
		{"198.18.0.1", false},
		{"192.0.2.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"192.88.99.1", false},
		{"::", false},
		{"::1", false},
		{"fe80::1", false},
		{"fe80::1%en0", false}, // a zone changes nothing
		{"fec0::1", false},
		{"fd00:ec2::254", false}, // AWS IPv6 metadata service, in fc00::/7
		{"fc00::1", false},
		{"ff02::1", false},
		{"2001:db8::1", false},
		{"100::1", false},
		{"2001:10::1", false},
		{"2001:20::1", false},
		// IPv4-mapped: checked as IPv4.
		{"::ffff:127.0.0.1", false},
		{"::ffff:169.254.169.254", false},
		{"::ffff:10.1.2.3", false},
		{"::ffff:8.8.8.8", true},
		// IPv4-compatible: denied outright.
		{"::127.0.0.1", false},
		{"::8.8.8.8", false},
		// NAT64: denied outright.
		{"64:ff9b::7f00:1", false},
		{"64:ff9b::808:808", false},
		{"64:ff9b:1::a9fe:a9fe", false},
		// 6to4: the embedded IPv4 decides.
		{"2002:7f00:1::1", false},    // 127.0.0.1
		{"2002:a9fe:a9fe::1", false}, // 169.254.169.254
		{"2002:c0a8:101::1", false},  // 192.168.1.1
		{"2002:a00:1::1", false},     // 10.0.0.1
		{"2002:808:808::1", true},    // 8.8.8.8
		// Teredo: the server in bits 32–63, the client inverted in the
		// last 32; both decide.
		{"2001:0:808:808::80ff:fffe", false}, // client 127.0.0.1
		{"2001:0:808:808::5601:5601", false}, // client 169.254.169.254
		{"2001:0:808:808::f5ff:fffe", false}, // client 10.0.0.1
		{"2001:0:7f00:1::f7f7:f7f7", false},  // server 127.0.0.1
		{"2001:0:a9fe:a9fe::f7f7:f7f7", false},
		{"2001:0:808:808::f7f7:f7f7", true}, // server and client 8.8.8.8
	}
	for _, c := range cases {
		ip := netip.MustParseAddr(c.ip)
		got := p.CheckAddr(ip, 443)
		if (got == "") != c.allow {
			t.Errorf("%s: got %q, want allowed=%v", c.ip, got, c.allow)
		}
		if got != "" && got != ReasonAddress {
			t.Errorf("%s: got reason %q, want address", c.ip, got)
		}
	}
}

func TestAllowCIDRsOpenHolesButNeverOverrideDeny(t *testing.T) {
	p := mustPolicy(t, Config{
		AllowCIDRs: []string{"10.20.0.0/16", "fd00:1::/48", "64:ff9b::/96"},
		DenyCIDRs:  []string{"10.20.5.0/24", "8.8.4.0/24"},
	})
	cases := []struct {
		ip   string
		want Reason
	}{
		{"10.20.0.0", ""}, // first of the hole
		{"10.20.1.1", ""},
		{"10.20.255.255", ""}, // last of the hole
		{"10.19.255.255", ReasonAddress},
		{"10.21.0.0", ReasonAddress},
		{"10.20.4.255", ""},
		{"10.20.5.0", ReasonAddress}, // deny wins over allow
		{"10.20.5.255", ReasonAddress},
		{"10.20.6.0", ""},
		{"::ffff:10.20.1.1", ""}, // mapped, as IPv4
		{"::ffff:10.20.5.1", ReasonAddress},
		{"fd00:1::5", ""},
		{"fd00:1:0:ffff::1", ""},
		{"fd00:1:1::1", ReasonAddress},
		{"fd00:2::5", ReasonAddress},
		{"fd00:ec2::254", ReasonAddress},
		{"8.8.4.4", ReasonAddress}, // explicit deny of a public range
		{"::ffff:8.8.4.4", ReasonAddress},
		{"8.8.8.8", ""},
		// The opened NAT64 prefix: the IPv4 inside still decides.
		{"64:ff9b::808:808", ""},
		{"64:ff9b::101:101", ""},
		{"64:ff9b::7f00:1", ReasonAddress},
		{"64:ff9b::a9fe:a9fe", ReasonAddress},
		{"64:ff9b::c0a8:101", ReasonAddress},
		{"64:ff9b::a14:101", ""},              // 10.20.1.1: opened
		{"64:ff9b::a14:501", ReasonAddress},   // 10.20.5.1: denied inside the hole
		{"64:ff9b::808:404", ReasonAddress},   // 8.8.4.4: explicitly denied
		{"64:ff9b:1::808:808", ReasonAddress}, // local-use NAT64 not opened
		{"::8.8.8.8", ReasonAddress},          // IPv4-compatible not opened
		// 6to4 and Teredo embedding explicitly denied or opened addresses.
		{"2002:808:404::1", ReasonAddress},
		{"2002:a14:101::1", ""},
		{"2002:a15:1::1", ReasonAddress},
		{"2001:0:808:404::f7f7:f7f7", ReasonAddress}, // server 8.8.4.4
		// Untouched built-in ranges.
		{"127.0.0.1", ReasonAddress},
		{"169.254.169.254", ReasonAddress},
		{"192.168.0.1", ReasonAddress},
		{"::1", ReasonAddress},
		{"fe80::1", ReasonAddress},
		{"2606:4700::1", ""},
	}
	for _, c := range cases {
		if got := p.CheckAddr(netip.MustParseAddr(c.ip), 443); got != c.want {
			t.Errorf("%s: got %q, want %q", c.ip, got, c.want)
		}
	}
}

func TestDenyCIDRsIPv4MatchesMapped(t *testing.T) {
	p := mustPolicy(t, Config{DenyCIDRs: []string{"::ffff:8.8.8.0/120"}})
	for _, ip := range []string{"8.8.8.8", "::ffff:8.8.8.8", "2002:808:808::1"} {
		if r := p.CheckAddr(netip.MustParseAddr(ip), 443); r != ReasonAddress {
			t.Errorf("%s: got %q, want address", ip, r)
		}
	}
}

func TestAllowedPorts(t *testing.T) {
	p := mustPolicy(t, Config{})
	pub := netip.MustParseAddr("8.8.8.8")
	if r := p.CheckAddr(pub, 443); r != "" {
		t.Fatalf("443 by default: %q", r)
	}
	for _, port := range []int{80, 8443, 22, 0, 65535} {
		if r := p.CheckAddr(pub, port); r != ReasonPort {
			t.Errorf("port %d by default: got %q, want port", port, r)
		}
	}
	p = mustPolicy(t, Config{AllowedPorts: []int{8443, 443}})
	for port, want := range map[int]Reason{8443: "", 443: "", 80: ReasonPort} {
		if r := p.CheckAddr(pub, port); r != want {
			t.Errorf("port %d with [8443 443]: got %q, want %q", port, r, want)
		}
	}
	// The port is checked before the address.
	if r := p.CheckAddr(netip.MustParseAddr("127.0.0.1"), 80); r != ReasonPort {
		t.Errorf("denied address on a denied port: %q", r)
	}
	if r := p.CheckAddr(netip.Addr{}, 443); r != ReasonAddress {
		t.Errorf("invalid address: %q", r)
	}
}

func TestCheckConfig(t *testing.T) {
	probs := Check(Config{
		AllowCIDRs:   []string{"10.0.0.0/8", "10.0.0.1/8", "nonsense", "fe80::1%en0/64", "::ffff:0:0/80"},
		DenyCIDRs:    []string{"8.8.8.8", "2001:db8::/32"},
		AllowHosts:   []string{"*.openai.azure.com", "", "a..b", "x*.example.com", "*", "UPPER.Example.com."},
		AllowedPorts: []int{443, 0, 70000},
	})
	want := []string{
		"allow_cidrs[1]", "allow_cidrs[2]", "allow_cidrs[3]", "allow_cidrs[4]",
		"deny_cidrs[0]",
		"allow_hosts[1]", "allow_hosts[2]", "allow_hosts[3]",
		"allowed_ports[1]", "allowed_ports[2]",
	}
	if len(probs) != len(want) {
		t.Fatalf("problems: %+v", probs)
	}
	for i, p := range probs {
		if p.Path != want[i] || p.Message == "" {
			t.Errorf("problem %d: %+v, want path %s", i, p, want[i])
		}
	}
	if _, err := New(Config{AllowCIDRs: []string{"bad"}}, Options{}); err == nil {
		t.Fatal("New accepted a bad CIDR")
	}
	if err := ValidateCIDR("10.20.0.0/16"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateHostGlob("*.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePort(443); err != nil {
		t.Fatal(err)
	}
}

func TestDeniedError(t *testing.T) {
	err := error(&Denied{Reason: ReasonAddress})
	if err.Error() != "egress policy refused the connection (address)" {
		t.Fatalf("message: %q", err)
	}
	wrapped := &net.OpError{Op: "dial", Net: "tcp", Err: err}
	if r, ok := IsDenied(wrapped); !ok || r != ReasonAddress {
		t.Fatalf("IsDenied(wrapped) = %q, %v", r, ok)
	}
	if _, ok := IsDenied(context.Canceled); ok {
		t.Fatal("IsDenied(context.Canceled)")
	}
}
