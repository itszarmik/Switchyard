package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"switchyard/internal/apierror"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/secrets"
	"switchyard/internal/usage"
)

// Bring your own key (DESIGN §16.2). A tenant in byok mode preferred or
// required has its attempts on a provider it holds a credential for carry
// its own API key (providers.Request.APIKey) instead of the operator's;
// in required mode, a provider it holds none for is ineligible. A
// credential that exists but cannot be decrypted makes its provider
// ineligible in both modes: the gateway never falls back to the
// operator's key for a tenant that expected to pay. Everything else about
// the deployment (base URL, timeouts, pricing, capabilities) stays the
// operator's.
//
// A tenant's key that the provider refuses (401, 403) or rate-limits
// (429) must not open the deployment's shared breaker, or start its
// shared cooldown, for every tenant: those outcomes go to the
// credential's own state (credTracker), and the shared tracker sees them
// as neutral. Latency and server errors still feed the shared health.
// A tenant without byok pays nothing for any of this: its record's byok
// state is nil.

// Ineligibility reasons of a BYOK candidate, as explain and
// no_eligible_model show them.
const (
	reasonCredentialUnavailable = "credential_unavailable"  //nolint:gosec // G101: an error code or reason, not a credential
	reasonCredentialRejected    = "credential_rejected"     //nolint:gosec // G101: an error code or reason, not a credential
	reasonCredentialLimited     = "credential_rate_limited" //nolint:gosec // G101: an error code or reason, not a credential
	reasonBYOKRequired          = "byok_required"
)

// Credential sources, as explain shows them per candidate.
const (
	credentialOperator = "operator"
	credentialTenant   = "tenant"
)

// Error codes of BYOK answers.
const (
	codeTenantCredentialRejected = "tenant_credential_rejected"     //nolint:gosec // G101: an error code or reason, not a credential
	codeCredentialUnavailable    = "credential_unavailable"         //nolint:gosec // G101: an error code or reason, not a credential
	codeTenantCredentialLimited  = "tenant_credential_rate_limited" //nolint:gosec // G101: an error code or reason, not a credential
	// codeTenantCredentialSaturated is every candidate's credential or
	// endpoint at its max_concurrency.
	codeTenantCredentialSaturated = "tenant_credential_saturated" //nolint:gosec // G101: an error code or reason, not a credential
)

// PaidByOperator is what the usage event and the ledger record as the
// credential of a request served with the operator's key.
const PaidByOperator = usage.CredentialOperator

// configCredentialPrefix starts the id of a configuration credential,
// "config:<provider>", in the ledger ("<tenant>/config:<provider>").
const configCredentialPrefix = "config:"

// Causes of credential_unavailable, for its message.
const (
	causeNoKMS       = "no_kms"
	causeUnknownKey  = "unknown_key"
	causeUndecodable = "undecryptable"
	causeKMSDown     = "kms_unavailable"
	// causeNoCredential is a tenant endpoint that needs a key and has no
	// credential.
	causeNoCredential = "no_credential" //nolint:gosec // G101: a cause, not a credential
)

// credSlot is a request's credential for one provider, resolved once.
type credSlot struct {
	provider string
	// id is the credential as the ledger records who paid,
	// "<tenant>/<credential id>" ("<tenant>/config:<provider>" for one of
	// the configuration), or "" for the operator's key; it is also its
	// key in the credTracker, and version its version there: the key's
	// own (controlplane.Credential.Fingerprint, keyVersion), not the
	// row's, so a rewrap keeps its health and a replaced key starts
	// afresh.
	id      string
	version int64
	key     string
	// reason is why the provider is ineligible for the request, or "";
	// cause says why a credential is unavailable.
	reason, cause string
	// lim is the credential's concurrency handle when it has a
	// max_concurrency, or nil; ep is the tenant endpoint the provider is,
	// or nil.
	lim *health.Provider
	ep  *endpointEntry
}

// probeClaim is a rejected credential's probe that the request took for
// an attempt on deployment dep (claim), at at, for unclaim.
type probeClaim struct {
	dep string
	at  time.Time
}

