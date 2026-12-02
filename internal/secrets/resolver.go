package secrets

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Resolver defaults.
const (
	// DefaultCacheTTL is how long a decrypted credential is served before
	// the KMS is asked again (control_plane.credentials.cache_ttl).
	DefaultCacheTTL = 10 * time.Minute
	// DefaultNegativeTTL is how long a failure is remembered: requests
	// meanwhile fail at once instead of calling the KMS again, so an
	// outage does not turn into a stampede.
	DefaultNegativeTTL = 10 * time.Second
	// sweepEvery is how often expired entries are dropped.
	sweepEvery = time.Minute
)

// ErrNoKMS is a credential to resolve without a KMS configured.
var ErrNoKMS = errors.New("secrets: no KMS is configured (control_plane.credentials.kms.backend)")

// CredentialRef is a stored credential to resolve: its id (unique per
// tenant) and version, its binding and its sealed key. The cache keys on
// the tenant and id, and checks the sealed payload on every hit.
type CredentialRef struct {
	ID      string
	Version int64
	Binding Binding
	Sealed  *Sealed
}

// ResolverOptions configures a CredentialResolver.
type ResolverOptions struct {
	// KMS unwraps the data keys; nil fails every resolution with ErrNoKMS.
	KMS KMS
	// TTL is how long a decrypted credential is served before it is
	// decrypted again; while the KMS fails it is served for up to one more
	// TTL. 0 means DefaultCacheTTL.
	TTL time.Duration
	// NegativeTTL is how long a failure is remembered. 0 means
	// DefaultNegativeTTL.
	NegativeTTL time.Duration
	// Metrics, if set, counts the resolutions and the cache's size.
	Metrics *Metrics
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// CredentialResolver turns a synced, sealed credential into its plaintext
// API key (DESIGN §16.2): the plaintext lives only in its cache, for a
// TTL. An entry is keyed by the credential's tenant and id, and a hit
// also requires the entry to have been decrypted from the very same
// sealed payload (provider, nonce and ciphertext): a replaced key, or a
// row a database restore or failover gave the same id and version, is a
// miss, never another key's plaintext; a rewrap, which wraps the data key
// anew but keeps the payload, is a hit, with no KMS call. A burst of
// requests for one credential makes one KMS call (the others wait for
// it); a failure is remembered for NegativeTTL; while the KMS fails, a
// cached credential keeps being served (counted as stale) for up to one
// more TTL; expired plaintext is dropped as lookups pass by and by Run.
// A cached credential costs a read lock, a map lookup and two byte
// comparisons, with no allocation. It is safe for concurrent use.
type CredentialResolver struct {
	o ResolverOptions

	mu      sync.RWMutex
	entries map[credKey]*cacheEntry
	// inflight holds the decryptions in progress of each credential, one
	// per payload (P16 review A22): a slow decryption of a replaced
	// payload does not keep the current one's requests from sharing
	// theirs.
	inflight map[credKey][]*flight
	// tombstones holds the payloads Forget dropped, until their
	// staleUntil (P16 review A30): a decryption of one, started before or
	// after the Forget (a request still on the previous directory), is
	// served to its caller but never cached again.
	tombstones map[credKey][]*cacheEntry
	nextSweep  atomic.Int64 // Unix nanoseconds
}

// credKey identifies a credential: ids are unique per tenant.
type credKey struct{ tenant, id string }

// cacheEntry is one credential's state. Entries are replaced, never
// modified, so a reader under the read lock sees a consistent one.
type cacheEntry struct {
	version int64
	// provider, nonce and ct are what the entry was decrypted from (or
	// failed to be): a lookup must present the same.
	provider  string
	nonce, ct []byte
	// key is the plaintext, or "" when it was never decrypted.
	key string
	// expires is when key is due to be decrypted again, and staleUntil
	// the end of the time it may be served while the KMS fails.
	expires, staleUntil time.Time
	// failedUntil is the end of the remembered failure err.
	failedUntil time.Time
	err         error
}

// matches reports whether e was made from ref's sealed payload.
func (e *cacheEntry) matches(ref *CredentialRef) bool {
	return e.provider == ref.Binding.Provider && ref.Sealed != nil &&
		bytes.Equal(e.nonce, ref.Sealed.Nonce) && bytes.Equal(e.ct, ref.Sealed.Ciphertext)
}

// flight is a decryption in progress, which concurrent resolutions of the
// same payload wait for.
type flight struct {
	entry *cacheEntry // the payload it decrypts (key unset)
	done  chan struct{}
	key   string
	err   error
	// forgotten is set, under the resolver's lock, when Forget or Reset
	// dropped the credential while the decryption ran: its result is
	// handed to its waiters but not cached.
	forgotten bool
}

// NewCredentialResolver returns an empty resolver.
func NewCredentialResolver(o ResolverOptions) *CredentialResolver {
	if o.TTL <= 0 {
		o.TTL = DefaultCacheTTL
	}
	if o.NegativeTTL <= 0 {
		o.NegativeTTL = DefaultNegativeTTL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &CredentialResolver{o: o, entries: make(map[credKey]*cacheEntry), inflight: make(map[credKey][]*flight),
		tombstones: make(map[credKey][]*cacheEntry)}
}

// Resolve returns ref's plaintext key, from the cache or decrypted through
// the KMS. The error says why it cannot be used (no KMS, the KMS failed or
// timed out, the key id is not one the KMS may use, or the ciphertext
// does not open: ErrOpen); it never holds key material.
func (r *CredentialResolver) Resolve(ctx context.Context, ref *CredentialRef) (string, error) {
	now := r.o.Now()
	if now.UnixNano() >= r.nextSweep.Load() {
		r.Sweep()
	}
	k := credKey{ref.Binding.Tenant, ref.ID}
	r.mu.RLock()
	e := r.entries[k]
	r.mu.RUnlock()
	if e != nil && e.matches(ref) {
		switch {
		case e.key != "" && now.Before(e.expires):
			r.o.Metrics.resolution(ResolveHit)
			return e.key, nil
		case now.Before(e.failedUntil) && e.key != "" && now.Before(e.staleUntil):
			r.o.Metrics.resolution(ResolveStale)
			return e.key, nil
		case now.Before(e.failedUntil):
			r.o.Metrics.resolution(ResolveNegative)
			return "", e.err
		}
	}
	return r.fill(ctx, k, ref)
}

// fill decrypts ref, or waits for the decryption of the same payload
// already in progress. Its result is cached unless the credential was
// forgotten meanwhile, or the entry now holds a newer version's payload
// (a slow decryption of a replaced key must not overwrite the current
// one; P16 review A22): versions still order a credential's payloads,
// though they no longer identify them.
func (r *CredentialResolver) fill(ctx context.Context, k credKey, ref *CredentialRef) (string, error) {
	r.mu.Lock()
	// A decryption that ended since the lookup may have filled it.
	if e := r.entries[k]; e != nil && e.key != "" && e.matches(ref) && r.o.Now().Before(e.expires) {
		r.mu.Unlock()
		r.o.Metrics.resolution(ResolveHit)
		return e.key, nil
	}
	for _, f := range r.inflight[k] {
		if f.entry.matches(ref) {
			r.mu.Unlock()
			select {
			case <-f.done:
				return f.key, f.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	f := &flight{entry: payloadOf(ref), done: make(chan struct{})}
	r.inflight[k] = append(r.inflight[k], f)
	r.mu.Unlock()

	// The decryption is shared, so it does not end with the request that
	// started it; the KMS's own timeout bounds it.
	key, err := r.decrypt(context.WithoutCancel(ctx), ref)
	now := r.o.Now()
	result := ResolveDecrypted

	r.mu.Lock()
	r.land(k, f)
	old := r.entries[k]
	next := *f.entry
	next.version = ref.Version
	store := !f.forgotten && !r.buried(k, ref, now) && (old == nil || old.matches(ref) || ref.Version >= old.version)
	switch {
	case err == nil:
		next.key, next.expires, next.staleUntil = key, now.Add(r.o.TTL), now.Add(2*r.o.TTL)
	case callerGone(ctx, err):
		// The caller's own context ended (it cannot here, the decryption
		// runs without it, but a backend may report one): not the
		// credential's failure, so nothing is remembered.
		store, result = false, ResolveFailed
	case old != nil && old.matches(ref) && old.key != "" && now.Before(old.staleUntil):
		// The KMS failed, but the key is known: keep serving it for now.
		next = *old
		next.failedUntil, next.err = now.Add(r.o.NegativeTTL), err
		key, err, result = old.key, nil, ResolveStale
	default:
		next.failedUntil, next.err = now.Add(r.o.NegativeTTL), err
		result = ResolveFailed
	}
	if store {
		r.entries[k] = &next
		r.o.Metrics.cacheSize(r.size())
	}
	r.mu.Unlock()

	f.key, f.err = key, err
	close(f.done)
	r.o.Metrics.resolution(result)
	return key, err
}

// buried reports whether ref's payload was forgotten and its tombstone
// still stands, with r.mu held.
func (r *CredentialResolver) buried(k credKey, ref *CredentialRef, now time.Time) bool {
	for _, t := range r.tombstones[k] {
		if now.Before(t.staleUntil) && t.matches(ref) {
			return true
		}
	}
	return false
}

// bury records the tombstone of payload p of k until now plus two TTLs,
// the longest any plaintext of it could have been served, with r.mu held.
func (r *CredentialResolver) bury(k credKey, p *cacheEntry, now time.Time) {
	t := &cacheEntry{provider: p.provider, nonce: p.nonce, ct: p.ct, staleUntil: now.Add(2 * r.o.TTL)}
	for i, old := range r.tombstones[k] {
		if old.provider == t.provider && bytes.Equal(old.nonce, t.nonce) && bytes.Equal(old.ct, t.ct) {
			r.tombstones[k][i] = t
			return
		}
	}
	r.tombstones[k] = append(r.tombstones[k], t)
}

// land removes the finished flight f of k, with r.mu held.
func (r *CredentialResolver) land(k credKey, f *flight) {
	fs := r.inflight[k]
	if i := slices.Index(fs, f); i >= 0 {
		fs = slices.Delete(fs, i, i+1)
	}
	if len(fs) == 0 {
		delete(r.inflight, k)
	} else {
		r.inflight[k] = fs
	}
}

// payloadOf returns an entry naming ref's sealed payload, with copies of
// its nonce and ciphertext.
func payloadOf(ref *CredentialRef) *cacheEntry {
	e := &cacheEntry{provider: ref.Binding.Provider, version: ref.Version}
	if ref.Sealed != nil {
		e.nonce = bytes.Clone(ref.Sealed.Nonce)
		e.ct = bytes.Clone(ref.Sealed.Ciphertext)
	}
	return e
}

// callerGone reports whether err is ctx's own end.
func callerGone(ctx context.Context, err error) bool {
	return ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// decrypt opens ref's sealed key.
func (r *CredentialResolver) decrypt(ctx context.Context, ref *CredentialRef) (string, error) {
	if r.o.KMS == nil {
		return "", ErrNoKMS
	}
	if ref.Sealed == nil {
		return "", ErrFormat
	}
	pt, err := Open(ctx, r.o.KMS, ref.Sealed, ref.Binding)
	if err != nil {
		return "", err
	}
	key := string(pt)
	clear(pt)
	return key, nil
}

// Sweep drops the entries that can no longer be served: their plaintext
// is past its stale window, and their failure past its memory. Resolve
// calls it as lookups pass by (at most once a sweepEvery), and Run on a
// timer, so a quiet replica does not keep plaintext either.
func (r *CredentialResolver) Sweep() {
	now := r.o.Now()
	r.nextSweep.Store(now.Add(sweepEvery).UnixNano())
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, e := range r.entries {
		if !now.Before(e.staleUntil) && !now.Before(e.failedUntil) {
			delete(r.entries, k)
		}
	}
	for k, ts := range r.tombstones {
		ts = slices.DeleteFunc(ts, func(t *cacheEntry) bool { return !now.Before(t.staleUntil) })
		if len(ts) == 0 {
			delete(r.tombstones, k)
		} else {
			r.tombstones[k] = ts
		}
	}
	r.o.Metrics.cacheSize(r.size())
}

// Run sweeps every sweepEvery until ctx is done.
func (r *CredentialResolver) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Sweep()
		}
	}
}

// size is the number of decrypted keys held, with r.mu held.
func (r *CredentialResolver) size() int {
	n := 0
	for _, e := range r.entries {
		if e.key != "" {
			n++
		}
	}
	return n
}

// Forget drops what the resolver holds of the tenant's credential id,
// such as after it was deleted, and leaves a tombstone of each payload it
// knew (the cached one, those being decrypted): a decryption of one of
// them, in progress or started later by a request still on the previous
// directory, is served to its caller but not cached (P16 review A30).
func (r *CredentialResolver) Forget(tenant, id string) {
	k := credKey{tenant, id}
	now := r.o.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.entries[k]; e != nil {
		r.bury(k, e, now)
		delete(r.entries, k)
	}
	for _, f := range r.inflight[k] {
		f.forgotten = true
		r.bury(k, f.entry, now)
	}
	r.o.Metrics.cacheSize(r.size())
}

// ForgetRef forgets ref's payload only, as the sync does for a credential
// deleted or replaced: its cached plaintext and its decryptions in
// progress, with a tombstone, whether or not this replica knew it. A new
// payload under the same id, which a request on the new directory may
// have cached already, is unaffected.
func (r *CredentialResolver) ForgetRef(ref *CredentialRef) {
	k := credKey{ref.Binding.Tenant, ref.ID}
	now := r.o.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.entries[k]; e != nil && e.matches(ref) {
		delete(r.entries, k)
	}
	for _, f := range r.inflight[k] {
		if f.entry.matches(ref) {
			f.forgotten = true
		}
	}
	r.bury(k, payloadOf(ref), now)
	r.o.Metrics.cacheSize(r.size())
}

// Reset drops everything the resolver holds, as after the control plane's
// versions went back (a restore or a failover).
func (r *CredentialResolver) Reset() {
	r.mu.Lock()
	clear(r.entries)
	clear(r.tombstones)
	for _, fs := range r.inflight {
		for _, f := range fs {
			f.forgotten = true
		}
	}
	r.o.Metrics.cacheSize(0)
	r.mu.Unlock()
}

// KMS returns the resolver's KMS, or nil.
func (r *CredentialResolver) KMS() KMS { return r.o.KMS }
