package controlplane

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"switchyard/internal/apierror"
	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/egress"
	"switchyard/internal/reqctx"
	"switchyard/internal/secrets"
	"switchyard/internal/server"
)

// The admin API (docs/admin-api.md): tenants and keys under /admin/v1/,
// behind the admin token. Listings include the configuration's tenants and
// keys, marked "source": "config", which are read only.

// Paging and body limits.
const (
	// DefaultPageLimit and MaxPageLimit bound ?limit= on listings.
	DefaultPageLimit = 100
	MaxPageLimit     = 1000
	// maxBody bounds a request body.
	maxBody = 64 << 10
	// applyWait bounds how long a write waits for this replica's
	// directory to apply it, so that the key it creates authenticates
	// here as soon as the response arrives.
	applyWait = time.Second
	// storeTimeout bounds each store call.
	storeTimeout = 10 * time.Second
	// idRandomBytes is the randomness of a generated id.
	idRandomBytes = 10
)

// Error codes of the admin API.
const (
	codeDisabled      = "control_plane_disabled"
	codeUnavailable   = "control_plane_unavailable"
	codeInvalidBody   = "invalid_request"
	codeInvalidValue  = "invalid_value"
	codeImmutable     = "immutable_field"
	codeInvalidLimit  = "invalid_limit"
	codeInvalidCursor = "invalid_cursor"
	codeInvalidBool   = "invalid_include_revoked"
	codeTenantMissing = "tenant_not_found"
	codeKeyMissing    = "key_not_found"
	codeIDConflict    = "id_conflict"
	codeHashConflict  = "hash_conflict"
	codeReadOnly      = "read_only_source"
	codeDeleted       = "deleted"
	codePrecondition  = "precondition_failed"
	codeInactive      = "key_inactive"
	codeInvalidSource = "invalid_source"
	// BYOK (DESIGN §16.2).
	codeCredentialMissing  = "credential_not_found" //nolint:gosec // G101: an error code or reason, not a credential
	codeCredentialConflict = "credential_conflict"  //nolint:gosec // G101: an error code or reason, not a credential
	codeCredentialsOff     = "credentials_unavailable"
	codeCredentialRejected = "credential_rejected" //nolint:gosec // G101: an error code or reason, not a credential
	codeVerificationFailed = "verification_unavailable"
	codeAdminTokenMissing  = "admin_token_not_found"
	codeInvalidVerify      = "invalid_verify"
	codeForbiddenScope     = server.ForbiddenScopeCode
)

// Audit actions.
const (
	auditTenantCreate = "tenant.create"
	auditTenantUpdate = "tenant.update"
	auditTenantDelete = "tenant.delete"
	auditKeyCreate    = "key.create"
	auditKeyUpdate    = "key.update"
	auditKeyRevoke    = "key.revoke"
	auditKeyRotate    = "key.rotate"
	// BYOK (DESIGN §16.2).
	auditCredentialCreate  = "credential.create"  //nolint:gosec // G101: an error code or reason, not a credential
	auditCredentialReplace = "credential.replace" //nolint:gosec // G101: an error code or reason, not a credential
	auditCredentialDelete  = "credential.delete"  //nolint:gosec // G101: an error code or reason, not a credential
	auditCredentialRewrap  = "credentials.rewrap"
	auditAdminTokenCreate  = "admin_token.create"
	auditAdminTokenRevoke  = "admin_token.revoke" //nolint:gosec // G101: an error code or reason, not a credential
)

// AdminOptions configures the admin API.
type AdminOptions struct {
	// Store holds the control plane's tenants and keys; nil when the
	// control plane is off, which makes every write 404
	// control_plane_disabled while the listings show the configuration's
	// entries.
	Store Store
	// Config returns the configuration in force: its tenants, keys and
	// hashes are reserved, and its policies and profiles are the ones
	// tenants and keys may name.
	Config func() *config.Config
	// Directory returns the directory in force, whose skipped entries the
	// listings show. Nil shows none.
	Directory func() *Directory
	// Syncer, when set, is asked to sync after each write, and the
	// response waits (up to a second) until this replica applies it.
	Syncer *Syncer
	// Now is the clock for statuses and expiries. Nil means time.Now.
	Now func() time.Time
	// KMS seals the tenants' credentials (bring your own key, DESIGN
	// §16.2); nil refuses to store them (503 credentials_unavailable).
	KMS secrets.KMS
	// Verify, when set, checks a tenant's API key for a provider with one
	// cheap authenticated call, for ?verify=true: nil when the provider
	// accepted it, a *providers.Error otherwise.
	Verify func(ctx context.Context, provider, apiKey string) error
	// CredentialHealth, when set, reports what this replica's routing
	// knows of a credential's key, by its Fingerprint: "" (nothing
	// wrong), "rejected" (the provider refused it) or "rate_limited",
	// shown as its status.
	CredentialHealth func(tenant, id string, fingerprint int64) string
	// Forget, when set, drops a deleted credential's plaintext from this
	// replica's cache at once (the others drop it as they sync).
	Forget func(tenant, id string)
	// Egress is the egress policy of tenant endpoints (DESIGN §17.3),
	// whose URL rules a stored endpoint's base_url must pass; nil, with
	// control_plane.endpoints off, refuses endpoint writes.
	Egress *egress.Policy
	// VerifyEndpoint, when set, calls an endpoint's model list through
	// the egress policy, with apiKey ("" for none), for ?verify=true on
	// an endpoint or on its credential.
	VerifyEndpoint func(ctx context.Context, ep *Endpoint, apiKey string) error
	// Features, when set, reports which features a database policy may
	// use are running on this gateway; a policy write that turns on one
	// that is not gets 400 feature_not_enabled. Nil allows them all.
	Features func() Features
}

// Admin serves the control plane's admin API.
type Admin struct {
	o AdminOptions
	// verifies limits ?verify=true per tenant.
	verifies verifyLimiter
}

// Route is one admin route: a net/http ServeMux pattern and its handler.
// Tenant routes take tenant admin tokens, which their handlers confine to
// their tenant (server.HandleAdminTenant); the others are the operator's
// (server.HandleAdmin).
type Route struct {
	Pattern string
	Handler http.Handler
	Tenant  bool
}

// NewAdmin returns the admin API.
func NewAdmin(o AdminOptions) *Admin {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Admin{o: o}
}

