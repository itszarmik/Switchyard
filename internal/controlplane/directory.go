package controlplane

import (
	"cmp"
	"crypto/sha256"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/budget"
	"switchyard/internal/config"
)

// Data is the database part of a directory: the active tenants and keys
// (neither deleted nor revoked; expired keys included, since an expiry can
// be changed), credentials (by Credential.Key, "<tenant>/<id>"), tenant
// admin tokens, by id, tenant endpoints (by Endpoint.Key,
// "<tenant>/<id>"), and the highest
// version applied. A credential is held sealed, never in plaintext. A
// Syncer never modifies a Data it has published.
type Data struct {
	Version     int64
	Tenants     map[string]*Tenant
	Keys        map[string]*Key
	Credentials map[string]*Credential
	AdminTokens map[string]*AdminToken
	Endpoints   map[string]*Endpoint
	// Policies are the active database policies, by id.
	Policies map[string]*Policy
}

// entry is one key of a directory.
type entry struct {
	p auth.Principal
	// db is set for a database key; expires is its expiry in Unix
	// nanoseconds, or 0 for never.
	db      bool
	expires int64
}

// Directory is an immutable, in-memory merge of the configuration's
// tenants and keys and those of the control plane's database, which the
// auth middleware authenticates against. It is safe for concurrent use.
type Directory struct {
	byHash map[[sha256.Size]byte]*entry
	// keys holds every key by tenant and key id; configKeys the ids of
	// the configuration's keys; tenants every tenant by id: a config
	// tenant with all its keys, a database tenant without keys.
	keys       map[[2]string]*entry
	configKeys map[string]bool
	tenants    map[string]*config.Tenant
	// dbTenants marks the tenants that come from the database.
	dbTenants map[string]bool
	scopes    []budget.Scope
	// creds holds the database tenants' credentials, sealed, by tenant
	// and provider; adminTokens their admin tokens by hash.
	creds       map[string]map[string]*Credential
	adminTokens map[[sha256.Size]byte]*adminEntry
	// endpoints holds the database tenants' active endpoints by tenant,
	// sorted by id.
	endpoints map[string][]*Endpoint
	// policies are the database policies, flattened and validated, or
	// nil when there are none.
	policies *PolicySet

	version int64
	// lastSync is the Unix time in nanoseconds of the Syncer's last
	// successful sync, shared by every directory it publishes, or nil
	// with the control plane off. maxStale is control_plane.max_staleness
	// in nanoseconds, 0 for none.
	lastSync *atomic.Int64
	maxStale int64
	now      func() time.Time
	metrics  *Metrics
	// skipped maps each skipped database entry ("tenant:<id>" or
	// "key:<id>") to its reason, so that the next build counts and logs
	// only the entries that start being skipped.
	skipped map[string]string
	counts  struct{ configTenants, configKeys, dbTenants, dbKeys int }
}

// BuildOptions are the inputs of Build.
type BuildOptions struct {
	// Config is the configuration in force: its tenants, and the
	// policies and profiles database entries must name.
	Config *config.Config
	// Data is the database part, or nil with the control plane off.
	Data *Data
	// LastSync is the Syncer's last successful sync time (Syncer.LastSync),
	// or nil with the control plane off. MaxStaleness is
	// control_plane.max_staleness; 0 turns the check off.
	LastSync     *atomic.Int64
	MaxStaleness time.Duration
	// Now is the clock for expiry and staleness. Nil means time.Now.
	Now func() time.Time
	// Metrics, if set, records the directory's contents, skipped entries
	// and stale rejections.
	Metrics *Metrics
	// Logger receives a warning for each database entry that starts being
	// skipped. Nil discards them.
	Logger *slog.Logger
	// Previous is the directory this one replaces, or nil. Entries it
	// already skipped are not logged or counted again.
	Previous *Directory
	// Features, when set, are the features this replica runs: a database
	// policy that turns on one it does not run is compiled with it off and
	// counted as degraded (feature_not_enabled). Nil runs them all.
	Features *Features
}

