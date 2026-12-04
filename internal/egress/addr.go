package egress

import (
	"net/netip"
)

// hardDeny are the cloud metadata and link-local ranges: denied whatever
// allow_cidrs says (only deny_cidrs adds to them), because they hold the
// instance's credentials. A peered range the operator opens (100.64/10 for
// EKS custom networking, fd00::/8 for ULA peering, 192.0.0.0/24) must never
// open one by accident.
//
// This is the one list of them; add a service here, with its name.
var hardDeny = mustPrefixes(
	"169.254.0.0/16",     // link-local: AWS, GCP and Azure IMDS 169.254.169.254, ECS task credentials 169.254.170.2, EKS Pod Identity 169.254.170.23
	"fe80::/10",          // IPv6 link-local
	"fd00:ec2::/64",      // AWS over IPv6: IMDS fd00:ec2::254, EKS Pod Identity fd00:ec2::23
	"fd20:ce::254/128",   // GCP metadata server over IPv6
	"100.100.100.200/32", // Alibaba Cloud metadata
	"192.0.0.192/32",     // Oracle Cloud metadata
	"168.63.129.16/32",   // Azure WireServer (host agent: extension settings, certificates); a public address
)

// globalUnicast is the only IPv6 space allowed by default (RFC 4291):
// every IPv6 address outside it is denied unless allow_cidrs opens it,
// so ranges no table lists (IPv4-translated ::ffff:0:0:0/96, 4000::/3,
// 5f00::/16 SRv6 SIDs, reserved ::/8) are covered by construction.
var globalUnicast = netip.MustParsePrefix("2000::/3")

// builtin are the ranges denied by default inside the address spaces that
// are otherwise allowed (IPv4, and IPv6 global unicast; the IPv6 ranges
// outside 2000::/3 listed here are denied anyway, and are kept for the
// record). AllowCIDRs may open holes in them, but never in hardDeny.
var builtin = mustPrefixes(
	// IPv4.
	"0.0.0.0/8",       // "this network", including 0.0.0.0 (which reaches the local host on Linux)
	"10.0.0.0/8",      // private (RFC 1918)
	"100.64.0.0/10",   // shared address space, carrier-grade NAT (RFC 6598)
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local, including the cloud metadata services (169.254.169.254 and others)
	"172.16.0.0/12",   // private
	"192.0.0.0/24",    // IETF protocol assignments (RFC 6890), including 192.0.0.192 (Oracle Cloud metadata)
	"192.0.2.0/24",    // documentation (TEST-NET-1)
	"192.88.99.0/24",  // 6to4 relay anycast (deprecated)
	"192.168.0.0/16",  // private
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation (TEST-NET-2)
	"203.0.113.0/24",  // documentation (TEST-NET-3)
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, including the broadcast address 255.255.255.255
	// IPv6.
	"::/128",          // unspecified
	"::1/128",         // loopback
	"::/96",           // IPv4-compatible (deprecated)
	"64:ff9b::/96",    // NAT64 well-known prefix: would reach any IPv4 address through the translator
	"64:ff9b:1::/48",  // NAT64 local-use prefix
	"100::/64",        // discard-only
	"2001:10::/28",    // ORCHID (deprecated)
	"2001:20::/28",    // ORCHIDv2
	"2001:2::/48",     // benchmarking (RFC 5180)
	"2001:db8::/32",   // documentation
	"3fff::/20",       // documentation (RFC 9637)
	"5f00::/16",       // SRv6 SIDs (RFC 9602)
	"::ffff:0:0:0/96", // IPv4-translated (SIIT, RFC 6145)
	"fc00::/7",        // unique local, including fd00:ec2::254 (the AWS IPv6 metadata service)
	"fe80::/10",       // link-local
	"fec0::/10",       // site-local (deprecated)
	"ff00::/8",        // multicast
)