// Routes returns the admin routes, for server.HandleAdmin.
func (a *Admin) Routes() []Route {
	h := func(f func(w http.ResponseWriter, r *http.Request)) http.Handler { return http.HandlerFunc(f) }
	const tenant = true
	return []Route{
		{"GET /admin/v1/control-plane", h(a.status), false},
		{"GET /admin/v1/tenants", h(a.listTenants), tenant},
		{"POST /admin/v1/tenants", h(a.createTenant), false},
		{"GET /admin/v1/tenants/{id}", h(a.getTenant), tenant},
		{"PATCH /admin/v1/tenants/{id}", h(a.updateTenant), false},
		{"DELETE /admin/v1/tenants/{id}", h(a.deleteTenant), false},
		{"GET /admin/v1/tenants/{id}/keys", h(a.listKeys), tenant},
		{"POST /admin/v1/tenants/{id}/keys", h(a.createKey), tenant},
		{"GET /admin/v1/keys/{id}", h(a.getKey), tenant},
		{"PATCH /admin/v1/keys/{id}", h(a.updateKey), tenant},
		{"DELETE /admin/v1/keys/{id}", h(a.revokeKey), tenant},
		{"POST /admin/v1/keys/{id}/rotate", h(a.rotateKey), tenant},
		{"GET /admin/v1/tenants/{id}/credentials", h(a.listCredentials), tenant},
		{"POST /admin/v1/tenants/{id}/credentials", h(a.createCredential), tenant},
		{"GET /admin/v1/tenants/{id}/credentials/{cred}", h(a.getCredential), tenant},
		{"PUT /admin/v1/tenants/{id}/credentials/{cred}", h(a.replaceCredential), tenant},
		{"DELETE /admin/v1/tenants/{id}/credentials/{cred}", h(a.deleteCredential), tenant},
		{"POST /admin/v1/credentials/rewrap", h(a.rewrapCredentials), false},
		{"GET /admin/v1/tenants/{id}/endpoints", h(a.listEndpoints), tenant},
		{"POST /admin/v1/tenants/{id}/endpoints", h(a.createEndpoint), tenant},
		{"GET /admin/v1/tenants/{id}/endpoints/{endpoint}", h(a.getEndpoint), tenant},
		{"PUT /admin/v1/tenants/{id}/endpoints/{endpoint}", h(a.replaceEndpoint), tenant},
		{"DELETE /admin/v1/tenants/{id}/endpoints/{endpoint}", h(a.deleteEndpoint), tenant},
		{"GET /admin/v1/tenants/{id}/admin-tokens", h(a.listAdminTokens), tenant},
		{"POST /admin/v1/tenants/{id}/admin-tokens", h(a.createAdminToken), false},
		{"DELETE /admin/v1/tenants/{id}/admin-tokens/{tok}", h(a.revokeAdminToken), tenant},
		{"GET /admin/v1/policies", h(a.listOperatorPolicies), false},
		{"POST /admin/v1/policies", h(a.createOperatorPolicy), false},
		{"GET /admin/v1/policies/{policy}", h(a.getOperatorPolicy), false},
		{"PUT /admin/v1/policies/{policy}", h(a.replaceOperatorPolicy), false},
		{"DELETE /admin/v1/policies/{policy}", h(a.deleteOperatorPolicy), false},
		{"GET /admin/v1/tenants/{id}/policies", h(a.listTenantPolicies), tenant},
		{"POST /admin/v1/tenants/{id}/policies", h(a.createTenantPolicy), tenant},
		{"GET /admin/v1/tenants/{id}/policies/{policy}", h(a.getTenantPolicy), tenant},
		{"PUT /admin/v1/tenants/{id}/policies/{policy}", h(a.replaceTenantPolicy), tenant},
		{"DELETE /admin/v1/tenants/{id}/policies/{policy}", h(a.deleteTenantPolicy), tenant},
	}
}

// tenantObject is a tenant as the admin API shows it.
type tenantObject struct {
	Object    string        `json:"object"`
	ID        string        `json:"id"`
	Source    string        `json:"source"`
	Policy    string        `json:"policy"`
	RateLimit rateLimitJSON `json:"rate_limit"`
	Budgets   []budgetJSON  `json:"budgets"`
	// BYOK is the tenant's bring-your-own-key mode: off, preferred or
	// required.
	BYOK string `json:"byok"`
	// Skipped is why the directory leaves a database tenant out, if it
	// does (a reload made it collide or dangle).
	Skipped   string     `json:"skipped,omitempty"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
	Version   int64      `json:"version"`
}

// keyObject is a key as the admin API shows it: never its hash.
type keyObject struct {
	Object    string         `json:"object"`
	ID        string         `json:"id"`
	TenantID  string         `json:"tenant_id"`
	Source    string         `json:"source"`
	Status    string         `json:"status"`
	Hint      string         `json:"hint,omitempty"`
	Tags      []string       `json:"tags"`
	Policy    string         `json:"policy"`
	RateLimit *rateLimitJSON `json:"rate_limit"`
	Skipped   string         `json:"skipped,omitempty"`
	ExpiresAt *time.Time     `json:"expires_at"`
	// GraceUntil is the end of the grace period a rotation gave the key;
	// the key stops at the earlier of it and ExpiresAt.
	GraceUntil *time.Time `json:"grace_until"`
	CreatedAt  *time.Time `json:"created_at"`
	UpdatedAt  *time.Time `json:"updated_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	Version    int64      `json:"version"`
}

// Key statuses.
const (
	statusActive  = "active"
	statusExpired = "expired"
	statusRevoked = "revoked"
)

// listObject is a page of a listing.
type listObject[T any] struct {
	Object  string `json:"object"`
	Data    []T    `json:"data"`
	HasMore bool   `json:"has_more"`
	// NextAfter is the cursor of the next page (?after=), when HasMore.
	NextAfter string `json:"next_after,omitempty"`
}

// createdKey is the answer to a key creation or rotation: the key object,
// with the plaintext key when the server generated it, and for a rotation
// the previous key.
type createdKey struct {
	Key string `json:"key,omitempty"`
	keyObject
	Previous *keyObject `json:"previous,omitempty"`
}

// timePtr returns &t, or nil when t is zero.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// dbTenantObject shows a database tenant.
func (a *Admin) dbTenantObject(t *Tenant) tenantObject {
	o := tenantObject{
		Object: "tenant", ID: t.ID, Source: auth.SourceDatabase, Policy: t.Policy,
		RateLimit: rateLimitToJSON(t.RateLimit), Budgets: budgetsToJSON(t.Budgets), BYOK: byokMode(t.BYOK),
		CreatedAt: timePtr(t.CreatedAt), UpdatedAt: timePtr(t.UpdatedAt), DeletedAt: timePtr(t.DeletedAt), Version: t.Version,
	}
	if !t.Deleted() && a.o.Directory != nil {
		o.Skipped = a.o.Directory().Skipped("tenant", t.ID)
	}
	return o
}

// configTenantObject shows a config tenant.
func configTenantObject(t *config.Tenant) tenantObject {
	return tenantObject{Object: "tenant", ID: t.ID, Source: auth.SourceConfig, Policy: t.Policy,
		RateLimit: rateLimitToJSON(t.RateLimit), Budgets: budgetsToJSON(t.Budgets), BYOK: byokMode(t.BYOK)}
}

