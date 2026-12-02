package controlplane

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"switchyard/internal/config"
)

// Tenant is a control-plane tenant: a config tenant's settings, kept in
// the database.
type Tenant struct {
	// ID follows the config's tenant id rules (config.ValidID).
	ID string
	// Policy names a policy of the configuration in force, or "" for the
	// default.
	Policy string
	// RateLimit applies to each of the tenant's keys that sets none.
	RateLimit config.RateLimit
	// Budgets cap the tenant's spend, as a config tenant's do.
	Budgets []config.Budget
	// BYOK is the tenant's bring-your-own-key mode (config.Tenant.BYOK):
	// "" or off, preferred or required.
	BYOK string
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// DeletedAt is when the tenant was deleted, or zero.
	DeletedAt time.Time
	// Version is the global version of the tenant's last change.
	Version int64
}

// Deleted reports whether the tenant was deleted.
func (t *Tenant) Deleted() bool { return !t.DeletedAt.IsZero() }

// Config returns the tenant as a config tenant, without keys.
func (t *Tenant) Config() config.Tenant {
	return config.Tenant{ID: t.ID, Policy: t.Policy, RateLimit: t.RateLimit, Budgets: t.Budgets, BYOK: t.BYOK}
}

// Key is a control-plane API key. Only its hash is stored.
type Key struct {
	// ID follows the config's key id rules; it is unique across tenants
	// and sources.
	ID string
	// TenantID is the control-plane tenant that owns the key.
	TenantID string
	// Hash is "sha256:" and 64 lowercase hex digits, unique across
	// sources.
	Hash string
	// Hint is the last four characters of a key the server generated, or
	// "" for a key created from a hash.
	Hint string
	// Tags are matched by policy rules (key_tags).
	Tags []string
	// Policy, when set, overrides the tenant's policy for this key.
	Policy string
	// RateLimit, when set, replaces the tenant's rate limit for this key.
	RateLimit *config.RateLimit
	// ExpiresAt is the key's own expiry, or zero for never: a rotation
	// copies it to the new key.
	ExpiresAt time.Time
	// GraceUntil is the end of the grace period a rotation gave the key,
	// or zero; it only ever moves earlier. The key stops authenticating at
	// the earlier of ExpiresAt and GraceUntil (see Expiry).
	GraceUntil time.Time
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// RevokedAt is when the key was revoked, or zero.
	RevokedAt time.Time
	// Version is the global version of the key's last change.
	Version int64
}

// Revoked reports whether the key was revoked.
func (k *Key) Revoked() bool { return !k.RevokedAt.IsZero() }

// Expiry returns when the key stops authenticating: the earlier of its own
// expiry and its grace period's end, ignoring an unset one, or zero for
// never.
func (k *Key) Expiry() time.Time {
	switch {
	case k.GraceUntil.IsZero():
		return k.ExpiresAt
	case k.ExpiresAt.IsZero() || k.GraceUntil.Before(k.ExpiresAt):
		return k.GraceUntil
	}
	return k.ExpiresAt
}

// Expired reports whether the key's expiry has passed at now.
func (k *Key) Expired(now time.Time) bool {
	e := k.Expiry()
	return !e.IsZero() && !now.Before(e)
}

// Config returns the key as a config key.
func (k *Key) Config() config.APIKey {
	var lim *config.RateLimit
	if k.RateLimit != nil {
		l := *k.RateLimit
		lim = &l
	}
	return config.APIKey{ID: k.ID, Hash: k.Hash, Tags: slices.Clone(k.Tags), Policy: k.Policy, RateLimit: lim}
}

// rateLimitJSON is a rate limit as stored and as the admin API spells it,
// with the YAML field names. Burst is a pointer so that an explicit 0 is
// kept, as in the config.
type rateLimitJSON struct {
	RequestsPerMinute    int  `json:"requests_per_minute"`
	Burst                *int `json:"burst,omitempty"`
	MaxConcurrentStreams int  `json:"max_concurrent_streams"`
}

