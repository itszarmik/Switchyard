package controlplane

import (
	"context"
	"maps"
	"slices"
	"time"
)

// The MemoryStore's credentials and admin tokens (bring your own key,
// DESIGN §16.2).

// activeTenant reports why the tenant id cannot own a new credential or
// token, with m.mu held: it is missing or deleted.
func (m *MemoryStore) activeTenant(id string) error {
	t, ok := m.tenants[id]
	switch {
	case !ok:
		return ErrNotFound
	case t.Deleted():
		return ErrDeleted
	}
	return nil
}

// ListCredentials implements Store.
func (m *MemoryStore) ListCredentials(_ context.Context, tenantID string, p Page) ([]Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var after [2]string
	if tenantID != "" {
		after = [2]string{tenantID, p.After}
	} else if p.After != "" {
		t, id, ok := splitCursor(p.After)
		if !ok {
			return nil, nil
		}
		after = [2]string{t, id}
	}
	keys := slices.SortedFunc(maps.Keys(m.creds), compareCredKeys)
	var out []Credential
	for _, k := range keys {
		c := m.creds[k]
		switch {
		case tenantID != "" && k[0] != tenantID,
			(tenantID != "" || p.After != "") && compareCredKeys(k, after) <= 0,
			!p.IncludeDeleted && c.Deleted():
			continue
		}
		out = append(out, cloneCredential(c))
		if len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// GetCredential implements Store.
func (m *MemoryStore) GetCredential(_ context.Context, tenantID, id string) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Credential{}, m.fail
	}
	c, ok := m.creds[[2]string{tenantID, id}]
	if !ok {
		return Credential{}, ErrNotFound
	}
	return cloneCredential(c), nil
}

// CreateCredential implements Store.
func (m *MemoryStore) CreateCredential(_ context.Context, c Credential) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Credential{}, m.fail
	}
	if err := m.activeTenant(c.TenantID); err != nil {
		return Credential{}, err
	}
	if err := m.keyableEndpoint(c.TenantID, c.Provider); err != nil {
		return Credential{}, err
	}
	if _, dup := m.creds[[2]string{c.TenantID, c.ID}]; dup {
		return Credential{}, ErrDuplicateID
	}
	for _, o := range m.creds {
		if o.TenantID == c.TenantID && o.Provider == c.Provider && !o.Deleted() {
			return Credential{}, ErrDuplicateProvider
		}
	}
	c = cloneCredential(c)
	c.Version, c.CreatedAt = m.write()
	c.UpdatedAt, c.DeletedAt = c.CreatedAt, time.Time{}
	m.creds[[2]string{c.TenantID, c.ID}] = c
	return cloneCredential(c), nil
}

// UpdateCredential implements Store.
func (m *MemoryStore) UpdateCredential(_ context.Context, tenantID, id string, ifVersion int64, update func(*Credential) error) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Credential{}, m.fail
	}
	k := [2]string{tenantID, id}
	c, ok := m.creds[k]
	switch {
	case !ok:
		return Credential{}, ErrNotFound
	case ifVersion != 0 && ifVersion != c.Version:
		return Credential{}, ErrVersionMismatch
	case c.Deleted():
		return Credential{}, ErrDeleted
	}
	if err := m.keyableEndpoint(tenantID, c.Provider); err != nil {
		return Credential{}, err
	}
	next := cloneCredential(c)
	if err := update(&next); err != nil {
		return Credential{}, err
	}
	next.ID, next.TenantID, next.Provider, next.CreatedAt, next.DeletedAt = c.ID, c.TenantID, c.Provider, c.CreatedAt, time.Time{}
	next.Version, next.UpdatedAt = m.write()
	m.creds[k] = cloneCredential(next)
	return next, nil
}

// DeleteCredential implements Store.
func (m *MemoryStore) DeleteCredential(_ context.Context, tenantID, id string, ifVersion int64) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Credential{}, m.fail
	}
	k := [2]string{tenantID, id}
	c, ok := m.creds[k]
	switch {
	case !ok:
		return Credential{}, ErrNotFound
	case ifVersion != 0 && ifVersion != c.Version:
		return Credential{}, ErrVersionMismatch
	case c.Deleted():
		return cloneCredential(c), nil
	}
	v, now := m.write()
	c.DeletedAt, c.UpdatedAt, c.Version = now, now, v
	shred(&c)
	m.creds[k] = c
	return cloneCredential(c), nil
}

// ListAdminTokens implements Store.
func (m *MemoryStore) ListAdminTokens(_ context.Context, tenantID string, p Page) ([]AdminToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var all []AdminToken
	for _, t := range m.tokens {
		if t.TenantID == tenantID && (p.IncludeDeleted || !t.Revoked()) {
			all = append(all, t)
		}
	}
	return pageOf(all, func(t AdminToken) string { return t.ID }, p), nil
}

// GetAdminToken implements Store.
func (m *MemoryStore) GetAdminToken(_ context.Context, id string) (AdminToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return AdminToken{}, m.fail
	}
	t, ok := m.tokens[id]
	if !ok {
		return AdminToken{}, ErrNotFound
	}
	return t, nil
}

// CreateAdminToken implements Store.
func (m *MemoryStore) CreateAdminToken(_ context.Context, t AdminToken) (AdminToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return AdminToken{}, m.fail
	}
	if err := m.activeTenant(t.TenantID); err != nil {
		return AdminToken{}, err
	}
	if _, dup := m.tokens[t.ID]; dup {
		return AdminToken{}, ErrDuplicateID
	}
	if _, dup := m.tokHash[t.Hash]; dup {
		return AdminToken{}, ErrDuplicateHash
	}
	t.Version, t.CreatedAt = m.write()
	t.UpdatedAt, t.RevokedAt = t.CreatedAt, time.Time{}
	m.tokens[t.ID], m.tokHash[t.Hash] = t, t.ID
	return t, nil
}

// RevokeAdminToken implements Store.
func (m *MemoryStore) RevokeAdminToken(_ context.Context, id string, ifVersion int64) (AdminToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return AdminToken{}, m.fail
	}
	t, ok := m.tokens[id]
	switch {
	case !ok:
		return AdminToken{}, ErrNotFound
	case ifVersion != 0 && ifVersion != t.Version:
		return AdminToken{}, ErrVersionMismatch
	case t.Revoked():
		return t, nil
	}
	v, now := m.write()
	t.RevokedAt, t.UpdatedAt, t.Version = now, now, v
	m.tokens[id] = t
	return t, nil
}
