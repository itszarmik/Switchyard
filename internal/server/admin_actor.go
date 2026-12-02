package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"switchyard/internal/apierror"
)

// Tenant-scoped admin tokens (DESIGN §17.2). Besides the operator's admin
// token, an /admin/v1/* request may carry a tenant's admin token ("sya_…"),
// which acts for that tenant alone. Authorization is default-deny: a
// route registered with HandleAdmin is the operator's, and a tenant token
// gets 403 forbidden_scope there; only a route registered with
// HandleAdminTenant takes tenant tokens, and its handler confines them to
// their tenant (ActorFrom), answering 404 for another tenant's objects.

// TenantTokenPrefix starts every tenant admin token.
const TenantTokenPrefix = "sya_"

// The error of an operator route called with a tenant token.
const (
	forbiddenScopeCode    = "forbidden_scope"
	forbiddenScopeMessage = "This admin route needs the operator's admin token; a tenant admin token cannot use it."
	staleCode             = "control_plane_stale"
	staleMessage          = "The control plane's data on this replica is older than control_plane.max_staleness; tenant admin tokens are refused until it syncs. Please retry."
)

// ActorOperator is the actor of an operator request, in audit lines.
const ActorOperator = "operator"

// AdminActor is who an admin request acts as: the operator (the zero
// value), or a tenant through one of its admin tokens.
type AdminActor struct {
	// TenantID and TokenID are the tenant and its admin token's id, or
	// both empty for the operator.
	TenantID, TokenID string
}

// Operator reports whether the request acts as the operator.
func (a AdminActor) Operator() bool { return a.TenantID == "" }

// Name is the actor as audit lines name it: "operator", or the tenant
// token's id.
func (a AdminActor) Name() string {
	if a.Operator() {
		return ActorOperator
	}
	return a.TokenID
}

// Allows reports whether the actor may act on tenant's objects: the
// operator on any, a tenant token on its own tenant's only.
func (a AdminActor) Allows(tenant string) bool { return a.Operator() || a.TenantID == tenant }

// actorKey is the context key of the AdminActor.
type actorKey struct{}

// WithActor returns ctx carrying a.
func WithActor(ctx context.Context, a AdminActor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFrom returns the actor of an admin request: the operator when none
// was set (an admin API without a token is the operator's).
func ActorFrom(ctx context.Context) AdminActor {
	a, _ := ctx.Value(actorKey{}).(AdminActor)
	return a
}

// TokenResult is the outcome of checking a tenant admin token.
type TokenResult int

// Tenant token results.
const (
	// TokenUnknown is a token no tenant has: guessed, revoked or deleted.
	TokenUnknown TokenResult = iota
	// TokenOK is a valid token.
	TokenOK
	// TokenExpired is a known token past its expiry, refused like an
	// unknown one.
	TokenExpired
	// TokenStale is a known token refused because the replica's
	// control-plane data is older than control_plane.max_staleness: 503,
	// not counted as a failed authentication.
	TokenStale
)

// TenantTokens checks a tenant admin token, returning its tenant and id.
type TenantTokens func(token string) (tenantID, tokenID string, res TokenResult)

// SetTenantTokens makes /admin/v1/* routes take tenant admin tokens,
// checked by f, next to the operator's admin token. It must be called
// before Start. Without it, only the operator's token authenticates.
func (s *Server) SetTenantTokens(f TenantTokens) {
	s.mustNotBeStarted("SetTenantTokens")
	s.tenantTokens = f
}

// HandleAdminTenant registers h on the admin mux like HandleAdmin, but a
// route under /admin/v1/ also takes tenant admin tokens: h must confine
// them to their tenant (see ActorFrom and AdminActor.Allows).
func (s *Server) HandleAdminTenant(pattern string, h http.Handler) {
	s.mustNotBeStarted("HandleAdminTenant")
	if isAdminAPI(pattern) {
		h = s.guardAdmin(s.requireAdminToken(requireJSON(h)))
	}
	s.adminMux.Handle(pattern, h)
}

// operatorOnly wraps h, an operator route, so that a tenant token gets 403
// forbidden_scope, audited as rejected with its actor; the body is not
// read.
func operatorOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := ActorFrom(r.Context()); !a.Operator() {
			AbandonBody(w, r)
			apierror.Write(w, http.StatusForbidden, apierror.TypeInvalidRequest, forbiddenScopeCode, forbiddenScopeMessage)
			Audit(r, auditAdminRequest, AuditRejected, slog.String("route", r.Pattern), slog.String("reason", forbiddenScopeCode))
			return
		}
		h.ServeHTTP(w, r)
	})
}

// ForbiddenScope answers a tenant token's request for something only the
// operator may do, on a route that takes tenant tokens (such as setting a
// key's policy): 403 forbidden_scope, naming param.
func ForbiddenScope(w http.ResponseWriter, param, message string) {
	apierror.WriteParam(w, http.StatusForbidden, apierror.TypeInvalidRequest, forbiddenScopeCode, message, param)
}

// ForbiddenScopeCode is the error code ForbiddenScope sends.
const ForbiddenScopeCode = forbiddenScopeCode

// tenantToken checks token as a tenant admin token, when it looks like one
// and tenant tokens are on.
func (s *Server) tenantToken(token string) (AdminActor, TokenResult) {
	if s.tenantTokens == nil || !strings.HasPrefix(token, TenantTokenPrefix) {
		return AdminActor{}, TokenUnknown
	}
	tenant, id, res := s.tenantTokens(token)
	if res != TokenOK {
		return AdminActor{}, res
	}
	return AdminActor{TenantID: tenant, TokenID: id}, TokenOK
}
