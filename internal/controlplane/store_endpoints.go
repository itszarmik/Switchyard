package controlplane

import (
	"context"
	"maps"
	"slices"
	"time"
)

// The MemoryStore's tenant endpoints (DESIGN §17.3).

// ListEndpoints implements Store.
func (m *MemoryStore) ListEndpoints(_ context.Context, tenantID string, p Page) ([]Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var out []Endpoint
	for _, k := range slices.SortedFunc(maps.Keys(m.eps), compareCredKeys) {
		e := m.eps[k]
		if k[0] != tenantID || k[1] <= p.After || !p.IncludeDeleted && e.Deleted() {
			continue
		}
		out = append(out, cloneEndpoint(e))
		if len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// GetEndpoint implements Store.
func (m *MemoryStore) GetEndpoint(_ context.Context, tenantID, id string) (Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Endpoint{}, m.fail
	}
	e, ok := m.eps[[2]string{tenantID, id}]
	if !ok {
		return Endpoint{}, ErrNotFound
	}
	return cloneEndpoint(e), nil
}

// CreateEndpoint implements Store.
func (m *MemoryStore) CreateEndpoint(_ context.Context, e Endpoint, maxPerTenant int) (Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Endpoint{}, m.fail
	}
	if err := m.activeTenant(e.TenantID); err != nil {
		return Endpoint{}, err
	}
	if _, dup := m.eps[[2]string{e.TenantID, e.ID}]; dup {
		return Endpoint{}, ErrDuplicateID
	}
	if maxPerTenant > 0 {
		n := 0
		for _, o := range m.eps {
			if o.TenantID == e.TenantID && !o.Deleted() {
				n++
			}
		}
		if n >= maxPerTenant {
			return Endpoint{}, ErrLimit
		}
	}
	e = cloneEndpoint(e)
	e.Version, e.CreatedAt = m.write()
	e.UpdatedAt, e.DeletedAt = e.CreatedAt, time.Time{}
	m.eps[[2]string{e.TenantID, e.ID}] = e
	return cloneEndpoint(e), nil
}

// UpdateEndpoint implements Store.
func (m *MemoryStore) UpdateEndpoint(_ context.Context, tenantID, id string, ifVersion int64, update func(*Endpoint) error) (Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Endpoint{}, m.fail
	}
	k := [2]string{tenantID, id}
	e, ok := m.eps[k]
	switch {
	case !ok:
		return Endpoint{}, ErrNotFound
	case ifVersion != 0 && ifVersion != e.Version:
		return Endpoint{}, ErrVersionMismatch
	case e.Deleted():
		return Endpoint{}, ErrDeleted
	}
	next := cloneEndpoint(e)
	if err := update(&next); err != nil {
		return Endpoint{}, err
	}
	next.ID, next.TenantID, next.CreatedAt, next.DeletedAt = e.ID, e.TenantID, e.CreatedAt, time.Time{}
	next.Version, next.UpdatedAt = m.write()
	m.eps[k] = cloneEndpoint(next)
	out := cloneEndpoint(next)
	if Rebinds(&e, &next) {
		out.KeyRemoved = m.shredEndpointCredential(tenantID, id, next.Version, next.UpdatedAt) > 0
	}
	return out, nil
}

// shredEndpointCredential deletes and shreds the tenant's active
// credential of endpoint id at version v, with m.mu held, and returns how
// many it shredded.
func (m *MemoryStore) shredEndpointCredential(tenantID, id string, v int64, now time.Time) int {
	provider := EndpointProvider(id)
	n := 0
	for ck, c := range m.creds {
		if c.TenantID == tenantID && c.Provider == provider && !c.Deleted() {
			c.DeletedAt, c.UpdatedAt, c.Version = now, now, v
			shred(&c)
			m.creds[ck] = c
			n++
		}
	}
	return n
}

// keyableEndpoint reports why a credential for provider cannot be stored
// for tenant, with m.mu held: for "endpoint:<id>", the endpoint must be
// active and send a key (P17 review A6, B4); any other provider passes.
func (m *MemoryStore) keyableEndpoint(tenantID, provider string) error {
	id, ok := EndpointOf(provider)
	if !ok {
		return nil
	}
	e, found := m.eps[[2]string{tenantID, id}]
	if !found || e.Deleted() || e.Auth == AuthNone {
		return ErrNotFound
	}
	return nil
}

// DeleteEndpoint implements Store.
func (m *MemoryStore) DeleteEndpoint(_ context.Context, tenantID, id string, ifVersion int64) (Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Endpoint{}, m.fail
	}
	k := [2]string{tenantID, id}
	e, ok := m.eps[k]
	switch {
	case !ok:
		return Endpoint{}, ErrNotFound
	case ifVersion != 0 && ifVersion != e.Version:
		return Endpoint{}, ErrVersionMismatch
	case e.Deleted():
		return cloneEndpoint(e), nil
	}
	v, now := m.write()
	e.DeletedAt, e.UpdatedAt, e.Version = now, now, v
	m.eps[k] = e
	m.shredEndpointCredential(tenantID, id, v, now)
	return cloneEndpoint(e), nil
}
