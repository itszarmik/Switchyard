package auth

import (
	"log/slog"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/codes"

	"switchyard/internal/apierror"
	"switchyard/internal/reqctx"
	"switchyard/internal/server"
	"switchyard/internal/tracing"
)

const (
	// errCode and errMessage are OpenAI's for a bad key. The message never
	// includes the presented key.
	errCode    = "invalid_api_key"
	errMessage = "Incorrect API key provided."
)

// Reasons logged at DEBUG when authentication fails.
const (
	reasonMissing   = "missing_authorization"
	reasonMalformed = "malformed_authorization"
	reasonUnknown   = "unknown_key"
	reasonExpired   = "expired_key"
	reasonStale     = "stale_directory"
)

// The answer to a key refused because the directory is too old (see
// Stale): a server-side condition, so 503 with a short Retry-After.
const (
	staleCode    = "control_plane_stale"
	staleMessage = "The gateway cannot confirm this API key right now: its copy of the control plane is out of date. Please retry."
)

// Options configures Middleware.
type Options struct {
	// Guard, when set, is called with every request once its key has been
	// checked, before anything is written, with whether it authenticated
	// (false only for a missing, malformed or unknown key: see Middleware).
	// When it returns false it has answered the request itself (the app's
	// per-address limit on failed authentications answers 429:
	// ratelimit.AuthFailures.Check), and the middleware writes nothing
	// more and logs nothing.
	Guard func(w http.ResponseWriter, r *http.Request, authenticated bool) bool
}

// Middleware returns middleware that authenticates every request against
// a: a *Store, a *Keyring, or the app's controlplane.Holder, which
// implements Checker.
//
// It reads "Authorization: Bearer <key>", with the scheme matched
// case-insensitively. A missing, repeated or malformed header, or a key a
// does not know or reports Expired, gets 401 with WWW-Authenticate: Bearer
// and the error {"type":"invalid_request_error","code":"invalid_api_key"};
// a key a reports Stale gets 503 control_plane_stale with Retry-After: 1.
// The failure is logged at DEBUG with a reason, never with the key. Only
// missing, malformed and unknown keys are reported to Options.Guard as
// failed: an expired key matched a real entry, and staleness is the
// gateway's own condition.
//
// On success the request context carries the Principal (see FromContext),
// its request logger gains tenant and key_id attributes, and so does the
// request's access-log line (see reqctx.Annotate). The check is traced as
// a tracing.SpanAuth span, a child of the request's span that ends before
// next runs; it records the tenant and the key's ID, never the key.
func Middleware(a Authenticator, o Options) func(http.Handler) http.Handler {
	// Whether a says why it refuses is known once, not per request.
	c, _ := a.(Checker)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, span := tracing.Start(r.Context(), tracing.SpanAuth)
			key, reason := bearerToken(r.Header)
			var (
				p  Principal
				ok bool
			)
			if reason == "" {
				p, reason = check(a, c, key)
				ok = reason == ""
			}
			// Only a missing, malformed or unknown key counts against the
			// address: an expired key matched a real entry, and a stale
			// directory is the gateway's condition, not a guess.
			guess := reason == reasonMissing || reason == reasonMalformed || reason == reasonUnknown
			if o.Guard != nil && !o.Guard(w, r, !guess) {
				span.SetStatus(codes.Error, "auth_failures_limited")
				span.End()
				return
			}
			if !ok {
				span.SetStatus(codes.Error, reason)
				span.End()
				reject(w, r, reason)
				return
			}
			if span.IsRecording() {
				span.SetAttributes(tracing.AttrTenant.String(p.TenantID), tracing.AttrKeyID.String(p.KeyID))
			}
			span.End()
			ctx := newContext(r.Context(), p)
			ctx = reqctx.WithLogger(ctx, reqctx.Logger(ctx).With("tenant", p.TenantID, "key_id", p.KeyID))
			// The server's access-log line is logged outside this
			// middleware, with the logger from before it.
			reqctx.Annotate(ctx, slog.String("tenant", p.TenantID), slog.String("key_id", p.KeyID))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// check authenticates key with c, a's Checker, when a implements one,
// else with a, and returns the failure reason, or "".
func check(a Authenticator, c Checker, key string) (Principal, string) {
	if c == nil {
		p, ok := a.Authenticate(key)
		if !ok {
			return Principal{}, reasonUnknown
		}
		return p, ""
	}
	p, res := c.Check(key)
	switch res {
	case OK:
		return p, ""
	case Expired:
		return Principal{}, reasonExpired
	case Stale:
		return Principal{}, reasonStale
	}
	return Principal{}, reasonUnknown
}

// bearerToken extracts the token from the request's single Authorization
// header, which must be "Bearer" (in any case), one or more spaces, and a
// token without whitespace. It returns a failure reason instead of a token
// when the header is missing or malformed.
func bearerToken(h http.Header) (token, reason string) {
	values := h.Values("Authorization")
	switch {
	case len(values) == 0:
		return "", reasonMissing
	case len(values) > 1:
		return "", reasonMalformed
	}
	scheme, rest, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", reasonMalformed
	}
	token = strings.TrimLeft(rest, " ")
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", reasonMalformed
	}
	return token, ""
}

// reject logs the failure at DEBUG and writes the 401 response. The body
// is never read, so the connection is closed after the response rather
// than drained: an unauthenticated client cannot hold it by stalling.
func reject(w http.ResponseWriter, r *http.Request, reason string) {
	ctx := r.Context()
	reqctx.Logger(ctx).DebugContext(ctx, "authentication failed", "reason", reason)
	server.AbandonBody(w, r)
	if reason == reasonStale {
		w.Header().Set("Retry-After", "1")
		apierror.Write(w, http.StatusServiceUnavailable, apierror.TypeServer, staleCode, staleMessage)
		return
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	apierror.Write(w, http.StatusUnauthorized, apierror.TypeInvalidRequest, errCode, errMessage)
}
