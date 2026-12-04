// Package health keeps the per-replica state the gateway routes by
// (DESIGN §14.4–14.6): for every deployment a circuit breaker, a 429
// cooldown, a retry budget and latency statistics, and for every provider
// the count of requests in flight against its max_concurrency.
//
// One Tracker serves a replica. Its state is keyed by deployment and
// provider ID, so a caller that builds a new routing snapshot (a config
// reload) and asks the same Tracker for its handles keeps the breaker,
// cooldown and latency state of every deployment that still exists. The
// handles are safe for concurrent use, and their per-request methods do
// not allocate, except to format the reason a deployment is skipped.
package health

import (
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"switchyard/internal/providers"
)

// State is a circuit breaker state. The values are those of the
// switchyard_circuit_state gauge.
type State int

// The breaker states.
const (
	// StateClosed lets every request through.
	StateClosed State = 0
	// StateHalfOpen lets a few probe requests through.
	StateHalfOpen State = 1
	// StateOpen lets nothing through until OpenFor has passed.
	StateOpen State = 2
)

// String returns closed, half_open or open.
func (s State) String() string {
	switch s {
	case StateHalfOpen:
		return "half_open"
	case StateOpen:
		return "open"
	default:
		return "closed"
	}
}

// BudgetWindow is the sliding window of the retry budget.
const BudgetWindow = 10 * time.Second

// minLatencySamples is how many measurements a deployment needs before
// its own statistics replace the catalog's latency hint.
const minLatencySamples = 20

// ewmaAlpha is the weight of each new latency sample.
const ewmaAlpha = 0.2

// windowBuckets is the resolution of the sliding windows: a window is
// windowBuckets buckets long, and keeps one bucket more (see window).
const windowBuckets = 10

// Config holds the breaker, cooldown and retry budget settings.
type Config struct {
	// ConsecutiveFailures opens the breaker after that many failures in a
	// row.
	ConsecutiveFailures int
	// FailureRatio and MinRequests open the breaker when at least
	// MinRequests requests within Window failed at FailureRatio or more.
	FailureRatio float64
	MinRequests  int
	Window       time.Duration
	// OpenFor is how long an open breaker rejects requests.
	OpenFor time.Duration
	// HalfOpenProbes is how many concurrent probes a half-open breaker
	// admits.
	HalfOpenProbes int
	// CooldownDefault is the cooldown after a 429 without Retry-After;
	// CooldownMax caps every cooldown.
	CooldownDefault, CooldownMax time.Duration
	// BudgetRatio and BudgetMin bound the retries to a deployment within
	// BudgetWindow: at most max(BudgetMin, BudgetRatio × requests).
	BudgetRatio float64
	BudgetMin   int
}

// Observer is told about the events that the gateway's metrics count. Its
// methods are called with internal locks held and must not call back into
// the Tracker.
type Observer interface {
	// Transition is called when one of a deployment's circuits, its
	// breaker or the operator key's (scope), changes state.
	Transition(deployment string, scope Scope, to State)
	// Cooldown is called when a deployment starts a rate-limit cooldown.
	Cooldown(deployment string)
	// Saturated is called when a request is turned away from a provider
	// at max_concurrency.
	Saturated(provider string)
	// BudgetExhausted is called when a retry is refused because the
	// deployment's retry budget is spent.
	BudgetExhausted(deployment string)
}

// Options configure a Tracker.
type Options struct {
	Config Config
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Observer, if set, receives the countable events.
	Observer Observer
}

// Tracker holds the health state of every deployment and provider.
type Tracker struct {
	now func() time.Time
	obs Observer

	cfg Config // immutable

	mu          sync.Mutex
	deployments map[string]*Deployment
	providers   map[string]*Provider
}

// New returns an empty Tracker.
func New(opts Options) *Tracker {
	t := &Tracker{
		now:         opts.Now,
		obs:         opts.Observer,
		deployments: make(map[string]*Deployment),
		providers:   make(map[string]*Provider),
	}
	t.cfg = opts.Config
	if t.now == nil {
		t.now = time.Now
	}
	if t.obs == nil {
		t.obs = nopObserver{}
	}
	return t
}

type nopObserver struct{}

func (nopObserver) Transition(string, Scope, State) {}
func (nopObserver) Cooldown(string)                 {}
func (nopObserver) Saturated(string)                {}
func (nopObserver) BudgetExhausted(string)          {}

// LatencyHint seeds a deployment's latency estimates until it has enough
// measurements. Zero values mean unknown.
type LatencyHint struct {
	TTFT         time.Duration
	TokensPerSec float64
}

// Deployment returns the handle of deployment id, served by provider,
// creating its state on first use. A later call with the same id returns
// the same handle, with the hint updated.
func (t *Tracker) Deployment(id, provider string, hint LatencyHint) *Deployment {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := t.deployments[id]
	if d == nil {
		d = t.newDeployment(id, provider)
		t.deployments[id] = d
	}
	d.set(provider, hint)
	return d
}