// Build returns the directory of o.Config's tenants and o.Data's. The
// configuration wins every collision: a database tenant whose id it uses
// is skipped with its keys, and so is a database key whose id or hash it
// uses. The database's policies are flattened and validated against the
// configuration (PolicySet); one that fails is skipped with a reason. A
// database tenant or key that names a policy neither the configuration
// nor the valid database policies define (in its scope), or a tenant
// whose budget names an undefined soft profile, is skipped too (fail
// closed). Each entry that starts being
// skipped is logged at WARN and counted in
// switchyard_control_plane_skipped_total. Building is linear in the number
// of keys.
func Build(o BuildOptions) *Directory {
	cfg := o.Config
	n := 0
	for i := range cfg.Tenants {
		n += len(cfg.Tenants[i].Keys)
	}
	if o.Data != nil {
		n += len(o.Data.Keys)
	}
	d := &Directory{
		byHash:     make(map[[sha256.Size]byte]*entry, n),
		keys:       make(map[[2]string]*entry, n),
		configKeys: make(map[string]bool),
		tenants:    make(map[string]*config.Tenant, len(cfg.Tenants)),
		dbTenants:  make(map[string]bool),
		lastSync:   o.LastSync,
		maxStale:   int64(o.MaxStaleness),
		now:        o.Now,
		metrics:    o.Metrics,
		skipped:    make(map[string]string),
	}
	if d.now == nil {
		d.now = time.Now
	}
	if o.LastSync == nil {
		d.maxStale = 0
	}
	seenScope := make(map[string]bool)
	addScopes := func(scopes []budget.Scope) {
		for _, s := range scopes {
			if !seenScope[s.Name] {
				seenScope[s.Name] = true
				d.scopes = append(d.scopes, s)
			}
		}
	}

	// The configuration's keys, as auth.NewStore indexes them.
	for i := range cfg.Tenants {
		t := &cfg.Tenants[i]
		if _, dup := d.tenants[t.ID]; dup {
			continue // validation refuses duplicates
		}
		d.tenants[t.ID] = t
		d.counts.configTenants++
		scoper := budget.KeyScoper(*t)
		for j := range t.Keys {
			k := &t.Keys[j]
			id := [2]string{t.ID, k.ID}
			if _, dup := d.keys[id]; dup {
				continue // validation refuses duplicates
			}
			e := &entry{p: auth.NewPrincipal(t, k, scoper(k.ID), auth.SourceConfig)}
			d.keys[id], d.configKeys[k.ID] = e, true
			d.counts.configKeys++
			// A key whose hash is malformed (only in a configuration built
			// by hand: validation refuses it) can never authenticate, but
			// Caller still knows it.
			if sum, ok := auth.ParseHash(k.Hash); ok {
				if _, dup := d.byHash[sum]; !dup {
					d.byHash[sum] = e
				}
			}
			if len(t.Budgets) > 0 {
				addScopes(e.p.Budgets)
			}
		}
	}
	if o.Data == nil {
		o.Metrics.policiesSkipped(nil)
		return d.finish(o)
	}
	d.version = o.Data.Version

	policies := make(map[string]bool, len(cfg.Policies))
	for _, p := range cfg.Policies {
		policies[p.ID] = true
	}
	var prevSet *PolicySet
	if o.Previous != nil {
		prevSet = o.Previous.policies
	}
	// With control_plane.policies.enabled off, the database's policies
	// are not in force: tenants and keys that name one fail closed as
	// dangling (review round 1, B1).
	if cfg.ControlPlane.Policies.Enabled {
		d.policies = buildPolicies(o, o.Data.Tenants, prevSet)
	}
	d.recordPolicySkips(o)

	// The database's tenants, in id order, so that the budget gauge's
	// order is stable.
	dbTenants := make(map[string]*config.Tenant, len(o.Data.Tenants))
	tenantSkips := make(map[string]string)
	scopers := make(map[string]func(string) []budget.Scope, len(o.Data.Tenants))
	for _, id := range slices.Sorted(maps.Keys(o.Data.Tenants)) {
		row := o.Data.Tenants[id]
		reason := ""
		switch {
		case d.tenants[id] != nil:
			reason = ReasonIDCollision
		case !policyKnown(policies, d.policies, row.Policy, ""):
			reason = ReasonDanglingPolicy
		case !profilesKnown(cfg, row.Budgets):
			reason = ReasonDanglingProfile
		}
		if reason != "" {
			d.skip(o, "tenant:"+id, reason, "tenant", id)
			tenantSkips[id] = reason
			continue
		}
		t := row.Config()
		dbTenants[id] = &t
		scopers[id] = budget.KeyScoper(t)
	}
	keys := slices.SortedFunc(maps.Values(o.Data.Keys), func(a, b *Key) int { return cmp.Compare(a.ID, b.ID) })
	for _, row := range keys {
		t := dbTenants[row.TenantID]
		if t == nil {
			// Its tenant is skipped (or deleted, which revokes it): it is
			// skipped for the tenant's reason, counted and logged once,
			// with the tenant.
			if reason := tenantSkips[row.TenantID]; reason != "" {
				d.skipped["key:"+row.ID] = reason
			}
			continue
		}
		sum, ok := auth.ParseHash(row.Hash)
		reason := ""
		switch {
		case !ok:
			continue // the store accepts only valid hashes
		case d.configKeys[row.ID]:
			reason = ReasonIDCollision
		case d.byHash[sum] != nil:
			reason = ReasonHashCollision
		case !policyKnown(policies, d.policies, row.Policy, row.TenantID):
			reason = ReasonDanglingPolicy
		}
		if reason != "" {
			d.skip(o, "key:"+row.ID, reason, "key", row.ID)
			continue
		}
		k := row.Config()
		e := &entry{p: auth.NewPrincipal(t, &k, scopers[t.ID](k.ID), auth.SourceDatabase), db: true}
		if exp := row.Expiry(); !exp.IsZero() {
			e.expires = expiryNanos(exp)
		}
		d.byHash[sum], d.keys[[2]string{t.ID, row.ID}] = e, e
		d.counts.dbKeys++
	}
	for id, t := range dbTenants {
		d.tenants[id] = t
		d.dbTenants[id] = true
	}
	d.counts.dbTenants = len(dbTenants)
	d.indexBYOK(o.Data, dbTenants)
	d.indexEndpoints(o.Data, dbTenants)
	return d.finish(o)
}

