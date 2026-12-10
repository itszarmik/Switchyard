package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// Listener delivers change notifications; PostgresStore implements it
// with LISTEN on a connection of its own.
type Listener interface {
	// Listen connects and listens, calls ready once it is listening, then
	// calls wake for every notification, until ctx is done or the
	// connection fails, and returns why it stopped.
	Listen(ctx context.Context, ready, wake func()) error
}

// Sync timing.
const (
	// syncTimeout bounds one read of the changes.
	syncTimeout = 10 * time.Second
	// listenBackoffMin and listenBackoffMax bound the wait before the
	// LISTEN connection is opened again after it failed.
	listenBackoffMin = 100 * time.Millisecond
	listenBackoffMax = 5 * time.Second
	// listenStable is how long a LISTEN connection must have lasted for
	// its failure to reset the backoff.
	listenStable = 30 * time.Second
)

// FullResyncInterval is how often a Syncer reloads every active row and
// replaces its database part, whatever the incremental syncs said, so
// that any divergence from the database (a history that went back
// unnoticed, say) heals within it.
const FullResyncInterval = 5 * time.Minute

// SyncerOptions configures a Syncer.
type SyncerOptions struct {
	// Source is read for changes.
	Source Source
	// Listener, when set, wakes the Syncer as changes are notified.
	// Without one, changes arrive by polling alone.
	Listener Listener
	// PollInterval is how often the changes are read anyway
	// (control_plane.poll_interval).
	PollInterval time.Duration
	// Publish is called, from the Syncer's goroutine (Start's for the
	// full load), with each new database part, which it must not modify.
	Publish func(d *Data)
	// Metrics, if set, counts the syncs and records the last success.
	Metrics *Metrics
	// Logger receives the sync failures and recoveries. Nil discards them.
	Logger *slog.Logger
	// Now is the clock of the last sync time. Nil means time.Now.
	Now func() time.Time
	// FullResync is the interval of the full reloads; 0 means
	// FullResyncInterval.
	FullResync time.Duration
	// OnRegression, when set, is called before the data of a reload that
	// follows a version regression (a restore, a failover) is published:
	// what was derived from versions the database no longer has, such as
	// decrypted credentials, must not survive it.
	OnRegression func()
}

// Syncer keeps the database part of the directory current: a full load at
// Start, then an incremental sync whenever a notification arrives and
// every poll interval. It is safe for concurrent use.
type Syncer struct {
	o    SyncerOptions
	log  *slog.Logger
	wake chan struct{}
	poll atomic.Int64 // the poll interval, in nanoseconds

	// lastSync is the Unix time in nanoseconds of the last successful
	// sync, shared with every Directory built from this Syncer's data.
	lastSync atomic.Int64

	// mu guards data, doneSeq and failing, which the sync goroutine writes;
	// changed is closed and replaced at each successful sync. reads
	// counts the reads started; doneSeq is the sequence number of the last
	// read whose sync succeeded.
	mu      sync.Mutex
	data    *Data
	failing bool
	changed chan struct{}
	doneSeq uint64
	reads   atomic.Uint64

	// installation is the database's installation id, read by the full
	// load at Start; a read from another installation is refused.
	// loaded is set once the full load is in force; wrongInstallation
	// while the last read was refused as another installation, until a
	// sync succeeds.
	installation      string
	loaded            atomic.Bool
	wrongInstallation atomic.Bool

	cancel context.CancelFunc
	done   sync.WaitGroup
}