// newDeployment returns a new, unregistered deployment handle.
func (t *Tracker) newDeployment(id, provider string) *Deployment {
	d := &Deployment{
		id: id, provider: provider, t: t,
		window: newWindow(t.config().Window),
		budget: newWindow(BudgetWindow),
		hedges: newWindow(BudgetWindow),
	}
	d.breaker.closed.Store(true)
	d.opKey.scope = ScopeOperatorKey
	d.opKey.closed.Store(true)
	return d
}

// set updates the deployment's provider and latency hint.
func (d *Deployment) set(provider string, hint LatencyHint) {
	d.mu.Lock()
	d.provider = provider
	d.hint = hint
	d.mu.Unlock()
}

// Provider returns the handle of provider id, creating it on first use,
// and sets its concurrency limit; 0 means unlimited.
func (t *Tracker) Provider(id string, maxConcurrency int) *Provider {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.providers[id]
	if p == nil {
		p = &Provider{id: id, t: t}
		t.providers[id] = p
	}
	p.max.Store(int64(maxConcurrency))
	return p
}

// Detached returns a new deployment handle that the Tracker does not
// register: it shares the Tracker's settings, clock and observer, but
// Deployment, Snapshot and the metrics' health collector never see it,
// and its state is gone once its owner drops it. Tenant endpoints'
// deployments (DESIGN §17.3) use such handles, so that deleting an
// endpoint forgets its health. id is what the observer is told, so it
// must not be a tenant-chosen string.
func (t *Tracker) Detached(id, provider string, hint LatencyHint) *Deployment {
	d := t.newDeployment(id, provider)
	d.set(provider, hint)
	return d
}

// DetachedProvider returns a new concurrency handle that the Tracker
// does not register, with the limit maxConcurrency (0 for unlimited); id
// is what the observer is told when it turns a request away.
func (t *Tracker) DetachedProvider(id string, maxConcurrency int) *Provider {
	p := &Provider{id: id, t: t}
	p.max.Store(int64(maxConcurrency))
	return p
}

// Registry hands out deployment and provider handles. *Tracker registers
// them, and applies their settings, at once; *Batch defers both to Apply.
type Registry interface {
	Deployment(id, provider string, hint LatencyHint) *Deployment
	Provider(id string, maxConcurrency int) *Provider
}

// Batch collects handle registrations and setting changes, for a
// configuration that may never be put in force (a reload is staged, then
// checked, then committed), and applies them with Apply. Until then the
// Tracker and every handle it holds are unchanged: the handle of an ID the
// Tracker does not know is created unregistered, and the settings given
// for a known one are recorded, not set. A Batch is used by one goroutine.
// Batches whose lifetimes overlap must not register the same new IDs.
type Batch struct {
	t     *Tracker
	deps  map[string]depSettings
	provs map[string]provSettings
}

type depSettings struct {
	d        *Deployment
	provider string
	hint     LatencyHint
}

type provSettings struct {
	p   *Provider
	max int
}

// Batch returns an empty Batch over t.
func (t *Tracker) Batch() *Batch {
	return &Batch{t: t, deps: make(map[string]depSettings), provs: make(map[string]provSettings)}
}

// Deployment returns the handle of deployment id: the Tracker's, or a new
// one that Apply registers. Apply sets its provider and hint.
func (b *Batch) Deployment(id, provider string, hint LatencyHint) *Deployment {
	s, ok := b.deps[id]
	if !ok {
		b.t.mu.Lock()
		s.d = b.t.deployments[id]
		b.t.mu.Unlock()
		if s.d == nil {
			s.d = b.t.newDeployment(id, provider)
		}
	}
	s.provider, s.hint = provider, hint
	b.deps[id] = s
	return s.d
}

// Provider returns the handle of provider id: the Tracker's, or a new one
// that Apply registers. Apply sets its concurrency limit.
func (b *Batch) Provider(id string, maxConcurrency int) *Provider {
	s, ok := b.provs[id]
	if !ok {
		b.t.mu.Lock()
		s.p = b.t.providers[id]
		b.t.mu.Unlock()
		if s.p == nil {
			s.p = &Provider{id: id, t: b.t}
		}
	}
	s.max = maxConcurrency
	b.provs[id] = s
	return s.p
}

// Apply registers the batch's new handles with the Tracker and applies
// every setting the batch recorded, the last one given for each ID.
func (b *Batch) Apply() {
	t := b.t
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, s := range b.provs {
		if t.providers[id] == nil {
			t.providers[id] = s.p
		}
		s.p.max.Store(int64(s.max))
	}
	for id, s := range b.deps {
		if t.deployments[id] == nil {
			t.deployments[id] = s.d
		}
		s.d.set(s.provider, s.hint)
	}
}

// Provider is the concurrency state of one provider on this replica.
type Provider struct {
	id       string
	t        *Tracker
	max      atomic.Int64
	inFlight atomic.Int64
	// onIdle, when set, runs once, when a Release brings the count to 0
	// (see OnIdle).
	onIdle atomic.Pointer[func()]
	// overReleased counts Releases with nothing in flight (see Release);
	// warned is set once one was logged.
	overReleased atomic.Int64
	warned       atomic.Bool
}

