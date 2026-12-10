package controlplane

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"
)

// Errors of a Store.
var (
	// ErrNotFound is a tenant or key that does not exist.
	ErrNotFound = errors.New("controlplane: not found")
	// ErrVersionMismatch is a write whose expected version (If-Match) is
	// not the row's.
	ErrVersionMismatch = errors.New("controlplane: version mismatch")
	// ErrDuplicateID is a create whose id is already used.
	ErrDuplicateID = errors.New("controlplane: duplicate id")
	// ErrDuplicateHash is a key create whose hash is already used.
	ErrDuplicateHash = errors.New("controlplane: duplicate key hash")
	// ErrDeleted is a change to a deleted tenant or a revoked key, which
	// can only be read.
	ErrDeleted = errors.New("controlplane: deleted")
	// ErrInactive is the rotation of a key past its expiry.
	ErrInactive = errors.New("controlplane: inactive")
	// ErrDuplicateProvider is a credential for a provider its tenant
	// already has an active credential for.
	ErrDuplicateProvider = errors.New("controlplane: the tenant already has a credential for the provider")
	// ErrLimit is a create that would take its tenant past a limit, such
	// as control_plane.endpoints.max_per_tenant.
	ErrLimit = errors.New("controlplane: limit reached")
)

// Page selects a page of a listing, in id order.
type Page struct {
	// After is the id the page starts after, or "" for the first page.
	After string
	// Limit is the most rows returned.
	Limit int
	// IncludeDeleted includes deleted tenants or revoked keys.
	IncludeDeleted bool
}

// Changes is what changed since a version.
type Changes struct {
	// Tenants and Keys are the rows whose version is above the one asked
	// for (or, for a full load, the active rows).
	Tenants []Tenant
	Keys    []Key
	// Credentials and AdminTokens are the changed (or, for a full load,
	// active) credentials and tenant admin tokens.
	Credentials []Credential
	AdminTokens []AdminToken
	// Endpoints are the changed (or, for a full load, active) tenant
	// endpoints.
	Endpoints []Endpoint
	// Policies are the changed (or, for a full load, active) database
	// policies.
	Policies []Policy
	// Version is the highest version of any row, and at least the one
	// asked for.
	Version int64
	// Head is the database's own current version, read in the same
	// snapshot: the highest of any row's and of the version sequence. A
	// Head below the version asked for means the database's history went
	// back (a restore, or a failover to a standby that lacked the last
	// commits), so an incremental read can no longer be trusted.
	Head int64
	// Installation is the database's installation id (cp_meta), which
	// identifies it across restores and failovers: a Syncer refuses data
	// from another one.
	Installation string
}

// Source is what a Syncer reads.
type Source interface {
	// Changes returns the rows whose version is above since, deleted and
	// revoked ones included, read from one snapshot of the database. With
	// since 0 it is a full load, which may leave out deleted tenants and
	// revoked keys.
	Changes(ctx context.Context, since int64) (Changes, error)
}