// toJSON returns l as stored, with its burst explicit.
func rateLimitToJSON(l config.RateLimit) rateLimitJSON {
	b := l.Burst
	return rateLimitJSON{RequestsPerMinute: l.RequestsPerMinute, Burst: &b, MaxConcurrentStreams: l.MaxConcurrentStreams}
}

// config returns the rate limit, and whether its burst was set.
func (r rateLimitJSON) config() (config.RateLimit, bool) {
	l := config.RateLimit{RequestsPerMinute: r.RequestsPerMinute, MaxConcurrentStreams: r.MaxConcurrentStreams}
	if r.Burst != nil {
		l.Burst = *r.Burst
	}
	return l, r.Burst != nil
}

// budgetJSON is a budget as stored and as the admin API spells it, with
// the YAML field names; limit_usd is a decimal string, as in the config
// ("2000", "0.5").
type budgetJSON struct {
	Scope       string  `json:"scope"`
	Window      string  `json:"window"`
	LimitUSD    string  `json:"limit_usd"`
	SoftAt      float64 `json:"soft_at,omitempty"`
	OnExhausted string  `json:"on_exhausted,omitempty"`
	SoftProfile string  `json:"soft_profile,omitempty"`
}

// budgetsToJSON returns bs as stored. It is never nil, so it encodes as [].
func budgetsToJSON(bs []config.Budget) []budgetJSON {
	out := make([]budgetJSON, len(bs))
	for i, b := range bs {
		out[i] = budgetJSON{Scope: b.Scope, Window: b.Window, LimitUSD: b.LimitUSD.String(), SoftAt: b.SoftAt,
			OnExhausted: b.OnExhausted, SoftProfile: b.SoftProfile}
	}
	return out
}

// budgetsFromJSON parses stored or requested budgets. A limit_usd that is
// not a decimal is an error naming the budget's index.
func budgetsFromJSON(bs []budgetJSON) ([]config.Budget, error) {
	if len(bs) == 0 {
		return nil, nil
	}
	out := make([]config.Budget, len(bs))
	for i, b := range bs {
		out[i] = config.Budget{Scope: b.Scope, Window: b.Window, SoftAt: b.SoftAt, OnExhausted: b.OnExhausted, SoftProfile: b.SoftProfile}
		if b.LimitUSD == "" {
			continue // reported as required by validation
		}
		p, err := config.ParsePrice(b.LimitUSD)
		if err != nil {
			return nil, &fieldError{path: fmt.Sprintf("budgets[%d].limit_usd", i), msg: "must be a decimal number of USD, such as \"2000\" or \"0.5\""}
		}
		out[i].LimitUSD = p
	}
	return out, nil
}

// encodeRateLimit returns the stored form of l, or nil for none.
func encodeRateLimit(l *config.RateLimit) ([]byte, error) {
	if l == nil {
		return nil, nil
	}
	return json.Marshal(rateLimitToJSON(*l))
}

// decodeRateLimit parses a stored rate limit; nil or JSON null is none.
func decodeRateLimit(b []byte) (*config.RateLimit, error) {
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	var r rateLimitJSON
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("controlplane: stored rate_limit: %w", err)
	}
	l, _ := r.config()
	return &l, nil
}

// encodeBudgets returns the stored form of bs.
func encodeBudgets(bs []config.Budget) ([]byte, error) { return json.Marshal(budgetsToJSON(bs)) }

// decodeBudgets parses stored budgets.
func decodeBudgets(b []byte) ([]config.Budget, error) {
	if len(b) == 0 || string(b) == "null" {
		return nil, nil
	}
	var bs []budgetJSON
	if err := json.Unmarshal(b, &bs); err != nil {
		return nil, fmt.Errorf("controlplane: stored budgets: %w", err)
	}
	out, err := budgetsFromJSON(bs)
	if err != nil {
		return nil, fmt.Errorf("controlplane: stored budgets: %w", err)
	}
	return out, nil
}

// fieldError is a request field that cannot be used, with its path in the
// request body.
type fieldError struct {
	path, msg string
}

func (e *fieldError) Error() string { return e.path + ": " + e.msg }