// expiryNanos returns t in Unix nanoseconds, clamped to the range of
// int64 nanoseconds (1677-09-21 to 2262-04-11) without ever wrapping: a
// time past its end (such as the "never" sentinel 9999-12-31) is 0, never,
// and one before its start is 1, long expired.
func expiryNanos(t time.Time) int64 {
	switch {
	case t.After(time.Unix(0, math.MaxInt64)):
		return 0
	case t.Before(time.Unix(0, math.MinInt64)):
		return 1
	}
	if n := t.UnixNano(); n != 0 {
		return n
	}
	return 1 // 1970-01-01 exactly: 0 would read as never
}

// finish records the directory in the metrics and returns it.
func (d *Directory) finish(o BuildOptions) *Directory {
	o.Metrics.directory(d)
	return d
}

// skip records the database entry id (kind "tenant" or "key") as skipped
// for reason, logging and counting it unless the previous directory
// skipped it for the same reason.
func (d *Directory) skip(o BuildOptions, name, reason, kind, id string) {
	d.skipped[name] = reason
	if o.Previous != nil && o.Previous.skipped[name] == reason {
		return
	}
	o.Metrics.skip(reason)
	if o.Logger != nil {
		o.Logger.Warn("control plane: a database "+kind+" is skipped; it cannot authenticate", kind, id, "reason", reason)
	}
}

// profilesKnown reports whether every soft profile of bs is a profile of
// cfg.
func profilesKnown(cfg *config.Config, bs []config.Budget) bool {
	for _, b := range bs {
		if _, ok := cfg.Routing.Profiles[b.SoftProfile]; b.SoftProfile != "" && !ok {
			return false
		}
	}
	return true
}

// Authenticate implements auth.Authenticator: it returns the Principal of
// key. A key longer than 256 bytes, or one that does not start with "sy_",
// is refused without being hashed. A database key is refused once it has
// expired, and, with max_staleness set, while the last successful sync is
// older than that (counted in switchyard_control_plane_stale_rejections_total).
// A nil Directory authenticates nothing.
func (d *Directory) Authenticate(key string) (auth.Principal, bool) {
	p, res := d.Check(key)
	return p, res == auth.OK
}

