package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	byoksecrets "switchyard/internal/secrets"
	"switchyard/internal/server"
)

// The dynamic control plane (DESIGN §17.2). Every request authenticates
// against the directory in a controlplane.Holder: the configuration's
// tenants merged with the control plane's database part. A reload rebuilds
// it from the new configuration and the database part it already holds;
// each sync of the control plane rebuilds it from the configuration in
// force and the new database part. Both go through directory.mu, so
// neither loses the other's change, and neither rebuilds the gateway's
// snapshot (whose adapters, with their connection pools, stay).

// controlPlaneStartTimeout bounds connecting to the control plane's
// database and the full load at startup.
const controlPlaneStartTimeout = 30 * time.Second

// controlPlaneStorage is what openStorage opens for the control plane:
// its store and the notifications of its changes. Both are nil with the
// control plane off.
type controlPlaneStorage struct {
	store    controlplane.Store
	listener controlplane.Listener
	// close releases the store's connections, or is nil.
	close func()
}

// openControlPlane connects to the control plane's database (the
// ledger's) and applies its migrations, when control_plane.enabled. The
// error never includes the DSN.
func openControlPlane(cfg *config.Config) (controlPlaneStorage, error) {
	if !cfg.ControlPlane.Enabled {
		return controlPlaneStorage{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), controlPlaneStartTimeout)
	defer cancel()
	s, err := controlplane.NewPostgresStore(ctx, cfg.Storage.Ledger.DSN.Value())
	if err != nil {
		return controlPlaneStorage{}, fmt.Errorf("app: control_plane: cannot open the control plane's tables in the ledger's database: %w", err)
	}
	return controlPlaneStorage{store: s, listener: s, close: s.Close}, nil
}

// directory is the App's directory state.
type directory struct {
	holder  *controlplane.Holder
	metrics *controlplane.Metrics
	log     *slog.Logger
	now     func() time.Time
	// syncer is the control plane's Syncer, or nil with it off; loaded
	// is set once its full load is in force, for /readyz.
	syncer *controlplane.Syncer
	loaded atomic.Bool

	// mu serializes rebuilds; cfg is the configuration in force and data
	// the database part in force (nil with the control plane off).
	mu   sync.Mutex
	cfg  *config.Config
	data *controlplane.Data
	// current is the configuration in force, for the admin API, which
	// reads it without mu.
	current atomic.Pointer[config.Config]
	// features are the features this replica runs, which database
	// policies are compiled against (setFeatures); nil before startup
	// knows them.
	features atomic.Pointer[controlplane.Features]
	// creds is the resolver of the database's credentials, or nil: a sync
	// that deletes or replaces a credential drops its plaintext, a version
	// regression drops everything, and its sweeper runs until stop.
	creds     *byoksecrets.CredentialResolver
	stopSweep context.CancelFunc
	// onData, when set, is told of each new directory once it is in
	// force: after a sync's change (prev the data before it) and after a
	// reload (prev nil, next the data in force), so that the gateway
	// forgets the tenant endpoints and credential limits that went.
	onData func(prev, next *controlplane.Data, dir *controlplane.Directory)
}

// installation returns the control plane's installation id, or "" with it
// off.
func (d *directory) installation() string {
	if d.syncer == nil {
		return ""
	}
	return d.syncer.Installation()
}

// setOnData sets the hook setData and setConfig call after each change of
// the directory (see directory.onData).
func (d *directory) setOnData(f func(prev, next *controlplane.Data, dir *controlplane.Directory)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onData = f
}

// useCredentials ties the resolver of tenant credentials to the
// directory's lifecycle (see directory.creds).
func (d *directory) useCredentials(r *byoksecrets.CredentialResolver) {
	if r == nil {
		return
	}
	d.creds = r
	ctx, cancel := context.WithCancel(context.Background())
	d.stopSweep = cancel
	go r.Run(ctx)
}

// forgetChanged drops, from the resolver, the plaintext of the
// credentials that next no longer has, or has with another payload, than
// prev: a key deleted or replaced through any replica leaves this one's
// memory at its next sync, and its payload is tombstoned, so a request
// still on the previous directory cannot cache it again (P16 review A30).
// A rewrap, which bumps the version but keeps the payload, keeps it (A20):
// the resolver serves it on, with no KMS call. The caller holds d.mu, and
// has published next's directory already.
func (d *directory) forgetChanged(prev, next *controlplane.Data) {
	if d.creds == nil || prev == nil {
		return
	}
	for k, c := range prev.Credentials {
		if n := next.Credentials[k]; n == nil || !n.SamePayload(c) {
			ref := c.Ref()
			d.creds.ForgetRef(&ref)
		}
	}
}

// newDirectory builds the directory of cfg's tenants, before the control
// plane's data is loaded.
func newDirectory(cfg *config.Config, reg prometheus.Registerer, logger *slog.Logger, now func() time.Time) (*directory, error) {
	m, err := controlplane.NewMetrics(reg)
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	d := &directory{metrics: m, log: logger.With("component", "control_plane"), now: now, cfg: cfg}
	d.current.Store(cfg)
	d.holder = controlplane.NewHolder(d.build(nil))
	return d, nil
}

// build returns the directory of d.cfg and data, with d.mu held (or
// before d is shared).
func (d *directory) build(previous *controlplane.Directory) *controlplane.Directory {
	return d.buildFor(d.cfg, d.data, previous)
}

