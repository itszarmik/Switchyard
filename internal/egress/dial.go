package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"
)

// Transport settings of a tenant endpoint's client.
const (
	// MaxResponseHeaderBytes caps a tenant endpoint's response headers.
	MaxResponseHeaderBytes = 64 << 10
	// maxIdleConnsPerHost and idleConnTimeout pool connections as the
	// operator's adapters do.
	maxIdleConnsPerHost = 16
	idleConnTimeout     = 90 * time.Second
	tcpKeepAlive        = 30 * time.Second
)

// DialContext returns a dial function that applies the policy to every
// connection it makes, for an http.Transport. For each dial it:
//
//   - refuses a network other than tcp, tcp4 or tcp6, and a port outside
//     allowed_ports;
//   - checks a host name with the name rules of CheckURL (allow_hosts
//     included), and resolves it once with the policy's resolver, fully
//     qualified (a trailing dot), so that no resolver search domain
//     (Kubernetes' <ns>.svc.cluster.local) turns "redis.prod" into a
//     cluster-internal name; a literal IP address is not resolved, and is
//     refused in a non-canonical form;
//   - drops each resolved address the address policy denies (counting
//     each), and when none is left refuses the dial (ReasonAddress, or
//     ReasonResolve when the name did not resolve);
//   - dials the allowed addresses in order, as IP literals, until one
//     connects, so that nothing resolves the name again;
//   - checks the socket's remote address once more in the dialer's
//     Control hook, just before it connects.
//
// dialer supplies the timeouts and keep-alive; it is copied, not
// modified, and a Control or ControlContext hook it has runs after the
// policy's. Its Timeout bounds the whole dial: the lookup and every
// address tried, together, so that neither a slow authoritative server
// nor a name with many black-holed addresses holds an attempt longer. A
// refusal is a *net.OpError wrapping a *Denied, which names neither the
// host nor the address; it is logged at info level with the host name
// (never the address).
func (p *Policy) DialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialContext(dialer, nil)
}

// dialContext is DialContext with attrs added to the refusals' log lines.
func (p *Policy) dialContext(dialer *net.Dialer, attrs []slog.Attr) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := p.guardedDialer(dialer, attrs)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if d.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d.Timeout)
			// The connection, once made, outlives the dial's context.
			defer cancel()
		}
		ips, port, err := p.resolve(ctx, network, addr, attrs)
		if err != nil {
			return nil, &net.OpError{Op: "dial", Net: network, Err: err}
		}
		var last error
		for _, ip := range ips {
			c, err := d.DialContext(ctx, network, netip.AddrPortFrom(ip, uint16(port)).String()) //nolint:gosec // G115: port is checked to be in 1–65535
			if err == nil {
				return c, nil
			}
			last = err
			if ctx.Err() != nil {
				break
			}
		}
		return nil, last
	}
}

// guardedDialer returns a copy of base whose Control hook checks every
// socket's remote address.
func (p *Policy) guardedDialer(base *net.Dialer, attrs []slog.Attr) *net.Dialer {
	d := &net.Dialer{}
	if base != nil {
		*d = *base
	}
	prevCtx, prev := d.ControlContext, d.Control
	d.Control = nil
	d.ControlContext = func(ctx context.Context, network, address string, c syscall.RawConn) error {
		if err := p.control(network, address, attrs); err != nil {
			return err
		}
		switch {
		case prevCtx != nil:
			return prevCtx(ctx, network, address, c)
		case prev != nil:
			return prev(network, address, c)
		}
		return nil
	}
	return d
}

// control is the Control hook's check of a socket's remote address,
// "ip:port".
func (p *Policy) control(network, address string, attrs []slog.Attr) error {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return p.refuseDial(ReasonAddress, "", attrs)
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return p.refuseDial(ReasonAddress, "", attrs)
	}
	if r := p.CheckAddr(ap.Addr(), int(ap.Port())); r != "" {
		return p.refuseDial(r, "", attrs)
	}
	return nil
}

// resolve returns the allowed addresses of a dial's host, in the
// resolver's order, and its port.
func (p *Policy) resolve(ctx context.Context, network, addr string, attrs []slog.Attr) ([]netip.Addr, int, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, 0, p.refuseDial(ReasonAddress, "", attrs)
	}
	host, ps, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, 0, p.refuseDial(ReasonURL, "", attrs)
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 || !p.portAllowed(port) {
		return nil, 0, p.refuseDial(ReasonPort, "", attrs)
	}
	// A literal address: bracketed IPv6 arrives here without brackets.
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return nil, 0, p.refuseDial(ReasonLiteralIP, "", attrs)
		}
		if r := p.literalReason(ip); r != "" {
			return nil, 0, p.refuseDial(r, "", attrs)
		}
		if !networkHas(network, ip) {
			return nil, 0, p.refuseDial(ReasonResolve, "", attrs)
		}
		return []netip.Addr{ip.Unmap()}, port, nil
	}
	h := normalizeHost(host)
	if h == "" || looksNumeric(h) {
		return nil, 0, p.refuseDial(ReasonLiteralIP, "", attrs)
	}
	if r := p.nameReason(h); r != "" {
		return nil, 0, p.refuseDial(r, h, attrs)
	}
	// Rooted: resolv.conf's search list and ndots never apply.
	answers, err := p.resolver.LookupIPAddr(ctx, h+".")
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, p.refuseDial(ReasonResolve, h, attrs)
	}
	var out []netip.Addr
	matched := false
	for _, a := range answers {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if !networkHas(network, ip) {
			continue
		}
		matched = true
		if p.addrDenied(ip) {
			p.countDial(ReasonAddress, h, attrs)
			continue
		}
		out = append(out, ip)
	}
	switch {
	case !matched:
		return nil, 0, p.refuseDial(ReasonResolve, h, attrs)
	case len(out) == 0:
		return nil, 0, &Denied{Reason: ReasonAddress} // each address was counted
	}
	return out, port, nil
}

