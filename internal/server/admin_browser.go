package server

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"switchyard/internal/apierror"
)

// Browser requests to the admin API. The admin listener is meant for
// operators' tools (curl, scripts, the CLI), which send neither an Origin
// nor a Sec-Fetch-Site header. A browser sends one of them on every
// cross-site request, and a web page can make "simple" requests (a POST
// with a text/plain body, say) to a loopback admin listener without any
// CORS preflight. Without an admin token, which a loopback listener may
// lack, such a request could change the configuration in force or mint
// gateway keys (DESIGN §17.1).

// Error codes of refused browser requests.
const (
	invalidHostCode      = "invalid_host"
	invalidHostMessage   = "The Host header must name the loopback admin listener (localhost, 127.0.0.1 or [::1]): reach it through a port-forward to localhost."
	crossSiteCode        = "cross_site_request"
	crossSiteMessage     = "Admin requests from a browser page are refused: the request carries Origin or a cross-site Sec-Fetch-Site."
	mediaTypeCode        = "unsupported_media_type"
	mediaTypeMessage     = "An admin request with a body must send Content-Type: application/json."
	auditAdminRequest    = "admin.request"
	sameOriginFetchSite  = "same-origin"
	userInitiatedFetches = "none"
)

// guardAdmin wraps h, an /admin/v1/* route already behind the admin
// token, with the checks that keep a web page an operator visits away
// from the admin API. The first two read nothing but headers and run
// before the token's, so a page cannot charge the token failures to the
// operator's address; the third may read a byte of the body, so it runs
// after the token's, and an unauthenticated client gets its 401 with
// nothing read (see requireJSON). In order:
//
//   - On a loopback admin listener, a Host other than localhost,
//     127.0.0.1, [::1] or the listen address's host (with or without a
//     port) gets 403 invalid_host: a page whose name was rebound to
//     127.0.0.1 (DNS rebinding) is same-origin to itself and sends no
//     Origin on a GET, but it cannot send one of these hosts.
//   - A request that carries an Origin header, or a Sec-Fetch-Site other
//     than none or same-origin, gets 403 cross_site_request.
//   - (after the token) A request with a non-empty body without
//     Content-Type: application/json (parameters allowed) gets 415
//     unsupported_media_type: the type forces a browser to send a CORS
//     preflight, which the admin listener never grants. A request without
//     a body, chunked and empty included, needs no type.
//
// Refusals are audited as rejected, with the matched route pattern (never
// the raw path), and the body is never read.
func (s *Server) guardAdmin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.adminHosts != nil && !s.adminHosts[requestHost(r.Host)] {
			refuse(w, r, http.StatusForbidden, invalidHostCode, invalidHostMessage)
			return
		}
		site := r.Header.Get("Sec-Fetch-Site")
		if len(r.Header.Values("Origin")) > 0 || (site != "" && site != userInitiatedFetches && site != sameOriginFetchSite) {
			refuse(w, r, http.StatusForbidden, crossSiteCode, crossSiteMessage)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// requireJSON wraps h, an /admin/v1/* route, so that a request with a
// non-empty body without Content-Type: application/json gets 415 (see
// guardAdmin). It runs after the admin token's check.
func requireJSON(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasBody(w, r) {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				refuse(w, r, http.StatusUnsupportedMediaType, mediaTypeCode, mediaTypeMessage)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// loopbackAdminHosts returns the Host names a loopback admin listener at
// addr accepts, lower case and without a port, or nil when addr is not a
// loopback address (no Host check: such a listener needs the admin token,
// and operators reach it by name).
func loopbackAdminHosts(addr string) map[string]bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	ip, ipErr := netip.ParseAddr(host)
	if !strings.EqualFold(host, "localhost") && (ipErr != nil || !ip.Unmap().IsLoopback()) {
		return nil
	}
	return map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true, strings.ToLower(host): true}
}

// requestHost returns a Host header's name, lower case, without its port
// or IPv6 brackets.
func requestHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"))
}

// peekTimeout bounds the wait for the first byte of a chunked body; tests
// shorten it.
var peekTimeout = 5 * time.Second

// hasBody reports whether r has a body: a positive length, or an unknown
// one (chunked) whose first byte arrives within peekTimeout; the peeked
// byte is put back.
func hasBody(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0:
		return false
	case r.ContentLength > 0:
		return true
	}
	rc := http.NewResponseController(w)
	deadline := rc.SetReadDeadline(time.Now().Add(peekTimeout)) == nil
	var b [1]byte
	n, err := io.ReadFull(r.Body, b[:])
	if deadline {
		_ = rc.SetReadDeadline(time.Time{})
	}
	if n == 0 {
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return true // a broken or stalled body: let the handler meet the error
		}
		return false
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b[:n]), r.Body), r.Body}
	return true
}

// refuse audits and answers a refused admin request.
func refuse(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	Audit(r, auditAdminRequest, AuditRejected, slog.String("method", r.Method), slog.String("route", r.Pattern), slog.String("reason", code))
	AbandonBody(w, r)
	apierror.Write(w, status, apierror.TypeInvalidRequest, code, message)
}