// NewSyncer returns a Syncer; Start loads the data and starts it.
func NewSyncer(o SyncerOptions) *Syncer {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Publish == nil {
		o.Publish = func(*Data) {}
	}
	if o.FullResync <= 0 {
		o.FullResync = FullResyncInterval
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Syncer{o: o, log: log, wake: make(chan struct{}, 1), changed: make(chan struct{})}
	s.poll.Store(int64(o.PollInterval))
	return s
}

// Start loads every active tenant and key, publishes them, and starts
// syncing in the background until Close. It returns the full load's
// error, and then starts nothing: a replica must not serve before it has
// the control plane's keys.
func (s *Syncer) Start(ctx context.Context) error {
	r, err := s.read(ctx, 0)
	if err != nil {
		s.o.Metrics.sync(TriggerStart, false)
		return err
	}
	c := r.c
	if c.Installation == "" {
		s.o.Metrics.syncResult(TriggerStart, resultWrongInstallation)
		return errors.New("controlplane: the database has no installation id (cp_meta); was migration 0005 applied?")
	}
	s.installation = c.Installation
	d := fullData(c)
	s.publish(d, TriggerStart, r)
	s.loaded.Store(true)
	bg, stop := context.WithCancel(context.Background())
	s.cancel = stop
	s.done.Go(func() { s.loop(bg) })
	if s.o.Listener != nil {
		s.done.Go(func() { s.listen(bg) })
	}
	s.log.Info("control plane loaded", "version", c.Version, "tenants", len(d.Tenants), "keys", len(d.Keys),
		"credentials", len(d.Credentials), "admin_tokens", len(d.AdminTokens), "endpoints", len(d.Endpoints))
	return nil
}

// Close stops syncing and waits for the background goroutines.
func (s *Syncer) Close() {
	if s.cancel != nil {
		s.cancel()
	}
	s.done.Wait()
}

// LastSync returns the Unix time in nanoseconds at which the last
// successful sync started reading, for the directory's staleness check
// (BuildOptions.LastSync).
func (s *Syncer) LastSync() *atomic.Int64 { return &s.lastSync }

// Data returns the database part last published.
func (s *Syncer) Data() *Data {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// SetPollInterval changes the poll interval from the next poll on, for a
// reload.
func (s *Syncer) SetPollInterval(d time.Duration) { s.poll.Store(int64(d)) }

// Kick asks for a sync now, as a notification would: the admin API calls
// it after each write, so the replica that served the write applies it
// at once.
func (s *Syncer) Kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// WaitVersion waits until the published data has version v or later, or
// ctx is done, and reports whether it got there.
func (s *Syncer) WaitVersion(ctx context.Context, v int64) bool {
	for {
		s.mu.Lock()
		cur, ch := s.data, s.changed
		s.mu.Unlock()
		if cur != nil && cur.Version >= v {
			return true
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// Writable reports whether writes to the control plane's database may go
// ahead: the full load is in force, and the database last read is the
// installation loaded at startup. The admin API answers 503 otherwise,
// rather than write into a database this replica refuses to read.
func (s *Syncer) Writable() bool { return s.loaded.Load() && !s.wrongInstallation.Load() }

// Installation returns the database's installation id, as the full load
// at Start read it.
func (s *Syncer) Installation() string { return s.installation }

// Mark returns a mark of the reads started so far, for WaitSynced: call it
// once a write has committed.
func (s *Syncer) Mark() uint64 { return s.reads.Load() }

// WaitSynced waits until a sync whose read started after mark (see Mark)
// has succeeded and its data is in force, or ctx is done, and reports
// whether it got there. Unlike WaitVersion, it cannot be fooled by a
// database whose versions went back: such a sync either finds the write
// or reloads everything first.
func (s *Syncer) WaitSynced(ctx context.Context, mark uint64) bool {
	for {
		s.mu.Lock()
		done, ch := s.doneSeq, s.changed
		s.mu.Unlock()
		if done > mark {
			return true
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// loop syncs on every wake-up and poll until ctx is done.
func (s *Syncer) loop(ctx context.Context) {
	interval := time.Duration(s.poll.Load())
	t := time.NewTimer(interval)
	defer t.Stop()
	full := time.NewTicker(s.o.FullResync)
	defer full.Stop()
	for {
		trigger := TriggerPoll
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			trigger = TriggerNotify
		case <-full.C:
			trigger = TriggerFull
		case <-t.C:
		}
		s.sync(ctx, trigger)
		// The next poll is an interval after this sync, whatever woke it.
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(time.Duration(s.poll.Load()))
	}
}

// sync reads the changes since the version last published, and publishes
// them, if any; for TriggerFull it reloads every active row and replaces
// the database part instead. When the database's head is below the
// version last published, its history went back (a restore, a failover):
// the changes since that version cannot be trusted, so the sync turns
// into a full, replacing reload, logged at WARN and counted with trigger
// regression. A failure keeps the data in force; it is logged at WARN
// when syncing starts failing, at DEBUG while it goes on, and the
// recovery at INFO.
func (s *Syncer) sync(ctx context.Context, trigger string) {
	cur := s.Data()
	since := cur.Version
	if trigger == TriggerFull {
		since = 0
	}
	r, err := s.read(ctx, since)
	if err == nil && r.c.Installation == s.installation && trigger != TriggerFull && r.c.Head < cur.Version {
		s.log.Warn("control plane: the database's version went back (a restore or a failover?); reloading everything",
			"replica_version", cur.Version, "database_version", r.c.Head)
		trigger = TriggerRegression
		r, err = s.read(ctx, 0)
	}
	if err == nil && r.c.Installation != s.installation {
		err = errWrongInstallation
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.failed(trigger, err)
		return
	}
	c := r.c
	s.mu.Lock()
	recovered := s.failing
	s.failing = false
	s.mu.Unlock()
	s.wrongInstallation.Store(false)
	if recovered {
		s.log.Info("control plane: sync recovered", "trigger", trigger, "version", c.Version)
	}
	if trigger == TriggerRegression && s.o.OnRegression != nil {
		s.o.OnRegression()
	}
	if trigger == TriggerFull || trigger == TriggerRegression {
		s.publish(fullData(c), trigger, r)
		return
	}
	if len(c.Tenants) == 0 && len(c.Keys) == 0 && len(c.Credentials) == 0 && len(c.AdminTokens) == 0 && len(c.Endpoints) == 0 && len(c.Policies) == 0 && c.Version == cur.Version {
		s.synced(trigger, r)
		return
	}
	next := &Data{
		Version: max(cur.Version, c.Version), Tenants: maps.Clone(cur.Tenants), Keys: maps.Clone(cur.Keys),
		Credentials: maps.Clone(cur.Credentials), AdminTokens: maps.Clone(cur.AdminTokens), Endpoints: maps.Clone(cur.Endpoints),
		Policies: maps.Clone(cur.Policies),
	}
	apply(next, c)
	s.publish(next, trigger, r)
}

// errWrongInstallation is a read from a database whose installation id is
// not the one the Syncer started with.
var errWrongInstallation = errors.New("controlplane: the database is another installation (its cp_meta installation_id differs from the one loaded at startup)")

// failed records a failed sync: the data in force is kept. It is logged at
// WARN when syncing starts failing (at ERROR when the database is another
// installation), at DEBUG while it goes on.
func (s *Syncer) failed(trigger string, err error) {
	wrong := errors.Is(err, errWrongInstallation)
	if wrong {
		s.wrongInstallation.Store(true)
		s.o.Metrics.syncResult(trigger, resultWrongInstallation)
	} else {
		s.o.Metrics.sync(trigger, false)
	}
	s.mu.Lock()
	first := !s.failing
	s.failing = true
	s.mu.Unlock()
	age := time.Duration(s.o.Now().UnixNano() - s.lastSync.Load()).Round(time.Millisecond)
	switch {
	case wrong && first:
		s.log.Error("control plane: refusing to sync from another database; the directory in force keeps serving (restart the replica after a deliberate move)",
			"trigger", trigger, "staleness", age.String(), "installation", s.installation)
	case first:
		s.log.Warn("control plane: sync failed; the directory in force keeps serving", "trigger", trigger, "staleness", age.String(), "error", err)
	default:
		s.log.Debug("control plane: sync failed", "trigger", trigger, "staleness", age.String(), "error", err)
	}
}

// readResult is a read of the changes: their data, when the read started
// (Unix nanoseconds: the data is as of then), and its sequence number.
type readResult struct {
	c     Changes
	start int64
	seq   uint64
}

// read reads the changes since since, within syncTimeout.
func (s *Syncer) read(ctx context.Context, since int64) (readResult, error) {
	r := readResult{seq: s.reads.Add(1), start: s.o.Now().UnixNano()}
	sctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	var err error
	r.c, err = s.o.Source.Changes(sctx, since)
	return r, err
}

// fullData returns the database part of a full load.
func fullData(c Changes) *Data {
	d := &Data{
		Version: c.Version, Tenants: make(map[string]*Tenant, len(c.Tenants)), Keys: make(map[string]*Key, len(c.Keys)),
		Credentials: make(map[string]*Credential, len(c.Credentials)), AdminTokens: make(map[string]*AdminToken, len(c.AdminTokens)),
		Endpoints: make(map[string]*Endpoint, len(c.Endpoints)), Policies: make(map[string]*Policy, len(c.Policies)),
	}
	apply(d, c)
	return d
}

// apply applies the changed rows of c to d: active rows replace their
// entry, deleted tenants and revoked keys remove it.
func apply(d *Data, c Changes) {
	for i := range c.Tenants {
		t := &c.Tenants[i]
		if t.Deleted() {
			delete(d.Tenants, t.ID)
			continue
		}
		d.Tenants[t.ID] = t
	}
	for i := range c.Keys {
		k := &c.Keys[i]
		if k.Revoked() {
			delete(d.Keys, k.ID)
			continue
		}
		d.Keys[k.ID] = k
	}
	if d.Credentials == nil {
		d.Credentials = make(map[string]*Credential)
	}
	for i := range c.Credentials {
		cr := &c.Credentials[i]
		if cr.Deleted() {
			delete(d.Credentials, cr.Key())
			continue
		}
		d.Credentials[cr.Key()] = cr
	}
	if d.AdminTokens == nil {
		d.AdminTokens = make(map[string]*AdminToken)
	}
	for i := range c.AdminTokens {
		t := &c.AdminTokens[i]
		if t.Revoked() {
			delete(d.AdminTokens, t.ID)
			continue
		}
		d.AdminTokens[t.ID] = t
	}
	if d.Endpoints == nil {
		d.Endpoints = make(map[string]*Endpoint)
	}
	for i := range c.Endpoints {
		e := &c.Endpoints[i]
		if e.Deleted() {
			delete(d.Endpoints, e.Key())
			continue
		}
		d.Endpoints[e.Key()] = e
	}
	if d.Policies == nil {
		d.Policies = make(map[string]*Policy)
	}
	for i := range c.Policies {
		p := &c.Policies[i]
		if p.Deleted() {
			delete(d.Policies, p.ID)
			continue
		}
		d.Policies[p.ID] = p
	}
}

// publish hands d to Publish, makes it the data in force and records the
// sync of the read r. The sync is recorded only once the
// directory with d is in force, so staleness never counts a sync whose
// changes do not apply yet.
func (s *Syncer) publish(d *Data, trigger string, r readResult) {
	s.o.Publish(d)
	s.mu.Lock()
	s.data = d
	s.mu.Unlock()
	s.synced(trigger, r)
}

// synced records a successful sync of the read r: the data is as of the
// read's start, so the directory's age, and max_staleness, count from the
// start of the read, not its end; and every read up to r's has synced.
func (s *Syncer) synced(trigger string, r readResult) {
	s.lastSync.Store(r.start)
	s.mu.Lock()
	s.doneSeq = max(s.doneSeq, r.seq)
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	s.o.Metrics.sync(trigger, true)
	s.o.Metrics.synced(r.start)
}

// listen keeps a LISTEN connection open until ctx is done, waking the
// sync loop for each notification and after each (re)connection, which
// may have missed some. A failed connection is opened again after a
// backoff with full jitter, from 100ms doubling to 5s, reset once a
// connection has lasted 30s.
func (s *Syncer) listen(ctx context.Context) {
	backoff := listenBackoffMin
	for {
		start := time.Now()
		err := s.o.Listener.Listen(ctx, s.Kick, s.Kick)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > listenStable {
			backoff = listenBackoffMin
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			s.log.Debug("control plane: the LISTEN connection failed; polling covers the gap", "error", err, "retry_in", backoff.String())
		}
		wait := time.Duration(rand.Int64N(int64(backoff) + 1)) //nolint:gosec // G404: backoff jitter needs no cryptographic randomness
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, listenBackoffMax)
	}
}