// networkHas reports whether network can dial ip: tcp4 only IPv4, tcp6
// only IPv6, tcp either.
func networkHas(network string, ip netip.Addr) bool {
	ip = ip.Unmap()
	switch network {
	case "tcp4":
		return ip.Is4()
	case "tcp6":
		return ip.Is6()
	}
	return true
}

// Transport returns an http.Transport for a tenant endpoint: no proxy, a
// dialer guarded by the policy (DialContext) with connect as its timeout,
// certificate verification always on (TLS 1.2 at least), the TLS
// handshake bounded by connect, response headers capped at
// MaxResponseHeaderBytes, compression off (no Accept-Encoding is sent and
// nothing is inflated, so every byte a body cap counts is a byte the
// endpoint sent), and idle connections pooled. Use it with
// CheckRedirect, or use RoundTripper.
func (p *Policy) Transport(connect time.Duration) *http.Transport {
	return p.transport(connect, TransportOptions{})
}

// transport is Transport with o's connection cap and log attributes.
func (p *Policy) transport(connect time.Duration, o TransportOptions) *http.Transport {
	dialer := &net.Dialer{Timeout: connect, KeepAlive: tcpKeepAlive}
	return &http.Transport{
		// Never from the environment: the guard must see the address it
		// connects to, which a proxy would hide.
		Proxy:                  nil,
		DialContext:            p.dialContext(dialer, o.LogAttrs),
		DisableCompression:     true,
		MaxConnsPerHost:        max(o.MaxConnsPerHost, 0),
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    connect,
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: MaxResponseHeaderBytes,
		MaxIdleConnsPerHost:    maxIdleConnsPerHost,
		IdleConnTimeout:        idleConnTimeout,
		ExpectContinueTimeout:  time.Second,
	}
}

// Client returns an http.Client over Transport(connect) that refuses
// redirects (CheckRedirect). Its overall timeout is the caller's, through
// the request context.
func (p *Policy) Client(connect time.Duration) *http.Client {
	return &http.Client{Transport: p.Transport(connect), CheckRedirect: p.CheckRedirect}
}

// CheckRedirect is an http.Client's CheckRedirect for a tenant endpoint:
// it follows no redirect and counts each one (ReasonRedirect). It returns
// http.ErrUseLastResponse, as the operator's adapters do, so the 3xx
// answer itself reaches the adapter, which treats it as an upstream
// error; the redirect's target is never contacted.
func (p *Policy) CheckRedirect(*http.Request, []*http.Request) error {
	p.count(ReasonRedirect, "")
	return http.ErrUseLastResponse
}

// CheckRedirect follows no redirect, like Policy.CheckRedirect, without
// counting.
func CheckRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// ErrResponseTooLarge is a tenant endpoint's response body, a stream's
// included, that went past TransportOptions.MaxResponseBytes: the read
// that would pass it fails with this error.
var ErrResponseTooLarge = errors.New("egress: the tenant endpoint's response is larger than the gateway accepts")

// TransportOptions are the per-endpoint settings of RoundTripper.
type TransportOptions struct {
	// MaxConnsPerHost caps the connections to the endpoint, dialing,
	// active and idle; 0 means unlimited.
	MaxConnsPerHost int
	// MaxResponseBytes, when positive, caps the bytes of each response
	// body, a stream's whole length included (every byte read, events the
	// reader skips too): the read that would pass it fails with
	// ErrResponseTooLarge.
	MaxResponseBytes int64
	// LogAttrs are added to the log lines of this transport's dial-time
	// refusals, such as the tenant and endpoint ids.
	LogAttrs []slog.Attr
}

// RoundTripper returns the transport of a tenant endpoint: Transport's,
// with o's connection cap, its dial-time refusals logged with o.LogAttrs,
// and each response body capped at o.MaxResponseBytes. It implements
// CloseIdleConnections, which http.Client.CloseIdleConnections relies on.
// Use it with CheckRedirect.
func (p *Policy) RoundTripper(connect time.Duration, o TransportOptions) http.RoundTripper {
	t := p.transport(connect, o)
	if o.MaxResponseBytes <= 0 {
		return t
	}
	return &cappedTransport{t: t, max: o.MaxResponseBytes}
}

// cappedTransport caps every response body it returns.
type cappedTransport struct {
	t   *http.Transport
	max int64
}

// RoundTrip implements http.RoundTripper.
func (c *cappedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.t.RoundTrip(req)
	if err == nil && resp.Body != nil {
		resp.Body = &cappedBody{rc: resp.Body, left: c.max}
	}
	return resp, err
}

// CloseIdleConnections closes the transport's idle connections.
func (c *cappedTransport) CloseIdleConnections() { c.t.CloseIdleConnections() }

// cappedBody is a response body that fails with ErrResponseTooLarge past
// its cap.
type cappedBody struct {
	rc   io.ReadCloser
	left int64
}

// Read implements io.Reader.
func (b *cappedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.left <= 0 {
		// The cap is reached: one more byte means too large; the body's
		// own end is a clean end.
		var one [1]byte
		n, err := b.rc.Read(one[:])
		if n > 0 {
			return 0, ErrResponseTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	return n, err
}

// Close implements io.Closer.
func (b *cappedBody) Close() error { return b.rc.Close() }