// OnIdle arms f to run once, when a Release brings the handle's count to
// 0, or at once when it is 0 already. Its owner uses it to drop a retired
// handle only after its last attempt ended; DisarmIdle cancels it when
// the handle is taken into use again.
func (p *Provider) OnIdle(f func()) {
	fp := &f
	p.onIdle.Store(fp)
	if p.inFlight.Load() == 0 && p.onIdle.CompareAndSwap(fp, nil) {
		f()
	}
}

// DisarmIdle cancels a pending OnIdle callback.
func (p *Provider) DisarmIdle() {
	if p.onIdle.Load() != nil {
		p.onIdle.Store(nil)
	}
}

// OverReleased returns how many Releases found nothing in flight.
func (p *Provider) OverReleased() int64 { return p.overReleased.Load() }

// Max returns the concurrency limit, 0 for unlimited.
func (p *Provider) Max() int { return int(p.max.Load()) }

// InFlight returns the number of requests in flight.
func (p *Provider) InFlight() int64 { return p.inFlight.Load() }

// IsSaturated reports whether the provider is at its concurrency limit. It
// has no side effects, so that routing decisions and explanations can
// read it freely; only Acquire counts a request turned away.
func (p *Provider) IsSaturated() bool {
	m := p.max.Load()
	return m > 0 && p.inFlight.Load() >= m
}