// Store keeps the control plane's tenants and keys. Every write assigns
// the rows it changes one new global version, higher than any committed
// before it, and notifies the replicas. Rows are never removed: deleting a
// tenant and revoking a key are soft. Implementations are safe for
// concurrent use.
type Store interface {
	Source

	// ListTenants returns a page of tenants in id order.
	ListTenants(ctx context.Context, p Page) ([]Tenant, error)
	// GetTenant returns the tenant id, deleted or not, or ErrNotFound.
	GetTenant(ctx context.Context, id string) (Tenant, error)
	// CreateTenant stores t, which must be valid, with its timestamps and
	// version set; ErrDuplicateID if its id is used.
	CreateTenant(ctx context.Context, t Tenant) (Tenant, error)
	// UpdateTenant calls update with the tenant id, within the write, and
	// stores what it leaves, unless update fails (its error is
	// returned). ifVersion, when not 0, must be the tenant's version
	// (ErrVersionMismatch). A deleted tenant is ErrDeleted.
	UpdateTenant(ctx context.Context, id string, ifVersion int64, update func(*Tenant) error) (Tenant, error)
	// DeleteTenant deletes the tenant id, revokes its active keys and
	// admin tokens and deletes its credentials, endpoints and policies,
	// in one write. A tenant
	// already deleted is returned as it is.
	DeleteTenant(ctx context.Context, id string, ifVersion int64) (Tenant, error)

	// ListKeys returns a page of the tenant's keys in id order.
	ListKeys(ctx context.Context, tenantID string, p Page) ([]Key, error)
	// GetKey returns the key id, revoked or not, or ErrNotFound.
	GetKey(ctx context.Context, id string) (Key, error)
	// CreateKey stores k, which must be valid, for its active tenant
	// (ErrNotFound otherwise, ErrDeleted if deleted); ErrDuplicateID or
	// ErrDuplicateHash if its id or hash is used.
	CreateKey(ctx context.Context, k Key) (Key, error)
	// UpdateKey is UpdateTenant for a key; a revoked key is ErrDeleted.
	UpdateKey(ctx context.Context, id string, ifVersion int64, update func(*Key) error) (Key, error)
	// RevokeKey revokes the key id. A key already revoked is returned as
	// it is.
	RevokeKey(ctx context.Context, id string, ifVersion int64) (Key, error)
	// RotateKey creates next (its id, hash and hint) for the key id's
	// tenant, with the key's tags, policy, rate limit and expiry copied
	// from the key as the write reads it (an expiry a rotation set, a
	// grace period's, is not copied), and in the same write ends the key
	// id: it is revoked when grace is 0, and otherwise expires after
	// grace, or at its own expiry if that is sooner. A revoked key is
	// ErrDeleted, an expired one ErrInactive.
	RotateKey(ctx context.Context, id string, ifVersion int64, next Key, grace time.Duration) (old, created Key, err error)

	// ListCredentials returns a page of the tenant's credentials in id
	// order, or, with tenantID "", of every tenant's in (tenant, id)
	// order, for a rewrap: p.After is then a CredentialCursor.
	ListCredentials(ctx context.Context, tenantID string, p Page) ([]Credential, error)
	// GetCredential returns the tenant's credential id, deleted or not, or
	// ErrNotFound. Credential ids are unique per tenant.
	GetCredential(ctx context.Context, tenantID, id string) (Credential, error)
	// CreateCredential stores c, which must be valid and sealed, for its
	// active tenant (ErrNotFound otherwise, ErrDeleted if deleted);
	// ErrDuplicateID if the tenant uses its id, ErrDuplicateProvider if
	// the tenant has an active credential for its provider.
	CreateCredential(ctx context.Context, c Credential) (Credential, error)
	// UpdateCredential is UpdateTenant for a credential: update may change
	// its Sealed and Hint (a replace or a rewrap) and its MaxConcurrency
	// only. A deleted credential is ErrDeleted.
	UpdateCredential(ctx context.Context, tenantID, id string, ifVersion int64, update func(*Credential) error) (Credential, error)
	// DeleteCredential deletes the tenant's credential id and destroys its
	// sealed key. A credential already deleted is returned as it is.
	DeleteCredential(ctx context.Context, tenantID, id string, ifVersion int64) (Credential, error)

	// ListAdminTokens returns a page of the tenant's admin tokens in id
	// order.
	ListAdminTokens(ctx context.Context, tenantID string, p Page) ([]AdminToken, error)
	// GetAdminToken returns the admin token id, revoked or not, or
	// ErrNotFound.
	GetAdminToken(ctx context.Context, id string) (AdminToken, error)
	// CreateAdminToken stores t for its active tenant, as CreateKey does;
	// ErrDuplicateID or ErrDuplicateHash if its id or hash is used.
	CreateAdminToken(ctx context.Context, t AdminToken) (AdminToken, error)
	// RevokeAdminToken revokes the admin token id. A token already revoked
	// is returned as it is.
	RevokeAdminToken(ctx context.Context, id string, ifVersion int64) (AdminToken, error)

	// ListEndpoints returns a page of the tenant's endpoints in id order.
	ListEndpoints(ctx context.Context, tenantID string, p Page) ([]Endpoint, error)
	// GetEndpoint returns the tenant's endpoint id, deleted or not, or
	// ErrNotFound. Endpoint ids are unique per tenant.
	GetEndpoint(ctx context.Context, tenantID, id string) (Endpoint, error)
	// CreateEndpoint stores e, which must be valid, for its active tenant
	// (ErrNotFound otherwise, ErrDeleted if deleted); ErrDuplicateID if
	// the tenant ever used its id, a deleted endpoint's included. With
	// maxPerTenant above 0, a tenant that already has that many active
	// endpoints gets ErrLimit: the count is taken within the write, so
	// concurrent creates cannot exceed it.
	CreateEndpoint(ctx context.Context, e Endpoint, maxPerTenant int) (Endpoint, error)
	// UpdateEndpoint is UpdateTenant for an endpoint: update may change
	// everything but its ID, TenantID and timestamps. A deleted endpoint
	// is ErrDeleted.
	UpdateEndpoint(ctx context.Context, tenantID, id string, ifVersion int64, update func(*Endpoint) error) (Endpoint, error)
	// DeleteEndpoint deletes the tenant's endpoint id and, in the same
	// write, the tenant's active credential for it (provider
	// EndpointProvider(id)), destroying its sealed key. An endpoint
	// already deleted is returned as it is.
	DeleteEndpoint(ctx context.Context, tenantID, id string, ifVersion int64) (Endpoint, error)

	// ListPolicies returns a page of the tenant's policies in id order,
	// or, with tenantID "", of the operator's.
	ListPolicies(ctx context.Context, tenantID string, p Page) ([]Policy, error)
	// GetPolicy returns the policy id, deleted or not, or ErrNotFound.
	GetPolicy(ctx context.Context, id string) (Policy, error)
	// CreatePolicy stores p, which must be valid: for a tenant policy, for
	// its active tenant (ErrNotFound otherwise, ErrDeleted if deleted).
	// ErrDuplicateID if an active policy has its id (a deleted one is
	// replaced). With opts.Limit above 0, a tenant (or, for an operator
	// policy, the operator) that already has that many active policies
	// gets ErrLimit. Within the write, the chain of database policies p
	// extends is checked (checkChain): ErrUnknownPolicy or
	// ErrPolicyCycle; and unless opts.Adopt, an id that an active tenant,
	// key or policy already names (a configuration policy a reload
	// removed, say) is a *ReferencedError (ErrPolicyIDReferenced) naming
	// them: creating the policy would silently change what they route by.
	CreatePolicy(ctx context.Context, p Policy, opts CreatePolicyOptions) (Policy, error)
	// UpdatePolicy is UpdateTenant for a policy: update may change its
	// Extends and Body only, and the new chain is checked as
	// CreatePolicy checks it. A deleted policy is ErrDeleted.
	UpdatePolicy(ctx context.Context, id string, ifVersion int64, update func(*Policy) error) (Policy, error)
	// DeletePolicy deletes the policy id unless an active tenant, key or
	// policy references it: then it returns an *InUseError (ErrInUse)
	// naming them, checked within the write. A row a configuration policy
	// of the same id shadows is deleted whatever names the id: the
	// references resolve to the configuration's policy. A policy already
	// deleted is returned as it is.
	DeletePolicy(ctx context.Context, id string, ifVersion int64) (Policy, error)

	// SetConfigPolicies tells the store which policy ids the configuration
	// in force defines, so that a write resolves a reference the database
	// has no row for against it, within the write (resolveRef). Until it
	// is called, such an id is unknown (ErrUnknownPolicy): the store fails
	// closed. The app sets it at startup and after every reload.
	SetConfigPolicies(isConfig func(id string) bool)
}

