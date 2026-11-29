package promptcache

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Defaults of CircuitOptions.
const (
	// DefaultCircuitFailures is how many consecutive failures, timeouts
	// included, open the circuit. Failures count across every request, so
	// at hundreds of requests a second a Redis whose p99 sits near
	// prompt_cache.lookup_timeout times out a few lookups in a row now
	// and then; ten in a row means it is down or hung, not slow, and
	// affinity should not switch off for a slow tail.
	DefaultCircuitFailures = 10
	// DefaultCircuitOpenFor is how long an open circuit skips the store:
	// short, since affinity is only an optimization and a probe costs one
	// lookup, so a Redis that comes back is used again within 2 s.
	DefaultCircuitOpenFor = 2 * time.Second
)

// ErrCircuitOpen is the error of a call a Circuit skips because its store
// failed.
var ErrCircuitOpen = errors.New("promptcache: affinity store marked unavailable after failures")

// CircuitOptions configures NewCircuit. Zero values take the defaults.
type CircuitOptions struct {
	// Failures is how many consecutive failures open the circuit
	// (DefaultCircuitFailures).
	Failures int
	// OpenFor is how long an open circuit skips the store
	// (DefaultCircuitOpenFor).
	OpenFor time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Circuit is a Store that stops calling a failing store for a while, so
// that while the state Redis is down or hung every chat request does not
// wait prompt_cache.lookup_timeout for it (DESIGN §14.7). It works like
// ratelimit.Circuit and budget.Circuit, but opens only after Failures
// consecutive failures (10 by default): affinity is an optimization, and
// a few timeouts under load should not turn it off.
//
// While open, every call fails at once with ErrCircuitOpen: the gateway
// counts a lookup as skipped and a record as dropped. After OpenFor, one
// call probes the store while the others still fail at once; if it
// succeeds the circuit closes, else it opens for another OpenFor. A call
// whose own context ends before the store answers counts as a failure
// only when the store did not answer within the context's deadline, not
// when the caller canceled it.
//
// It is safe for concurrent use.
type Circuit struct {
	store    Store
	failures int
	openFor  time.Duration
	now      func() time.Time

	mu        sync.Mutex
	failed    int       // consecutive failures
	openUntil time.Time // zero while closed
	probing   bool      // a probe is in flight
}

var _ Store = (*Circuit)(nil)

// NewCircuit wraps s in a Circuit.
func NewCircuit(s Store, o CircuitOptions) *Circuit {
	c := &Circuit{store: s, failures: o.Failures, openFor: o.OpenFor, now: o.Now}
	if c.failures <= 0 {
		c.failures = DefaultCircuitFailures
	}
	if c.openFor <= 0 {
		c.openFor = DefaultCircuitOpenFor
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// begin reports whether a call may go to the store, and whether it is the
// probe of an open circuit.
func (c *Circuit) begin() (ok, probe bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.openUntil.IsZero():
		return true, false
	case c.now().Before(c.openUntil) || c.probing:
		return false, false
	}
	c.probing = true
	return true, true
}

// end records a call's outcome.
func (c *Circuit) end(ctx context.Context, err error, probe bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if probe {
		c.probing = false
	}
	switch {
	case err == nil:
		c.failed, c.openUntil = 0, time.Time{}
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		// The caller went away: the store said nothing.
	default:
		c.failed++
		if probe || c.failed >= c.failures {
			c.openUntil = c.now().Add(c.openFor)
		}
	}
}

// call runs f through the circuit.
func (c *Circuit) call(ctx context.Context, f func() error) error {
	ok, probe := c.begin()
	if !ok {
		return ErrCircuitOpen
	}
	err := f()
	c.end(ctx, err, probe)
	return err
}

// Get implements Store.
func (c *Circuit) Get(ctx context.Context, keys []string) ([]Entry, error) {
	var out []Entry
	err := c.call(ctx, func() error {
		var err error
		out, err = c.store.Get(ctx, keys)
		return err
	})
	return out, err
}

// Set implements Store.
func (c *Circuit) Set(ctx context.Context, keys []string, entries []Entry, ttl time.Duration) error {
	return c.call(ctx, func() error { return c.store.Set(ctx, keys, entries, ttl) })
}

// Delete implements Store.
func (c *Circuit) Delete(ctx context.Context, keys []string) error {
	return c.call(ctx, func() error { return c.store.Delete(ctx, keys) })
}

// Open reports whether the circuit is open, for tests and diagnostics.
func (c *Circuit) Open() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.openUntil.IsZero()
}