// Acquire takes a concurrency slot. It never waits: it returns false at
// once, counting the request turned away, when the provider is saturated.
// Every successful Acquire must be matched by a Release.
func (p *Provider) Acquire() bool {
	for {
		n := p.inFlight.Load()
		if m := p.max.Load(); m > 0 && n >= m {
			p.t.obs.Saturated(p.id)
			return false
		}
		if p.inFlight.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// SetMax sets the concurrency limit; 0 means unlimited. Slots already
// taken stay taken.
func (p *Provider) SetMax(n int) { p.max.Store(int64(max(n, 0))) }

// Release returns a slot taken by Acquire. A Release with nothing in
// flight, a bug of its caller, never takes the count below zero (which
// would lift the limit): it is ignored, counted (OverReleased) and logged
// at WARN, once per handle.
func (p *Provider) Release() {
	for {
		n := p.inFlight.Load()
		if n <= 0 {
			p.overReleased.Add(1)
			if p.warned.CompareAndSwap(false, true) {
				slog.Warn("health: a concurrency slot was released with none in flight; ignored", "handle", p.id)
			}
			return
		}
		if p.inFlight.CompareAndSwap(n, n-1) {
			if n == 1 {
				if f := p.onIdle.Swap(nil); f != nil {
					(*f)()
				}
			}
			return
		}
	}
}

// Scope says which of a deployment's two circuits a transition is of.
type Scope int

// The circuits of a deployment.
const (
	// ScopeDeployment is the deployment's breaker. Failures of the
	// deployment itself (5xx, timeouts, connection failures) move it,
	// whichever key the attempt used, and it keeps every key out.
	ScopeDeployment Scope = iota
	// ScopeOperatorKey is the circuit of the operator's key on the
	// deployment. Only the operator key's refusals (401, 402, 403) open
	// it, and it keeps only attempts with the operator's key out: a
	// tenant's own key (bring your own key) ignores it.
	ScopeOperatorKey
)

// String returns deployment or operator_key, the scope label of the
// circuit metrics.
func (s Scope) String() string {
	if s == ScopeOperatorKey {
		return "operator_key"
	}
	return "deployment"
}

// circuit is a circuit breaker's state: closed, open for OpenFor after
// ConsecutiveFailures failures in a row, then half-open, admitting
// HalfOpenProbes probes, until a probe succeeds (closed) or fails (open
// again). The deployment's breaker adds a failure-ratio trigger over its
// window; the operator key's circuit has only the run of refusals. Its
// fields are guarded by the deployment's mu, except closed.
type circuit struct {
	scope       Scope
	state       State
	consecutive int
	openUntil   time.Time
	probes      int
	// episode counts the half-open episodes, so that a probe admitted in
	// an earlier one cannot move the circuit or free a probe slot of the
	// current one.
	episode uint64
	// closed mirrors state == StateClosed, for the lock-free Skip.
	closed atomic.Bool
}

// advance moves an open circuit whose time is up to half-open.
func (c *circuit) advance(d *Deployment, now time.Time) {
	if c.state == StateOpen && !now.Before(c.openUntil) {
		c.setState(d, StateHalfOpen)
	}
}

// setState changes the circuit's state and tells the Observer.
func (c *circuit) setState(d *Deployment, s State) {
	if c.state == s {
		return
	}
	c.state = s
	c.probes = 0
	if s == StateHalfOpen {
		c.episode++
	}
	c.closed.Store(s == StateClosed)
	d.t.obs.Transition(d.id, c.scope, s)
}

// open opens the circuit for OpenFor.
func (c *circuit) open(d *Deployment, now time.Time, cfg Config) {
	c.openUntil = now.Add(cfg.OpenFor)
	c.consecutive = 0
	c.setState(d, StateOpen)
}

// full reports whether a half-open circuit has its probes in flight.
func (c *circuit) full(cfg Config) bool {
	return c.state == StateHalfOpen && c.probes >= cfg.HalfOpenProbes
}

// admit takes a probe slot of a half-open circuit: it returns whether the
// attempt is a probe, and of which episode.
func (c *circuit) admit() (bool, uint64) {
	if c.state != StateHalfOpen {
		return false, 0
	}
	c.probes++
	return true, c.episode
}

// isProbe reports whether an attempt admitted as a probe of episode is a
// probe of the circuit's current half-open episode.
func (c *circuit) isProbe(probe bool, episode uint64) bool {
	return probe && c.state == StateHalfOpen && episode == c.episode
}

// release frees the probe slot of a current probe that ended without
// moving the circuit.
func (c *circuit) release(probe bool) {
	if probe && c.probes > 0 {
		c.probes--
	}
}

// snapshot returns the circuit's state for /admin/v1/providers.
func (c *circuit) snapshot() BreakerSnapshot {
	s := BreakerSnapshot{State: c.state.String(), ConsecutiveFailures: c.consecutive, ProbesInFlight: c.probes}
	if c.state == StateOpen {
		t := c.openUntil
		s.NextTransition = &t
	}
	return s
}

// Deployment is the health state of one deployment on this replica.
type Deployment struct {
	id string
	t  *Tracker

	// cooldownNanos mirrors cooldown, for the lock-free Skip.
	cooldownNanos atomic.Int64

	mu       sync.Mutex
	provider string
	hint     LatencyHint
	// breaker is the deployment's circuit breaker.
	breaker circuit
	window  window // breaker: requests and failures
	// opKey is the operator key's circuit (P16 review B2, B23): a refused
	// key is the key's problem, not the deployment's, so refusals do not
	// count toward the breaker; ConsecutiveFailures of them in a row open
	// this circuit instead, which keeps the operator's key out, and a
	// tenant's own key ignores it, as it ignores the rate-limit cooldown,
	// which only the operator key's 429s start.
	opKey    circuit
	cooldown time.Time
	budget   window // retry budget: requests and retries
	hedges   window // hedge budget: hedges started from the deployment
	ttft     ewma
	tps      ewma
	// streamTTFT and responseTTFT keep the recent times to first token of
	// streams and of non-streaming answers, for their p95 (the hedge
	// delay).
	streamTTFT, responseTTFT sketch
}

// advance moves open circuits whose time is up to half-open. The caller
// holds d.mu.
func (d *Deployment) advance(now time.Time) {
	d.breaker.advance(d, now)
	d.opKey.advance(d, now)
}

// Skip reports why a new request should not be planned on the deployment
// ("circuit open", "rate-limit cooldown 4s", ...), or "" if it may be.
// It reserves nothing; Admit does. It is SkipFor(false): an attempt with
// the operator's key.
func (d *Deployment) Skip() string { return d.SkipFor(false) }

// SkipFor is Skip for an attempt with the operator's key (tenantKey
// false), which the operator key's circuit and rate-limit cooldown keep
// out, or with a tenant's own key (bring your own key), which only the
// breaker keeps out: key-scoped outcomes belong to the key that got them.
func (d *Deployment) SkipFor(tenantKey bool) string {
	now := d.t.now()
	if d.breaker.closed.Load() && (tenantKey || d.opKey.closed.Load() && now.UnixNano() >= d.cooldownNanos.Load()) {
		return ""
	}
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	return d.skipLocked(now, cfg, false, tenantKey)
}

func (d *Deployment) skipLocked(now time.Time, cfg Config, retry, tenantKey bool) string {
	switch {
	case d.breaker.state == StateOpen:
		return "circuit open"
	case d.breaker.full(cfg):
		return "circuit half-open, probes in flight"
	case tenantKey:
		return ""
	case d.opKey.state == StateOpen:
		return "operator key rejected " + roundUp(d.opKey.openUntil.Sub(now))
	case d.opKey.full(cfg):
		return "operator key rejected, probes in flight"
	case !retry && now.Before(d.cooldown):
		return "rate-limit cooldown " + roundUp(d.cooldown.Sub(now))
	}
	return ""
}

// roundUp formats d rounded up to a whole second, or to a millisecond
// below one second.
func roundUp(d time.Duration) string {
	if d < time.Second {
		return (d + time.Millisecond - 1).Truncate(time.Millisecond).String()
	}
	return (d + time.Second - 1).Truncate(time.Second).String()
}

// Admission is an attempt that Admit let through, to be ended with Done.
// The zero value is an ordinary attempt with the operator's key, not a
// probe.
type Admission struct {
	probe   bool
	episode uint64 // the breaker's half-open episode of a probe
	// keyProbe and keyEpisode are the same for the operator key's circuit.
	keyProbe   bool
	keyEpisode uint64
	tenantKey  bool
}

// Probe reports whether the attempt is a half-open probe of the breaker.
func (a Admission) Probe() bool { return a.probe }

// Admit reserves an attempt on the deployment: it returns the admission,
// or why the attempt may not be made. A retry of the same request ignores
// the rate-limit cooldown, whose Retry-After it has waited out. A
// request's first attempt (not a retry) counts the request for the retry
// budget. Every admitted attempt must be ended with Done.
func (d *Deployment) Admit(retry bool) (Admission, string) { return d.AdmitFor(retry, false) }

// AdmitFor is Admit for an attempt with the operator's key (tenantKey
// false) or a tenant's own key, which ignores the operator key's circuit
// and cooldown (see SkipFor). An attempt with the operator's key while
// its circuit is half-open is one of that circuit's probes.
func (d *Deployment) AdmitFor(retry, tenantKey bool) (Admission, string) {
	now := d.t.now()
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	if r := d.skipLocked(now, cfg, retry, tenantKey); r != "" {
		return Admission{}, r
	}
	if !retry {
		d.budget.add(now, 1, 0)
	}
	a := Admission{tenantKey: tenantKey}
	a.probe, a.episode = d.breaker.admit()
	if !tenantKey {
		a.keyProbe, a.keyEpisode = d.opKey.admit()
	}
	return a, ""
}

// Result is the outcome of an attempt.
type Result struct {
	// Kind is "" for success, else the failure's kind.
	Kind providers.Kind
	// RetryAfter is the upstream's Retry-After of a 429, if any.
	RetryAfter time.Duration
	// TTFT and TokensPerSec measure a successful attempt; zero values are
	// unknown and not recorded. Stream says whether TTFT is a stream's
	// first event or a non-streaming answer's headers.
	TTFT         time.Duration
	TokensPerSec float64
	Stream       bool
	// TenantKey is set for an attempt made with a tenant's own key (bring
	// your own key): its success says nothing of the operator's key, and
	// its key-scoped failures (auth, rate limits), which the gateway
	// records against the tenant's credential, are not the deployment's.
	// An attempt admitted with AdmitFor(_, true) is one already.
	TenantKey bool
}

// Done records the result of an admitted attempt. It is called once per
// admission.
//
// Only the kinds that count toward the breaker are failures for it, and
// only probes of the current half-open episode move a half-open breaker:
// a success closes it, a failure opens it again. A probe admitted before
// the breaker last re-opened is an ordinary attempt. A rate-limited
// failure of the operator's key starts a cooldown of min(Retry-After, or
// CooldownDefault without one, CooldownMax). A refusal of the operator's
// key counts toward the operator key's circuit, which moves the same way
// (see operatorKey). A success adds its latency measurements.
func (d *Deployment) Done(a Admission, r Result) {
	now := d.t.now()
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	tenantKey := a.tenantKey || r.TenantKey
	d.operatorKey(now, cfg, r.Kind, tenantKey, d.opKey.isProbe(a.keyProbe, a.keyEpisode))
	halfOpenProbe := d.breaker.isProbe(a.probe, a.episode)
	kind := r.Kind
	switch {
	case kind == "":
		d.recordLatency(r.TTFT, r.TokensPerSec, r.Stream)
		d.window.add(now, 1, 0)
		d.breaker.consecutive = 0
		if halfOpenProbe {
			d.window.reset()
			d.breaker.setState(d, StateClosed)
			return
		}
	case kind == providers.KindAuth:
		// The key's, not the deployment's (see operatorKey).
	case kind == providers.KindRateLimited && tenantKey:
		// The tenant's own key's limit: not the deployment's.
	case kind.CountsTowardBreaker():
		d.window.add(now, 1, 1)
		d.breaker.consecutive++
		if halfOpenProbe || (d.breaker.state == StateClosed && d.tripped(now, cfg)) {
			d.open(now, cfg)
			return
		}
	case kind == providers.KindRateLimited:
		cool := r.RetryAfter
		if cool <= 0 {
			cool = cfg.CooldownDefault
		}
		cool = min(cool, cfg.CooldownMax)
		if until := now.Add(cool); until.After(d.cooldown) {
			d.cooldown = until
			d.cooldownNanos.Store(until.UnixNano())
		}
		d.t.obs.Cooldown(d.id)
	}
	d.breaker.release(halfOpenProbe)
}

// operatorKey records an attempt's outcome kind in the operator key's
// circuit (P16 review B23): nothing for an attempt with a tenant's key.
// While the circuit is closed, a refusal adds to the run of refusals,
// which opens it at ConsecutiveFailures, and a success ends the run. Once
// it is open, only a probe of the current half-open episode moves it: a
// success closes it, a refusal opens it again. So an attempt admitted
// before the key was refused, which ends afterwards, cannot close it
// (B22). Any other outcome of a probe frees its slot. The caller holds
// d.mu.
func (d *Deployment) operatorKey(now time.Time, cfg Config, kind providers.Kind, tenantKey, probe bool) {
	c := &d.opKey
	switch {
	case tenantKey:
	case kind == "" && probe:
		c.setState(d, StateClosed)
		return
	case kind == "" && c.state == StateClosed:
		c.consecutive = 0
	case kind == providers.KindAuth && probe:
		c.open(d, now, cfg)
		return
	case kind == providers.KindAuth && c.state == StateClosed:
		c.consecutive++
		if c.consecutive >= max(cfg.ConsecutiveFailures, 1) {
			c.open(d, now, cfg)
			return
		}
	}
	c.release(probe)
}

// tripped reports whether the closed breaker's counts call for opening it.
// The caller holds d.mu.
func (d *Deployment) tripped(now time.Time, cfg Config) bool {
	if d.breaker.consecutive >= cfg.ConsecutiveFailures {
		return true
	}
	reqs, fails := d.window.sum(now)
	return reqs >= float64(cfg.MinRequests) && fails >= cfg.FailureRatio*reqs
}

// open opens the breaker for OpenFor. The caller holds d.mu.
func (d *Deployment) open(now time.Time, cfg Config) {
	d.window.reset()
	d.breaker.open(d, now, cfg)
}

// State returns the breaker state.
func (d *Deployment) State() State {
	now := d.t.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	return d.breaker.state
}

// OperatorKeyState returns the state of the operator key's circuit.
func (d *Deployment) OperatorKeyState() State {
	now := d.t.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	return d.opKey.state
}

// startRequest counts a request for the retry budget, as Admit does for
// a first attempt.
func (d *Deployment) startRequest() {
	now := d.t.now()
	d.mu.Lock()
	d.budget.add(now, 1, 0)
	d.mu.Unlock()
}

// CanRetry reports whether the deployment's retry budget has room for one
// more retry, without taking it; TryRetry takes it. It returns false,
// counting the refusal, when the budget is spent. A caller checks it
// before waiting for a retry, so that it does not wait for one it may not
// make, and takes the retry only once the wait is over.
func (d *Deployment) CanRetry() bool {
	return d.retry(false)
}

// TryRetry takes one retry from the deployment's budget. It returns false,
// counting the refusal, when the budget is spent: the retries in the last
// BudgetWindow already reach max(BudgetMin, BudgetRatio × requests).
func (d *Deployment) TryRetry() bool {
	return d.retry(true)
}

func (d *Deployment) retry(take bool) bool {
	now := d.t.now()
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	reqs, retries := d.budget.sum(now)
	if retries+1 > budgetAllowed(cfg, reqs) {
		d.t.obs.BudgetExhausted(d.id)
		return false
	}
	if take {
		d.budget.add(now, 0, 1)
	}
	return true
}

// budgetAllowed is the retries a window with reqs requests allows.
func budgetAllowed(cfg Config, reqs float64) float64 {
	return math.Max(float64(cfg.BudgetMin), cfg.BudgetRatio*reqs)
}

// Commit ends admission a at the attempt's commit point, once the upstream
// has answered (a stream's first event, or a whole non-streaming
// response), instead of Done. A half-open probe of the current episode
// closes the breaker and frees its slot at once, as a successful Done
// would; any other attempt only adds its time to first token, a stream's
// (stream) or a non-streaming answer's. The attempt's outcome is recorded
// later with Finish, once it is known.
func (d *Deployment) Commit(a Admission, ttft time.Duration, stream bool) {
	now := d.t.now()
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	d.recordLatency(ttft, 0, stream)
	// The upstream accepted the key: a success for the operator key's
	// circuit (P16 review B26), whatever the stream does next.
	d.operatorKey(now, cfg, "", a.tenantKey, d.opKey.isProbe(a.keyProbe, a.keyEpisode))
	if d.breaker.isProbe(a.probe, a.episode) {
		d.breaker.consecutive = 0
		d.window.reset()
		d.breaker.setState(d, StateClosed)
	}
}

// Finish records the outcome of an attempt that Commit ended. A success
// counts a request in the breaker window, resets the runs of consecutive
// failures (the breaker's, and the operator key's refusals for an attempt
// with the operator's key) and adds its speed (r.TokensPerSec; its TTFT
// was recorded by Commit). A failure of a kind that counts toward the
// breaker (an upstream that stalled, dropped the connection or sent an
// error mid-stream) is an ordinary failure for it: a closed breaker that
// crosses its thresholds opens. A refusal of the operator's key counts
// toward its circuit. Any other kind (the client going away, the
// request's own total timeout, which the caller reports as neutral)
// records nothing.
func (d *Deployment) Finish(r Result) {
	now := d.t.now()
	cfg := d.t.config()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	d.operatorKey(now, cfg, r.Kind, r.TenantKey, false)
	switch {
	case r.Kind == "":
		d.recordLatency(0, r.TokensPerSec, r.Stream)
		d.window.add(now, 1, 0)
		d.breaker.consecutive = 0
	case r.Kind == providers.KindAuth:
	case r.Kind.CountsTowardBreaker():
		d.window.add(now, 1, 1)
		d.breaker.consecutive++
		if d.breaker.state == StateClosed && d.tripped(now, cfg) {
			d.open(now, cfg)
		}
	}
}

// recordLatency adds the measurements of a successful attempt, a stream
// or not. The caller holds d.mu.
func (d *Deployment) recordLatency(ttft time.Duration, tokensPerSec float64, stream bool) {
	if ttft > 0 {
		d.ttft.add(float64(ttft))
		if stream {
			d.streamTTFT.add(int64(ttft))
		} else {
			d.responseTTFT.add(int64(ttft))
		}
	}
	if tokensPerSec > 0 && !math.IsInf(tokensPerSec, 0) {
		d.tps.add(tokensPerSec)
	}
}

// EstimatedTTFT returns the time-to-first-token estimate: the catalog hint
// until the deployment has 20 measurements, then their EWMA. It is 0 when
// unknown.
func (d *Deployment) EstimatedTTFT() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return time.Duration(d.ttft.estimate(float64(d.hint.TTFT)))
}

// EstimatedTokensPerSec returns the output-speed estimate, as
// EstimatedTTFT does.
func (d *Deployment) EstimatedTokensPerSec() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tps.estimate(d.hint.TokensPerSec)
}