// MemoryStore is a Store and Listener in memory, for tests and
// development: it follows the Store contract, versions and soft deletes
// included, but nothing leaves the process. Each write wakes every Listen
// in progress, as a Postgres notification would. It is safe for
// concurrent use.
type MemoryStore struct {
	mu      sync.Mutex
	version int64
	tenants map[string]Tenant
	keys    map[string]Key
	hashes  map[string]string        // hash -> key id
	creds   map[[2]string]Credential // by tenant and id
	tokens  map[string]AdminToken
	tokHash map[string]string      // hash -> admin token id
	eps     map[[2]string]Endpoint // by tenant and id
	pols    map[string]Policy
	// isConfig is SetConfigPolicies'.
	isConfig configPolicies
	now      func() time.Time
	// listeners are the channels of the Listen calls in progress;
	// silent, when set, sends no notifications.
	listeners map[chan struct{}]bool
	silent    bool
	// fail, when set, makes every call fail with its error, as a
	// database outage would.
	fail error
	// installation is the store's installation id.
	installation string
}

var (
	_ Store    = (*MemoryStore)(nil)
	_ Listener = (*MemoryStore)(nil)
)

// NewMemoryStore returns an empty MemoryStore with the clock now (nil
// means time.Now).
func NewMemoryStore(now func() time.Time) *MemoryStore {
	if now == nil {
		now = time.Now
	}
	id, _ := randomID("inst_")
	return &MemoryStore{
		tenants: map[string]Tenant{}, keys: map[string]Key{}, hashes: map[string]string{},
		creds: map[[2]string]Credential{}, tokens: map[string]AdminToken{}, tokHash: map[string]string{},
		eps: map[[2]string]Endpoint{}, pols: map[string]Policy{},
		now: now, listeners: map[chan struct{}]bool{}, installation: id,
	}
}

