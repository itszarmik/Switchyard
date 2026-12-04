// Package egress is the egress policy of tenant endpoints (DESIGN §17.3):
// the guard on every connection the gateway makes to a URL a tenant chose.
//
// The threat is server-side request forgery (SSRF): a tenant who can set an
// endpoint's base URL could otherwise make the gateway call the operator's
// internal network, a cloud metadata service (169.254.169.254 and its
// IPv6 and DNS-named twins), or the gateway itself, and read the answers
// back through the API. Validating the URL when it is stored is not
// enough: a host name can resolve to a public address when it is checked
// and to a private one when it is used (DNS rebinding), answer with
// several addresses of which one is private, or reach a denied address
// through an IPv6 form that embeds an IPv4 one (IPv4-mapped, NAT64, 6to4,
// Teredo). So the decision is made at dial time, on the IP address
// actually connected to:
//
//   - Policy.DialContext resolves the host once with the policy's
//     resolver, drops every answer the policy denies, and dials the
//     remaining addresses as IP literals, so that nothing resolves the
//     name a second time between the check and the connection;
//   - the dialer's Control hook checks the remote address of every
//     socket again, just before connect(2), so that no path to a socket
//     (a pooled client reconnecting, a future change to the dial code)
//     escapes the check;
//   - the transport has no proxy (Proxy nil): with a proxy from the
//     environment, the gateway would connect to the proxy, which the
//     check would see instead of the target, and the proxy would resolve
//     and reach the tenant's host unchecked;
//   - redirects are refused, so that a permitted host cannot send the
//     client on to a forbidden one, and response headers are capped;
//   - names are resolved fully qualified, so that no resolver search
//     domain turns a public-looking name into a cluster-internal one,
//     and the dialer's timeout bounds the lookup and every address
//     tried, together;
//   - compression is off (nothing is inflated), and RoundTripper caps
//     each response body, a stream's whole length included, and the
//     connections to the endpoint.
//
// The address policy denies everything but ordinary public unicast:
// IPv4 outside the special ranges, and IPv6 only inside global unicast
// 2000::/3, outside its special ranges. allow_cidrs (no broader than /8
// or /32) opens holes for peered networks, but never in the cloud
// metadata and link-local ranges (169.254.0.0/16, fe80::/10,
// fd00:ec2::254, 100.100.100.200, 192.0.0.192), which stay denied
// whatever the configuration says; deny_cidrs adds to them. IPv4
// addresses embedded in IPv6 forms (IPv4-mapped, -compatible and
// -translated, NAT64 at the RFC 6052 positions, 6to4, Teredo, ISATAP)
// are checked as IPv4 addresses.
//
// Policy.CheckURL runs the same rules on a URL's shape when an endpoint is
// created or updated (scheme, port, credentials in the URL, literal IP
// addresses in any of the forms resolvers accept, and names such as
// localhost or *.internal), so that obvious mistakes are refused early.
// It never resolves anything: whatever it lets through, the dial-time
// check still decides.
//
// Errors never name the host or the address: they say the policy refused
// the connection, with a Reason from a small fixed set, which also labels
// the switchyard_egress_denied_total counter.
package egress

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Reason is why the policy refused a URL, a connection or a redirect. The
// values are the reason label of switchyard_egress_denied_total.
type Reason string

// The reasons.
const (
	// ReasonScheme is a scheme other than https (or http with
	// allow_http).
	ReasonScheme Reason = "scheme"
	// ReasonPort is a port outside allowed_ports.
	ReasonPort Reason = "port"
	// ReasonUserinfo is a URL with credentials ("https://user:pass@host").
	ReasonUserinfo Reason = "userinfo"
	// ReasonHost is a host name the policy refuses: malformed, a
	// single-label name, localhost and the internal-only suffixes
	// (.localhost, .local, .internal, .home.arpa, .localdomain, .svc),
	// metadata.*, or one that allow_hosts does not match.
	ReasonHost Reason = "host"
	// ReasonLiteralIP is a literal IP address in a URL that the address
	// policy denies, written in a non-canonical form (decimal, octal, hex
	// or shortened IPv4 such as 2130706433 or 127.1), or with an IPv6
	// zone.
	ReasonLiteralIP Reason = "literal_ip"
	// ReasonAddress is an address a connection would reach that the
	// address policy denies: a resolved address, or a socket's remote
	// address in the dialer's Control hook.
	ReasonAddress Reason = "address"
	// ReasonResolve is a host that did not resolve, or resolved to no
	// address of the dialed network.
	ReasonResolve Reason = "resolve"
	// ReasonRedirect is a redirect the client refused to follow.
	ReasonRedirect Reason = "redirect"
	// ReasonURL is a URL that does not parse, is not absolute, or carries
	// a query or a fragment.
	ReasonURL Reason = "url"
)

