package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"switchyard/internal/apierror"
	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/secrets"
	"switchyard/internal/server"
	"switchyard/internal/usage"
)

// The admin API of bring your own key (DESIGN §16.2, docs/admin-api.md):
// a database tenant's provider credentials, which are sealed under the
// KMS before they are stored and never returned or logged (only their
// last four characters, the hint); the rewrap of every credential to the
// KMS's active key; and the tenant's admin tokens, whose value is
// returned once, by their creation.

// Credential limits.
const (
	// minAPIKeyLen and maxAPIKeyLen bound a tenant's API key: a short key
	// would be mostly its own hint.
	minAPIKeyLen = 16
	maxAPIKeyLen = 4096
	// hintLen is the length of a credential's or token's hint.
	hintLen = 4
	// verifyTimeout bounds ?verify=true's call to the provider.
	verifyTimeout = 10 * time.Second
	// rewrapDefaultLimit and rewrapMaxLimit bound a rewrap page.
	rewrapDefaultLimit = 100
	rewrapMaxLimit     = 1000
	// adminTokenBytes is the randomness of an admin token.
	adminTokenBytes = 32
)

// Credential statuses.
const (
	credentialActive      = "active"
	credentialDeleted     = "deleted"
	credentialRejected    = "rejected"
	credentialRateLimited = "rate_limited"
)