// byokState is a BYOK request's credentials. It is nil for a tenant
// without byok.
type byokState struct {
	// mu guards slots: a hedge race may stage two attempts at once.
	mu     sync.Mutex
	g      *snapshot
	ctx    context.Context
	tenant string
	mode   string
	// byok is set when the tenant's byok mode is preferred or required:
	// its own keys apply to the configured providers. A tenant with
	// endpoints has a byokState whatever its mode, for its endpoints'
	// keys; ov is its overlay, or nil.
	byok bool
	ov   *tenantOverlay
	// dryRun is set for explain: nothing it does may have a side effect
	// (no probe claimed, no metric counted).
	dryRun bool
	// cfg holds the configuration tenant's credentials, db the database
	// tenant's (sealed).
	cfg   map[string]config.Secret
	db    map[string]*controlplane.Credential
	slots []credSlot
	// inline holds the first slots, so that a request on a few providers
	// allocates none.
	inline [4]credSlot
	// claims are the probes the request took (claim), with b.mu held.
	// They are kept here, not in the slots, whose elements are never
	// written once handed out (see slot).
	claims []probeClaim
}

// newByok returns the BYOK state of rec's caller, or nil when its byok is
// off and it has no endpoints (DESIGN §17.3).
func (g *snapshot) newByok(ctx context.Context, rec *record, dir *controlplane.Directory) *byokState {
	t := rec.caller
	if t == nil {
		return nil
	}
	on := t.BYOK != "" && t.BYOK != config.BYOKOff
	ov, dir := g.overlayIn(dir, t.ID)
	if !on && ov == nil {
		return nil
	}
	// The overlay's endpoints and the credentials come from one
	// directory load, so a key always goes with its endpoint's version.
	b := &byokState{g: g, ctx: ctx, tenant: t.ID, mode: t.BYOK, byok: on, ov: ov, db: dir.Credentials(t.ID), dryRun: rec.dryRun}
	if on {
		b.cfg = t.Credentials
	}
	b.slots = b.inline[:0]
	return b
}

// overlay returns the request's tenant overlay, or nil.
func (b *byokState) overlay() *tenantOverlay {
	if b == nil {
		return nil
	}
	return b.ov
}

// required reports whether the request's tenant requires its own keys.
func (b *byokState) required() bool { return b != nil && b.mode == config.BYOKRequired }

// slot returns the request's credential for provider, resolving it on
// first use: decrypting a database credential through the resolver,
// whose cache makes that a map lookup but for the first request of a
// replica, and checking the credential's health (without side effects).
//
// The pointer it returns is read without b.mu by the request's attempts,
// hedge lanes included, which run concurrently. That is safe because a
// slot is written only here, before it is handed out, and never again:
// when a later slot's append moves b.slots, an earlier pointer still
// points at a complete, unchanging copy. So nothing per attempt is kept in
// a slot: claim and unclaim keep the probes they take in b.claims, under
// b.mu, and look slots up afresh.
func (b *byokState) slot(provider string) *credSlot {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.slots {
		if b.slots[i].provider == provider {
			return &b.slots[i]
		}
	}
	s := credSlot{provider: provider}
	if strings.HasPrefix(provider, catalog.TenantProviderPrefix) {
		b.endpointSlot(&s)
	} else if !b.byok {
		// The operator's key: byok is off, the state is the endpoints'.
	} else if c := b.db[provider]; c != nil {
		b.useCredential(&s, c)
	} else if sec, ok := b.cfg[provider]; ok && sec.IsSet() {
		s.key = sec.Value()
		s.id, s.version = b.tenant+"/"+configCredentialPrefix+provider, keyVersion(s.key)
	} else if b.mode == config.BYOKRequired {
		s.reason = reasonBYOKRequired
	}
	if s.reason == "" && s.id != "" {
		s.reason = b.g.credHealth.skip(s.id, s.version, "")
	}
	if s.reason != "" {
		b.count(provider, s.reason)
	}
	// Slots are few (one per provider). A pointer handed out stays valid
	// when append moves the slice: its element is never modified again.
	b.slots = append(b.slots, s)
	return &b.slots[len(b.slots)-1]
}