// Prefixes whose addresses embed an IPv4 address that is checked too. The
// NAT64 and IPv4-compatible ones are denied outright by builtin; their
// embedded address matters only where allow_cidrs opens them (an
// IPv6-only cluster that reaches IPv4 through NAT64).
var (
	prefix6to4   = netip.MustParsePrefix("2002::/16")
	prefixTeredo = netip.MustParsePrefix("2001::/32")
	prefixNAT64  = netip.MustParsePrefix("64:ff9b::/96")
	prefixNAT64L = netip.MustParsePrefix("64:ff9b:1::/48")
	prefixCompat = netip.MustParsePrefix("::/96")
	prefixSIIT   = netip.MustParsePrefix("::ffff:0:0:0/96")
	// prefixUnspecOrLoop is :: and ::1.
	prefixUnspecOrLoop = netip.MustParsePrefix("::/127")
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// CheckAddr returns why a connection to ip on port is refused, or "" when
// it is allowed:
//
//   - ReasonPort when port is not in allowed_ports;
//   - ReasonAddress when ip, or an IPv4 address it embeds, is in
//     deny_cidrs or in the hard-denied metadata and link-local ranges
//     (which nothing overrides), or is in the built-in denied ranges, or
//     is an IPv6 address outside global unicast 2000::/3, and no
//     allow_cidrs entry contains it.
//
// An IPv4-mapped address (::ffff:a.b.c.d) is checked as its IPv4 address.
// The IPv4 addresses embedded in 6to4 (2002::/16), Teredo (2001::/32: the
// server's and the client's, which is stored inverted), NAT64
// (64:ff9b::/96 in its last 32 bits; 64:ff9b:1::/48 at every RFC 6052
// position its translators may use, /48, /56, /64 and /96, any denied
// reading denying the address), IPv4-translated
// (::ffff:0:0:0/96), IPv4-compatible (::/96) and ISATAP (an interface
// identifier of 0:5efe or 200:5efe and the IPv4 address, under any
// prefix) addresses are checked as well: an address that
// smuggles a denied IPv4 address is denied even when its own range is
// open. 6to4 and Teredo addresses that embed public IPv4 addresses are
// allowed; NAT64 and IPv4-compatible ones are denied by the built-in
// ranges unless allow_cidrs opens them. A zone is ignored.
func (p *Policy) CheckAddr(ip netip.Addr, port int) Reason {
	if !p.portAllowed(port) {
		return ReasonPort
	}
	if !ip.IsValid() {
		return ReasonAddress
	}
	if p.addrDenied(ip) {
		return ReasonAddress
	}
	return ""
}

// addrDenied reports whether the address policy denies ip.
func (p *Policy) addrDenied(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	if p.denied1(ip) {
		return true
	}
	if ip.Is6() {
		var buf [6]netip.Addr
		for _, v4 := range embedded(ip, buf[:0]) {
			if p.denied1(v4) {
				return true
			}
		}
	}
	return false
}

// denied1 reports whether ip itself, not what it embeds, is denied.
func (p *Policy) denied1(ip netip.Addr) bool {
	if containsAny(p.deny, ip) || containsAny(hardDeny, ip) {
		return true
	}
	byDefault := containsAny(builtin, ip) || ip.Is6() && !globalUnicast.Contains(ip)
	return byDefault && !containsAny(p.allow, ip)
}

// embedded appends the IPv4 addresses ip embeds (6to4, Teredo, NAT64,
// IPv4-compatible) to out.
func embedded(ip netip.Addr, out []netip.Addr) []netip.Addr {
	b := ip.As16()
	switch {
	case prefix6to4.Contains(ip):
		out = append(out, netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
	case prefixTeredo.Contains(ip):
		out = append(out,
			netip.AddrFrom4([4]byte{b[4], b[5], b[6], b[7]}),         // server
			netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})) // client, inverted
	case prefixNAT64L.Contains(ip):
		// RFC 8215's local-use prefix, which an operator subdivides: its
		// translators may use any RFC 6052 (§2.2) length from /48 on,
		// unknown here, so every reading is checked and any denied one
		// denies the address (P17 review A21). The IPv4 address sits in
		// bits 48–63 and 72–87 for /48, 56–63 and 72–95 for /56, 72–103
		// for /64 and 96–127 for /96 (bits 64–71 are the u octet). The
		// /32 and /40 layouts cannot occur inside a /48. A reading in
		// 0.0.0.0/8 of a layout other than /96 is how the shorter
		// layouts see the zero padding of a longer one, and is not a
		// destination a translator forwards to: it is skipped.
		out = appendNAT64(out, netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]}))
		out = appendNAT64(out, netip.AddrFrom4([4]byte{b[7], b[9], b[10], b[11]}))
		out = appendNAT64(out, netip.AddrFrom4([4]byte{b[9], b[10], b[11], b[12]}))
		out = appendNAT64(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	case prefixNAT64.Contains(ip), prefixSIIT.Contains(ip),
		prefixCompat.Contains(ip) && !prefixUnspecOrLoop.Contains(ip):
		// :: and ::1 are not IPv4-compatible addresses (RFC 4291
		// §2.5.5.1); the built-in ranges deny them as themselves.
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	// ISATAP (RFC 5214): the interface identifier 0000:5efe or 0200:5efe
	// followed by the IPv4 address, under any prefix.
	if (b[8] == 0 || b[8] == 2) && b[9] == 0 && b[10] == 0x5e && b[11] == 0xfe {
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	return out
}

// appendNAT64 appends v4, a reading of a local-use NAT64 address, unless
// it is in 0.0.0.0/8 (see embedded).
func appendNAT64(out []netip.Addr, v4 netip.Addr) []netip.Addr {
	if v4.As4()[0] == 0 {
		return out
	}
	return append(out, v4)
}

// containsAny reports whether one of ps contains ip.
func containsAny(ps []netip.Prefix, ip netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