// Installation returns the store's installation id: random, unless set
// with SetInstallation.
func (m *MemoryStore) Installation() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.installation
}

// SetInstallation sets the store's installation id: give a standby, or a
// restored copy, its primary's.
func (m *MemoryStore) SetInstallation(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.installation = id
}

// SetFailure makes every later call fail with err, Listen included, until
// it is called with nil.
func (m *MemoryStore) SetFailure(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = err
	if err != nil {
		for ch := range m.listeners {
			close(ch)
			delete(m.listeners, ch)
		}
	}
}

// SetSilent turns the notifications off (true) or on, as a connection
// pooler that drops LISTEN would.
func (m *MemoryStore) SetSilent(silent bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.silent = silent
}

// Listen implements Listener: it calls ready, then wake after each write,
// until ctx is done or SetFailure fails the store.
func (m *MemoryStore) Listen(ctx context.Context, ready, wake func()) error {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	if m.fail != nil {
		m.mu.Unlock()
		return m.fail
	}
	m.listeners[ch] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.listeners, ch)
		m.mu.Unlock()
	}()
	ready()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, open := <-ch:
			if !open {
				return errors.New("controlplane: the memory store failed")
			}
			wake()
		}
	}
}

// write returns the version and time of a new write, with m.mu held, and
// notifies the listeners.
func (m *MemoryStore) write() (int64, time.Time) {
	m.version++
	if !m.silent {
		for ch := range m.listeners {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return m.version, m.now().UTC()
}

// Changes implements Source.
func (m *MemoryStore) Changes(_ context.Context, since int64) (Changes, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Changes{}, m.fail
	}
	c := Changes{Version: since, Head: m.version, Installation: m.installation}
	for _, id := range slices.Sorted(maps.Keys(m.tenants)) {
		t := m.tenants[id]
		if t.Version > since && (since > 0 || !t.Deleted()) {
			c.Tenants = append(c.Tenants, cloneTenant(t))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.keys)) {
		k := m.keys[id]
		if k.Version > since && (since > 0 || !k.Revoked()) {
			c.Keys = append(c.Keys, cloneKey(k))
		}
	}
	for _, id := range slices.SortedFunc(maps.Keys(m.creds), compareCredKeys) {
		cr := m.creds[id]
		if cr.Version > since && (since > 0 || !cr.Deleted()) {
			c.Credentials = append(c.Credentials, cloneCredential(cr))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.tokens)) {
		t := m.tokens[id]
		if t.Version > since && (since > 0 || !t.Revoked()) {
			c.AdminTokens = append(c.AdminTokens, t)
		}
	}
	for _, id := range slices.SortedFunc(maps.Keys(m.eps), compareCredKeys) {
		e := m.eps[id]
		if e.Version > since && (since > 0 || !e.Deleted()) {
			c.Endpoints = append(c.Endpoints, cloneEndpoint(e))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.pols)) {
		p := m.pols[id]
		if p.Version > since && (since > 0 || !p.Deleted()) {
			c.Policies = append(c.Policies, clonePolicy(p))
		}
	}
	for _, p := range m.pols {
		c.Version = max(c.Version, p.Version)
	}
	for _, e := range m.eps {
		c.Version = max(c.Version, e.Version)
	}
	for _, cr := range m.creds {
		c.Version = max(c.Version, cr.Version)
	}
	for _, t := range m.tokens {
		c.Version = max(c.Version, t.Version)
	}
	// The version covers every row, deleted ones included, as a
	// database's max(version) does; m.version is its sequence.
	for _, t := range m.tenants {
		c.Version = max(c.Version, t.Version)
	}
	for _, k := range m.keys {
		c.Version = max(c.Version, k.Version)
	}
	return c, nil
}

// pageOf returns the rows of items after p.After, in id order, at most
// p.Limit.
func pageOf[T any](items []T, id func(T) string, p Page) []T {
	slices.SortFunc(items, func(a, b T) int { return cmp.Compare(id(a), id(b)) })
	var out []T
	for _, it := range items {
		if id(it) > p.After {
			out = append(out, it)
		}
		if len(out) == p.Limit {
			break
		}
	}
	return out
}

// ListTenants implements Store.
func (m *MemoryStore) ListTenants(_ context.Context, p Page) ([]Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var all []Tenant
	for _, t := range m.tenants {
		if p.IncludeDeleted || !t.Deleted() {
			all = append(all, cloneTenant(t))
		}
	}
	return pageOf(all, func(t Tenant) string { return t.ID }, p), nil
}

// GetTenant implements Store.
func (m *MemoryStore) GetTenant(_ context.Context, id string) (Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Tenant{}, m.fail
	}
	t, ok := m.tenants[id]
	if !ok {
		return Tenant{}, ErrNotFound
	}
	return cloneTenant(t), nil
}

