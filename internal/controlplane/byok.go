package controlplane

import (
	"bytes"
	"cmp"
	"strings"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/secrets"
)

// Credential is a tenant's own API key for one configured provider (bring
// your own key, DESIGN §16.2), sealed: the database, the synced
// directory data and the admin API hold its ciphertext, wrapped data key
// and hint, never its plaintext, which only a CredentialResolver's cache
// holds.
type Credential struct {
	// ID follows the config's id rules; it is unique within its tenant.
	ID string
	// TenantID is the control-plane tenant that owns the credential.
	TenantID string
	// Provider is a config provider id. A tenant has at most one active
	// credential per provider.
	Provider string
	// Hint is the key's last four characters.
	Hint string
	// MaxConcurrency is the most in-flight requests per replica the
	// tenant asked for with this credential, 0 for none (the operator's
	// default and cap apply: control_plane.credentials.max_concurrency).
	MaxConcurrency int
	// Sealed is the key, sealed (secrets.Seal) bound to Binding. A
	// deleted credential's is cleared.
	Sealed secrets.Sealed
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// DeletedAt is when the credential was deleted, or zero.
	DeletedAt time.Time
	// Version is the global version of the credential's last change: a
	// replaced key, and a rewrapped one, has a new one. What identifies
	// the key itself is its payload (SamePayload, Fingerprint).
	Version int64
}

// SamePayload reports whether c and o hold the same sealed key: the same
// provider, nonce and ciphertext. A rewrap, which wraps the data key anew
// and bumps the version, keeps the payload; a replaced key changes it.
func (c *Credential) SamePayload(o *Credential) bool {
	return c.Provider == o.Provider && bytes.Equal(c.Sealed.Nonce, o.Sealed.Nonce) && bytes.Equal(c.Sealed.Ciphertext, o.Sealed.Ciphertext)
}

// Fingerprint is a 63-bit FNV-1a hash of the credential's payload
// (provider, nonce and ciphertext): the version of the key itself, which
// the gateway's credential health is kept under, so that a rewrap keeps a
// rejected or rate-limited state and a replaced key starts afresh (P16
// review A20). It does not allocate.
func (c *Credential) Fingerprint() int64 {
	const prime = 1099511628211
	h := uint64(14695981039346656037)
	for i := range len(c.Provider) {
		h = (h ^ uint64(c.Provider[i])) * prime
	}
	h = (h ^ 0xff) * prime // separates the fields
	for _, x := range c.Sealed.Nonce {
		h = (h ^ uint64(x)) * prime
	}
	h = (h ^ 0xff) * prime
	for _, x := range c.Sealed.Ciphertext {
		h = (h ^ uint64(x)) * prime
	}
	return int64(h >> 1) //nolint:gosec // G115: the top bit is dropped
}

// Deleted reports whether the credential was deleted.
func (c *Credential) Deleted() bool { return !c.DeletedAt.IsZero() }

// Binding is what the credential's ciphertext is bound to.
func (c *Credential) Binding() secrets.Binding {
	return secrets.Binding{Tenant: c.TenantID, Credential: c.ID, Provider: c.Provider}
}

// Key is the credential's directory and sync key, "<tenant>/<id>":
// credential ids are unique per tenant.
func (c *Credential) Key() string { return c.TenantID + "/" + c.ID }

// CredentialCursor is the cursor of a listing of every tenant's
// credentials (ListCredentials with tenantID ""): the last credential's
// Key, "<tenant>/<id>".
func CredentialCursor(c *Credential) string { return c.Key() }

// splitCursor splits a CredentialCursor; ok is false when it is not one.
func splitCursor(cursor string) (tenant, id string, ok bool) {
	tenant, id, ok = strings.Cut(cursor, "/")
	return tenant, id, ok && config.ValidID(tenant) && config.ValidID(id)
}

// compareCredKeys orders credentials by tenant, then id.
func compareCredKeys(a, b [2]string) int {
	if c := cmp.Compare(a[0], b[0]); c != 0 {
		return c
	}
	return cmp.Compare(a[1], b[1])
}

// Ref returns the credential as a resolver reference.
func (c *Credential) Ref() secrets.CredentialRef {
	return secrets.CredentialRef{ID: c.ID, Version: c.Version, Binding: c.Binding(), Sealed: &c.Sealed}
}

// AdminToken is a tenant-scoped admin token (DESIGN §17.2): "sya_" and 43
// base64url characters, of which only the SHA-256 hash is stored. It
// authenticates on the admin API as its tenant, with the rights
// docs/admin-api.md lists.
type AdminToken struct {
	// ID follows the config's id rules.
	ID string
	// TenantID is the control-plane tenant the token acts for.
	TenantID string
	// Hash is "sha256:" and 64 lowercase hex digits, unique.
	Hash string
	// Hint is the token's last four characters.
	Hint string
	// ExpiresAt is when the token stops working, or zero for never.
	ExpiresAt time.Time
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// RevokedAt is when the token was revoked, or zero.
	RevokedAt time.Time
	// Version is the global version of the token's last change.
	Version int64
}

// Revoked reports whether the token was revoked.
func (t *AdminToken) Revoked() bool { return !t.RevokedAt.IsZero() }

// Expired reports whether the token's expiry has passed at now.
func (t *AdminToken) Expired(now time.Time) bool {
	return !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt)
}

// cloneCredential returns a copy of c that shares no slices with it.
func cloneCredential(c Credential) Credential {
	c.Sealed.Ciphertext = append([]byte(nil), c.Sealed.Ciphertext...)
	c.Sealed.Nonce = append([]byte(nil), c.Sealed.Nonce...)
	c.Sealed.WrappedDEK = append([]byte(nil), c.Sealed.WrappedDEK...)
	return c
}

// shred clears a deleted credential's key material.
func shred(c *Credential) {
	c.Sealed.Ciphertext, c.Sealed.Nonce, c.Sealed.WrappedDEK = []byte{}, []byte{}, []byte{}
}