// useCredential makes s use the database credential c: its key,
// resolved through the resolver's cache, and its concurrency handle.
func (b *byokState) useCredential(s *credSlot, c *controlplane.Credential) {
	// Health is kept under the key's payload, not the row's version, so a
	// rewrap keeps it (P16 review A20).
	s.id, s.version = c.Key(), c.Fingerprint()
	s.lim = b.g.credLimit(c)
	if b.dryRun {
		// Explain never needs the plaintext key, so it never decrypts one
		// (review round 3): a caller with an API key or a tenant admin
		// token cannot make the gateway call the KMS at will. The
		// credential is taken as usable, its health still applying.
		return
	}
	key, err := b.g.resolveCredential(b.ctx, c)
	if err != nil {
		s.reason, s.cause = reasonCredentialUnavailable, unavailableCause(err)
		reqctx.Logger(b.ctx).WarnContext(b.ctx, "a tenant credential cannot be used; its provider is ineligible for the request",
			"provider", s.provider, "credential_id", c.ID, "error", err)
	}
	s.key = key
}

// endpointSlot fills s, the slot of a tenant endpoint's provider: the
// endpoint's key, a credential whose provider is "endpoint:<id>", or, for
// auth none, no key with the endpoint itself as the payer
// ("<tenant>/endpoint:<id>").
func (b *byokState) endpointSlot(s *credSlot) {
	var e *endpointEntry
	if b.ov != nil {
		e = b.ov.entries[s.provider]
	}
	switch {
	case e == nil:
		s.reason = reasonEndpointRefused
		return
	case e.adapter == nil:
		s.ep, s.reason = e, e.reason
		return
	}
	s.ep = e
	cp := controlplane.EndpointProvider(e.ep.ID)
	if e.ep.Auth == controlplane.AuthNone {
		s.id, s.version = b.tenant+"/"+cp, e.ep.Version
		return
	}
	if c := b.db[cp]; c != nil {
		b.useCredential(s, c)
		return
	}
	s.reason, s.cause = reasonCredentialUnavailable, causeNoCredential
}

// keyless reports whether s is a tenant endpoint that takes no key.
func (s *credSlot) keyless() bool {
	return s.ep != nil && s.ep.ep.Auth == controlplane.AuthNone
}

// keylessOnly reports whether every tenant slot the request used is a
// keyless endpoint's, so that a refusal is not blamed on a key.
func (b *byokState) keylessOnly() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for i := range b.slots {
		if s := &b.slots[i]; s.id != "" {
			if !s.keyless() {
				return false
			}
			n++
		}
	}
	return n > 0
}

// count counts an ineligibility, but for a dry run.
func (b *byokState) count(provider, reason string) {
	if !b.dryRun && b.g.metrics != nil {
		b.g.metrics.credentialIneligible.WithLabelValues(providerLabel(provider), reason).Inc()
	}
}

// unavailableCause classifies why a credential cannot be decrypted.
func unavailableCause(err error) string {
	switch {
	case errors.Is(err, secrets.ErrNoKMS), errors.Is(err, secrets.ErrOtherBackend):
		return causeNoKMS
	case errors.Is(err, secrets.ErrUnknownKey):
		return causeUnknownKey
	case errors.Is(err, secrets.ErrOpen), errors.Is(err, secrets.ErrFormat):
		return causeUndecodable
	}
	return causeKMSDown
}

// resolveCredential returns a database credential's plaintext key.
func (g *snapshot) resolveCredential(ctx context.Context, c *controlplane.Credential) (string, error) {
	if g.creds == nil {
		return "", secrets.ErrNoKMS
	}
	ref := c.Ref()
	return g.creds.Resolve(ctx, &ref)
}