// Reasons returns every Reason, for metrics and documentation.
func Reasons() []Reason {
	return []Reason{ReasonScheme, ReasonPort, ReasonUserinfo, ReasonHost, ReasonLiteralIP, ReasonAddress, ReasonResolve, ReasonRedirect, ReasonURL}
}

// Denied is a refusal by the policy. Its message names the reason only,
// never the host or the address, so that it can reach a tenant without
// turning the API into a scanner of the operator's network.
type Denied struct {
	Reason Reason
}

// Error implements error.
func (d *Denied) Error() string {
	return "egress policy refused the connection (" + string(d.Reason) + ")"
}

// IsDenied reports whether err is, or wraps, a refusal by the policy, and
// its reason.
func IsDenied(err error) (Reason, bool) {
	var d *Denied
	if errors.As(err, &d) {
		return d.Reason, true
	}
	return "", false
}

// DefaultPort is the allowed port when Config.AllowedPorts is empty.
const DefaultPort = 443

// Config is the egress policy's settings: config.Egress, which the caller
// converts (this package imports no other package of the module, so the
// configuration's validation may use its helpers).
type Config struct {
	// AllowCIDRs open holes in the built-in denied ranges. They never
	// override DenyCIDRs.
	AllowCIDRs []string
	// DenyCIDRs are denied in addition to the built-in ranges.
	DenyCIDRs []string
	// AllowHosts, when set, restricts host names to those matching one of
	// these globs, where a "*" label matches one label or more. Literal
	// IP addresses then match none.
	AllowHosts []string
	// AllowedPorts are the ports a connection may use; empty means
	// [DefaultPort].
	AllowedPorts []int
	// AllowHTTP allows plain http:// URLs.
	AllowHTTP bool
}

// Problem is one invalid setting of a Config, for configuration
// validation.
type Problem struct {
	// Path is the setting within the Config, such as "allow_cidrs[1]".
	Path string
	// Message says what is wrong, without the path.
	Message string
}

// Minimum prefix lengths of an allow_cidrs entry: a hole is for a
// specific peered range, never a whole address family.
const (
	MinAllowBits4 = 8
	MinAllowBits6 = 32
)

// Check validates cfg: every CIDR parses and has no host bits set, no
// allow_cidrs entry is broader than /8 (IPv4) or /32 (IPv6), every host
// glob is well formed, and every port is in 1–65535. It returns the
// problems in field order.
func Check(cfg Config) []Problem {
	var out []Problem
	for _, l := range []struct {
		name string
		n    int
	}{{"allow_cidrs", len(cfg.AllowCIDRs)}, {"deny_cidrs", len(cfg.DenyCIDRs)}} {
		if l.n > MaxCIDRs {
			out = append(out, Problem{Path: l.name, Message: fmt.Sprintf("at most %d entries, got %d", MaxCIDRs, l.n)})
		}
	}
	for i, s := range cfg.AllowCIDRs {
		if err := validateAllowCIDR(s); err != nil {
			out = append(out, Problem{Path: "allow_cidrs[" + strconv.Itoa(i) + "]", Message: err.Error()})
		}
	}
	for i, s := range cfg.DenyCIDRs {
		if err := ValidateCIDR(s); err != nil {
			out = append(out, Problem{Path: "deny_cidrs[" + strconv.Itoa(i) + "]", Message: err.Error()})
		}
	}
	for i, s := range cfg.AllowHosts {
		if err := ValidateHostGlob(s); err != nil {
			out = append(out, Problem{Path: "allow_hosts[" + strconv.Itoa(i) + "]", Message: err.Error()})
		}
	}
	for i, p := range cfg.AllowedPorts {
		if err := ValidatePort(p); err != nil {
			out = append(out, Problem{Path: "allowed_ports[" + strconv.Itoa(i) + "]", Message: err.Error()})
		}
	}
	return out
}

// ValidateCIDR checks one allow_cidrs or deny_cidrs entry: an IPv4 or IPv6
// prefix such as "10.20.0.0/16" whose address has no bits set past the
// prefix length (a typo such as 10.20.0.1/16 is refused rather than
// guessed at), and no zone.
func ValidateCIDR(s string) error {
	_, err := parseCIDR(s)
	return err
}

