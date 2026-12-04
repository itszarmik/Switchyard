package egress

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Host name suffixes that only make sense inside a private network, and
// that resolvers and service meshes answer with internal addresses. They
// are refused outright, whatever they resolve to.
var internalSuffixes = []string{
	"localhost",                          // RFC 6761: always loopback
	"local",                              // mDNS, and Kubernetes' cluster.local
	"internal",                           // cloud-internal names: metadata.google.internal, *.ec2.internal, *.compute.internal
	"home.arpa",                          // RFC 8375 home networks
	"localdomain",                        // the classic resolver default
	"svc",                                // Kubernetes service names through search domains: name.namespace.svc
	"intranet", "corp", "lan", "private", // common private-use TLDs (RFC 6762 Appendix G)
}

// CheckURL checks the shape of an endpoint's base URL when it is created or
// updated, without resolving anything, and returns the refusal, or nil:
//
//   - it must parse as an absolute URL with a host, and carry no query
//     and no fragment (ReasonURL);
//   - its scheme must be https, or http with allow_http (ReasonScheme);
//   - it must not carry credentials (ReasonUserinfo);
//   - its port, explicit or the scheme's default, must be in
//     allowed_ports (ReasonPort);
//   - a literal IP address must be written canonically (dotted-quad
//     IPv4, or bracketed IPv6 without a zone) and be allowed by the
//     address policy (ReasonLiteralIP): the decimal, octal, hexadecimal
//     and shortened IPv4 forms (2130706433, 0177.0.0.1, 0x7f.1, 127.1)
//     that some resolvers accept are always refused. A public literal IP
//     address is allowed unless allow_hosts is set, which no address
//     matches;
//   - a host name must be well formed, have at least two labels, not be
//     localhost, metadata or metadata.*, nor end in an internal-only
//     suffix (.localhost, .local, .internal, .home.arpa, .localdomain,
//     .svc and a few private-use ones), and match allow_hosts when it is
//     set (ReasonHost).
//
// Every refusal is counted. Whatever CheckURL accepts is still checked
// at dial time, on the addresses the name resolves to then.
func (p *Policy) CheckURL(raw string) *Denied {
	if r := p.checkURL(raw); r != "" {
		return p.refuse(r, "")
	}
	return nil
}

// checkURL is CheckURL without counting.
func (p *Policy) checkURL(raw string) Reason {
	if strings.ContainsAny(raw, " \t\r\n\\") {
		return ReasonURL
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil, u.Opaque != "", u.Host == "":
		return ReasonURL
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#"):
		return ReasonURL
	case u.User != nil:
		return ReasonUserinfo
	}
	defPort := 0
	switch u.Scheme {
	case "https":
		defPort = 443
	case "http":
		if !p.allowHTTP {
			return ReasonScheme
		}
		defPort = 80
	default:
		return ReasonScheme
	}
	port := defPort
	if s := u.Port(); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 65535 {
			return ReasonPort
		}
		port = n
	} else if strings.HasSuffix(u.Host, ":") {
		return ReasonPort // an empty port
	}
	if !p.portAllowed(port) {
		return ReasonPort
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		// A bracketed IPv6 literal. A zone ("[fe80::1%25en0]") is never
		// meaningful for a remote endpoint.
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return ReasonLiteralIP
		}
		return p.literalReason(ip)
	}
	if strings.Contains(host, ":") || strings.Contains(host, "%") {
		return ReasonLiteralIP
	}
	return p.hostReason(host)
}

// literalReason checks a literal IP address of a URL or a dial.
func (p *Policy) literalReason(ip netip.Addr) Reason {
	if p.addrDenied(ip) {
		return ReasonLiteralIP
	}
	if len(p.hosts) > 0 {
		return ReasonHost // allow_hosts names hosts; no address matches
	}
	return ""
}

// hostReason checks a host of a URL that is not bracketed: a canonical
// IPv4 literal goes through the address policy; anything else that looks
// numeric is refused; a name must pass the name rules.
func (p *Policy) hostReason(host string) Reason {
	h := normalizeHost(host)
	if h == "" {
		return ReasonHost
	}
	if looksNumeric(h) {
		ip, err := netip.ParseAddr(h)
		if err != nil || !ip.Is4() {
			return ReasonLiteralIP
		}
		return p.literalReason(ip)
	}
	return p.nameReason(h)
}

// nameReason checks a normalized host name.
func (p *Policy) nameReason(h string) Reason {
	if len(h) > 253 {
		return ReasonHost
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		// A single label resolves through the resolver's search domains,
		// to whatever the operator's network calls it.
		return ReasonHost
	}
	for _, l := range labels {
		if !validLabel(l) {
			return ReasonHost
		}
	}
	if labels[0] == "metadata" {
		return ReasonHost
	}
	for _, s := range internalSuffixes {
		if h == s || strings.HasSuffix(h, "."+s) {
			return ReasonHost
		}
	}
	if len(p.hosts) > 0 && !p.hostAllowed(labels) {
		return ReasonHost
	}
	return ""
}

// hostAllowed reports whether a host's labels match an allow_hosts glob.
func (p *Policy) hostAllowed(labels []string) bool {
	for _, g := range p.hosts {
		if globMatch(g, labels) {
			return true
		}
	}
	return false
}

// globMatch matches host labels against glob labels, where "*" matches one
// label or more.
func globMatch(glob, labels []string) bool {
	if len(glob) == 0 {
		return len(labels) == 0
	}
	if glob[0] != "*" {
		return len(labels) > 0 && glob[0] == labels[0] && globMatch(glob[1:], labels[1:])
	}
	for n := 1; n <= len(labels); n++ {
		if globMatch(glob[1:], labels[n:]) {
			return true
		}
	}
	return false
}

// normalizeHost lowercases a host and drops one trailing dot; an empty
// label anywhere else leaves it invalid for validLabel.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// validLabel reports whether l is a DNS label of letters, digits, hyphens
// and underscores, 1–63 characters, not starting or ending with a hyphen.
func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// looksNumeric reports whether a normalized host would be read as an IPv4
// address by some resolver (inet_aton): its last label is all digits, or
// a hexadecimal number. No top-level domain is numeric, so such a host is
// never a name.
func looksNumeric(h string) bool {
	last := h[strings.LastIndexByte(h, '.')+1:]
	if last == "" {
		return true // a trailing empty label: not a name either
	}
	if strings.HasPrefix(last, "0x") {
		return true
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}