// config returns the current settings.
func (t *Tracker) config() Config { return t.cfg }

// ewma is an exponentially weighted moving average with a sample count.
type ewma struct {
	value float64
	n     int64
}

func (e *ewma) add(v float64) {
	if e.n == 0 {
		e.value = v
	} else {
		e.value += ewmaAlpha * (v - e.value)
	}
	e.n++
}

// estimate returns the average once there are enough samples, else hint
// when it is known, else the average of what there is.
func (e *ewma) estimate(hint float64) float64 {
	if e.n >= minLatencySamples || hint <= 0 {
		return e.value
	}
	return hint
}

// windowSlots is how many buckets a window keeps: windowBuckets, and the
// one that is sliding out.
const windowSlots = windowBuckets + 1

// window counts two quantities over a sliding window of windowBuckets
// buckets. The bucket that is sliding out of the window is kept too, and
// counted pro rata for the part of it still within the window, so the
// window covers its whole length at every moment. Without it, a window
// of ten 1s buckets would cover only 9 to 10 seconds.
type window struct {
	bucket time.Duration
	counts [windowSlots][2]int64
	epochs [windowSlots]int64 // the bucket number each slot holds
}

func newWindow(d time.Duration) window {
	b := d / windowBuckets
	if b <= 0 {
		b = time.Millisecond
	}
	return window{bucket: b}
}