// validateAllowCIDR checks an allow_cidrs entry: a valid CIDR no broader
// than MinAllowBits4 or MinAllowBits6.
func validateAllowCIDR(s string) error {
	p, err := parseCIDR(s)
	if err != nil {
		return err
	}
	least := MinAllowBits6
	if p.Addr().Is4() {
		least = MinAllowBits4
	}
	if p.Bits() < least {
		return fmt.Errorf("is broader than /%d: allow_cidrs opens a specific peered range (such as 10.200.0.0/16), never a whole address space", least)
	}
	return nil
}

// parseCIDR parses a validated CIDR entry. An IPv4-mapped prefix is kept as
// written: addresses are unmapped before they are matched, so it matches
// nothing an IPv4 entry would not.
func parseCIDR(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("must be a CIDR prefix such as 10.20.0.0/16 or fd00:1::/48, got %q", s)
	}
	if p != p.Masked() {
		return netip.Prefix{}, fmt.Errorf("has bits set past its prefix length: did you mean %s?", p.Masked())
	}
	if p.Addr().Is4In6() {
		// Matched against unmapped addresses, it could never match.
		bits := p.Bits() - 96
		if bits < 0 {
			return netip.Prefix{}, fmt.Errorf("an IPv4-mapped prefix must be at least /96; write the IPv4 prefix instead")
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), bits)
	}
	return p, nil
}

// ValidateHostGlob checks one allow_hosts entry: a host name of letters,
// digits, hyphens and underscores in dot-separated labels, any of which may
// be "*" (one label or more), such as "*.openai.azure.com" or
// "models.example.com". Matching ignores case and a trailing dot.
func ValidateHostGlob(s string) error {
	g := normalizeHost(s)
	if g == "" {
		return errors.New("must be a host name or a glob such as *.example.com")
	}
	for _, l := range strings.Split(g, ".") {
		if l == "*" {
			continue
		}
		if !validLabel(l) {
			return fmt.Errorf("must be a host name or a glob such as *.example.com, where * stands for whole labels, got %q", s)
		}
	}
	return nil
}

// ValidatePort checks one allowed_ports entry.
func ValidatePort(p int) error {
	if p < 1 || p > 65535 {
		return fmt.Errorf("must be a port between 1 and 65535, got %d", p)
	}
	return nil
}

// Resolver resolves host names. *net.Resolver implements it; tests inject
// their own.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Options are a Policy's dependencies.
type Options struct {
	// Resolver resolves host names at dial time; nil means
	// net.DefaultResolver.
	Resolver Resolver
	// Registerer, when set, receives switchyard_egress_denied_total. A
	// counter already registered under that name is reused, so that
	// several policies (a gateway rebuilt in tests) share it.
	Registerer prometheus.Registerer
	// Logger, when set, gets one line per refusal, with the reason: at
	// debug level for a URL check and a redirect, at info level, with the
	// host name and the transport's attributes (RoundTripper), for a
	// refusal at resolution or dial time. Never an address, a URL's
	// credentials or its path.
	Logger *slog.Logger
}

// Policy is a compiled egress policy. It is immutable and safe for
// concurrent use.
type Policy struct {
	allow, deny []netip.Prefix
	hosts       [][]string // allow_hosts globs, as labels
	ports       []int
	allowHTTP   bool
	resolver    Resolver
	log         *slog.Logger
	denied      *prometheus.CounterVec
	logs        *logLimiter
}

// MaxCIDRs is the most entries of allow_cidrs, and of deny_cidrs.
const MaxCIDRs = 64

// logEvery is how often refusals of one transport (one endpoint) are
// logged: one line, then the count of those suppressed since, at most
// every logEvery; the counter counts every one.
const logEvery = 10 * time.Second

// logLimiter keeps one log line per key (a transport's attributes) per
// logEvery. It is safe for concurrent use.
type logLimiter struct {
	mu   sync.Mutex
	now  func() time.Time
	last map[string]*logState
}

type logState struct {
	at         time.Time
	suppressed int
}

// allow reports whether a refusal of key may be logged now, and how many
// were suppressed since the last line.
func (l *logLimiter) allow(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	st := l.last[key]
	if st == nil {
		if len(l.last) > 10000 {
			clear(l.last) // bound the memory of many endpoints
		}
		st = &logState{}
		l.last[key] = st
	} else if now.Sub(st.at) < logEvery {
		st.suppressed++
		return false, 0
	}
	n := st.suppressed
	st.at, st.suppressed = now, 0
	return true, n
}

