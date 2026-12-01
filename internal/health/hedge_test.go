package health

import (
	"testing"
	"time"

	"switchyard/internal/providers"
)

// commit records one successful attempt with ttft, a stream or not.
func commit(t *testing.T, d *Deployment, ttft time.Duration, stream bool) {
	t.Helper()
	a, reason := d.Admit(false)
	if reason != "" {
		t.Fatalf("Admit refused: %s", reason)
	}
	d.Commit(a, ttft, stream)
	d.Finish(Result{Stream: stream})
}

func TestFirstTokenP95(t *testing.T) {
	tr, _, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{TTFT: 700 * time.Millisecond})
	if got, measured := d.FirstTokenP95(true); got != 700*time.Millisecond || measured {
		t.Fatalf("without samples: %v %v, want the hint", got, measured)
	}
	// 19 samples: still the hint.
	for i := range 19 {
		commit(t, d, time.Duration(i+1)*time.Millisecond, true)
	}
	if got, measured := d.FirstTokenP95(true); got != 700*time.Millisecond || measured {
		t.Fatalf("19 samples replaced the hint: %v", got)
	}
	// 1..100ms, in any order: the p95 by nearest rank is 95ms.
	tr2, _, _ := newTracker(testConfig())
	d2 := tr2.Deployment("m@a", "a", LatencyHint{})
	for i := range 100 {
		commit(t, d2, time.Duration((i*61)%100+1)*time.Millisecond, true)
	}
	if got, measured := d2.FirstTokenP95(true); got != 95*time.Millisecond || !measured {
		t.Errorf("p95 of 1..100ms = %v (%v), want 95ms", got, measured)
	}
	// Streams and non-streaming answers are kept apart.
	if got, measured := d2.FirstTokenP95(false); got != 0 || measured {
		t.Errorf("non-streaming p95 %v %v without samples", got, measured)
	}
	for range 25 {
		commit(t, d2, 2*time.Second, false)
	}
	if got, _ := d2.FirstTokenP95(false); got != 2*time.Second {
		t.Errorf("non-streaming p95 %v", got)
	}
	if got, _ := d2.FirstTokenP95(true); got != 95*time.Millisecond {
		t.Errorf("stream p95 moved to %v", got)
	}
	s := tr2.Snapshot().Providers[0].Deployments[0].Latency
	if s.StreamTTFTP95Ms != 95 || s.ResponseTTFTP95Ms != 2000 {
		t.Errorf("snapshot %+v", s)
	}
}

// TestSketchKeepsTheLast256 checks that the sketch forgets old
// observations and refreshes its p95 as new ones arrive, at most 16 late.
func TestSketchKeepsTheLast256(t *testing.T) {
	var s sketch
	for range 1000 {
		s.add(int64(time.Second))
	}
	if got := s.quantile95(); got != int64(time.Second) {
		t.Fatalf("p95 %v", got)
	}
	// 256 fast ones replace them all, read as they come; the p95 follows
	// within 16 more.
	for range sketchSize + sketchRefresh {
		s.add(int64(time.Millisecond))
		_ = s.quantile95()
	}
	if got := s.quantile95(); got != int64(time.Millisecond) {
		t.Errorf("p95 %v after the window turned over, want 1ms", time.Duration(got))
	}
	// Fewer than sketchRefresh new samples keep the cached value.
	before := s.quantile95()
	for range sketchRefresh - 1 {
		s.add(int64(time.Hour))
	}
	if got := s.quantile95(); got != before {
		t.Errorf("p95 recomputed after %d samples", sketchRefresh-1)
	}
	s.add(int64(time.Hour))
	if got := s.quantile95(); got != int64(time.Hour) {
		t.Errorf("p95 %v after %d new samples, want 1h", time.Duration(got), sketchRefresh)
	}
}

func TestSketchAllocationFree(t *testing.T) {
	var s sketch
	allocs := testing.AllocsPerRun(1000, func() {
		s.add(int64(time.Millisecond))
		_ = s.quantile95()
	})
	if allocs != 0 {
		t.Errorf("%v allocations per add and read", allocs)
	}
}

func BenchmarkFirstTokenP95(b *testing.B) {
	tr, _, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for i := range sketchSize {
		a, _ := d.Admit(false)
		d.Commit(a, time.Duration(i)*time.Millisecond, true)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		a, _ := d.Admit(false)
		d.Commit(a, time.Duration(i%300)*time.Millisecond, true)
		_, _ = d.FirstTokenP95(true)
	}
}

func TestHedgeBudget(t *testing.T) {
	tr, c, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{})
	// With no requests, one hedge per window.
	if !d.CanHedge(0.1) || !d.TryHedge(0.1) {
		t.Fatal("the first hedge of a window was refused")
	}
	if d.CanHedge(0.1) || d.TryHedge(0.1) {
		t.Fatal("a second hedge without requests")
	}
	// 40 requests at 0.1 allow 4.
	for range 40 {
		a, _ := d.Admit(false)
		d.Done(a, Result{})
	}
	n := 1
	for d.TryHedge(0.1) {
		n++
	}
	if n != 4 {
		t.Errorf("%d hedges for 40 requests at 0.1, want 4", n)
	}
	if s := tr.Snapshot().Providers[0].Deployments[0].Hedges; s.Started != 4 || s.WindowSeconds != 10 {
		t.Errorf("snapshot %+v", s)
	}
	// The window slides.
	c.Advance(BudgetWindow + time.Second)
	if !d.TryHedge(0.1) {
		t.Error("the budget did not refill after its window")
	}
}

func TestCancelIsNeutral(t *testing.T) {
	cfg := testConfig()
	cfg.ConsecutiveFailures = 1
	tr, c, _ := newTracker(cfg)
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for range 5 {
		a, _ := d.Admit(false)
		d.Cancel(a, 0, true)
	}
	if d.State() != StateClosed {
		t.Fatalf("canceled attempts moved the breaker to %v", d.State())
	}
	// A canceled half-open probe frees its slot.
	attempt(t, d, providers.KindServerError)
	c.Advance(cfg.OpenFor)
	for range cfg.HalfOpenProbes {
		p, reason := d.Admit(false)
		if reason != "" || !p.Probe() {
			t.Fatalf("probe refused: %s", reason)
		}
		d.Cancel(p, 0, true)
	}
	if _, reason := d.Admit(false); reason != "" {
		t.Errorf("probe slots not freed: %s", reason)
	}
}

func TestCancelSamples(t *testing.T) {
	tr, _, _ := newTracker(testConfig())
	d := tr.Deployment("m@a", "a", LatencyHint{})
	for range 20 {
		a, _ := d.Admit(false)
		d.Cancel(a, 3*time.Second, true) // censored: a lower bound
	}
	if got, measured := d.FirstTokenP95(true); got != 3*time.Second || !measured {
		t.Errorf("p95 %v %v, want the censored samples", got, measured)
	}
	// The router's EWMA sees the lower bounds too.
	if got := d.EstimatedTTFT(); got != 3*time.Second {
		t.Errorf("EWMA %v, want the censored samples' 3s", got)
	}
}