func (w *window) epoch(now time.Time) int64 { return now.UnixNano() / int64(w.bucket) }

func (w *window) add(now time.Time, a, b int64) {
	e := w.epoch(now)
	i := e % windowSlots
	if i < 0 {
		i += windowSlots
	}
	if w.epochs[i] != e {
		w.epochs[i] = e
		w.counts[i] = [2]int64{}
	}
	w.counts[i][0] += a
	w.counts[i][1] += b
}

// sum returns the totals within the window that ends now: the
// windowBuckets newest buckets (the current one included) in full, and
// the bucket sliding out weighted by the share of it still within the
// window, which is what the current bucket has yet to cover.
func (w *window) sum(now time.Time) (a, b float64) {
	n := now.UnixNano()
	e := n / int64(w.bucket)
	// The share of the oldest bucket still within the window.
	rest := 1 - float64(n-e*int64(w.bucket))/float64(w.bucket)
	for i := range w.counts {
		switch age := e - w.epochs[i]; {
		case age >= 0 && age < windowBuckets:
			a += float64(w.counts[i][0])
			b += float64(w.counts[i][1])
		case age == windowBuckets:
			a += rest * float64(w.counts[i][0])
			b += rest * float64(w.counts[i][1])
		}
	}
	return a, b
}

func (w *window) reset() {
	w.counts = [windowSlots][2]int64{}
	w.epochs = [windowSlots]int64{}
}