// buildFor returns the directory of cfg and data, previous the directory
// it replaces, whether d.mu is held or not.
func (d *directory) buildFor(cfg *config.Config, data *controlplane.Data, previous *controlplane.Directory) *controlplane.Directory {
	o := controlplane.BuildOptions{
		Config: cfg, Data: data, Now: d.now, Metrics: d.metrics, Logger: d.log, Previous: previous, Features: d.features.Load(),
		MaxStaleness: cfg.ControlPlane.MaxStaleness.Std(),
	}
	if d.syncer != nil {
		o.LastSync = d.syncer.LastSync()
	}
	return controlplane.Build(o)
}

// setConfig puts the directory of cfg, and the database part in force, in
// force: for a reload, after the gateway's snapshot is committed. The
// directory is built, and prime (if not nil) compiles its database
// policies for the staged snapshot, without d.mu held, so that syncs and
// admin writes do not wait on them (review round 3: about 0.9 s for 2,500
// policies); then, under d.mu, commit (if not nil) commits the snapshot
// and the directory goes in force: no request on the new snapshot uses
// policies flattened on the old configuration (review round 2). If the
// directory changed meanwhile (a sync), it is built and primed again
// under d.mu.
func (d *directory) setConfig(cfg *config.Config, prime func(next *controlplane.Directory), commit func()) {
	d.mu.Lock()
	prev, data := d.holder.Load(), d.data
	d.mu.Unlock()
	next := d.buildFor(cfg, data, prev)
	if prime != nil {
		prime(next)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur := d.holder.Load(); cur != prev || d.data != data {
		next = d.buildFor(cfg, d.data, cur)
		if prime != nil {
			prime(next)
		}
	}
	if commit != nil {
		commit()
	}
	d.cfg = cfg
	d.current.Store(cfg)
	d.holder.Store(next)
	if d.syncer != nil {
		d.syncer.SetPollInterval(cfg.ControlPlane.PollInterval.Std())
	}
	if d.onData != nil {
		// A reload can drop database tenants (a configuration tenant now
		// shadows one), and with them their endpoints (P17 review C5).
		d.onData(nil, d.data, d.holder.Load())
	}
}

// setFeatures records the features this replica runs and rebuilds the
// directory, whose database policies turn off the ones it does not.
func (d *directory) setFeatures(f controlplane.Features) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.features.Store(&f)
	d.holder.Store(d.build(d.holder.Load()))
	if d.onData != nil {
		d.onData(nil, d.data, d.holder.Load())
	}
}

// setData puts the directory of the configuration in force and data in
// force: the Syncer's Publish.
func (d *directory) setData(data *controlplane.Data) {
	d.mu.Lock()
	defer d.mu.Unlock()
	prev := d.data
	d.data = data
	// The new directory first, so that no request starting after the
	// Forget can still pick a forgotten credential (P16 review A30).
	d.holder.Store(d.build(d.holder.Load()))
	d.forgetChanged(prev, data)
	if d.onData != nil {
		d.onData(prev, data, d.holder.Load())
	}
}

// start starts the control plane's Syncer on cp, when the control plane
// is on: its full load is in force when start returns, so the replica
// never serves without the database's keys.
func (d *directory) start(cp controlPlaneStorage, cfg *config.Config) error {
	if cp.store == nil {
		return nil
	}
	// Writes resolve a policy reference the database has no row for
	// against the configuration in force, within the write.
	cp.store.SetConfigPolicies(func(id string) bool {
		c := d.current.Load()
		for i := range c.Policies {
			if c.Policies[i].ID == id {
				return true
			}
		}
		return false
	})
	o := controlplane.SyncerOptions{
		Source: cp.store, Listener: cp.listener, PollInterval: cfg.ControlPlane.PollInterval.Std(),
		Publish: d.setData, Metrics: d.metrics, Logger: d.log, Now: d.now,
	}
	if d.creds != nil {
		// Decrypted credentials of versions the database no longer has
		// must not survive a restore or failover.
		o.OnRegression = d.creds.Reset
	}
	d.syncer = controlplane.NewSyncer(o)
	ctx, cancel := context.WithTimeout(context.Background(), controlPlaneStartTimeout)
	defer cancel()
	if err := d.syncer.Start(ctx); err != nil {
		d.syncer = nil
		return fmt.Errorf("app: control_plane: the full load failed (the database must be reachable at startup): %w", err)
	}
	d.loaded.Store(true)
	return nil
}

// ready is the control_plane readiness check: not ready before the full
// load. A failing sync afterwards keeps the replica ready, since its
// directory keeps serving (and the configuration's keys always work);
// switchyard_control_plane_last_sync_timestamp_seconds shows it.
func (d *directory) ready(context.Context) error {
	if !d.loaded.Load() {
		return errors.New("the control plane's tenants and keys are not loaded yet")
	}
	return nil
}

// stop stops the Syncer and the credentials' sweeper.
func (d *directory) stop() {
	if d.syncer != nil {
		d.syncer.Close()
	}
	if d.stopSweep != nil {
		d.stopSweep()
	}
}

// adminRoutes registers the control plane's admin API on srv, the routes
// tenant admin tokens may use with HandleAdminTenant, which take them, and
// the operator's with HandleAdmin, which refuses them. byok holds the
// credentials' settings (bring your own key).
func (d *directory) adminRoutes(srv *server.Server, cp controlPlaneStorage, byok controlplane.AdminOptions) {
	o := byok
	o.Store, o.Config, o.Directory, o.Syncer, o.Now = cp.store, d.current.Load, d.holder.Load, d.syncer, d.now
	admin := controlplane.NewAdmin(o)
	for _, r := range admin.Routes() {
		if r.Tenant {
			srv.HandleAdminTenant(r.Pattern, r.Handler)
			continue
		}
		srv.HandleAdmin(r.Pattern, r.Handler)
	}
}