// credentialObject is a credential as the admin API shows it: never its
// key, ciphertext or wrapped data key.
type credentialObject struct {
	Object   string    `json:"object"`
	ID       string    `json:"id"`
	Tenant   string    `json:"tenant"`
	Provider string    `json:"provider"`
	Hint     string    `json:"hint"`
	KMS      kmsObject `json:"kms"`
	// MaxConcurrency is the tenant's limit of in-flight requests per
	// replica with the credential, 0 for the operator's default.
	MaxConcurrency int `json:"max_concurrency"`
	// Status is active or deleted, or, as this replica's routing knows
	// it, rejected (the provider refused the key) or rate_limited.
	Status    string     `json:"status"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
	Version   int64      `json:"version"`
	// Verified is set on a create or replace with ?verify=true: the
	// provider accepted the key.
	Verified *bool `json:"verified,omitempty"`
}

// kmsObject is the KMS key that wraps a credential's data key.
type kmsObject struct {
	Backend string `json:"backend"`
	KeyID   string `json:"key_id"`
}

// credentialBody is the body of POST /admin/v1/tenants/{id}/credentials;
// PUT takes api_key alone.
type credentialBody struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	APIKey         string `json:"api_key"`
	MaxConcurrency int    `json:"max_concurrency"`
}

// replaceBody is the body of PUT /admin/v1/tenants/{id}/credentials/{cred}.
type replaceBody struct {
	APIKey string `json:"api_key"`
	// MaxConcurrency, when given, replaces the credential's; with no
	// api_key, it is all that changes (no KMS call).
	MaxConcurrency *int `json:"max_concurrency"`
}

// credentialObjectOf shows c, to the request's actor: a tenant admin
// token does not see the operator's KMS key id (an AWS key ARN names the
// operator's account).
func (a *Admin) credentialObjectOf(r *http.Request, c *Credential) credentialObject {
	o := credentialObject{
		Object: "credential", ID: c.ID, Tenant: c.TenantID, Provider: c.Provider, Hint: c.Hint, MaxConcurrency: c.MaxConcurrency,
		KMS:    kmsObject{Backend: c.Sealed.Backend, KeyID: c.Sealed.KeyID},
		Status: credentialActive, CreatedAt: timePtr(c.CreatedAt), UpdatedAt: timePtr(c.UpdatedAt),
		DeletedAt: timePtr(c.DeletedAt), Version: c.Version,
	}
	switch {
	case c.Deleted():
		o.Status, o.KMS = credentialDeleted, kmsObject{}
	case a.o.CredentialHealth != nil:
		if st := a.o.CredentialHealth(c.TenantID, c.ID, c.Fingerprint()); st != "" {
			o.Status = st
		}
	}
	if !server.ActorFrom(r.Context()).Operator() {
		o.KMS.KeyID = ""
	}
	return o
}

// credentialsOff is the answer to a credential write without a KMS.
var credentialsOff = adminError{status: http.StatusServiceUnavailable, errType: apierror.TypeServer, code: codeCredentialsOff,
	message: "Tenant credentials cannot be stored: no KMS is configured (control_plane.credentials.kms.backend)."}

// credentialError maps a store error of a credential to its answer.
func credentialError(r *http.Request, err error) adminError {
	switch {
	case errors.Is(err, ErrNotFound):
		return adminError{status: http.StatusNotFound, code: codeCredentialMissing, message: "The credential does not exist."}
	case errors.Is(err, ErrDuplicateProvider):
		return adminError{status: http.StatusConflict, code: codeCredentialConflict, param: "provider",
			message: "The tenant already has a credential for this provider; replace it with PUT, or delete it first."}
	}
	return storeError(r, err, "credential")
}

// credentialTarget checks a credential request's path: the tenant is the
// actor's to address, and a database tenant (a configuration tenant's
// credentials are in the file, read only); cred, when asked for, is a
// valid id. It returns the tenant id, the credential id and the audit
// attributes.
func (a *Admin) credentialTarget(r *http.Request, withCred bool) (tenant, cred string, attrs []slog.Attr, e *adminError) {
	tenant, attrs = pathID(r, "tenant")
	if !inScope(r, tenant) {
		nf := storeError(r, ErrNotFound, "tenant")
		return "", "", attrs, &nf
	}
	if withCred {
		cred = r.PathValue("cred")
		if !config.ValidID(cred) {
			nf := credentialError(r, ErrNotFound)
			return "", "", attrs, &nf
		}
		attrs = append(attrs, slog.String("credential_id", cred))
	}
	if configTenant(a.o.Config(), tenant) != nil {
		ro := readOnly("tenant")
		ro.message = "The tenant comes from the configuration file, whose credentials are declared there (tenants[].credentials); edit the file and reload."
		return "", "", attrs, &ro
	}
	return tenant, cred, attrs, nil
}

// ownCredential reads the credential cred of tenant.
func (a *Admin) ownCredential(ctx context.Context, tenant, cred string) (Credential, error) {
	return a.o.Store.GetCredential(ctx, tenant, cred)
}

func (a *Admin) listCredentials(w http.ResponseWriter, r *http.Request) {
	tenant, _, _, e := a.credentialTarget(r, false)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, err := a.o.Store.GetTenant(ctx, tenant); err != nil {
		fail(w, r, "", storeError(r, err, "tenant"))
		return
	}
	rows, err := a.o.Store.ListCredentials(ctx, tenant, Page{After: p.After, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
	if err != nil {
		fail(w, r, "", credentialError(r, err))
		return
	}
	items := make([]credentialObject, 0, len(rows))
	for i := range rows {
		items = append(items, a.credentialObjectOf(r, &rows[i]))
	}
	more := len(items) > p.Limit
	if more {
		items = items[:p.Limit]
	}
	list(w, items, more, func(c *credentialObject) string { return c.ID })
}

func (a *Admin) getCredential(w http.ResponseWriter, r *http.Request) {
	tenant, cred, _, e := a.credentialTarget(r, true)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	c, err := a.ownCredential(ctx, tenant, cred)
	if err != nil {
		fail(w, r, "", credentialError(r, err))
		return
	}
	writeJSON(w, http.StatusOK, a.credentialObjectOf(r, &c), c.Version)
}

// checkAPIKey validates a tenant's API key: 1 to 4096 bytes, without
// whitespace or control characters. The key is never echoed.
func checkAPIKey(key string) *adminError {
	bad := len(key) < minAPIKeyLen || len(key) > maxAPIKeyLen
	for _, c := range key {
		if unicode.IsSpace(c) || unicode.IsControl(c) || c == unicode.ReplacementChar {
			bad = true
			break
		}
	}
	if bad {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "api_key",
			message: fmt.Sprintf("api_key must be the provider's API key: %d to %d characters, without whitespace or control characters.", minAPIKeyLen, maxAPIKeyLen)}
	}
	return nil
}

// verifyParam parses ?verify=.
func verifyParam(r *http.Request) (bool, *adminError) {
	v := r.URL.Query().Get("verify")
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, &adminError{status: http.StatusBadRequest, code: codeInvalidVerify, param: "verify", message: "verify must be true or false."}
	}
	return b, nil
}

// Verification limits: ?verify=true makes the gateway call a provider
// with a key the caller supplies, so a tenant may do it verifyPerMinute
// times a minute on each replica (P16 review C5; the count is in memory,
// so with N replicas behind a load balancer a tenant gets up to N times
// as many).
const (
	verifyPerMinute = 5
	verifyWindow    = time.Minute
	codeVerifyLimit = "verify_rate_limited"
)

// verifyLimiter counts each tenant's verifications in a sliding window.
type verifyLimiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

// allow records a verification by tenant at now, or returns how long
// until one is allowed.
func (l *verifyLimiter) allow(tenant string, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	recent := l.seen[tenant][:0]
	for _, t := range l.seen[tenant] {
		if now.Sub(t) < verifyWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= verifyPerMinute {
		l.seen[tenant] = recent
		return verifyWindow - now.Sub(recent[0]), false
	}
	if len(recent) == 0 && len(l.seen) > 10000 {
		clear(l.seen) // bound the memory of a flood of tenants
	}
	l.seen[tenant] = append(recent, now)
	return 0, true
}

// verifyAllowed answers 429 verify_rate_limited, with Retry-After, when
// the tenant has verified too many keys lately, and reports whether the
// verification may go ahead.
func (a *Admin) verifyAllowed(w http.ResponseWriter, tenant string) (*adminError, bool) {
	wait, ok := a.verifies.allow(tenant, a.o.Now())
	if ok {
		return nil, true
	}
	w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	return &adminError{status: http.StatusTooManyRequests, errType: "requests", code: codeVerifyLimit, param: "verify",
		message: fmt.Sprintf("At most %d keys a minute may be verified per tenant on each gateway replica; retry later, or store the key without ?verify=true.", verifyPerMinute)}, false
}

// verifyWith checks key when asked to, before anything is stored: against
// the configured provider, or, for an endpoint's credential, against the
// tenant endpoint ep through the egress policy. A key refused is 400
// credential_rejected; one that could not be checked is 502
// verification_unavailable (an endpoint: 502 endpoint_unreachable, saying
// nothing of why). Neither is stored, and the answer is never echoed. It
// is called once the request has passed every other check, right before
// the call, and only then takes one of tenant's verifications
// (verifyAllowed; P16 review B27), so a malformed request uses none.
func (a *Admin) verifyWith(w http.ResponseWriter, r *http.Request, tenant, key string, want bool, ep *Endpoint, provider string) (*bool, *adminError) {
	if !want {
		return nil, nil
	}
	call := func(ctx context.Context) error { return a.o.Verify(ctx, provider, key) }
	if ep != nil {
		call = func(ctx context.Context) error { return a.o.VerifyEndpoint(ctx, ep, key) }
	}
	if ep == nil && a.o.Verify == nil || ep != nil && a.o.VerifyEndpoint == nil {
		return nil, &adminError{status: http.StatusBadGateway, errType: apierror.TypeServer, code: codeVerificationFailed, param: "verify",
			message: "This gateway cannot verify credentials; retry without ?verify=true."}
	}
	if e, ok := a.verifyAllowed(w, tenant); !ok {
		return nil, e
	}
	ctx, cancel := context.WithTimeout(r.Context(), verifyTimeout)
	defer cancel()
	err := call(ctx)
	if err == nil {
		ok := true
		return &ok, nil
	}
	var pe *providers.Error
	if errors.As(err, &pe) && pe.Kind == providers.KindAuth {
		return nil, &adminError{status: http.StatusBadRequest, code: codeCredentialRejected, param: "api_key",
			message: fmt.Sprintf("The provider rejected the API key (HTTP %d); nothing was stored.", pe.Status)}
	}
	if ep != nil {
		return nil, unreachable() // nothing of what the endpoint's network said
	}
	reason := "the provider could not be reached"
	if errors.As(err, &pe) {
		reason = "the provider answered " + string(pe.Kind)
		if pe.Status != 0 {
			reason += " (HTTP " + strconv.Itoa(pe.Status) + ")"
		}
	}
	return nil, &adminError{status: http.StatusBadGateway, errType: apierror.TypeServer, code: codeVerificationFailed,
		message: "The API key could not be verified: " + reason + "; nothing was stored. Retry, or create it without ?verify=true."}
}

// hint returns the last four characters of a key.
func hint(key string) string {
	if len(key) < hintLen {
		return ""
	}
	return key[len(key)-hintLen:]
}

func (a *Admin) createCredential(w http.ResponseWriter, r *http.Request) {
	tenantID, _, attrs, e := a.credentialTarget(r, false)
	if e == nil {
		e = a.credentialWritable()
	}
	if e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	want, e := verifyParam(r)
	if e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	var body credentialBody
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	key := body.APIKey
	body.APIKey = ""
	c := Credential{ID: body.ID, TenantID: tenantID, Provider: body.Provider, Hint: hint(key), MaxConcurrency: body.MaxConcurrency}
	if c.ID == "" {
		var err error
		if c.ID, err = randomID("cred_"); err != nil {
			fail(w, r, auditCredentialCreate, storeError(r, err, "credential"), attrs...)
			return
		}
	}
	if e := a.checkCredential(&c, key); e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	attrs = append(attrs, slog.String("credential_id", c.ID), slog.String("provider", c.Provider))
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, e := a.tenantOf(ctx, r, a.o.Config(), tenantID); e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	ep, e := a.endpointOfCredential(ctx, r, tenantID, c.Provider)
	if e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	verified, e := a.verifyWith(w, r, tenantID, key, want, ep, c.Provider)
	if e != nil {
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	sealed, err := secrets.Seal(ctx, a.o.KMS, []byte(key), c.Binding())
	if err != nil {
		fail(w, r, auditCredentialCreate, a.kmsFailed(r, err), attrs...)
		return
	}
	c.Sealed = sealed
	created, err := a.o.Store.CreateCredential(ctx, c)
	if _, isEndpoint := EndpointOf(c.Provider); isEndpoint && errors.Is(err, ErrNotFound) {
		// The endpoint was deleted (or made auth none) since the check
		// above: the store refuses inside its write (P17 review A6, B4).
		_, e := a.endpointOfCredential(ctx, r, tenantID, c.Provider)
		if e == nil {
			e = &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "provider", message: "provider endpoint:<id> must name one of the tenant's endpoints, whose auth sends a key (not none)."}
		}
		fail(w, r, auditCredentialCreate, *e, attrs...)
		return
	}
	if err != nil {
		fail(w, r, auditCredentialCreate, credentialError(r, err), attrs...)
		return
	}
	server.Audit(r, auditCredentialCreate, server.AuditOK, append(attrs, slog.Bool("verified", verified != nil),
		slog.String("kms_key_id", created.Sealed.KeyID), slog.Int64("version", created.Version))...)
	a.applied(w, r)
	w.Header().Set("Location", "/admin/v1/tenants/"+tenantID+"/credentials/"+created.ID)
	out := a.credentialObjectOf(r, &created)
	out.Verified = verified
	writeJSON(w, http.StatusCreated, out, created.Version)
}

// checkCredential validates a new credential: its id, its provider (one
// of the configuration's) and its key.
func (a *Admin) checkCredential(c *Credential, key string) *adminError {
	if !config.ValidID(c.ID) {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "id",
			message: "id must be 1 to 63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit."}
	}
	if reservedCredentialID(c.ID) {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidBody, param: "id",
			message: "id must not be \"operator\" or start with \"config\": the usage ledger uses those for the operator's keys and the configuration's credentials."}
	}
	cfg := a.o.Config()
	_, endpoint := EndpointOf(c.Provider)
	switch {
	case endpoint && !cfg.ControlPlane.Endpoints.Enabled:
		return &endpointsOff
	case !endpoint && !slices.ContainsFunc(cfg.Providers, func(p config.Provider) bool { return p.ID == c.Provider }):
		return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "provider",
			message: "provider must be the id of a provider of the configuration, or endpoint:<id> for one of the tenant's endpoints."}
	}
	if e := checkCredentialConcurrency(cfg, c.MaxConcurrency); e != nil {
		return e
	}
	return checkAPIKey(key)
}

// checkCredentialConcurrency checks a credential's max_concurrency:
// between 0 (the operator's default) and the operator's cap.
func checkCredentialConcurrency(cfg *config.Config, n int) *adminError {
	if m := cfg.ControlPlane.Credentials.MaxConcurrency.Max; n < 0 || m > 0 && n > m {
		return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "max_concurrency",
			message: fmt.Sprintf("max_concurrency must be between 0 (the operator's default) and %d (control_plane.credentials.max_concurrency.max).", max(m, 0))}
	}
	return nil
}

// reservedCredentialID reports whether id is one the usage ledger uses for
// other payers: "operator", and anything starting with "config" (the
// configuration's credentials are "config:<provider>").
func reservedCredentialID(id string) bool {
	return id == usage.CredentialOperator || strings.HasPrefix(id, "config")
}

// credentialWritable refuses a credential write without a store, a KMS
// or a writable control plane.
func (a *Admin) credentialWritable() *adminError {
	switch {
	case a.o.Store == nil:
		return &disabled
	case a.o.KMS == nil:
		return &credentialsOff
	}
	return a.writable()
}

// kmsFailed is the answer to a KMS failure: 503, logged with the KMS's
// error, which never holds a secret.
func (a *Admin) kmsFailed(r *http.Request, err error) adminError {
	reqctx.Logger(r.Context()).WarnContext(r.Context(), "control plane: the KMS failed", "error", err)
	return adminError{status: http.StatusServiceUnavailable, errType: apierror.TypeServer, code: codeCredentialsOff,
		message: "The KMS is unavailable; nothing was changed. Please retry."}
}

func (a *Admin) replaceCredential(w http.ResponseWriter, r *http.Request) {
	tenantID, credID, attrs, e := a.credentialTarget(r, true)
	if e == nil {
		e = a.credentialWritable()
	}
	if e != nil {
		fail(w, r, auditCredentialReplace, *e, attrs...)
		return
	}
	want, e := verifyParam(r)
	if e != nil {
		fail(w, r, auditCredentialReplace, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditCredentialReplace, storeError(r, ErrVersionMismatch, "credential"), attrs...)
		return
	}
	var body replaceBody
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, auditCredentialReplace, *e, attrs...)
		return
	}
	key := body.APIKey
	body.APIKey = ""
	limitOnly := key == "" && body.MaxConcurrency != nil
	if !limitOnly {
		if e := checkAPIKey(key); e != nil {
			fail(w, r, auditCredentialReplace, *e, attrs...)
			return
		}
	}
	if body.MaxConcurrency != nil {
		if e := checkCredentialConcurrency(a.o.Config(), *body.MaxConcurrency); e != nil {
			fail(w, r, auditCredentialReplace, *e, attrs...)
			return
		}
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	cur, err := a.ownCredential(ctx, tenantID, credID)
	if err != nil {
		fail(w, r, auditCredentialReplace, credentialError(r, err), attrs...)
		return
	}
	if cur.Deleted() {
		fail(w, r, auditCredentialReplace, storeError(r, ErrDeleted, "credential"), attrs...)
		return
	}
	attrs = append(attrs, slog.String("provider", cur.Provider))
	if ifv != 0 && cur.Version != ifv {
		// Refused before the key is verified, which would take one of
		// the tenant's verifications for nothing.
		fail(w, r, auditCredentialReplace, storeError(r, ErrVersionMismatch, "credential"), attrs...)
		return
	}
	if limitOnly {
		c, err := a.o.Store.UpdateCredential(ctx, tenantID, credID, ifv, func(c *Credential) error {
			c.MaxConcurrency = *body.MaxConcurrency
			return nil
		})
		if err != nil {
			fail(w, r, auditCredentialReplace, credentialError(r, err), attrs...)
			return
		}
		server.Audit(r, auditCredentialReplace, server.AuditOK, append(attrs, slog.Int("max_concurrency", c.MaxConcurrency), slog.Int64("version", c.Version))...)
		a.applied(w, r)
		writeJSON(w, http.StatusOK, a.credentialObjectOf(r, &c), c.Version)
		return
	}
	var ep *Endpoint
	if _, ok := EndpointOf(cur.Provider); ok && want {
		if ep, e = a.endpointOfCredential(ctx, r, tenantID, cur.Provider); e != nil {
			fail(w, r, auditCredentialReplace, *e, attrs...)
			return
		}
	}
	verified, e := a.verifyWith(w, r, tenantID, key, want, ep, cur.Provider)
	if e != nil {
		fail(w, r, auditCredentialReplace, *e, attrs...)
		return
	}
	sealed, err := secrets.Seal(ctx, a.o.KMS, []byte(key), cur.Binding())
	if err != nil {
		fail(w, r, auditCredentialReplace, a.kmsFailed(r, err), attrs...)
		return
	}
	c, err := a.o.Store.UpdateCredential(ctx, tenantID, credID, ifv, func(c *Credential) error {
		c.Sealed, c.Hint = sealed, hint(key)
		if body.MaxConcurrency != nil {
			c.MaxConcurrency = *body.MaxConcurrency
		}
		return nil
	})
	if err != nil {
		fail(w, r, auditCredentialReplace, credentialError(r, err), attrs...)
		return
	}
	server.Audit(r, auditCredentialReplace, server.AuditOK, append(attrs, slog.Bool("verified", verified != nil),
		slog.String("kms_key_id", c.Sealed.KeyID), slog.Int64("version", c.Version))...)
	a.applied(w, r)
	out := a.credentialObjectOf(r, &c)
	out.Verified = verified
	writeJSON(w, http.StatusOK, out, c.Version)
}

func (a *Admin) deleteCredential(w http.ResponseWriter, r *http.Request) {
	tenantID, credID, attrs, e := a.credentialTarget(r, true)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e == nil {
		e = a.writable()
	}
	if e != nil {
		fail(w, r, auditCredentialDelete, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditCredentialDelete, storeError(r, ErrVersionMismatch, "credential"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, err := a.ownCredential(ctx, tenantID, credID); err != nil {
		fail(w, r, auditCredentialDelete, credentialError(r, err), attrs...)
		return
	}
	c, err := a.o.Store.DeleteCredential(ctx, tenantID, credID, ifv)
	if err != nil {
		fail(w, r, auditCredentialDelete, credentialError(r, err), attrs...)
		return
	}
	if a.o.Forget != nil {
		a.o.Forget(c.TenantID, c.ID)
	}
	server.Audit(r, auditCredentialDelete, server.AuditOK, append(attrs, slog.String("provider", c.Provider), slog.Int64("version", c.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.credentialObjectOf(r, &c), c.Version)
}

// rewrapBody is the body of POST /admin/v1/credentials/rewrap, which may
// be empty.
type rewrapBody struct {
	// After is the cursor, a previous answer's next_after
	// ("<tenant>/<credential id>"): the page starts after it.
	After string `json:"after"`
	// Limit is the most credentials examined, 1 to 1000; default 100.
	Limit int `json:"limit"`
}

// rewrapObject is the answer of a rewrap page.
type rewrapObject struct {
	Object string `json:"object"`
	// ActiveKeyID is the KMS key the credentials are moved to.
	KMS kmsObject `json:"kms"`
	// Examined counts the credentials of the page; Rewrapped those moved
	// to the active key; Unchanged those already under it; Conflicts those
	// that changed meanwhile (replaced or deleted: rewrap them again);
	// Failed those that could not be unwrapped or wrapped (FailedIDs,
	// "<tenant>/<credential id>"; see the log for why).
	Examined  int      `json:"examined"`
	Rewrapped int      `json:"rewrapped"`
	Unchanged int      `json:"unchanged"`
	Conflicts int      `json:"conflicts"`
	Failed    int      `json:"failed"`
	FailedIDs []string `json:"failed_ids"`
	// HasMore says whether credentials remain after NextAfter.
	HasMore   bool   `json:"has_more"`
	NextAfter string `json:"next_after,omitempty"`
}

// rewrapCredentials serves POST /admin/v1/credentials/rewrap: it moves a
// page of every tenant's credentials to the KMS's active key, each in a
// write of its own that keeps its ciphertext (only the wrapped data key
// and its key id change, and the version, which makes every replica
// decrypt it again). It is idempotent: a credential already under the
// active key is left alone.
func (a *Admin) rewrapCredentials(w http.ResponseWriter, r *http.Request) {
	if e := a.credentialWritable(); e != nil {
		fail(w, r, auditCredentialRewrap, *e)
		return
	}
	var body rewrapBody
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &body); e != nil {
			fail(w, r, auditCredentialRewrap, *e)
			return
		}
	}
	switch {
	case body.Limit == 0:
		body.Limit = rewrapDefaultLimit
	case body.Limit < 1 || body.Limit > rewrapMaxLimit:
		fail(w, r, auditCredentialRewrap, adminError{status: http.StatusBadRequest, code: codeInvalidLimit, param: "limit",
			message: fmt.Sprintf("limit must be an integer from 1 to %d.", rewrapMaxLimit)})
		return
	}
	if _, _, ok := splitCursor(body.After); body.After != "" && !ok {
		fail(w, r, auditCredentialRewrap, adminError{status: http.StatusBadRequest, code: codeInvalidCursor, param: "after",
			message: "after must be a previous answer's next_after."})
		return
	}
	lctx, cancel := storeCtx(r)
	rows, err := a.o.Store.ListCredentials(lctx, "", Page{After: body.After, Limit: body.Limit + 1})
	cancel()
	if err != nil {
		fail(w, r, auditCredentialRewrap, credentialError(r, err))
		return
	}
	// The key the KMS wraps under now: for an AWS alias, its current
	// target, so that a re-pointed alias moves the credentials under its
	// previous key (P16 review A21). Without an answer, the configured
	// key_id, which no credential's key ARN equals: each is rewrapped,
	// which is idempotent.
	actx, acancel := context.WithTimeout(context.WithoutCancel(r.Context()), rewrapTimeout)
	active := secrets.ActiveKey(actx, a.o.KMS)
	acancel()
	out := rewrapObject{Object: "credential_rewrap", KMS: kmsObject{Backend: a.o.KMS.Name(), KeyID: active}, FailedIDs: []string{}}
	if len(rows) > body.Limit {
		rows, out.HasMore = rows[:body.Limit], true
	}
	last := ""
	for i := range rows {
		c := &rows[i]
		// The client went away: stop where we are; the next page starts
		// after the last credential handled, and nothing healthy is
		// reported as failed.
		if r.Context().Err() != nil {
			out.HasMore = true
			break
		}
		last = CredentialCursor(c)
		out.Examined++
		if c.Sealed.Backend == a.o.KMS.Name() && c.Sealed.KeyID == active {
			out.Unchanged++ // under the active key already: no KMS call
			continue
		}
		res, err := a.rewrapOne(r, c)
		switch {
		case err != nil:
			fail(w, r, auditCredentialRewrap, credentialError(r, err), slog.Int("rewrapped", out.Rewrapped))
			return
		case res == rewrapFailed:
			out.Failed++
			out.FailedIDs = append(out.FailedIDs, CredentialCursor(c))
		case res == rewrapUnchanged:
			out.Unchanged++
		case res == rewrapConflict:
			out.Conflicts++
		default:
			out.Rewrapped++
		}
	}
	if out.HasMore && last != "" {
		out.NextAfter = last
	} else if out.HasMore {
		out.NextAfter = body.After
	}
	server.Audit(r, auditCredentialRewrap, server.AuditOK, slog.String("kms_key_id", out.KMS.KeyID), slog.Int("examined", out.Examined),
		slog.Int("rewrapped", out.Rewrapped), slog.Int("unchanged", out.Unchanged), slog.Int("conflicts", out.Conflicts), slog.Int("failed", out.Failed))
	if out.Rewrapped > 0 {
		a.applied(w, r)
	}
	writeJSON(w, http.StatusOK, out, 0)
}

// Outcomes of rewrapping one credential.
const (
	rewrapMoved = iota
	rewrapUnchanged
	rewrapConflict
	rewrapFailed
)

// rewrapTimeout bounds the rewrap of one credential: two KMS calls and a
// write.
const rewrapTimeout = 30 * time.Second

// rewrapOne moves c's data key to the active key, with a budget of its
// own. A KMS failure (or the credential's own budget running out) is
// rewrapFailed and logged; a credential replaced or deleted meanwhile is
// rewrapConflict; a store failure is returned.
func (a *Admin) rewrapOne(r *http.Request, c *Credential) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rewrapTimeout)
	defer cancel()
	moved, changed, err := secrets.Rewrap(ctx, a.o.KMS, &c.Sealed, c.Binding())
	switch {
	case err != nil:
		reqctx.Logger(r.Context()).WarnContext(r.Context(), "control plane: a credential could not be rewrapped",
			"tenant", c.TenantID, "credential_id", c.ID, "error", err)
		return rewrapFailed, nil
	case !changed:
		return rewrapUnchanged, nil
	}
	_, err = a.o.Store.UpdateCredential(ctx, c.TenantID, c.ID, c.Version, func(n *Credential) error {
		n.Sealed = moved
		return nil
	})
	switch {
	case errors.Is(err, ErrVersionMismatch), errors.Is(err, ErrDeleted), errors.Is(err, ErrNotFound):
		return rewrapConflict, nil
	case err != nil:
		return 0, err
	}
	return rewrapMoved, nil
}

// ---- tenant admin tokens ----

// adminTokenObject is a tenant admin token as the admin API shows it:
// never its hash.
type adminTokenObject struct {
	Object    string     `json:"object"`
	ID        string     `json:"id"`
	Tenant    string     `json:"tenant"`
	Hint      string     `json:"hint"`
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	Version   int64      `json:"version"`
}

// createdAdminToken is the answer to a token's creation, with its value,
// shown this once.
type createdAdminToken struct {
	Token string `json:"token"`
	adminTokenObject
}

// adminTokenBody is the body of POST /admin/v1/tenants/{id}/admin-tokens,
// which may be empty.
type adminTokenBody struct {
	ID        string     `json:"id"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// adminTokenObjectOf shows t.
func (a *Admin) adminTokenObjectOf(t *AdminToken) adminTokenObject {
	o := adminTokenObject{
		Object: "admin_token", ID: t.ID, Tenant: t.TenantID, Hint: t.Hint, Status: statusActive,
		ExpiresAt: timePtr(t.ExpiresAt), CreatedAt: timePtr(t.CreatedAt), UpdatedAt: timePtr(t.UpdatedAt),
		RevokedAt: timePtr(t.RevokedAt), Version: t.Version,
	}
	switch {
	case t.Revoked():
		o.Status = statusRevoked
	case t.Expired(a.o.Now()):
		o.Status = statusExpired
	}
	return o
}

// adminTokenError maps a store error of an admin token to its answer.
func adminTokenError(r *http.Request, err error) adminError {
	if errors.Is(err, ErrNotFound) {
		return adminError{status: http.StatusNotFound, code: codeAdminTokenMissing, message: "The admin token does not exist."}
	}
	return storeError(r, err, "admin token")
}

// newAdminToken returns a new admin token: "sya_" and the base64url of 32
// random bytes, its hash and its hint.
func newAdminToken() (plaintext string, t AdminToken, err error) {
	var b [adminTokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", AdminToken{}, fmt.Errorf("controlplane: generate an admin token: %w", err)
	}
	plaintext = AdminTokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return plaintext, AdminToken{Hash: auth.HashKey(plaintext), Hint: hint(plaintext)}, nil
}

// adminTokenTarget is credentialTarget for an admin token request.
func (a *Admin) adminTokenTarget(r *http.Request) (string, []slog.Attr, *adminError) {
	tenant, attrs := pathID(r, "tenant")
	if !inScope(r, tenant) {
		nf := storeError(r, ErrNotFound, "tenant")
		return "", attrs, &nf
	}
	if a.o.Store == nil {
		return "", attrs, &disabled
	}
	if configTenant(a.o.Config(), tenant) != nil {
		ro := readOnly("tenant")
		ro.message = "The tenant comes from the configuration file; tenant admin tokens are for the control plane's tenants."
		return "", attrs, &ro
	}
	return tenant, attrs, nil
}

func (a *Admin) listAdminTokens(w http.ResponseWriter, r *http.Request) {
	tenant, _, e := a.adminTokenTarget(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, err := a.o.Store.GetTenant(ctx, tenant); err != nil {
		fail(w, r, "", storeError(r, err, "tenant"))
		return
	}
	rows, err := a.o.Store.ListAdminTokens(ctx, tenant, Page{After: p.After, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
	if err != nil {
		fail(w, r, "", adminTokenError(r, err))
		return
	}
	items := make([]adminTokenObject, 0, len(rows))
	for i := range rows {
		items = append(items, a.adminTokenObjectOf(&rows[i]))
	}
	more := len(items) > p.Limit
	if more {
		items = items[:p.Limit]
	}
	list(w, items, more, func(t *adminTokenObject) string { return t.ID })
}

func (a *Admin) createAdminToken(w http.ResponseWriter, r *http.Request) {
	tenantID, attrs, e := a.adminTokenTarget(r)
	if e == nil {
		e = a.writable()
	}
	if e != nil {
		fail(w, r, auditAdminTokenCreate, *e, attrs...)
		return
	}
	var body adminTokenBody
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, &body); e != nil {
			fail(w, r, auditAdminTokenCreate, *e, attrs...)
			return
		}
	}
	plaintext, t, err := newAdminToken()
	if err != nil {
		fail(w, r, auditAdminTokenCreate, storeError(r, err, "admin token"), attrs...)
		return
	}
	t.ID, t.TenantID = body.ID, tenantID
	if t.ID == "" {
		if t.ID, err = randomID("at_"); err != nil {
			fail(w, r, auditAdminTokenCreate, storeError(r, err, "admin token"), attrs...)
			return
		}
	}
	if !config.ValidID(t.ID) {
		fail(w, r, auditAdminTokenCreate, adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "id",
			message: "id must be 1 to 63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit."}, attrs...)
		return
	}
	if body.ExpiresAt != nil {
		if e := expiryInRange(*body.ExpiresAt); e != nil {
			fail(w, r, auditAdminTokenCreate, *e, attrs...)
			return
		}
		if !body.ExpiresAt.After(a.o.Now()) {
			fail(w, r, auditAdminTokenCreate, adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "expires_at",
				message: "expires_at must be in the future."}, attrs...)
			return
		}
		t.ExpiresAt = body.ExpiresAt.UTC()
	}
	attrs = append(attrs, slog.String("admin_token_id", t.ID))
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, e := a.tenantOf(ctx, r, a.o.Config(), tenantID); e != nil {
		fail(w, r, auditAdminTokenCreate, *e, attrs...)
		return
	}
	created, err := a.o.Store.CreateAdminToken(ctx, t)
	if err != nil {
		fail(w, r, auditAdminTokenCreate, adminTokenError(r, err), attrs...)
		return
	}
	server.Audit(r, auditAdminTokenCreate, server.AuditOK, append(attrs, slog.Int64("version", created.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusCreated, createdAdminToken{Token: plaintext, adminTokenObject: a.adminTokenObjectOf(&created)}, created.Version)
}

func (a *Admin) revokeAdminToken(w http.ResponseWriter, r *http.Request) {
	tenantID, attrs, e := a.adminTokenTarget(r)
	tok := r.PathValue("tok")
	if e == nil && !config.ValidID(tok) {
		nf := adminTokenError(r, ErrNotFound)
		e = &nf
	}
	if e == nil {
		attrs = append(attrs, slog.String("admin_token_id", tok))
		e = a.writable()
	}
	if e != nil {
		fail(w, r, auditAdminTokenRevoke, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditAdminTokenRevoke, storeError(r, ErrVersionMismatch, "admin token"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	cur, err := a.o.Store.GetAdminToken(ctx, tok)
	if err == nil && cur.TenantID != tenantID {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, r, auditAdminTokenRevoke, adminTokenError(r, err), attrs...)
		return
	}
	t, err := a.o.Store.RevokeAdminToken(ctx, tok, ifv)
	if err != nil {
		fail(w, r, auditAdminTokenRevoke, adminTokenError(r, err), attrs...)
		return
	}
	server.Audit(r, auditAdminTokenRevoke, server.AuditOK, append(attrs, slog.Int64("version", t.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.adminTokenObjectOf(&t), t.Version)
}