// CreateTenant implements Store.
func (m *MemoryStore) CreateTenant(_ context.Context, t Tenant) (Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Tenant{}, m.fail
	}
	if _, dup := m.tenants[t.ID]; dup {
		return Tenant{}, ErrDuplicateID
	}
	if err := policyRefCheck(t.Policy, "", m.lookupPolicy, m.isConfig); err != nil {
		return Tenant{}, err
	}
	t = cloneTenant(t)
	t.Version, t.CreatedAt = m.write()
	t.UpdatedAt, t.DeletedAt = t.CreatedAt, time.Time{}
	m.tenants[t.ID] = t
	return cloneTenant(t), nil
}

// UpdateTenant implements Store.
func (m *MemoryStore) UpdateTenant(_ context.Context, id string, ifVersion int64, update func(*Tenant) error) (Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Tenant{}, m.fail
	}
	t, ok := m.tenants[id]
	switch {
	case !ok:
		return Tenant{}, ErrNotFound
	case ifVersion != 0 && ifVersion != t.Version:
		return Tenant{}, ErrVersionMismatch
	case t.Deleted():
		return Tenant{}, ErrDeleted
	}
	next := cloneTenant(t)
	if err := update(&next); err != nil {
		return Tenant{}, err
	}
	if next.Policy != t.Policy {
		if err := policyRefCheck(next.Policy, "", m.lookupPolicy, m.isConfig); err != nil {
			return Tenant{}, err
		}
	}
	next.ID, next.CreatedAt, next.DeletedAt = t.ID, t.CreatedAt, time.Time{}
	next.Version, next.UpdatedAt = m.write()
	m.tenants[id] = next
	return cloneTenant(next), nil
}

