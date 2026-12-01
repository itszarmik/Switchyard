package health

import (
	"math"
	"slices"
	"time"

	"switchyard/internal/providers"
)

// Hedging support (DESIGN §14.9): a per-deployment sketch of recent times
// to first token, whose p95 is the hedge delay of policies with
// hedging.delay auto, and the hedge budget, which caps the hedges started
// from a deployment as the retry budget caps its retries.

// sketchSize is how many observations a latency sketch keeps: the last
// 256, about the resolution a p95 needs (the 13th slowest).
const sketchSize = 256

// sketchRefresh is how many new observations make a full sketch compute
// its p95 again; until it is full, every new one does. A p95 that lags by
// fewer than 16 of 256 observations is as good a delay, and reading it
// stays cheap under load.
const sketchRefresh = 16

// sketch is a ring buffer of the last sketchSize observations, in
// nanoseconds, with a cached p95. Adding is a store; reading sorts a copy
// on the stack at most once per sketchRefresh additions. Neither
// allocates. The caller holds the deployment's lock.
type sketch struct {
	ring [sketchSize]int64
	// n counts the observations ever added; p95 was computed when n was
	// at.
	n, at int64
	p95   int64
}

// add records one observation.
func (s *sketch) add(v int64) {
	s.ring[s.n%sketchSize] = v
	s.n++
}

// quantile95 returns the p95 of the observations kept, by nearest rank,
// or 0 when there are none.
func (s *sketch) quantile95() int64 {
	if s.n == 0 {
		return 0
	}
	if s.n == s.at || (s.n >= sketchSize && s.n-s.at < sketchRefresh && s.at >= sketchSize) {
		return s.p95
	}
	m := int(min(s.n, sketchSize))
	var buf [sketchSize]int64
	vals := buf[:m]
	copy(vals, s.ring[:m])
	slices.Sort(vals)
	s.p95 = vals[int(math.Ceil(0.95*float64(m)))-1]
	s.at = s.n
	return s.p95
}

// FirstTokenP95 returns the p95 time to first token of the deployment's
// recent streams (stream) or non-streaming answers, and whether it is
// measured: with at least 20 of them, their p95 over the last 256. Before
// that, a stream's is the catalog's latency hint, unmeasured; a
// non-streaming answer's is 0, since the hint is a time to the first
// stream event and a non-streaming answer arrives whole (see Hint for a
// caller that can estimate one). 0 means unknown. A non-streaming
// answer's first token is its response headers, which most providers
// send with the whole answer, so it is kept apart from the streams'.
func (d *Deployment) FirstTokenP95(stream bool) (time.Duration, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := &d.responseTTFT
	if stream {
		s = &d.streamTTFT
	}
	switch {
	case s.n >= minLatencySamples:
		return time.Duration(s.quantile95()), true
	case stream:
		return d.hint.TTFT, false
	}
	return 0, false
}

// Hint returns the deployment's catalog latency hint.
func (d *Deployment) Hint() LatencyHint {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hint
}

// CanHedge reports whether the deployment's hedge budget has room for one
// more hedge started from it, without taking it; TryHedge takes it. The
// budget is ratio of the deployment's requests within BudgetWindow (the
// requests the retry budget counts), and at least one hedge per window, so
// that a deployment with little traffic can still be hedged. ratio is the
// request's policy's hedging.budget_ratio.
func (d *Deployment) CanHedge(ratio float64) bool {
	return d.hedge(ratio, false)
}

// TryHedge takes one hedge from the deployment's hedge budget, and
// returns false when it is spent (see CanHedge).
func (d *Deployment) TryHedge(ratio float64) bool {
	return d.hedge(ratio, true)
}

func (d *Deployment) hedge(ratio float64, take bool) bool {
	now := d.t.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	reqs, _ := d.budget.sum(now)
	hedges, _ := d.hedges.sum(now)
	if hedges+1 > hedgesAllowed(ratio, reqs) {
		return false
	}
	if take {
		d.hedges.add(now, 1, 0)
	}
	return true
}

// ReturnHedge gives back one hedge TryHedge took, for a hedge that did
// not start after all (its budget reservation was refused).
func (d *Deployment) ReturnHedge() {
	now := d.t.now()
	d.mu.Lock()
	d.hedges.add(now, -1, 0)
	d.mu.Unlock()
}

// hedgesAllowed is the hedges a window with reqs requests allows at
// ratio: max(1, ratio × reqs).
func hedgesAllowed(ratio, reqs float64) float64 {
	return math.Max(1, ratio*reqs)
}

// HedgeSnapshot is the deployment's hedges over BudgetWindow. How many
// are allowed depends on each request's policy (hedging.budget_ratio).
type HedgeSnapshot struct {
	WindowSeconds float64 `json:"window_seconds"`
	Started       int64   `json:"started"`
}

// Cancel ends admission a of an attempt canceled because another attempt
// of its request answered first (a hedge race): neutral for the breaker,
// as Done with providers.KindCanceled. ttft, when positive, is added to
// the deployment's time-to-first-token statistics of streams (stream) or
// non-streaming answers, the p95 sketch and the EWMA the router reads:
// the attempt's own when it had answered, or the time it had waited
// without answering. That is a lower bound, so the slow
// attempts hedging cuts short still count in the p95 it hedges by and in
// the router's latency estimate, if somewhat less than they would have
// had they answered.
func (d *Deployment) Cancel(a Admission, ttft time.Duration, stream bool) {
	if ttft > 0 {
		d.mu.Lock()
		d.recordLatency(ttft, 0, stream)
		d.mu.Unlock()
	}
	d.Done(a, Result{Kind: providers.KindCanceled})
}
