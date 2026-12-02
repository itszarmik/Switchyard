package controlplane

import (
	"crypto/sha256"
	"strings"

	"switchyard/internal/auth"
	"switchyard/internal/config"
)

// AdminTokenPrefix starts every tenant admin token, so that secret
// scanners can find them and the admin guard can tell them from the
// operator's token without hashing.
const AdminTokenPrefix = "sya_"

// maxAdminTokenLen bounds a presented admin token; longer ones are refused
// unhashed.
const maxAdminTokenLen = 256

// adminEntry is one tenant admin token of a directory.
type adminEntry struct {
	tenant, id string
	// expires is the token's expiry in Unix nanoseconds, or 0 for never.
	expires int64
}

// indexBYOK indexes data's credentials and admin tokens of the database
// tenants in tenants (those the directory keeps); those of a skipped or
// deleted tenant are left out, as its keys are.
func (d *Directory) indexBYOK(data *Data, tenants map[string]*config.Tenant) {
	for _, c := range data.Credentials {
		if tenants[c.TenantID] == nil {
			continue
		}
		if d.creds == nil {
			d.creds = make(map[string]map[string]*Credential)
		}
		byProvider := d.creds[c.TenantID]
		if byProvider == nil {
			byProvider = make(map[string]*Credential)
			d.creds[c.TenantID] = byProvider
		}
		byProvider[c.Provider] = c
	}
	for _, t := range data.AdminTokens {
		sum, ok := auth.ParseHash(t.Hash)
		if !ok || tenants[t.TenantID] == nil {
			continue
		}
		if d.adminTokens == nil {
			d.adminTokens = make(map[[sha256.Size]byte]*adminEntry)
		}
		e := &adminEntry{tenant: t.TenantID, id: t.ID}
		if !t.ExpiresAt.IsZero() {
			e.expires = expiryNanos(t.ExpiresAt)
		}
		d.adminTokens[sum] = e
	}
}

// Credentials returns the database tenant's credentials, sealed, by
// provider id, or nil when it has none. The map is shared; callers must
// not modify it.
func (d *Directory) Credentials(tenant string) map[string]*Credential {
	if d == nil {
		return nil
	}
	return d.creds[tenant]
}

// CheckAdminToken authenticates a tenant admin token: it returns the
// tenant and the token's id, and auth.OK, or why it is refused:
// auth.Unknown for a token no tenant has (or that is not shaped like one:
// longer than 256 bytes, or without the "sya_" prefix, which is not
// hashed), auth.Expired past its expiry, and auth.Stale while the
// directory is older than control_plane.max_staleness, as for a database
// key. A nil Directory knows no token.
func (d *Directory) CheckAdminToken(token string) (tenant, tokenID string, res auth.Result) {
	if d == nil || len(token) > maxAdminTokenLen || !strings.HasPrefix(token, AdminTokenPrefix) {
		return "", "", auth.Unknown
	}
	e, ok := d.adminTokens[sha256.Sum256([]byte(token))]
	if !ok {
		return "", "", auth.Unknown
	}
	now := d.now().UnixNano()
	if e.expires != 0 && now >= e.expires {
		return "", "", auth.Expired
	}
	if d.maxStale != 0 && now-d.lastSync.Load() > d.maxStale {
		d.metrics.staleRejection()
		return "", "", auth.Stale
	}
	return e.tenant, e.id, auth.OK
}