// dbKeyObject shows a database key.
func (a *Admin) dbKeyObject(k *Key) keyObject {
	o := keyObject{
		Object: "key", ID: k.ID, TenantID: k.TenantID, Source: auth.SourceDatabase, Status: statusActive, Hint: k.Hint,
		Tags: k.Tags, Policy: k.Policy, ExpiresAt: timePtr(k.ExpiresAt), GraceUntil: timePtr(k.GraceUntil),
		CreatedAt: timePtr(k.CreatedAt), UpdatedAt: timePtr(k.UpdatedAt), RevokedAt: timePtr(k.RevokedAt), Version: k.Version,
	}
	if k.RateLimit != nil {
		r := rateLimitToJSON(*k.RateLimit)
		o.RateLimit = &r
	}
	switch {
	case k.Revoked():
		o.Status = statusRevoked
	case k.Expired(a.o.Now()):
		o.Status = statusExpired
	}
	if o.Tags == nil {
		o.Tags = []string{}
	}
	if !k.Revoked() && a.o.Directory != nil {
		o.Skipped = a.o.Directory().Skipped("key", k.ID)
	}
	return o
}

// configKeyObject shows a config key.
func configKeyObject(t *config.Tenant, k *config.APIKey) keyObject {
	o := keyObject{Object: "key", ID: k.ID, TenantID: t.ID, Source: auth.SourceConfig, Status: statusActive,
		Tags: slices.Clone(k.Tags), Policy: k.Policy}
	if k.RateLimit != nil {
		r := rateLimitToJSON(*k.RateLimit)
		o.RateLimit = &r
	}
	if o.Tags == nil {
		o.Tags = []string{}
	}
	return o
}

// writeJSON sends v with status, and the ETag of version when it is set.
func writeJSON(w http.ResponseWriter, status int, v any, version int64) {
	data, err := json.Marshal(v)
	if err != nil {
		apierror.Write(w, http.StatusInternalServerError, apierror.TypeServer, "internal_error", "Could not encode the answer.")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	if version > 0 {
		h.Set("ETag", etag(version))
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

// etag is the entity tag of a row version.
func etag(version int64) string { return `"v` + strconv.FormatInt(version, 10) + `"` }

// ifMatch parses the If-Match header: 0 without one or with "*", else the
// version of its single strong entity tag "v<version>". A header that
// names no such tag can match no row: ok is false.
func ifMatch(r *http.Request) (version int64, ok bool) {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	if v == "" || v == "*" {
		return 0, true
	}
	inner, found := strings.CutPrefix(v, `"v`)
	inner, found2 := strings.CutSuffix(inner, `"`)
	n, err := strconv.ParseInt(inner, 10, 64)
	if !found || !found2 || err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// adminError is an error answer and its audit reason.
type adminError struct {
	status         int
	errType, code  string
	message, param string
}

// fail answers e and audits it under action, with e's code as the
// reason, unless action is "" (a read).
func fail(w http.ResponseWriter, r *http.Request, action string, e adminError, attrs ...slog.Attr) {
	if e.errType == "" {
		e.errType = apierror.TypeInvalidRequest
	}
	apierror.WriteParam(w, e.status, e.errType, e.code, e.message, e.param)
	if action == "" {
		return
	}
	result := server.AuditRejected
	if e.status >= 500 {
		result = server.AuditError
	}
	server.Audit(r, action, result, append(attrs, slog.String("reason", e.code))...)
}

// disabled is the answer to a write with the control plane off.
var disabled = adminError{status: http.StatusNotFound, code: codeDisabled,
	message: "The control plane is disabled (control_plane.enabled is false): tenants and keys come from the configuration only."}

// storeError maps a store error to its answer. what is "tenant" or "key".
func storeError(r *http.Request, err error, what string) adminError {
	missing := codeTenantMissing
	if what == "key" {
		missing = codeKeyMissing
	}
	var fe *fieldError
	switch {
	case errors.Is(err, ErrNotFound):
		return adminError{status: http.StatusNotFound, code: missing, message: "The " + what + " does not exist."}
	case errors.Is(err, ErrVersionMismatch):
		return adminError{status: http.StatusPreconditionFailed, code: codePrecondition,
			message: "The " + what + " has changed: If-Match does not name its current version (its ETag)."}
	case errors.Is(err, ErrDuplicateID):
		return adminError{status: http.StatusConflict, code: codeIDConflict, param: "id", message: "The id is already used."}
	case errors.Is(err, ErrDuplicateHash):
		return adminError{status: http.StatusConflict, code: codeHashConflict, param: "hash", message: "The key hash is already used."}
	case errors.Is(err, ErrDeleted):
		return adminError{status: http.StatusConflict, code: codeDeleted, message: "The " + what + " is deleted or revoked; it can only be read."}
	case errors.As(err, &fe):
		return adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: fe.path, message: fe.Error()}
	case errors.Is(err, ErrUnknownPolicy):
		// A database policy deleted, or never in scope, as the write
		// checked it.
		return adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "policy",
			message: "policy names a policy that does not exist or that this " + what + " may not use."}
	}
	reqctx.Logger(r.Context()).WarnContext(r.Context(), "control plane: store call failed", "error", err)
	return adminError{status: http.StatusServiceUnavailable, errType: apierror.TypeServer, code: codeUnavailable,
		message: "The control plane's database is unavailable; nothing was changed. Please retry."}
}

// decodeBody decodes the request's JSON object into v, refusing unknown
// fields, trailing data and bodies over 64 KiB.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) *adminError {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		msg := "The body must be one JSON object with the documented fields."
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) && ute.Field != "" {
			msg = "The field " + ute.Field + " has the wrong type."
		} else if err != nil && strings.HasPrefix(err.Error(), "json: unknown field ") {
			msg = "Unknown field " + strings.TrimPrefix(err.Error(), "json: unknown field ") + "."
		}
		return &adminError{status: http.StatusBadRequest, code: codeInvalidBody, message: msg}
	}
	return nil
}

// decodePatch decodes a JSON merge patch: an object whose keys must be in
// allowed; immutable keys are refused with immutable_field.
func decodePatch(w http.ResponseWriter, r *http.Request, allowed, immutable []string) (map[string]json.RawMessage, *adminError) {
	var m map[string]json.RawMessage
	if e := decodeBody(w, r, &m); e != nil {
		return nil, e
	}
	if m == nil {
		return nil, &adminError{status: http.StatusBadRequest, code: codeInvalidBody, message: "The body must be a JSON object."}
	}
	for _, k := range slices.Sorted(mapsKeys(m)) {
		switch {
		case slices.Contains(immutable, k):
			return nil, &adminError{status: http.StatusBadRequest, code: codeImmutable, param: k, message: "The field " + k + " cannot be changed."}
		case !slices.Contains(allowed, k):
			return nil, &adminError{status: http.StatusBadRequest, code: codeInvalidBody, param: k,
				message: "Unknown field " + strconv.Quote(k) + "; a patch may set " + strings.Join(allowed, ", ") + "."}
		}
	}
	return m, nil
}

// mapsKeys returns the keys of m.
func mapsKeys(m map[string]json.RawMessage) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// isNull reports whether a patch value is JSON null.
func isNull(v json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(v), []byte("null")) }

