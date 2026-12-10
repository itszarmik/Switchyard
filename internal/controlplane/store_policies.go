package controlplane

import (
	"context"
	"maps"
	"slices"
	"time"
)

// The MemoryStore's policies (DESIGN §17.2).

// lookupPolicy is a policyLookup over m's policies, tombstones included,
// with m.mu held.
func (m *MemoryStore) lookupPolicy(id string) (Policy, bool, error) {
	p, ok := m.pols[id]
	return p, ok, nil
}

// SetConfigPolicies implements Store.
func (m *MemoryStore) SetConfigPolicies(isConfig func(id string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.isConfig = isConfig
}

// ListPolicies implements Store.
func (m *MemoryStore) ListPolicies(_ context.Context, tenantID string, p Page) ([]Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var out []Policy
	for _, id := range slices.Sorted(maps.Keys(m.pols)) {
		pol := m.pols[id]
		if pol.TenantID != tenantID || id <= p.After || !p.IncludeDeleted && pol.Deleted() {
			continue
		}
		out = append(out, clonePolicy(pol))
		if len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// GetPolicy implements Store.
func (m *MemoryStore) GetPolicy(_ context.Context, id string) (Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Policy{}, m.fail
	}
	p, ok := m.pols[id]
	if !ok {
		return Policy{}, ErrNotFound
	}
	return clonePolicy(p), nil
}

// CreatePolicy implements Store.
func (m *MemoryStore) CreatePolicy(_ context.Context, p Policy, opts CreatePolicyOptions) (Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Policy{}, m.fail
	}
	if p.TenantID != "" {
		if err := m.activeTenant(p.TenantID); err != nil {
			return Policy{}, err
		}
	}
	if old, dup := m.pols[p.ID]; dup && !old.Deleted() {
		return Policy{}, ErrDuplicateID
	}
	// An id comes (back) only when nothing names it, or when adopting.
	if err := referenced(m.policyReferrers(p.ID), opts.Adopt); err != nil {
		return Policy{}, err
	}
	if limit := opts.Limit; limit > 0 {
		n := 0
		for _, o := range m.pols {
			if o.TenantID == p.TenantID && !o.Deleted() {
				n++
			}
		}
		if n >= limit {
			return Policy{}, ErrLimit
		}
	}
	if err := checkChain(&p, m.lookupPolicy, m.isConfig); err != nil {
		return Policy{}, err
	}
	p = clonePolicy(p)
	p.Version, p.CreatedAt = m.write()
	p.UpdatedAt, p.DeletedAt = p.CreatedAt, time.Time{}
	m.pols[p.ID] = p
	return clonePolicy(p), nil
}

// UpdatePolicy implements Store.
func (m *MemoryStore) UpdatePolicy(_ context.Context, id string, ifVersion int64, update func(*Policy) error) (Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Policy{}, m.fail
	}
	p, ok := m.pols[id]
	switch {
	case !ok:
		return Policy{}, ErrNotFound
	case ifVersion != 0 && ifVersion != p.Version:
		return Policy{}, ErrVersionMismatch
	case p.Deleted():
		return Policy{}, ErrDeleted
	}
	next := clonePolicy(p)
	if err := update(&next); err != nil {
		return Policy{}, err
	}
	next.ID, next.TenantID, next.CreatedAt, next.DeletedAt = p.ID, p.TenantID, p.CreatedAt, time.Time{}
	if err := checkChain(&next, m.lookupPolicy, m.isConfig); err != nil {
		return Policy{}, err
	}
	next.Version, next.UpdatedAt = m.write()
	m.pols[id] = clonePolicy(next)
	return next, nil
}

// policyReferrers returns what references the policy id, with m.mu held.
func (m *MemoryStore) policyReferrers(id string) *InUseError {
	e := &InUseError{}
	for _, t := range m.tenants {
		if t.Policy == id && !t.Deleted() {
			e.Tenants = append(e.Tenants, t.ID)
		}
	}
	for _, k := range m.keys {
		if k.Policy == id && !k.Revoked() {
			e.Keys = append(e.Keys, k.ID)
		}
	}
	for _, p := range m.pols {
		if p.Extends == id && !p.Deleted() {
			e.Policies = append(e.Policies, p.ID)
		}
	}
	slices.Sort(e.Tenants)
	slices.Sort(e.Keys)
	slices.Sort(e.Policies)
	return e
}

// DeletePolicy implements Store.
func (m *MemoryStore) DeletePolicy(_ context.Context, id string, ifVersion int64) (Policy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Policy{}, m.fail
	}
	p, ok := m.pols[id]
	switch {
	case !ok:
		return Policy{}, ErrNotFound
	case ifVersion != 0 && ifVersion != p.Version:
		return Policy{}, ErrVersionMismatch
	case p.Deleted():
		return clonePolicy(p), nil
	}
	if refs := m.policyReferrers(id); !refs.empty() && !shadowed(id, m.isConfig) {
		return Policy{}, refs
	}
	v, now := m.write()
	p.DeletedAt, p.UpdatedAt, p.Version = now, now, v
	m.pols[id] = p
	return clonePolicy(p), nil
}