// Snapshot is the state of every provider and deployment, for
// /admin/v1/providers. It holds no secrets.
type Snapshot struct {
	Providers []ProviderSnapshot `json:"providers"`
}

// ProviderSnapshot is one provider and its deployments.
type ProviderSnapshot struct {
	ID             string               `json:"id"`
	InFlight       int64                `json:"in_flight"`
	MaxConcurrency int                  `json:"max_concurrency"`
	Deployments    []DeploymentSnapshot `json:"deployments"`
}

// DeploymentSnapshot is one deployment's state.
type DeploymentSnapshot struct {
	ID      string          `json:"id"`
	Breaker BreakerSnapshot `json:"breaker"`
	// CooldownUntil is when the rate-limit cooldown of the operator's key
	// ends, or nil.
	CooldownUntil *time.Time `json:"cooldown_until"`
	// OperatorKey is the operator key's circuit: open after the
	// operator's key was refused (401, 402, 403) ConsecutiveFailures
	// times in a row, when only attempts with a tenant's own key are
	// made; its consecutive_failures counts the refusals.
	OperatorKey BreakerSnapshot `json:"operator_key"`
	// Recent counts the requests and breaker failures within the breaker
	// window.
	Recent      RecentSnapshot  `json:"recent"`
	RetryBudget BudgetSnapshot  `json:"retry_budget"`
	Hedges      HedgeSnapshot   `json:"hedges"`
	Latency     LatencySnapshot `json:"latency"`
}