// field decodes a patch value into v, strictly.
func field(name string, raw json.RawMessage, v any) *adminError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidBody, param: name, message: "The field " + name + " has the wrong type or shape."}
	}
	return nil
}

// problems maps validation errors to an answer: the first error's path is
// the param, and the message lists them all. prefix is stripped from the
// paths.
func problems(ps []config.Problem, prefix string) *adminError {
	if len(ps) == 0 {
		return nil
	}
	msgs := make([]string, len(ps))
	for i, p := range ps {
		path := strings.TrimPrefix(strings.TrimPrefix(p.Path, prefix), ".")
		msgs[i] = path + ": " + p.Message
		ps[i].Path = path
	}
	return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: ps[0].Path, message: strings.Join(msgs, "; ")}
}

// page parses ?limit=, ?after= and ?include_revoked=.
func page(r *http.Request) (Page, *adminError) {
	q := r.URL.Query()
	p := Page{Limit: DefaultPageLimit, After: q.Get("after")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxPageLimit {
			return Page{}, &adminError{status: http.StatusBadRequest, code: codeInvalidLimit, param: "limit",
				message: fmt.Sprintf("limit must be an integer from 1 to %d.", MaxPageLimit)}
		}
		p.Limit = n
	}
	if p.After != "" && !config.ValidID(p.After) {
		return Page{}, &adminError{status: http.StatusBadRequest, code: codeInvalidCursor, param: "after",
			message: "after must be an id from a previous page's next_after."}
	}
	if v := q.Get("include_revoked"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Page{}, &adminError{status: http.StatusBadRequest, code: codeInvalidBool, param: "include_revoked",
				message: "include_revoked must be true or false."}
		}
		p.IncludeDeleted = b
	}
	return p, nil
}

// merge returns the first p.Limit items of a and b (each sorted by id) in
// id order, and whether more remain.
func merge[T any](a, b []T, id func(*T) string, limit int) ([]T, bool) {
	all := append(slices.Clone(a), b...)
	slices.SortStableFunc(all, func(x, y T) int { return cmp.Compare(id(&x), id(&y)) })
	if len(all) > limit {
		return all[:limit], true
	}
	return all, false
}

// list sends a page.
func list[T any](w http.ResponseWriter, items []T, more bool, id func(*T) string) {
	out := listObject[T]{Object: "list", Data: items, HasMore: more}
	if out.Data == nil {
		out.Data = []T{}
	}
	if more && len(items) > 0 {
		out.NextAfter = id(&items[len(items)-1])
	}
	writeJSON(w, http.StatusOK, out, 0)
}

// storeCtx bounds a store call.
func storeCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), storeTimeout)
}

// HeaderApplied is the response header of an admin write that says
// whether the replica that served it had applied the change to its own
// directory before answering: "true", or "false" when it had not within a
// second (it then applies it shortly, as every replica does).
const HeaderApplied = "X-Switchyard-Applied"

// applied, called once a write has committed, asks for a sync and waits,
// up to a second, until a sync whose read started after the write has
// succeeded on this replica (Syncer.WaitSynced: its directory then holds
// the write, even if the database's versions went back), and sets
// HeaderApplied.
func (a *Admin) applied(w http.ResponseWriter, r *http.Request) {
	ok := false
	if a.o.Syncer != nil {
		mark := a.o.Syncer.Mark()
		a.o.Syncer.Kick()
		ctx, cancel := context.WithTimeout(r.Context(), applyWait)
		ok = a.o.Syncer.WaitSynced(ctx, mark)
		cancel()
	}
	w.Header().Set(HeaderApplied, strconv.FormatBool(ok))
}

// writable refuses a write, without touching the database, while the
// replica's Syncer cannot vouch for it: before its full load, or while it
// refuses the database as another installation (see Syncer.Writable).
func (a *Admin) writable() *adminError {
	if a.o.Syncer == nil || a.o.Syncer.Writable() {
		return nil
	}
	return &adminError{status: http.StatusServiceUnavailable, errType: apierror.TypeServer, code: codeUnavailable,
		message: "The control plane's database is not the one this replica loaded at startup, or it is not loaded yet; nothing was changed. See GET /admin/v1/control-plane."}
}

// pathID returns the {id} path value, and an attribute naming it for
// the audit line when it is a valid id (anything else is client input
// that is not logged).
func pathID(r *http.Request, attr string) (string, []slog.Attr) {
	id := r.PathValue("id")
	if config.ValidID(id) {
		return id, []slog.Attr{slog.String(attr, id)}
	}
	return id, nil
}

// Sources a request can address with ?source=.
const (
	sourceAny      = ""
	sourceConfig   = "config"
	sourceDatabase = "database"
)

// sourceParam parses ?source=: empty (the configuration's entry when it
// has the id, else the database's), config or database.
func sourceParam(r *http.Request) (string, *adminError) {
	switch s := r.URL.Query().Get("source"); s {
	case sourceAny, sourceConfig, sourceDatabase:
		return s, nil
	}
	return "", &adminError{status: http.StatusBadRequest, code: codeInvalidSource, param: "source",
		message: "source must be config or database."}
}

// configTenant returns cfg's tenant id, or nil.
func configTenant(cfg *config.Config, id string) *config.Tenant {
	for i := range cfg.Tenants {
		if cfg.Tenants[i].ID == id {
			return &cfg.Tenants[i]
		}
	}
	return nil
}

// configKey returns cfg's key id and its tenant, or nil.
func configKey(cfg *config.Config, id string) (*config.Tenant, *config.APIKey) {
	for i := range cfg.Tenants {
		t := &cfg.Tenants[i]
		for j := range t.Keys {
			if t.Keys[j].ID == id {
				return t, &t.Keys[j]
			}
		}
	}
	return nil, nil
}

// configHash reports whether cfg uses hash.
func configHash(cfg *config.Config, hash string) bool {
	for _, t := range cfg.Tenants {
		for _, k := range t.Keys {
			if k.Hash == hash {
				return true
			}
		}
	}
	return false
}

// readOnly is the answer to a write to a config entry.
func readOnly(what string) adminError {
	return adminError{status: http.StatusConflict, code: codeReadOnly,
		message: "The " + what + " comes from the configuration file, which the admin API cannot change; edit the file and reload. " +
			"A database entry with the same id, which the configuration overrides, can be addressed with ?source=database."}
}