// DeleteTenant implements Store.
func (m *MemoryStore) DeleteTenant(_ context.Context, id string, ifVersion int64) (Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Tenant{}, m.fail
	}
	t, ok := m.tenants[id]
	switch {
	case !ok:
		return Tenant{}, ErrNotFound
	case ifVersion != 0 && ifVersion != t.Version:
		return Tenant{}, ErrVersionMismatch
	case t.Deleted():
		return cloneTenant(t), nil
	}
	v, now := m.write()
	t.DeletedAt, t.UpdatedAt, t.Version = now, now, v
	m.tenants[id] = t
	for kid, k := range m.keys {
		if k.TenantID == id && !k.Revoked() {
			k.RevokedAt, k.UpdatedAt, k.Version = now, now, v
			m.keys[kid] = k
		}
	}
	for cid, c := range m.creds {
		if c.TenantID == id && !c.Deleted() {
			c.DeletedAt, c.UpdatedAt, c.Version = now, now, v
			shred(&c)
			m.creds[cid] = c
		}
	}
	for eid, e := range m.eps {
		if e.TenantID == id && !e.Deleted() {
			e.DeletedAt, e.UpdatedAt, e.Version = now, now, v
			m.eps[eid] = e
		}
	}
	for pid, p := range m.pols {
		if p.TenantID == id && !p.Deleted() {
			p.DeletedAt, p.UpdatedAt, p.Version = now, now, v
			m.pols[pid] = p
		}
	}
	for tid, tok := range m.tokens {
		if tok.TenantID == id && !tok.Revoked() {
			tok.RevokedAt, tok.UpdatedAt, tok.Version = now, now, v
			m.tokens[tid] = tok
		}
	}
	return cloneTenant(t), nil
}

// ListKeys implements Store.
func (m *MemoryStore) ListKeys(_ context.Context, tenantID string, p Page) ([]Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var all []Key
	for _, k := range m.keys {
		if k.TenantID == tenantID && (p.IncludeDeleted || !k.Revoked()) {
			all = append(all, cloneKey(k))
		}
	}
	return pageOf(all, func(k Key) string { return k.ID }, p), nil
}

// GetKey implements Store.
func (m *MemoryStore) GetKey(_ context.Context, id string) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Key{}, m.fail
	}
	k, ok := m.keys[id]
	if !ok {
		return Key{}, ErrNotFound
	}
	return cloneKey(k), nil
}

// checkNewKey reports why k cannot be created, with m.mu held: its tenant
// is missing or deleted, or its id or hash is used.
func (m *MemoryStore) checkNewKey(k Key) error {
	t, ok := m.tenants[k.TenantID]
	switch {
	case !ok:
		return ErrNotFound
	case t.Deleted():
		return ErrDeleted
	}
	if _, dup := m.keys[k.ID]; dup {
		return ErrDuplicateID
	}
	if _, dup := m.hashes[k.Hash]; dup {
		return ErrDuplicateHash
	}
	return policyRefCheck(k.Policy, k.TenantID, m.lookupPolicy, m.isConfig)
}

// CreateKey implements Store.
func (m *MemoryStore) CreateKey(_ context.Context, k Key) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Key{}, m.fail
	}
	if err := m.checkNewKey(k); err != nil {
		return Key{}, err
	}
	k = cloneKey(k)
	k.Version, k.CreatedAt = m.write()
	k.UpdatedAt, k.RevokedAt = k.CreatedAt, time.Time{}
	m.keys[k.ID], m.hashes[k.Hash] = k, k.ID
	return cloneKey(k), nil
}