// BreakerSnapshot is a circuit's state.
type BreakerSnapshot struct {
	State string `json:"state"`
	// NextTransition is when an open breaker goes half-open, or nil.
	NextTransition      *time.Time `json:"next_transition"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	ProbesInFlight      int        `json:"probes_in_flight"`
}

// RecentSnapshot counts what the breaker window holds.
type RecentSnapshot struct {
	WindowSeconds float64 `json:"window_seconds"`
	Requests      int64   `json:"requests"`
	Failures      int64   `json:"failures"`
}

// BudgetSnapshot is the retry budget over BudgetWindow.
type BudgetSnapshot struct {
	WindowSeconds float64 `json:"window_seconds"`
	Requests      int64   `json:"requests"`
	Used          int64   `json:"used"`
	Allowed       int64   `json:"allowed"`
}

// LatencySnapshot holds the latency statistics. TTFTMs and TokensPerSec
// are the current estimates (the hint until there are 20 samples); the
// EWMA fields are the measurements alone. The p95 fields are the p95 time
// to first token over the last 256 streams and non-streaming answers, the
// delay of hedging.delay auto, once there are 20 of them; 0 before.
type LatencySnapshot struct {
	TTFTMs            float64 `json:"ttft_ms"`
	TTFTEWMAMs        float64 `json:"ttft_ewma_ms"`
	TTFTSamples       int64   `json:"ttft_samples"`
	TokensPerSec      float64 `json:"tokens_per_sec"`
	TokensPerSecEWMA  float64 `json:"tokens_per_sec_ewma"`
	TPSSamples        int64   `json:"tokens_per_sec_samples"`
	StreamTTFTP95Ms   float64 `json:"stream_ttft_p95_ms"`
	ResponseTTFTP95Ms float64 `json:"response_ttft_p95_ms"`
}

// Snapshot returns the state of every provider and deployment, sorted by
// ID. Deployments are listed under their provider.
func (t *Tracker) Snapshot() Snapshot {
	now := t.now()
	cfg := t.config()
	t.mu.Lock()
	provs := make([]*Provider, 0, len(t.providers))
	for _, p := range t.providers {
		provs = append(provs, p)
	}
	deps := make([]*Deployment, 0, len(t.deployments))
	for _, d := range t.deployments {
		deps = append(deps, d)
	}
	t.mu.Unlock()

	byProvider := make(map[string][]DeploymentSnapshot)
	for _, d := range deps {
		provider, ds := d.snapshot(now, cfg)
		byProvider[provider] = append(byProvider[provider], ds)
	}
	out := Snapshot{Providers: make([]ProviderSnapshot, 0, len(provs))}
	add := func(ps ProviderSnapshot) {
		ds := byProvider[ps.ID]
		delete(byProvider, ps.ID)
		slices.SortFunc(ds, func(a, b DeploymentSnapshot) int { return strings.Compare(a.ID, b.ID) })
		if ds == nil {
			ds = []DeploymentSnapshot{}
		}
		ps.Deployments = ds
		out.Providers = append(out.Providers, ps)
	}
	for _, p := range provs {
		add(ProviderSnapshot{ID: p.id, InFlight: p.InFlight(), MaxConcurrency: p.Max()})
	}
	// Deployments of a provider without a handle of its own.
	for id := range byProvider {
		add(ProviderSnapshot{ID: id})
	}
	slices.SortFunc(out.Providers, func(a, b ProviderSnapshot) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// round rounds a pro-rated window count to the nearest whole one.
func round(x float64) int64 { return int64(math.Round(x)) }

func (d *Deployment) snapshot(now time.Time, cfg Config) (string, DeploymentSnapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advance(now)
	reqs, fails := d.window.sum(now)
	breqs, retries := d.budget.sum(now)
	hedges, _ := d.hedges.sum(now)
	s := DeploymentSnapshot{
		ID:          d.id,
		Breaker:     d.breaker.snapshot(),
		OperatorKey: d.opKey.snapshot(),
		Recent:      RecentSnapshot{WindowSeconds: cfg.Window.Seconds(), Requests: round(reqs), Failures: round(fails)},
		RetryBudget: BudgetSnapshot{
			WindowSeconds: BudgetWindow.Seconds(), Requests: round(breqs), Used: round(retries),
			Allowed: int64(budgetAllowed(cfg, breqs)),
		},
		Latency: LatencySnapshot{
			TTFTMs:           d.ttft.estimate(float64(d.hint.TTFT)) / float64(time.Millisecond),
			TTFTEWMAMs:       d.ttft.value / float64(time.Millisecond),
			TTFTSamples:      d.ttft.n,
			TokensPerSec:     d.tps.estimate(d.hint.TokensPerSec),
			TokensPerSecEWMA: d.tps.value,
			TPSSamples:       d.tps.n,
		},
		Hedges: HedgeSnapshot{WindowSeconds: BudgetWindow.Seconds(), Started: round(hedges)},
	}
	if d.streamTTFT.n >= minLatencySamples {
		s.Latency.StreamTTFTP95Ms = float64(d.streamTTFT.quantile95()) / float64(time.Millisecond)
	}
	if d.responseTTFT.n >= minLatencySamples {
		s.Latency.ResponseTTFTP95Ms = float64(d.responseTTFT.quantile95()) / float64(time.Millisecond)
	}
	if now.Before(d.cooldown) {
		t := d.cooldown
		s.CooldownUntil = &t
	}
	return d.provider, s
}