// Check implements auth.Checker: Authenticate, saying why a key is
// refused: auth.Expired for a database key past its expiry, auth.Stale
// for a database key while the directory is older than max_staleness
// (measured from the start of the last successful sync), and
// auth.Unknown for a key no entry has.
func (d *Directory) Check(key string) (auth.Principal, auth.Result) {
	if d == nil || !auth.Candidate(key) {
		return auth.Principal{}, auth.Unknown
	}
	// The map is keyed by the hash, so no comparison involves the secret
	// key itself.
	e, ok := d.byHash[sha256.Sum256([]byte(key))]
	if !ok {
		return auth.Principal{}, auth.Unknown
	}
	if e.db && (e.expires != 0 || d.maxStale != 0) {
		now := d.now().UnixNano()
		if e.expires != 0 && now >= e.expires {
			return auth.Principal{}, auth.Expired
		}
		if d.maxStale != 0 && now-d.lastSync.Load() > d.maxStale {
			d.metrics.staleRejection()
			return auth.Principal{}, auth.Stale
		}
	}
	return e.p, auth.OK
}

// Caller returns the Principal of the key keyID of tenant, as Authenticate
// would return it for the key itself, but without the expiry and
// staleness checks: for callers that identify a key by id, such as a
// request authenticated some other way, or `switchyard route explain`.
func (d *Directory) Caller(tenant, keyID string) (auth.Principal, bool) {
	if d == nil {
		return auth.Principal{}, false
	}
	e, ok := d.keys[[2]string{tenant, keyID}]
	if !ok {
		return auth.Principal{}, false
	}
	return e.p, true
}

// Tenant returns the tenant id, with all its keys for a config tenant and
// without keys for a database one, and whether it comes from the
// database. The tenant is shared; callers must not modify it.
func (d *Directory) Tenant(id string) (t *config.Tenant, database bool, ok bool) {
	if d == nil {
		return nil, false, false
	}
	t, ok = d.tenants[id]
	return t, d.dbTenants[id], ok
}

// BudgetScopes returns the budget scopes the utilization gauge reports,
// each once, in config order: those of the configuration's keys only. The
// database's budgets are enforced like any other but left out of the
// gauge, which reads the budget store once per scope at each scrape and
// would grow, with a series each, with the database's tenants and keys.
// The slice is shared; callers must not modify it.
func (d *Directory) BudgetScopes() []budget.Scope {
	if d == nil {
		return nil
	}
	return d.scopes
}

// Version returns the highest control-plane version the directory has
// applied, 0 with the control plane off.
func (d *Directory) Version() int64 {
	if d == nil {
		return 0
	}
	return d.version
}

// Len returns the number of keys that can authenticate (expired ones
// included).
func (d *Directory) Len() int {
	if d == nil {
		return 0
	}
	return len(d.byHash)
}

// Skipped returns the reason the database entry is skipped, or "": kind
// is "tenant" or "key".
func (d *Directory) Skipped(kind, id string) string {
	if d == nil {
		return ""
	}
	return d.skipped[kind+":"+id]
}

// Holder holds the directory in force and replaces it atomically: each
// request authenticates against the directory in force when it arrives.
// It implements auth.Authenticator. It is safe for concurrent use.
type Holder struct {
	cur atomic.Pointer[Directory]
}

// NewHolder returns a Holder that holds d.
func NewHolder(d *Directory) *Holder {
	h := &Holder{}
	h.cur.Store(d)
	return h
}

// Load returns the directory in force.
func (h *Holder) Load() *Directory { return h.cur.Load() }

// Store makes d the directory in force.
func (h *Holder) Store(d *Directory) { h.cur.Store(d) }

// Authenticate authenticates key against the directory in force.
func (h *Holder) Authenticate(key string) (auth.Principal, bool) {
	return h.cur.Load().Authenticate(key)
}

// Check implements auth.Checker against the directory in force.
func (h *Holder) Check(key string) (auth.Principal, auth.Result) { return h.cur.Load().Check(key) }