// keyVersion is the version of a configuration credential in the
// credTracker: the 64-bit FNV-1a hash of the key, so that changing it in
// the file (and reloading) clears its rejection. It is held in memory
// only.
func keyVersion(key string) int64 {
	h := uint64(14695981039346656037) // FNV-1a, 64 bits
	for i := range len(key) {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	return int64(h >> 1) //nolint:gosec // G115: the top bit is dropped
}

// keep is the request's BYOK filter of candidates: why d is ineligible,
// or "": its provider's credential cannot be used, or the provider
// refused it for d's model (a 403).
func (b *byokState) keep(d *catalog.Deployment) string {
	if b == nil {
		return ""
	}
	s := b.slot(d.Provider)
	if s.reason != "" || s.id == "" {
		return s.reason
	}
	if r := b.g.credHealth.skip(s.id, s.version, d.ID); r != "" {
		b.count(d.Provider, r)
		return r
	}
	if s.lim != nil && s.lim.IsSaturated() || s.ep != nil && s.ep.prov.IsSaturated() {
		b.count(d.Provider, reasonCredentialSaturated)
		return reasonCredentialSaturated
	}
	return ""
}

// limiter returns the concurrency handle of the credential the request
// calls d with, or nil.
func (b *byokState) limiter(d *catalog.Deployment) *health.Provider {
	if s := b.tenantSlot(d.Provider); s != nil {
		return s.lim
	}
	return nil
}

// usesTenantKey reports whether the request calls d with the tenant's own
// key (for the health checks that key-scoped outcomes do not touch).
func (b *byokState) usesTenantKey(d *catalog.Deployment) bool {
	return b.tenantSlot(d.Provider) != nil
}

// keyFor returns the tenant's key for d's provider, or "" for the
// operator's.
func (b *byokState) keyFor(d *catalog.Deployment) string {
	if b == nil {
		return ""
	}
	return b.slot(d.Provider).key
}

// claim is called once an attempt on d is admitted, before it is sent: it
// returns "" when the attempt may go, or reasonCredentialRejected when
// the tenant's credential (or the credential on d) was rejected and its
// one probe after the recheck interval is another request's (P16 review
// B21). The probe is taken here, by a compare-and-set, not at
// eligibility, so exactly one attempt per window tries the credential
// again; the loser skips the plan entry. A dry run never claims it.
func (b *byokState) claim(d *catalog.Deployment) string {
	if b == nil || b.dryRun {
		return ""
	}
	s := b.slot(d.Provider)
	if s.id == "" || s.reason != "" {
		return ""
	}
	if at, ok := b.g.credHealth.claim(s.id, s.version, d.ID); ok {
		if !at.IsZero() {
			b.mu.Lock()
			b.claims = append(b.claims, probeClaim{dep: d.ID, at: at})
			b.mu.Unlock()
		}
		return ""
	}
	b.count(d.Provider, reasonCredentialRejected)
	return reasonCredentialRejected
}

// unclaim gives back a probe that claim took for an attempt on d that is
// not sent after all (a hedge its spend reservation refused), so that
// another request may take it at once.
func (b *byokState) unclaim(d *catalog.Deployment) {
	if b == nil {
		return
	}
	s := b.slot(d.Provider)
	var at time.Time
	b.mu.Lock()
	for i, c := range b.claims {
		if c.dep == d.ID {
			at = c.at
			b.claims = slices.Delete(b.claims, i, i+1)
			break
		}
	}
	b.mu.Unlock()
	if !at.IsZero() {
		b.g.credHealth.unclaim(s.id, s.version, d.ID, at)
	}
}

// tenantSlot returns the tenant's credential for provider when the
// request uses one there, or nil.
func (b *byokState) tenantSlot(provider string) *credSlot {
	if b == nil {
		return nil
	}
	if s := b.slot(provider); s.id != "" && s.reason == "" {
		return s
	}
	return nil
}

// source is the credential source of provider as explain shows it.
func (b *byokState) source(provider string) string {
	if b == nil {
		return credentialOperator
	}
	if s := b.slot(provider); s.id != "" {
		return credentialTenant
	}
	return credentialOperator
}

// keyLabel is the credential label of an attempt's metrics on provider:
// credentialTenant when the attempt uses the tenant's own key, else
// credentialOperator. Never a tenant or credential id.
func (b *byokState) keyLabel(provider string) string {
	if b.tenantSlot(provider) != nil {
		return credentialTenant
	}
	return credentialOperator
}

// paidBy returns who pays for a call on provider: PaidByOperator, or the
// tenant credential, "<tenant>/<id>".
func (b *byokState) paidBy(provider string) string {
	if s := b.tenantSlot(provider); s != nil {
		return s.id
	}
	return PaidByOperator
}

// cooldownLeft is the longest remaining cooldown of the request's
// rate-limited credentials, rounded up to a second, at least one.
func (b *byokState) cooldownLeft() time.Duration {
	left := time.Second
	if b == nil {
		return left
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.slots {
		if s := &b.slots[i]; s.reason == reasonCredentialLimited {
			left = max(left, b.g.credHealth.cooldownLeft(s.id, s.version))
		}
	}
	return (left + time.Second - 1).Truncate(time.Second)
}

// unavailableCause is the most telling cause among the request's
// unavailable credentials.
func (b *byokState) unavailableCause() string {
	if b == nil {
		return causeKMSDown
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cause := ""
	for i := range b.slots {
		if c := b.slots[i].cause; c != "" && (cause == "" || c == causeKMSDown) {
			cause = c
		}
	}
	if cause == "" {
		cause = causeKMSDown
	}
	return cause
}

// withByok composes keep with the BYOK filter of b.
func withByok(keep func(*catalog.Deployment) string, b *byokState) func(*catalog.Deployment) string {
	if b == nil {
		return keep
	}
	return func(d *catalog.Deployment) string {
		if keep != nil {
			if r := keep(d); r != "" {
				return r
			}
		}
		return b.keep(d)
	}
}

// keyOutcome sorts an attempt's outcome by the key it used (P16 review
// B1, B2): key-scoped outcomes (a refusal, a rate limit, and, for a
// tenant's key, a 404) are the key's.
// With the tenant's own key they go to its credential's health, the
// error is marked (providers.Error.TenantKey) so that the answer blames
// the tenant's key, and the shared tracker records them as neutral; with
// the operator's key they reach the shared tracker, which keeps them
// apart from the breaker (health.Deployment). res is the shared result,
// edited in place; started is when the attempt began. Every place that
// records an attempt's health goes through here: the executor
// (recordAttempt) and the hedge race (recordLate).
func (g *snapshot) keyOutcome(rec *record, d *catalog.Deployment, kind providers.Kind, err error, started time.Time, res *health.Result) {
	s := rec.byok.tenantSlot(d.Provider)
	if s == nil {
		switch kind {
		case providers.KindAuth:
			g.metrics.credentialOutcomes.WithLabelValues(providerLabel(d.Provider), credentialOperator, "auth").Inc()
		case providers.KindRateLimited:
			g.metrics.credentialOutcomes.WithLabelValues(providerLabel(d.Provider), credentialOperator, "rate_limited").Inc()
		}
		return
	}
	res.TenantKey = true
	var pe *providers.Error
	isPE := errors.As(err, &pe)
	switch kind {
	case providers.KindAuth:
		// A 403 is often one model the key may not use: only that
		// deployment is out. A 401 or 402 is the whole key.
		dep := ""
		if isPE && pe.Status == http.StatusForbidden {
			dep = d.ID
		}
		g.credHealth.reject(s.id, s.version, dep)
		g.metrics.credentialOutcomes.WithLabelValues(providerLabel(d.Provider), credentialTenant, "auth").Inc()
	case providers.KindNotFound:
		// A 404 to a tenant's key is usually a model its organization or
		// project may not use (OpenAI's model_not_found, Gemini's model not
		// enabled): key-scoped, like a 403, so that credential is out of
		// that deployment until the recheck interval (P16 review B40).
		g.credHealth.reject(s.id, s.version, d.ID)
		g.metrics.credentialOutcomes.WithLabelValues(providerLabel(d.Provider), credentialTenant, "not_found").Inc()
	case providers.KindRateLimited:
		var after time.Duration
		if isPE {
			after = pe.RetryAfter
		}
		g.credHealth.limit(s.id, s.version, g.credCooldown(after))
		g.metrics.credentialOutcomes.WithLabelValues(providerLabel(d.Provider), credentialTenant, "rate_limited").Inc()
	case "":
		g.credHealth.succeed(s.id, s.version, d.ID, started)
		return
	default:
		g.credHealth.release(s.id, s.version, d.ID, started)
		return
	}
	if isPE {
		pe.TenantKey = true
		pe.Keyless = s.keyless()
	}
	res.Kind = providers.KindCanceled
}

// credCooldown is the cooldown of a rate-limited tenant key: Retry-After,
// else routing.rate_limit_cooldown.default, at most its max.
func (g *snapshot) credCooldown(after time.Duration) time.Duration {
	c := g.routing.RateLimitCooldown
	if after <= 0 {
		after = c.Default.Std()
	}
	if m := c.Max.Std(); m > 0 && after > m {
		after = m
	}
	return max(after, time.Second)
}

// credTracker is the replica's health of tenant credentials: rejected by
// the provider, for the whole credential (401, 402) or for one deployment
// (403; out of routing until the credential is replaced, or until recheck
// has passed, when one attempt may try it again), or rate-limited (out of
// routing until its cooldown ends). Updates are ordered: a success of an
// attempt that started before a newer refusal or cooldown does not clear
// it. It survives reloads. It is safe for concurrent use.
type credTracker struct {
	mu      sync.RWMutex
	m       map[credStateKey]*credState
	now     func() time.Time
	recheck time.Duration
}

// credStateKey is a credential's state: dep "" is the whole credential,
// else the state of one deployment (a 403).
type credStateKey struct{ id, dep string }

// credState is one credential's (or credential and deployment's) health.
type credState struct {
	version int64
	// rejectedAt is when the provider last refused it, or zero; probeAt
	// is when an attempt was last sent to try it again after recheck,
	// which keeps the others out for probeWindow.
	rejectedAt time.Time
	probeAt    time.Time
	// cooldownUntil is the end of a rate limit's cooldown.
	cooldownUntil time.Time
	// since is when the state last turned bad: a success of an attempt
	// started before it does not clear it.
	since time.Time
}

// probeWindow is how long an attempt sent to try a rejected credential
// again keeps the others out.
const probeWindow = 30 * time.Second

func newCredTracker(now func() time.Time, recheck time.Duration) *credTracker {
	if recheck <= 0 {
		recheck = config.DefaultCredentialRecheck
	}
	return &credTracker{m: make(map[credStateKey]*credState), now: now, recheck: recheck}
}

// skip returns why the credential (dep "") or the credential on the
// deployment dep cannot take a request now, or "". It has no side
// effect: after recheck a rejected credential is eligible again until an
// attempt claims its probe (claim).
func (t *credTracker) skip(id string, version int64, dep string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	st := t.m[credStateKey{id, dep}]
	if st == nil || st.version != version {
		return ""
	}
	now := t.now()
	if !st.rejectedAt.IsZero() {
		if now.Before(st.rejectedAt.Add(t.recheck)) || now.Before(st.probeAt.Add(probeWindow)) {
			return reasonCredentialRejected
		}
		return ""
	}
	if now.Before(st.cooldownUntil) {
		return reasonCredentialLimited
	}
	return ""
}

// claim takes the probe of a rejected credential (and of the credential
// on dep), atomically: it returns false when either is still rejected
// (within recheck) or another attempt took its probe within probeWindow,
// else marks the probe taken and returns true, with the time it took it
// (zero when nothing needed a probe). A credential that is not rejected
// needs no probe: true.
func (t *credTracker) claim(id string, version int64, dep string) (time.Time, bool) {
	t.mu.RLock()
	a, b := t.m[credStateKey{id, ""}], t.m[credStateKey{id, dep}]
	t.mu.RUnlock()
	if a == nil && b == nil {
		return time.Time{}, true
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	keys := [...]credStateKey{{id, ""}, {id, dep}}
	for _, k := range keys {
		if st := t.m[k]; st != nil && st.version == version && !st.rejectedAt.IsZero() &&
			(now.Before(st.rejectedAt.Add(t.recheck)) || now.Before(st.probeAt.Add(probeWindow))) {
			return time.Time{}, false
		}
	}
	claimed := time.Time{}
	for _, k := range keys {
		if st := t.m[k]; st != nil && st.version == version && !st.rejectedAt.IsZero() {
			st.probeAt, claimed = now, now
		}
	}
	return claimed, true
}

// unclaim gives back the probe claim took at at, unless another attempt
// has taken it since.
func (t *credTracker) unclaim(id string, version int64, dep string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range [...]credStateKey{{id, ""}, {id, dep}} {
		if st := t.m[k]; st != nil && st.version == version && st.probeAt.Equal(at) {
			st.probeAt = time.Time{}
		}
	}
}

// state returns the state of k for version, with t.mu held, creating it.
func (t *credTracker) state(k credStateKey, version int64) *credState {
	st := t.m[k]
	if st == nil || st.version != version {
		st = &credState{version: version}
		t.m[k] = st
	}
	return st
}

// reject records the provider's refusal of the credential (dep "") or of
// the credential on dep.
func (t *credTracker) reject(id string, version int64, dep string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	st := t.state(credStateKey{id, dep}, version)
	st.rejectedAt, st.probeAt, st.since = now, time.Time{}, now
}

// limit records a rate limit of the credential, with its cooldown.
func (t *credTracker) limit(id string, version int64, cooldown time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	st := t.state(credStateKey{id, ""}, version)
	if until := now.Add(cooldown); until.After(st.cooldownUntil) {
		st.cooldownUntil = until
	}
	st.since = now
}

// succeed records a success, on dep, of an attempt that started at
// started: what was wrong with the credential (and on dep) is over,
// unless it turned bad after the attempt started.
func (t *credTracker) succeed(id string, version int64, dep string, started time.Time) {
	t.mu.RLock()
	a, b := t.m[credStateKey{id, ""}], t.m[credStateKey{id, dep}]
	t.mu.RUnlock()
	if a == nil && b == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range [...]credStateKey{{id, ""}, {id, dep}} {
		if st := t.m[k]; st != nil && st.version == version && !started.Before(st.since) {
			delete(t.m, k)
		}
	}
}

// release ends a probe that neither succeeded nor was refused (a timeout,
// a server error): the credential stays rejected, and may be tried again
// after another recheck interval.
func (t *credTracker) release(id string, version int64, dep string, started time.Time) {
	t.mu.RLock()
	a, b := t.m[credStateKey{id, ""}], t.m[credStateKey{id, dep}]
	t.mu.RUnlock()
	if a == nil && b == nil {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range [...]credStateKey{{id, ""}, {id, dep}} {
		if st := t.m[k]; st != nil && st.version == version && !st.probeAt.IsZero() && !started.Before(st.since) {
			st.probeAt, st.rejectedAt = time.Time{}, now
		}
	}
}

// cooldownLeft is the credential's remaining cooldown, or 0.
func (t *credTracker) cooldownLeft(id string, version int64) time.Duration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	st := t.m[credStateKey{id, ""}]
	if st == nil || st.version != version {
		return 0
	}
	return max(st.cooldownUntil.Sub(t.now()), 0)
}

// Status reports what this replica knows of a credential's version, for
// the admin API: "rejected" (for the whole credential or some
// deployment), "rate_limited" or "".
func (t *credTracker) Status(id string, version int64) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	now := t.now()
	status := ""
	for k, st := range t.m {
		if k.id != id || st.version != version {
			continue
		}
		switch {
		case !st.rejectedAt.IsZero():
			return "rejected"
		case now.Before(st.cooldownUntil):
			status = "rate_limited"
		}
	}
	return status
}

// CredentialStatus reports what this replica's routing knows of the
// tenant's database credential id with the key of fingerprint
// (controlplane.Credential.Fingerprint): "rejected", "rate_limited" or ""
// (see controlplane.AdminOptions.CredentialHealth). A configuration
// credential's fingerprint is keyVersion of its key.
func (g *Gateway) CredentialStatus(tenant, id string, fingerprint int64) string {
	return g.credHealth.Status(tenant+"/"+id, fingerprint)
}

// VerifyCredential checks a tenant's API key for provider with one cheap
// authenticated call through the provider's adapter (its base URL,
// transport and timeouts), for the admin API's ?verify=true.
func (g *Gateway) VerifyCredential(ctx context.Context, provider, apiKey string) error {
	v, ok := g.current().adapters[provider].(providers.Verifier)
	if !ok {
		return &providers.Error{Kind: providers.KindUnsupported, Provider: provider, Message: "the provider's adapter cannot verify keys"}
	}
	return v.VerifyKey(ctx, apiKey)
}

// credentialAnswer is the answer when every candidate of model was
// excluded and the exclusions are all the request's own credentials' (a
// provider without one in required mode counting as neutral): 429 while
// a rate-limited tenant key cools down (Retry-After its remaining
// cooldown), 400 when the provider refused the tenant's key, 503 when it
// cannot be decrypted (saying why: no KMS, a retired key, a ciphertext
// that does not open, or the KMS down), and nil when another reason is
// among them (no_eligible_model then explains each). b may be nil.
func credentialAnswer(model string, exclusions []catalog.Exclusion, b *byokState) *Error {
	if len(exclusions) == 0 {
		return nil
	}
	limited, saturated, rejected, unavailable, other := false, false, false, false, false
	for _, x := range exclusions {
		switch x.Reason {
		case reasonCredentialLimited:
			limited = true
		case reasonCredentialSaturated:
			saturated = true
		case reasonCredentialRejected:
			rejected = true
		case reasonCredentialUnavailable:
			unavailable = true
		case reasonBYOKRequired:
			// No credential for the provider: says nothing of the others.
		default:
			other = true
		}
	}
	switch {
	case saturated:
		// A candidate that only lacked a free slot may take the request
		// a moment later, whatever excluded the others: retryable (P17
		// review C6).
		return &Error{Status: http.StatusTooManyRequests, Type: typeRateLimitErrors, Code: codeTenantCredentialSaturated, RetryAfter: time.Second,
			Message: "The deployments of the model `" + model + "` that could serve this request use your organization's own credential or endpoint, which is at its max_concurrency. Please retry shortly."}
	case other:
		return nil
	case limited:
		return &Error{Status: http.StatusTooManyRequests, Type: typeRateLimitErrors, Code: codeTenantCredentialLimited, RetryAfter: b.cooldownLeft(),
			Message: "The provider rate-limited your organization's own API key for every deployment of the model `" + model + "`. Please retry later."}
	case rejected && b.keylessOnly():
		return endpointRefused(0)
	case rejected:
		return &Error{Status: http.StatusBadRequest, Type: apierror.TypeInvalidRequest, Code: codeTenantCredentialRejected,
			Message: "The provider rejected your organization's own API key for every deployment of the model `" + model + "`; replace the credential through the admin API."}
	case unavailable:
		return &Error{Status: http.StatusServiceUnavailable, Type: apierror.TypeServer, Code: codeCredentialUnavailable,
			Message: "Your organization's own API key for the model `" + model + "` cannot be used: " + unavailableText(b.unavailableCause()) +
				"; the gateway does not fall back to its own key."}
	}
	return nil
}

// unavailableText explains a cause of credential_unavailable, naming
// neither key ids nor anything of other tenants.
func unavailableText(cause string) string {
	switch cause {
	case causeNoKMS:
		return "this gateway has no key management service configured to decrypt it; ask the operator"
	case causeUnknownKey:
		return "it was sealed under a key the gateway's key management service no longer uses (retired before a rewrap); ask the operator, or store the key again"
	case causeUndecodable:
		return "its stored ciphertext does not decrypt; store the key again"
	case causeNoCredential:
		return "your endpoint needs a key and none is stored for it; store a credential with provider endpoint:<id> through the admin API"
	}
	return "the key management service is unavailable right now. Please retry"
}

// endpointRefused is the answer to an attempt a tenant's own endpoint
// without a key (auth none) refused (status 0 when it was refused
// earlier): nothing for the tenant to replace in the gateway.
func endpointRefused(status int) *Error {
	msg := "Your organization's own endpoint refused the gateway's requests"
	if status != 0 {
		msg += " (HTTP " + strconv.Itoa(status) + ")"
	}
	return &Error{Status: http.StatusBadGateway, Type: apierror.TypeServer, Code: codeUpstreamError,
		Message: msg + "; it takes no key (auth none), so check its own access settings (or give it an auth mode that sends a key)."}
}

// tenantKeyRejected is the answer to an attempt the provider refused
// with the tenant's own key: the tenant's to fix, never echoing the key.
func tenantKeyRejected(status int) *Error {
	return &Error{
		Status: http.StatusBadRequest, Type: apierror.TypeInvalidRequest, Code: codeTenantCredentialRejected,
		Message: "The upstream provider rejected your organization's own API key (HTTP " + strconv.Itoa(status) + "); replace the credential through the admin API.",
	}
}
