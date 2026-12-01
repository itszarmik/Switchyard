package gateway

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/providers/anthropic"
	"switchyard/internal/providers/openai"
	"switchyard/test/fakeanthropic"
	"switchyard/test/fakeupstream"
)

// TestHedgeRealAdaptersRace races hedges through the real OpenAI and
// Anthropic adapters (not the scripted one) under the race detector: both
// lanes answering at about the same time, streams and JSON, many requests
// at once. The conformance tests exercise the adapters through the binary,
// which is not built with -race.
func TestHedgeRealAdaptersRace(t *testing.T) {
	fa := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(fa.Close)
	fb := fakeanthropic.New(fakeanthropic.Options{})
	t.Cleanup(fb.Close)
	e := newHedgeEnv(t, "2ms", func(h *config.HedgingPolicy) { h.BudgetRatio = 1 })
	// Raise the hedge budget's floor: one hedge per window is too few
	// for this test, so make every request count toward a's budget first.
	a, err := openai.New(config.Provider{ID: "a", Type: "openai", BaseURL: fa.BaseURL(), APIKey: config.NewSecret("sk-test")}, providers.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := anthropic.New(config.Provider{ID: "b", Type: "anthropic", BaseURL: fb.BaseURL(), APIKey: config.NewSecret("sk-ant-test")}, providers.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.CloseIdleConnections)
	t.Cleanup(b.CloseIdleConnections)
	e.g.current().adapters["a"], e.g.current().adapters["b"] = a, b
	fa.Script(fakeupstream.Behavior{TTFT: 3 * time.Millisecond, ChunkDelay: time.Millisecond})
	fb.Script(fakeanthropic.Behavior{TTFT: 1 * time.Millisecond, ChunkDelay: time.Millisecond})

	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string]int{}
	for i := range 60 {
		wg.Go(func() {
			res := e.chatH(i%2 == 0, bounded)
			mu.Lock()
			statuses[fmt.Sprintf("%d/%s/%s", res.status, res.info.Provider, res.info.Hedge)]++
			mu.Unlock()
		})
	}
	wg.Wait()
	t.Logf("outcomes %v", statuses)
	for k := range statuses {
		if k[:3] != "200" {
			t.Errorf("non-200 outcome %s", k)
		}
	}
	waitFor(t, "slots", func() bool {
		for _, p := range e.g.current().provs {
			if p.InFlight() != 0 {
				return false
			}
		}
		return true
	})
}