// randomID returns prefix and 20 random hex digits: a valid tenant or key
// id.
func randomID(prefix string) (string, error) {
	var b [idRandomBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("controlplane: generate an id: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

// target resolves the entry a write to id addresses, for a store-backed
// write: it returns nil when the database's entry is addressed, and the
// answer otherwise (409 read_only_source for a configuration entry, which
// an id the configuration uses addresses unless ?source=database; 404
// for ?source=config without one).
func target(r *http.Request, inConfig bool, what string) *adminError {
	src, e := sourceParam(r)
	switch {
	case e != nil:
		return e
	case src == sourceDatabase:
		return nil
	case inConfig:
		ro := readOnly(what)
		return &ro
	case src == sourceConfig:
		nf := storeError(r, ErrNotFound, what)
		return &nf
	}
	return nil
}

// statusObject is the answer of GET /admin/v1/control-plane.
type statusObject struct {
	Object  string `json:"object"`
	Enabled bool   `json:"enabled"`
	// InstallationID identifies the database the replica loaded at
	// startup; a replica refuses data from another one.
	InstallationID string `json:"installation_id,omitempty"`
	// Version is the highest version the replica's directory applied.
	Version int64 `json:"version"`
	// LastSyncAt is when the last successful sync started reading.
	LastSyncAt *time.Time `json:"last_sync_at,omitempty"`
	// Writable is false while writes are refused (see Syncer.Writable).
	Writable bool `json:"writable"`
}

// status serves GET /admin/v1/control-plane: this replica's view of the
// control plane. It reads nothing from the database.
func (a *Admin) status(w http.ResponseWriter, _ *http.Request) {
	out := statusObject{Object: "control_plane", Enabled: a.o.Store != nil}
	out.Writable = a.o.Store != nil && a.writable() == nil
	if s := a.o.Syncer; s != nil {
		out.InstallationID = s.Installation()
		if d := s.Data(); d != nil {
			out.Version = d.Version
		}
		if n := s.LastSync().Load(); n > 0 {
			t := time.Unix(0, n).UTC()
			out.LastSyncAt = &t
		}
	}
	writeJSON(w, http.StatusOK, out, 0)
}

// ---- tenants ----

// tenantBody is the body of POST /admin/v1/tenants.
type tenantBody struct {
	ID        string         `json:"id"`
	Policy    string         `json:"policy"`
	RateLimit *rateLimitJSON `json:"rate_limit"`
	Budgets   []budgetJSON   `json:"budgets"`
	BYOK      string         `json:"byok"`
}

// keepRowPolicy returns extra, and, when patch leaves `policy` alone, also
// the row's own policy (as the write reads it): it was checked when it was
// set, the store refuses a reference that dangles, and the directory
// fails closed if one ever does, so a patch of other fields never fails on
// it (review round 2, B10).
func keepRowPolicy(extra func(string) *config.Policy, patch map[string]json.RawMessage, rowPolicy string) func(string) *config.Policy {
	if _, ok := patch["policy"]; ok || rowPolicy == "" {
		return extra
	}
	return func(id string) *config.Policy {
		if id == rowPolicy {
			return &config.Policy{ID: id, BaselineModel: "-"}
		}
		if extra != nil {
			return extra(id)
		}
		return nil
	}
}

// checkTenant applies the defaults to t and validates it against cfg,
// with the database policies extra returns (Admin.policyRefs) as valid
// policies too; burstSet says whether the rate limit's burst was given.
func checkTenant(cfg *config.Config, t *Tenant, burstSet bool, extra func(string) *config.Policy) *adminError {
	ct := t.Config()
	config.ApplyTenantDefaults(&ct, func(path string) bool { return burstSet && path == "rate_limit.burst" })
	if e := problems(config.CheckTenantWith(cfg, &ct, extra), ""); e != nil {
		return e
	}
	t.RateLimit, t.Budgets = ct.RateLimit, ct.Budgets
	return nil
}

func (a *Admin) listTenants(w http.ResponseWriter, r *http.Request) {
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	if actor := server.ActorFrom(r.Context()); !actor.Operator() {
		a.listOwnTenant(w, r, actor.TenantID, p)
		return
	}
	cfg := a.o.Config()
	var cfgItems []tenantObject
	for i := range cfg.Tenants {
		if t := &cfg.Tenants[i]; t.ID > p.After {
			cfgItems = append(cfgItems, configTenantObject(t))
		}
	}
	var dbItems []tenantObject
	if a.o.Store != nil {
		ctx, cancel := storeCtx(r)
		defer cancel()
		rows, err := a.o.Store.ListTenants(ctx, Page{After: p.After, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
		if err != nil {
			fail(w, r, "", storeError(r, err, "tenant"))
			return
		}
		for i := range rows {
			dbItems = append(dbItems, a.dbTenantObject(&rows[i]))
		}
	}
	id := func(t *tenantObject) string { return t.ID }
	items, more := merge(cfgItems, dbItems, id, p.Limit)
	list(w, items, more, id)
}

func (a *Admin) getTenant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !inScope(r, id) {
		fail(w, r, "", storeError(r, ErrNotFound, "tenant"))
		return
	}
	src, e := sourceParam(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	if src != sourceDatabase {
		if t := configTenant(a.o.Config(), id); t != nil {
			writeJSON(w, http.StatusOK, configTenantObject(t), 0)
			return
		}
	}
	if a.o.Store == nil || src == sourceConfig {
		fail(w, r, "", storeError(r, ErrNotFound, "tenant"))
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	t, err := a.o.Store.GetTenant(ctx, id)
	if err != nil {
		fail(w, r, "", storeError(r, err, "tenant"))
		return
	}
	writeJSON(w, http.StatusOK, a.dbTenantObject(&t), t.Version)
}

func (a *Admin) createTenant(w http.ResponseWriter, r *http.Request) {
	if a.o.Store == nil {
		fail(w, r, auditTenantCreate, disabled)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditTenantCreate, *e)
		return
	}
	var body tenantBody
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, auditTenantCreate, *e)
		return
	}
	cfg := a.o.Config()
	t := Tenant{ID: body.ID, Policy: body.Policy, BYOK: body.BYOK}
	if t.ID == "" {
		var err error
		if t.ID, err = randomID("t_"); err != nil {
			fail(w, r, auditTenantCreate, storeError(r, err, "tenant"))
			return
		}
	}
	burstSet := false
	if body.RateLimit != nil {
		t.RateLimit, burstSet = body.RateLimit.config()
	}
	var err error
	if t.Budgets, err = budgetsFromJSON(body.Budgets); err != nil {
		fail(w, r, auditTenantCreate, storeError(r, err, "tenant"))
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	extra, err := a.policyRefs(ctx, "", t.Policy)
	if err != nil {
		fail(w, r, auditTenantCreate, storeError(r, err, "tenant"))
		return
	}
	if e := checkTenant(cfg, &t, burstSet, extra); e != nil {
		fail(w, r, auditTenantCreate, *e)
		return
	}
	attrs := []slog.Attr{slog.String("tenant", t.ID)}
	if configTenant(cfg, t.ID) != nil {
		fail(w, r, auditTenantCreate, adminError{status: http.StatusConflict, code: codeIDConflict, param: "id",
			message: "The id is used by a tenant of the configuration file."}, attrs...)
		return
	}
	t, err = a.o.Store.CreateTenant(ctx, t)
	if err != nil {
		fail(w, r, auditTenantCreate, storeError(r, err, "tenant"), attrs...)
		return
	}
	server.Audit(r, auditTenantCreate, server.AuditOK, append(attrs, slog.Int64("version", t.Version))...)
	a.applied(w, r)
	w.Header().Set("Location", "/admin/v1/tenants/"+t.ID)
	writeJSON(w, http.StatusCreated, a.dbTenantObject(&t), t.Version)
}

// tenantPatchFields are the fields a tenant patch may set.
var tenantPatchFields = []string{"policy", "rate_limit", "budgets", "byok"}

func (a *Admin) updateTenant(w http.ResponseWriter, r *http.Request) {
	id, attrs := pathID(r, "tenant")
	if a.o.Store == nil {
		fail(w, r, auditTenantUpdate, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditTenantUpdate, *e, attrs...)
		return
	}
	cfg := a.o.Config()
	if e := target(r, configTenant(cfg, id) != nil, "tenant"); e != nil {
		fail(w, r, auditTenantUpdate, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditTenantUpdate, storeError(r, ErrVersionMismatch, "tenant"), attrs...)
		return
	}
	patch, e := decodePatch(w, r, tenantPatchFields, []string{"id", "source", "version"})
	if e != nil {
		fail(w, r, auditTenantUpdate, *e, attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	// The database policy the patch names, read before the write (which
	// checks it again within itself).
	var named string
	if v, ok := patch["policy"]; ok && !isNull(v) {
		_ = json.Unmarshal(v, &named)
	}
	extra, err := a.policyRefs(ctx, "", named)
	if err != nil {
		fail(w, r, auditTenantUpdate, storeError(r, err, "tenant"), attrs...)
		return
	}
	t, err := a.o.Store.UpdateTenant(ctx, id, ifv, func(t *Tenant) error {
		burstSet := true // a stored rate limit keeps its burst
		if v, ok := patch["policy"]; ok {
			t.Policy = ""
			if !isNull(v) {
				if e := field("policy", v, &t.Policy); e != nil {
					return e
				}
			}
		}
		if v, ok := patch["rate_limit"]; ok {
			t.RateLimit, burstSet = config.RateLimit{}, false
			if !isNull(v) {
				var rl rateLimitJSON
				if e := field("rate_limit", v, &rl); e != nil {
					return e
				}
				t.RateLimit, burstSet = rl.config()
			}
		}
		if v, ok := patch["byok"]; ok {
			t.BYOK = ""
			if !isNull(v) {
				if e := field("byok", v, &t.BYOK); e != nil {
					return e
				}
			}
		}
		if v, ok := patch["budgets"]; ok {
			t.Budgets = nil
			if !isNull(v) {
				var bs []budgetJSON
				if e := field("budgets", v, &bs); e != nil {
					return e
				}
				var err error
				if t.Budgets, err = budgetsFromJSON(bs); err != nil {
					return err
				}
			}
		}
		if e := checkTenant(cfg, t, burstSet, keepRowPolicy(extra, patch, t.Policy)); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		a.failWrite(w, r, auditTenantUpdate, err, "tenant", attrs)
		return
	}
	server.Audit(r, auditTenantUpdate, server.AuditOK, append(attrs, slog.Int64("version", t.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.dbTenantObject(&t), t.Version)
}

// failWrite answers a failed write: an *adminError from the update
// function as it is, and the rest through storeError.
func (a *Admin) failWrite(w http.ResponseWriter, r *http.Request, action string, err error, what string, attrs []slog.Attr) {
	var ae *adminError
	if errors.As(err, &ae) {
		fail(w, r, action, *ae, attrs...)
		return
	}
	fail(w, r, action, storeError(r, err, what), attrs...)
}

// Error makes *adminError an error, so update functions can return one.
func (e *adminError) Error() string { return e.message }

func (a *Admin) deleteTenant(w http.ResponseWriter, r *http.Request) {
	id, attrs := pathID(r, "tenant")
	if a.o.Store == nil {
		fail(w, r, auditTenantDelete, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditTenantDelete, *e, attrs...)
		return
	}
	if e := target(r, configTenant(a.o.Config(), id) != nil, "tenant"); e != nil {
		fail(w, r, auditTenantDelete, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditTenantDelete, storeError(r, ErrVersionMismatch, "tenant"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	t, err := a.o.Store.DeleteTenant(ctx, id, ifv)
	if err != nil {
		a.failWrite(w, r, auditTenantDelete, err, "tenant", attrs)
		return
	}
	server.Audit(r, auditTenantDelete, server.AuditOK, append(attrs, slog.Int64("version", t.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.dbTenantObject(&t), t.Version)
}

// ---- keys ----

// keyBody is the body of POST /admin/v1/tenants/{id}/keys.
type keyBody struct {
	ID        string         `json:"id"`
	Tags      []string       `json:"tags"`
	Policy    string         `json:"policy"`
	RateLimit *rateLimitJSON `json:"rate_limit"`
	ExpiresAt *time.Time     `json:"expires_at"`
	Hash      string         `json:"hash"`
}

// rotateBody is the body of POST /admin/v1/keys/{id}/rotate.
type rotateBody struct {
	// Grace is how long the old key keeps working, as a Go duration
	// ("1h", "30m"); "" or "0s" revokes it at once.
	Grace string `json:"grace"`
}

// checkKey applies the defaults to k and validates it, as a key of its
// tenant, against cfg. Only the key's own problems are reported.
func checkKey(cfg *config.Config, tenant *Tenant, k *Key, burstSet bool, extra func(string) *config.Policy) *adminError {
	ct := tenant.Config()
	ct.Keys = []config.APIKey{k.Config()}
	config.ApplyTenantDefaults(&ct, func(path string) bool {
		return path == "rate_limit.burst" || burstSet && path == "keys[0].rate_limit.burst"
	})
	var own []config.Problem
	for _, p := range config.CheckTenantWith(cfg, &ct, extra) {
		if strings.HasPrefix(p.Path, "keys[0]") {
			own = append(own, p)
		}
	}
	if e := problems(own, "keys[0]"); e != nil {
		return e
	}
	k.RateLimit = ct.Keys[0].RateLimit
	return nil
}

// tenantOf reads the database tenant of a key creation, mapping a missing
// one to its answer. An id the configuration uses addresses the
// configuration's tenant, which is read only.
func (a *Admin) tenantOf(ctx context.Context, r *http.Request, cfg *config.Config, id string) (Tenant, *adminError) {
	if configTenant(cfg, id) != nil {
		e := readOnly("tenant")
		return Tenant{}, &e
	}
	t, err := a.o.Store.GetTenant(ctx, id)
	switch {
	case err != nil:
		e := storeError(r, err, "tenant")
		return Tenant{}, &e
	case t.Deleted():
		e := storeError(r, ErrDeleted, "tenant")
		return Tenant{}, &e
	}
	return t, nil
}

func (a *Admin) listKeys(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	if !inScope(r, tenantID) {
		fail(w, r, "", storeError(r, ErrNotFound, "tenant"))
		return
	}
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	var cfgItems []keyObject
	ct := configTenant(a.o.Config(), tenantID)
	if ct != nil {
		for i := range ct.Keys {
			if k := &ct.Keys[i]; k.ID > p.After {
				cfgItems = append(cfgItems, configKeyObject(ct, k))
			}
		}
	}
	var dbItems []keyObject
	if a.o.Store != nil {
		ctx, cancel := storeCtx(r)
		defer cancel()
		if ct == nil {
			if _, err := a.o.Store.GetTenant(ctx, tenantID); err != nil {
				fail(w, r, "", storeError(r, err, "tenant"))
				return
			}
		}
		rows, err := a.o.Store.ListKeys(ctx, tenantID, Page{After: p.After, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
		if err != nil {
			fail(w, r, "", storeError(r, err, "key"))
			return
		}
		for i := range rows {
			dbItems = append(dbItems, a.dbKeyObject(&rows[i]))
		}
	} else if ct == nil {
		fail(w, r, "", storeError(r, ErrNotFound, "tenant"))
		return
	}
	id := func(k *keyObject) string { return k.ID }
	items, more := merge(cfgItems, dbItems, id, p.Limit)
	list(w, items, more, id)
}

func (a *Admin) getKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	src, e := sourceParam(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	if src != sourceDatabase {
		if t, k := configKey(a.o.Config(), id); k != nil && inScope(r, t.ID) {
			writeJSON(w, http.StatusOK, configKeyObject(t, k), 0)
			return
		}
	}
	if a.o.Store == nil || src == sourceConfig {
		fail(w, r, "", storeError(r, ErrNotFound, "key"))
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	k, err := a.o.Store.GetKey(ctx, id)
	if err == nil && !inScope(r, k.TenantID) {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, r, "", storeError(r, err, "key"))
		return
	}
	writeJSON(w, http.StatusOK, a.dbKeyObject(&k), k.Version)
}

// newKey returns a new generated key: its plaintext, hash and hint.
func newKey() (plaintext string, k Key, err error) {
	plaintext, hash, err := auth.GenerateKey()
	if err != nil {
		return "", Key{}, err
	}
	return plaintext, Key{Hash: hash, Hint: plaintext[len(plaintext)-4:]}, nil
}

func (a *Admin) createKey(w http.ResponseWriter, r *http.Request) {
	tenantID, attrs := pathID(r, "tenant")
	if !inScope(r, tenantID) {
		fail(w, r, auditKeyCreate, storeError(r, ErrNotFound, "tenant"))
		return
	}
	if a.o.Store == nil {
		fail(w, r, auditKeyCreate, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	var body keyBody
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	e := tenantKeyFields(r, body.Tags != nil, false, body.RateLimit != nil)
	if e == nil {
		e = tenantKeyPolicy(r, tenantID, "", body.Policy)
	}
	if e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	cfg := a.o.Config()
	ctx, cancel := storeCtx(r)
	defer cancel()
	tenant, e := a.tenantOf(ctx, r, cfg, tenantID)
	if e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	var (
		plaintext string
		k         Key
		err       error
	)
	if body.Hash != "" {
		k = Key{Hash: body.Hash}
	} else if plaintext, k, err = newKey(); err != nil {
		fail(w, r, auditKeyCreate, storeError(r, err, "key"), attrs...)
		return
	}
	k.ID, k.TenantID, k.Tags, k.Policy = body.ID, tenant.ID, body.Tags, body.Policy
	if k.ID == "" {
		if k.ID, err = randomID("k_"); err != nil {
			fail(w, r, auditKeyCreate, storeError(r, err, "key"), attrs...)
			return
		}
	}
	burstSet := false
	if body.RateLimit != nil {
		l, set := body.RateLimit.config()
		k.RateLimit, burstSet = &l, set
	}
	if body.ExpiresAt != nil {
		if e := expiryInRange(*body.ExpiresAt); e != nil {
			fail(w, r, auditKeyCreate, *e, attrs...)
			return
		}
		if !body.ExpiresAt.After(a.o.Now()) {
			fail(w, r, auditKeyCreate, adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "expires_at",
				message: "expires_at must be in the future."}, attrs...)
			return
		}
		k.ExpiresAt = body.ExpiresAt.UTC()
	}
	extra, err := a.policyRefs(ctx, tenant.ID, k.Policy)
	if err != nil {
		fail(w, r, auditKeyCreate, storeError(r, err, "key"), attrs...)
		return
	}
	if e := checkKey(cfg, &tenant, &k, burstSet, extra); e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	attrs = append(attrs, slog.String("key_id", k.ID))
	if e := reserved(cfg, &k); e != nil {
		fail(w, r, auditKeyCreate, *e, attrs...)
		return
	}
	created, err := a.o.Store.CreateKey(ctx, k)
	if err != nil {
		fail(w, r, auditKeyCreate, storeError(r, err, "key"), attrs...)
		return
	}
	server.Audit(r, auditKeyCreate, server.AuditOK, append(attrs, slog.Bool("generated", plaintext != ""), slog.Int64("version", created.Version))...)
	a.applied(w, r)
	w.Header().Set("Location", "/admin/v1/keys/"+created.ID)
	writeJSON(w, http.StatusCreated, createdKey{Key: plaintext, keyObject: a.dbKeyObject(&created)}, created.Version)
}

// reserved refuses a key whose id or hash cfg uses.
func reserved(cfg *config.Config, k *Key) *adminError {
	if _, ck := configKey(cfg, k.ID); ck != nil {
		return &adminError{status: http.StatusConflict, code: codeIDConflict, param: "id", message: "The id is used by a key of the configuration file."}
	}
	if configHash(cfg, k.Hash) {
		return &adminError{status: http.StatusConflict, code: codeHashConflict, param: "hash", message: "The key hash is used by a key of the configuration file."}
	}
	return nil
}

// The range of expires_at the admin API accepts.
var (
	minExpiry = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	maxExpiry = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
)

// expiryInRange refuses an expires_at before 1970-01-01 or after
// 9999-12-31 (the zero time included), which no real expiry needs and
// which would not survive conversion to nanoseconds.
func expiryInRange(t time.Time) *adminError {
	if t.Before(minExpiry) || t.After(maxExpiry) {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "expires_at",
			message: "expires_at must be between 1970-01-01 and 9999-12-31."}
	}
	return nil
}

// keyPatchFields are the fields a key patch may set.
var keyPatchFields = []string{"tags", "policy", "rate_limit", "expires_at"}

// keyTarget is target for a write to the key id.
func (a *Admin) keyTarget(r *http.Request, cfg *config.Config, id string) *adminError {
	_, ck := configKey(cfg, id)
	return target(r, ck != nil, "key")
}

func (a *Admin) updateKey(w http.ResponseWriter, r *http.Request) {
	id, attrs := pathID(r, "key_id")
	if a.o.Store == nil {
		fail(w, r, auditKeyUpdate, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditKeyUpdate, *e, attrs...)
		return
	}
	cfg := a.o.Config()
	if e := a.keyInScope(r, id); e != nil {
		fail(w, r, auditKeyUpdate, *e, attrs...)
		return
	}
	if e := a.keyTarget(r, cfg, id); e != nil {
		fail(w, r, auditKeyUpdate, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditKeyUpdate, storeError(r, ErrVersionMismatch, "key"), attrs...)
		return
	}
	patch, e := decodePatch(w, r, keyPatchFields, []string{"id", "hash", "tenant_id", "hint", "source", "version"})
	if e != nil {
		fail(w, r, auditKeyUpdate, *e, attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	// The key's tenant, whose settings the key is validated with. A key
	// never changes tenant.
	cur, err := a.o.Store.GetKey(ctx, id)
	if err == nil && !inScope(r, cur.TenantID) {
		err = ErrNotFound
	}
	if err != nil {
		a.failWrite(w, r, auditKeyUpdate, err, "key", attrs)
		return
	}
	_, hasTags := patch["tags"]
	_, hasRate := patch["rate_limit"]
	if e := tenantKeyFields(r, hasTags, false, hasRate); e != nil {
		fail(w, r, auditKeyUpdate, *e, attrs...)
		return
	}
	tenant, err := a.o.Store.GetTenant(ctx, cur.TenantID)
	if err != nil {
		fail(w, r, auditKeyUpdate, storeError(r, err, "tenant"), attrs...)
		return
	}
	// The database policy the patch names, read before the write (which
	// checks it again within itself).
	var named string
	if v, ok := patch["policy"]; ok && !isNull(v) {
		_ = json.Unmarshal(v, &named)
	}
	extra, err := a.policyRefs(ctx, cur.TenantID, named)
	if err != nil {
		fail(w, r, auditKeyUpdate, storeError(r, err, "key"), attrs...)
		return
	}
	k, err := a.o.Store.UpdateKey(ctx, id, ifv, func(k *Key) error {
		if v, ok := patch["tags"]; ok {
			k.Tags = nil
			if !isNull(v) {
				if e := field("tags", v, &k.Tags); e != nil {
					return e
				}
			}
		}
		if v, ok := patch["policy"]; ok {
			prev := k.Policy
			k.Policy = ""
			if !isNull(v) {
				if e := field("policy", v, &k.Policy); e != nil {
					return e
				}
			}
			// Checked on the row the write reads: a policy the operator
			// assigned meanwhile stays the operator's.
			if e := tenantKeyPolicy(r, k.TenantID, prev, k.Policy); e != nil {
				return e
			}
		}
		burstSet := true
		if v, ok := patch["rate_limit"]; ok {
			k.RateLimit, burstSet = nil, false
			if !isNull(v) {
				var rl rateLimitJSON
				if e := field("rate_limit", v, &rl); e != nil {
					return e
				}
				l, set := rl.config()
				k.RateLimit, burstSet = &l, set
			}
		}
		if v, ok := patch["expires_at"]; ok {
			// The key's own expiry; a rotation's grace period stays.
			k.ExpiresAt = time.Time{}
			if !isNull(v) {
				var t time.Time
				if e := field("expires_at", v, &t); e != nil {
					return e
				}
				if e := expiryInRange(t); e != nil {
					return e
				}
				k.ExpiresAt = t.UTC()
			}
		}
		if e := checkKey(cfg, &tenant, k, burstSet, keepRowPolicy(extra, patch, k.Policy)); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		a.failWrite(w, r, auditKeyUpdate, err, "key", attrs)
		return
	}
	server.Audit(r, auditKeyUpdate, server.AuditOK, append(attrs, slog.String("tenant", k.TenantID), slog.Int64("version", k.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.dbKeyObject(&k), k.Version)
}

func (a *Admin) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, attrs := pathID(r, "key_id")
	if a.o.Store == nil {
		fail(w, r, auditKeyRevoke, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditKeyRevoke, *e, attrs...)
		return
	}
	if e := a.keyInScope(r, id); e != nil {
		fail(w, r, auditKeyRevoke, *e, attrs...)
		return
	}
	if e := a.keyTarget(r, a.o.Config(), id); e != nil {
		fail(w, r, auditKeyRevoke, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditKeyRevoke, storeError(r, ErrVersionMismatch, "key"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	k, err := a.o.Store.RevokeKey(ctx, id, ifv)
	if err != nil {
		a.failWrite(w, r, auditKeyRevoke, err, "key", attrs)
		return
	}
	server.Audit(r, auditKeyRevoke, server.AuditOK, append(attrs, slog.String("tenant", k.TenantID), slog.Int64("version", k.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.dbKeyObject(&k), k.Version)
}

func (a *Admin) rotateKey(w http.ResponseWriter, r *http.Request) {
	id, attrs := pathID(r, "key_id")
	if a.o.Store == nil {
		fail(w, r, auditKeyRotate, disabled, attrs...)
		return
	}
	if e := a.writable(); e != nil {
		fail(w, r, auditKeyRotate, *e, attrs...)
		return
	}
	if e := a.keyInScope(r, id); e != nil {
		fail(w, r, auditKeyRotate, *e, attrs...)
		return
	}
	if e := a.keyTarget(r, a.o.Config(), id); e != nil {
		fail(w, r, auditKeyRotate, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditKeyRotate, storeError(r, ErrVersionMismatch, "key"), attrs...)
		return
	}
	var body rotateBody
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &body); e != nil {
			fail(w, r, auditKeyRotate, *e, attrs...)
			return
		}
	}
	var grace time.Duration
	if body.Grace != "" {
		var err error
		if grace, err = time.ParseDuration(body.Grace); err != nil || grace < 0 {
			fail(w, r, auditKeyRotate, adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "grace",
				message: `grace must be a non-negative duration, such as "1h" or "30m".`}, attrs...)
			return
		}
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	plaintext, next, err := newKey()
	if err == nil {
		next.ID, err = randomID("k_")
	}
	if err != nil {
		fail(w, r, auditKeyRotate, storeError(r, err, "key"), attrs...)
		return
	}
	// The store copies the old key's settings into next, in the write.
	prev, created, err := a.o.Store.RotateKey(ctx, id, ifv, next, grace)
	switch {
	case errors.Is(err, ErrDeleted), errors.Is(err, ErrInactive):
		fail(w, r, auditKeyRotate, adminError{status: http.StatusConflict, code: codeInactive,
			message: "The key is revoked or expired; only an active key can be rotated. Create a new key instead."}, attrs...)
		return
	case err != nil:
		a.failWrite(w, r, auditKeyRotate, err, "key", attrs)
		return
	}
	server.Audit(r, auditKeyRotate, server.AuditOK, append(attrs, slog.String("tenant", created.TenantID),
		slog.String("new_key_id", created.ID), slog.String("grace", grace.String()), slog.Int64("version", created.Version))...)
	a.applied(w, r)
	p := a.dbKeyObject(&prev)
	w.Header().Set("Location", "/admin/v1/keys/"+created.ID)
	writeJSON(w, http.StatusCreated, createdKey{Key: plaintext, keyObject: a.dbKeyObject(&created), Previous: &p}, created.Version)
}