// UpdateKey implements Store.
func (m *MemoryStore) UpdateKey(_ context.Context, id string, ifVersion int64, update func(*Key) error) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Key{}, m.fail
	}
	k, ok := m.keys[id]
	switch {
	case !ok:
		return Key{}, ErrNotFound
	case ifVersion != 0 && ifVersion != k.Version:
		return Key{}, ErrVersionMismatch
	case k.Revoked():
		return Key{}, ErrDeleted
	}
	next := cloneKey(k)
	if err := update(&next); err != nil {
		return Key{}, err
	}
	if next.Policy != k.Policy {
		if err := policyRefCheck(next.Policy, k.TenantID, m.lookupPolicy, m.isConfig); err != nil {
			return Key{}, err
		}
	}
	next.ID, next.TenantID, next.Hash, next.Hint, next.CreatedAt, next.RevokedAt = k.ID, k.TenantID, k.Hash, k.Hint, k.CreatedAt, time.Time{}
	next.GraceUntil = k.GraceUntil // only a rotation sets it
	next.Version, next.UpdatedAt = m.write()
	m.keys[id] = next
	return cloneKey(next), nil
}

// RevokeKey implements Store.
func (m *MemoryStore) RevokeKey(_ context.Context, id string, ifVersion int64) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Key{}, m.fail
	}
	k, ok := m.keys[id]
	switch {
	case !ok:
		return Key{}, ErrNotFound
	case ifVersion != 0 && ifVersion != k.Version:
		return Key{}, ErrVersionMismatch
	case k.Revoked():
		return cloneKey(k), nil
	}
	v, now := m.write()
	k.RevokedAt, k.UpdatedAt, k.Version = now, now, v
	m.keys[id] = k
	return cloneKey(k), nil
}

// RotateKey implements Store.
func (m *MemoryStore) RotateKey(_ context.Context, id string, ifVersion int64, next Key, grace time.Duration) (Key, Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Key{}, Key{}, m.fail
	}
	k, ok := m.keys[id]
	switch {
	case !ok:
		return Key{}, Key{}, ErrNotFound
	case ifVersion != 0 && ifVersion != k.Version:
		return Key{}, Key{}, ErrVersionMismatch
	case k.Revoked():
		return Key{}, Key{}, ErrDeleted
	case k.Expired(m.now()):
		return Key{}, Key{}, ErrInactive
	}
	next = rotated(k, next)
	if err := m.checkNewKey(next); err != nil {
		return Key{}, Key{}, err
	}
	v, now := m.write()
	endOld(&k, now, grace)
	k.UpdatedAt, k.Version = now, v
	next = cloneKey(next)
	next.Version, next.CreatedAt, next.UpdatedAt, next.RevokedAt = v, now, now, time.Time{}
	m.keys[id] = k
	m.keys[next.ID], m.hashes[next.Hash] = next, next.ID
	return cloneKey(k), cloneKey(next), nil
}

// rotated returns next, the new key of a rotation of old, with old's
// tenant, tags, policy, rate limit and own expiry, never its grace period.
func rotated(old, next Key) Key {
	next.TenantID, next.Tags, next.Policy, next.RateLimit = old.TenantID, slices.Clone(old.Tags), old.Policy, old.RateLimit
	next.ExpiresAt, next.GraceUntil = old.ExpiresAt, time.Time{}
	return next
}

// endOld ends a rotated key at now: revoked without a grace period,
// otherwise its grace period ends after grace, or earlier if an earlier
// rotation set an earlier end (a grace period never grows). Its own expiry
// is kept, so the key stops at the earlier of the two.
func endOld(k *Key, now time.Time, grace time.Duration) {
	if grace <= 0 {
		k.RevokedAt = now
		return
	}
	if end := now.Add(grace); k.GraceUntil.IsZero() || end.Before(k.GraceUntil) {
		k.GraceUntil = end
	}
}

// cloneTenant returns a copy of t that shares no slices with it.
func cloneTenant(t Tenant) Tenant {
	t.Budgets = slices.Clone(t.Budgets)
	return t
}

// cloneKey returns a copy of k that shares nothing with it.
func cloneKey(k Key) Key {
	k.Tags = slices.Clone(k.Tags)
	if k.RateLimit != nil {
		l := *k.RateLimit
		k.RateLimit = &l
	}
	return k
}
