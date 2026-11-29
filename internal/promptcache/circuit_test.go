package promptcache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// flakyStore fails while down is set, and counts its calls.
type flakyStore struct {
	mu    sync.Mutex
	down  bool
	calls int
}

func (s *flakyStore) do() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.down {
		return errors.New("down")
	}
	return nil
}

func (s *flakyStore) Get(_ context.Context, keys []string) ([]Entry, error) {
	if err := s.do(); err != nil {
		return nil, err
	}
	return make([]Entry, len(keys)), nil
}
func (s *flakyStore) Set(context.Context, []string, []Entry, time.Duration) error { return s.do() }
func (s *flakyStore) Delete(context.Context, []string) error                      { return s.do() }

func (s *flakyStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestCircuit: consecutive failures open the circuit, which then fails
// at once without calling the store; after OpenFor one probe goes
// through, closing it on success and reopening it on failure; a caller's
// own cancellation is no failure.
func TestCircuit(t *testing.T) {
	clk := &clock{now: time.Unix(1_800_000_000, 0)}
	s := &flakyStore{down: true}
	c := NewCircuit(s, CircuitOptions{Failures: 3, OpenFor: 5 * time.Second, Now: clk.Now})
	ctx := t.Context()
	for i := range 3 {
		if _, err := c.Get(ctx, []string{"k"}); err == nil || errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("call %d: %v, want the store's error", i, err)
		}
	}
	if !c.Open() {
		t.Fatal("three failures did not open the circuit")
	}
	if _, err := c.Get(ctx, []string{"k"}); !errors.Is(err, ErrCircuitOpen) || s.count() != 3 {
		t.Errorf("open circuit: %v after %d store calls", err, s.count())
	}
	if err := c.Set(ctx, []string{"k"}, []Entry{{Deployment: "d"}}, time.Minute); !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("open circuit Set: %v", err)
	}
	clk.Advance(6 * time.Second)
	if _, err := c.Get(ctx, []string{"k"}); err == nil || errors.Is(err, ErrCircuitOpen) || !c.Open() {
		t.Errorf("failed probe: %v, open %v", err, c.Open())
	}
	if _, err := c.Get(ctx, []string{"k"}); !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("after a failed probe: %v, want open again", err)
	}
	clk.Advance(6 * time.Second)
	s.mu.Lock()
	s.down = false
	s.mu.Unlock()
	if _, err := c.Get(ctx, []string{"k"}); err != nil || c.Open() {
		t.Errorf("successful probe: %v, open %v", err, c.Open())
	}

	// A canceled caller is no failure.
	c2 := NewCircuit(&canceledStore{}, CircuitOptions{Failures: 1, Now: clk.Now})
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c2.Get(cctx, nil); !errors.Is(err, context.Canceled) || c2.Open() {
		t.Errorf("canceled caller: %v, open %v", err, c2.Open())
	}
}

// canceledStore fails with its context's error.
type canceledStore struct{}

func (canceledStore) Get(ctx context.Context, _ []string) ([]Entry, error) { return nil, ctx.Err() }
func (canceledStore) Set(ctx context.Context, _ []string, _ []Entry, _ time.Duration) error {
	return ctx.Err()
}
func (canceledStore) Delete(ctx context.Context, _ []string) error { return ctx.Err() }