// metricName is the denial counter's name.
const metricName = "switchyard_egress_denied_total"

// New compiles cfg. It returns an error for a setting Check refuses, or
// when the counter cannot be registered.
func New(cfg Config, opts Options) (*Policy, error) {
	if probs := Check(cfg); len(probs) > 0 {
		return nil, fmt.Errorf("egress: %s: %s", probs[0].Path, probs[0].Message)
	}
	p := &Policy{allowHTTP: cfg.AllowHTTP, resolver: opts.Resolver, log: opts.Logger,
		logs: &logLimiter{now: time.Now, last: map[string]*logState{}}}
	for _, s := range cfg.AllowCIDRs {
		pr, _ := parseCIDR(s)
		p.allow = append(p.allow, pr)
	}
	for _, s := range cfg.DenyCIDRs {
		pr, _ := parseCIDR(s)
		p.deny = append(p.deny, pr)
	}
	for _, s := range cfg.AllowHosts {
		p.hosts = append(p.hosts, strings.Split(normalizeHost(s), "."))
	}
	p.ports = slices.Clone(cfg.AllowedPorts)
	if len(p.ports) == 0 {
		p.ports = []int{DefaultPort}
	}
	if p.resolver == nil {
		p.resolver = net.DefaultResolver
	}
	vec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricName,
		Help: "Connections, URLs and redirects to tenant endpoints that the egress policy refused, by reason (scheme, port, userinfo, host, literal_ip, address, resolve, redirect, url).",
	}, []string{"reason"})
	if reg := opts.Registerer; reg != nil {
		if err := reg.Register(vec); err != nil {
			var are prometheus.AlreadyRegisteredError
			if !errors.As(err, &are) {
				return nil, fmt.Errorf("egress: register metrics: %w", err)
			}
			existing, ok := are.ExistingCollector.(*prometheus.CounterVec)
			if !ok {
				return nil, fmt.Errorf("egress: %s is registered with another type", metricName)
			}
			vec = existing
		}
	}
	for _, r := range Reasons() {
		vec.WithLabelValues(string(r))
	}
	p.denied = vec
	return p, nil
}

// count counts one refusal and logs it at debug level; host may be "".
func (p *Policy) count(r Reason, host string) {
	p.denied.WithLabelValues(string(r)).Inc()
	if p.log != nil {
		if host != "" {
			p.log.Debug("egress policy refused a tenant endpoint connection", "reason", string(r), "host", host)
		} else {
			p.log.Debug("egress policy refused a tenant endpoint connection", "reason", string(r))
		}
	}
}

// countDial counts one dial-time or resolution-time refusal and logs it at
// info level, with the host name (never an address) and attrs (the
// endpoint's tenant and id): a tenant endpoint pointed at a denied
// address is something the operator needs to see. A tenant drives the
// rate, so one line per reason and endpoint is logged per logEvery, with
// the count suppressed since.
func (p *Policy) countDial(r Reason, host string, attrs []slog.Attr) {
	p.denied.WithLabelValues(string(r)).Inc()
	if p.log == nil {
		return
	}
	key := string(r)
	for _, a := range attrs {
		key += "\x00" + a.String()
	}
	ok, suppressed := p.logs.allow(key)
	if !ok {
		return
	}
	args := make([]any, 0, 3+len(attrs))
	args = append(args, slog.String("reason", string(r)))
	if suppressed > 0 {
		args = append(args, slog.Int("suppressed", suppressed))
	}
	if host != "" {
		args = append(args, slog.String("host", host))
	}
	for _, a := range attrs {
		args = append(args, a)
	}
	p.log.Info("egress policy refused a tenant endpoint connection", args...)
}

// refuseDial counts a dial-time refusal (countDial) and returns it.
func (p *Policy) refuseDial(r Reason, host string, attrs []slog.Attr) *Denied {
	p.countDial(r, host, attrs)
	return &Denied{Reason: r}
}

// refuse counts a refusal and returns it.
func (p *Policy) refuse(r Reason, host string) *Denied {
	p.count(r, host)
	return &Denied{Reason: r}
}

// portAllowed reports whether port is in allowed_ports.
func (p *Policy) portAllowed(port int) bool { return slices.Contains(p.ports, port) }
