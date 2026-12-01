package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/reqctx"
)

// TestHedgeNoGoroutineLeak: requests whose client goes away while
// both lanes wait (streams and JSON, with and without keep-alives) leave
// no goroutine and no slot behind.
func TestHedgeNoGoroutineLeak(t *testing.T) {
	for _, ka := range []time.Duration{0, 15 * time.Millisecond} {
		t.Run(fmt.Sprintf("keepalive=%v", ka), func(t *testing.T) {
			r := fastRouting()
			r.Fallback.RetriesPerDeployment = 0
			r.StreamKeepalive = config.Duration(ka)
			e := newExecEnv(t, r, hedgePolicy("5ms", func(h *config.HedgingPolicy) { h.BudgetRatio = 1 }))
			e.a.script(step{hang: true})
			e.b.script(step{hang: true})
			e.c.script(step{hang: true})
			runtime.GC()
			before := runtime.NumGoroutine()
			var wg sync.WaitGroup
			for i := range 40 {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
					defer cancel()
					ann := &reqctx.Annotations{}
					ctx = reqctx.WithAnnotations(reqctx.WithLogger(ctx, slog.New(slog.NewJSONHandler(e.logs, nil))), ann)
					x := &hdrExchange{recExchange: recExchange{body: fmt.Appendf(nil, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":%v}`, i%2 == 0)}}
					e.g.ChatCompletions(ctx, x)
				})
			}
			wg.Wait()
			waitFor(t, "goroutines to settle", func() bool { return runtime.NumGoroutine() <= before+2 })
			e.slotsFree(t)
			t.Logf("launched %v, canceled %v, cut_keepalive %v, skipped_keepalive %v", hedgeCount(t, e, "m@a", hedgeLaunched),
				hedgeCount(t, e, "m@a", hedgeCanceled), hedgeCount(t, e, "m@a", hedgeCutKeepalive), hedgeCount(t, e, "m@a", hedgeSkippedKeepalive))
		})
	}
}
