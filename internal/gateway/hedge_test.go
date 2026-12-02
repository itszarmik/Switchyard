package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"switchyard/internal/budget"
	"switchyard/internal/config"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/router"
	"switchyard/internal/usage"
)

// hedgePolicy is the default policy of the hedging tests: hedging after
// delay, with max_extra_cost_ratio 3 so that b (twice a's price) and c
// (three times) may hedge a. edit changes the block.
func hedgePolicy(delay string, edit func(*config.HedgingPolicy)) func(*config.Config) {
	return func(c *config.Config) {
		h := config.HedgingPolicy{Enabled: true, Delay: delay, MaxExtraCostRatio: 3}
		if edit != nil {
			edit(&h)
		}
		c.Policies = append(c.Policies, config.Policy{ID: "default", Hedging: h})
	}
}

// newHedgeEnv is an execEnv over m on a, b and c whose default policy
// hedges (see hedgePolicy), without retries.
func newHedgeEnv(t *testing.T, delay string, edit func(*config.HedgingPolicy)) *execEnv {
	t.Helper()
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	return newExecEnv(t, r, hedgePolicy(delay, edit))
}

// bounded bounds a test request, so that a hedge that never starts fails
// the test instead of hanging it.
var bounded = hdr(HeaderTimeoutMs, "5000")

// chatH serves a chat request with headers h.
func (e *execEnv) chatH(stream bool, h http.Header) exchangeResult {
	return e.do(EndpointChatCompletions, fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream), h)
}

// inFlight returns the calls a is serving now.
func (a *scripted) inFlightNow() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inFlight
}

// waitFor polls cond until it holds, failing the test after five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// slotsFree checks that every provider's concurrency slots were given
// back.
func (e *execEnv) slotsFree(t *testing.T) {
	t.Helper()
	for id, p := range e.g.current().provs {
		if n := p.InFlight(); n != 0 {
			t.Errorf("provider %s has %d slots taken after the request", id, n)
		}
	}
}

func hedgeCount(t *testing.T, e *execEnv, deployment, outcome string) float64 {
	t.Helper()
	return metricValue(t, e.reg, "switchyard_hedges_total", deployment, outcome)
}

// TestHedgeSlowPrimary: a primary slower than the delay is hedged, the
// hedge answers, the primary's call is canceled (its upstream sees the
// client go), both slots are given back, and the response, headers, log
// and metrics say so. The primary never answers, so the request can only
// finish through the hedge.
func TestHedgeSlowPrimary(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newHedgeEnv(t, "10ms", nil)
			never := make(chan struct{})
			defer close(never)
			e.a.script(step{hold: never})
			res := e.chatH(stream, bounded)
			if res.status != 200 || res.info.Provider != "b" || res.info.Hedge != usage.HedgeHedge || res.info.Attempts != 2 ||
				res.info.UpstreamRequestID != "b-rid" || res.info.RouteReason != reasonCheapest {
				t.Fatalf("status %d, info %+v", res.status, res.info)
			}
			if stream && (len(res.events) != 4 || res.events[3] != "[DONE]") {
				t.Errorf("events %v, want a clean stream", res.events)
			}
			if !stream && !strings.Contains(res.body, "chat.completion") {
				t.Errorf("body %s", res.body)
			}
			if e.a.cancels() != 1 || e.calls() != "a=1 b=1 c=0" {
				t.Errorf("a canceled %d times, calls %s", e.a.cancels(), e.calls())
			}
			e.slotsFree(t)
			if s := e.g.current().deps["m@a"].State(); s != health.StateClosed {
				t.Errorf("the canceled primary moved its breaker: %v", s)
			}
			ann := res.ann
			if ann["hedge"] != usage.HedgeHedge || ann["hedge_delay_ms"] != float64(10) || ann["attempts"] != int64(2) ||
				ann["attempt_chain"] != "m@b:ok:hedge,m@a:canceled" || ann["deployment"] != "m@b" {
				t.Errorf("annotations %v", ann)
			}
			if hedgeCount(t, e, "m@a", hedgeLaunched) != 1 || hedgeCount(t, e, "m@a", hedgeWonHedge) != 1 {
				t.Errorf("hedges: launched %v, won_hedge %v", hedgeCount(t, e, "m@a", hedgeLaunched), hedgeCount(t, e, "m@a", hedgeWonHedge))
			}
			if got := metricValue(t, e.reg, "switchyard_upstream_requests_total", "operator", "m", "canceled", "a"); got != 1 {
				t.Errorf("upstream_requests_total{a, canceled} = %v", got)
			}
		})
	}
}

// TestHedgePrimaryBeforeDelay: a primary that answers before the delay
// starts no hedge and the request is served as without hedging.
func TestHedgePrimaryBeforeDelay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newHedgeEnv(t, "1s", nil)
			res := e.chat(stream)
			if res.status != 200 || res.info.Provider != "a" || res.info.Hedge != "" || res.info.Attempts != 1 {
				t.Fatalf("status %d, info %+v", res.status, res.info)
			}
			if e.calls() != "a=1 b=0 c=0" || res.ann["attempt_chain"] != "m@a:ok" {
				t.Errorf("calls %s, chain %v", e.calls(), res.ann["attempt_chain"])
			}
			if _, ok := res.ann["hedge"]; ok {
				t.Errorf("hedge logged without a hedge: %v", res.ann)
			}
			if got := hedgeCount(t, e, "m@a", hedgeLaunched); got != 0 {
				t.Errorf("launched = %v", got)
			}
			e.slotsFree(t)
		})
	}
}

// TestHedgeSkipped: when a gate refuses at the delay, or the request
// cannot race at all, no hedge starts, the primary serves alone, and the
// reason is counted. Health gates are set while the primary runs, since
// the plan already leaves out deployments that are unhealthy when it is
// made.
func TestHedgeSkipped(t *testing.T) {
	saturate := func(t *testing.T, e *execEnv) {
		for _, p := range []string{"b", "c"} {
			if !e.g.current().provs[p].Acquire() {
				t.Fatal("acquire")
			}
			t.Cleanup(e.g.current().provs[p].Release)
		}
	}
	tests := []struct {
		name    string
		delay   string
		edit    func(*config.HedgingPolicy)
		cfg     func(*config.Config)
		before  func(t *testing.T, e *execEnv)
		running func(t *testing.T, e *execEnv)
		body    string
		want    string
	}{
		{name: "cost", delay: "30ms", edit: func(h *config.HedgingPolicy) { h.MaxExtraCostRatio = 1.5 }, want: hedgeSkippedCost},
		{name: "saturated", delay: "30ms", cfg: func(c *config.Config) {
			c.Providers[1].MaxConcurrency, c.Providers[2].MaxConcurrency = 1, 1
		}, running: saturate, want: hedgeSkippedSaturated},
		{name: "breaker open", delay: "30ms", running: func(t *testing.T, e *execEnv) {
			for _, d := range []string{"m@b", "m@c"} {
				trip(t, e.g.current().deps[d])
			}
		}, want: hedgeSkippedBreaker},
		{name: "budget_ratio", delay: "30ms", before: func(t *testing.T, e *execEnv) {
			// The window's one hedge is taken.
			if !e.g.current().deps["m@a"].TryHedge(0.05) {
				t.Fatal("the first hedge of a window was refused")
			}
		}, want: hedgeSkippedBudget},
		{name: "no candidate", delay: "5ms", body: `{"model":"m@a","messages":[{"role":"user","content":"hi"}]}`, want: hedgeSkippedNoCandidate},
		{name: "no estimate", delay: "auto", want: hedgeSkippedNoEstimate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fastRouting()
			r.Fallback.RetriesPerDeployment = 0
			r.Breaker.ConsecutiveFailures = 1
			e := newExecEnv(t, r, func(c *config.Config) {
				hedgePolicy(tt.delay, tt.edit)(c)
				if tt.cfg != nil {
					tt.cfg(c)
				}
			})
			if tt.before != nil {
				tt.before(t, e)
			}
			e.a.script(step{delay: 80 * time.Millisecond})
			body := tt.body
			if body == "" {
				body = chatBody
			}
			done := make(chan exchangeResult, 1)
			go func() { done <- e.do(EndpointChatCompletions, body, bounded) }()
			if tt.running != nil {
				waitFor(t, "the primary to start", func() bool { return e.a.inFlightNow() == 1 })
				tt.running(t, e)
			}
			res := <-done
			if res.status != 200 || res.info.Provider != "a" || res.info.Hedge != "" || e.calls() != "a=1 b=0 c=0" {
				t.Fatalf("status %d, info %+v, calls %s", res.status, res.info, e.calls())
			}
			if got := hedgeCount(t, e, "m@a", tt.want); got != 1 {
				t.Errorf("%s = %v, want 1", tt.want, got)
			}
			if got := hedgeCount(t, e, "m@a", hedgeLaunched); got != 0 {
				t.Errorf("launched = %v", got)
			}
		})
	}
}

// trip opens d's breaker with failures, whatever its thresholds.
func trip(t *testing.T, d *health.Deployment) {
	t.Helper()
	for range 2000 {
		if d.State() == health.StateOpen {
			return
		}
		adm, why := d.Admit(false)
		if why != "" {
			return
		}
		d.Done(adm, health.Result{Kind: providers.KindServerError})
	}
	t.Fatal("the breaker did not open")
}

// TestHedgeBudgetRatio: hedges started from a deployment are capped by
// budget_ratio of its requests (at least one per window).
func TestHedgeBudgetRatio(t *testing.T) {
	e := newHedgeEnv(t, "5ms", func(h *config.HedgingPolicy) { h.BudgetRatio = 0.5 })
	never := make(chan struct{})
	defer close(never)
	e.a.script(step{hold: never})
	// Two requests in the window allow max(1, 0.5 × 2) = 1 hedge.
	if res := e.chatH(false, bounded); res.info.Hedge != usage.HedgeHedge {
		t.Fatalf("first request not hedged: %+v", res.info)
	}
	e.a.script(step{delay: 30 * time.Millisecond})
	if res := e.chatH(false, bounded); res.info.Hedge != "" || res.info.Provider != "a" {
		t.Fatalf("second request hedged within the budget's window: %+v", res.info)
	}
	if hedgeCount(t, e, "m@a", hedgeLaunched) != 1 || hedgeCount(t, e, "m@a", hedgeSkippedBudget) != 1 {
		t.Errorf("launched %v, skipped_budget %v", hedgeCount(t, e, "m@a", hedgeLaunched), hedgeCount(t, e, "m@a", hedgeSkippedBudget))
	}
}

// TestHedgeLaneFailures: a lane that fails before the commit point leaves
// the other serving; both failing continues the plan's fallback; a
// failure that does not fall back is answered once no lane is left; a
// primary that fails before the delay is an ordinary first attempt.
func TestHedgeLaneFailures(t *testing.T) {
	tests := []struct {
		name         string
		a, b, c      step
		wantStatus   int
		wantProvider string
		wantHedge    string
		wantCalls    string
		wantChain    string
		wantOutcome  string
	}{
		{name: "primary fails, hedge serves",
			a: step{delay: 30 * time.Millisecond, err: err503}, b: step{delay: 60 * time.Millisecond},
			wantStatus: 200, wantProvider: "b", wantHedge: "hedge", wantCalls: "a=1 b=1 c=0",
			wantChain: "m@a:server_error,m@b:ok:hedge", wantOutcome: hedgeWonHedge},
		{name: "hedge fails, primary serves",
			a: step{delay: 60 * time.Millisecond}, b: step{err: err503},
			wantStatus: 200, wantProvider: "a", wantHedge: "primary", wantCalls: "a=1 b=1 c=0",
			wantChain: "m@b:server_error:hedge,m@a:ok", wantOutcome: hedgeWonPrimary},
		{name: "both fail, the plan falls back",
			a: step{delay: 30 * time.Millisecond, err: err503}, b: step{err: err503},
			wantStatus: 200, wantProvider: "c", wantHedge: "", wantCalls: "a=1 b=1 c=1",
			wantChain: "m@b:server_error:hedge,m@a:server_error,m@c:ok", wantOutcome: hedgeBothFailed},
		{name: "a 400 waits for the other lane",
			a: step{delay: 20 * time.Millisecond, err: err400}, b: step{delay: 50 * time.Millisecond},
			wantStatus: 200, wantProvider: "b", wantHedge: "hedge", wantCalls: "a=1 b=1 c=0",
			wantChain: "m@a:client_error,m@b:ok:hedge", wantOutcome: hedgeWonHedge},
		{name: "a 400 from both is answered",
			a: step{delay: 20 * time.Millisecond, err: err400}, b: step{delay: 30 * time.Millisecond, err: err400},
			wantStatus: 400, wantProvider: "a", wantHedge: "", wantCalls: "a=1 b=1 c=0",
			wantChain: "m@a:client_error,m@b:client_error:hedge", wantOutcome: hedgeBothFailed},
		{name: "primary fails before the delay",
			a: step{err: err503}, b: step{},
			wantStatus: 200, wantProvider: "b", wantCalls: "a=1 b=1 c=0",
			wantChain: "m@a:server_error,m@b:ok"},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tt.name, stream), func(t *testing.T) {
				e := newHedgeEnv(t, "5ms", nil)
				e.a.script(tt.a)
				e.b.script(tt.b)
				e.c.script(tt.c)
				res := e.chatH(stream, bounded)
				if res.status != tt.wantStatus || res.info.Provider != tt.wantProvider || res.info.Hedge != tt.wantHedge {
					t.Fatalf("status %d, info %+v", res.status, res.info)
				}
				if got := e.calls(); got != tt.wantCalls {
					t.Errorf("calls %s, want %s", got, tt.wantCalls)
				}
				if res.ann["attempt_chain"] != tt.wantChain {
					t.Errorf("chain %v, want %s", res.ann["attempt_chain"], tt.wantChain)
				}
				if tt.wantOutcome != "" {
					if got := hedgeCount(t, e, "m@a", tt.wantOutcome); got != 1 {
						t.Errorf("%s = %v", tt.wantOutcome, got)
					}
				} else if got := hedgeCount(t, e, "m@a", hedgeLaunched); got != 0 {
					t.Errorf("launched = %v", got)
				}
				e.slotsFree(t)
			})
		}
	}
}

// TestHedgeRetryBeforeDelay: a primary that fails before the delay is
// retried as any first attempt.
func TestHedgeRetryBeforeDelay(t *testing.T) {
	e := newExecEnv(t, fastRouting(), hedgePolicy("50ms", nil))
	e.a.script(step{err: err503}, step{})
	res := e.chat(false)
	if res.status != 200 || res.info.Provider != "a" || res.info.Attempts != 2 || e.calls() != "a=2 b=0 c=0" {
		t.Fatalf("status %d, info %+v, calls %s", res.status, res.info, e.calls())
	}
}

// TestHedgeDeadline: a deadline that expires while both lanes run answers
// 504, cancels both, gives back their slots and counts canceled.
func TestHedgeDeadline(t *testing.T) {
	e := newHedgeEnv(t, "5ms", nil)
	e.a.script(step{hang: true})
	e.b.script(step{hang: true})
	res := e.chatH(true, hdr(HeaderTimeoutMs, "80"))
	if res.status != 504 || res.err.Code != codeTimeout {
		t.Fatalf("status %d, error %+v", res.status, res.err)
	}
	if e.calls() != "a=1 b=1 c=0" {
		t.Errorf("calls %s", e.calls())
	}
	if got := hedgeCount(t, e, "m@a", hedgeCanceled); got != 1 {
		t.Errorf("canceled = %v", got)
	}
	e.slotsFree(t)
}

// TestHedgeKeepalive: a keep-alive due before the delay ends means no
// race; one that falls due while two lanes race decides it for the
// primary, cancels the hedge and goes on as usual.
func TestHedgeKeepalive(t *testing.T) {
	t.Run("due before the delay", func(t *testing.T) {
		r := fastRouting()
		r.StreamKeepalive = config.Duration(20 * time.Millisecond)
		e := newExecEnv(t, r, hedgePolicy("50ms", nil))
		e.a.script(step{delay: 70 * time.Millisecond})
		res := e.chat(true)
		if res.status != 200 || res.info.Provider != "a" || res.events[0] != ": keep-alive" || e.calls() != "a=1 b=0 c=0" {
			t.Fatalf("status %d, info %+v, events %v, calls %s", res.status, res.info, res.events, e.calls())
		}
		if got := hedgeCount(t, e, "m@a", hedgeSkippedKeepalive); got != 1 {
			t.Errorf("skipped_keepalive = %v", got)
		}
	})
	t.Run("due during the race", func(t *testing.T) {
		r := fastRouting()
		r.StreamKeepalive = config.Duration(40 * time.Millisecond)
		e := newExecEnv(t, r, hedgePolicy("5ms", nil))
		e.a.script(step{delay: 100 * time.Millisecond})
		e.b.script(step{hang: true})
		res := e.chat(true)
		if res.status != 200 || res.info.Provider != "a" || res.info.Hedge != usage.HedgePrimary || res.events[0] != ": keep-alive" {
			t.Fatalf("status %d, info %+v, events %v", res.status, res.info, res.events)
		}
		if last := res.events[len(res.events)-1]; last != "[DONE]" {
			t.Errorf("events %v", res.events)
		}
		if e.b.cancels() != 1 || hedgeCount(t, e, "m@a", hedgeCutKeepalive) != 1 || hedgeCount(t, e, "m@a", hedgeWonPrimary) != 0 {
			t.Errorf("b canceled %d, cut %v", e.b.cancels(), hedgeCount(t, e, "m@a", hedgeCutKeepalive))
		}
		e.slotsFree(t)
	})
	t.Run("committed lane fails", func(t *testing.T) {
		r := fastRouting()
		r.StreamKeepalive = config.Duration(30 * time.Millisecond)
		e := newExecEnv(t, r, hedgePolicy("5ms", nil))
		e.a.script(step{delay: 60 * time.Millisecond, err: err503})
		e.b.script(step{hang: true})
		res := e.chat(true)
		if res.status != 200 || !strings.Contains(res.events[len(res.events)-1], `"error"`) || e.c.count() != 0 {
			t.Fatalf("status %d, events %v, calls %s", res.status, res.events, e.calls())
		}
		e.slotsFree(t)
	})
}

// TestHedgeShims: legacy completions are hedged too, natively and through
// the chat shim.
func TestHedgeShims(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newHedgeEnv(t, "5ms", nil)
			never := make(chan struct{})
			defer close(never)
			e.a.script(step{hold: never})
			res := e.do(EndpointCompletions, fmt.Sprintf(`{"model":"m","prompt":"hi","stream":%v}`, stream), bounded)
			if res.status != 200 || res.info.Provider != "b" || res.info.Shim != ShimChat || res.info.Hedge != usage.HedgeHedge {
				t.Fatalf("status %d, info %+v", res.status, res.info)
			}
			if stream && res.events[len(res.events)-1] != "[DONE]" {
				t.Errorf("events %v", res.events)
			}
			if !stream && !strings.Contains(res.body, "text_completion") {
				t.Errorf("body %s", res.body)
			}
			e.slotsFree(t)
		})
	}
}

// writeOnce is an Exchange that fails the test when the response is
// committed twice. Its fields are not guarded: the race detector reports
// any write from a goroutine other than the handler's.
type writeOnce struct {
	recExchange
	t       *testing.T
	commits int
}

func (x *writeOnce) commit() {
	if x.commits++; x.commits > 1 {
		x.t.Errorf("the response was committed %d times", x.commits)
	}
}
func (x *writeOnce) Header() http.Header { return http.Header{} }
func (x *writeOnce) Respond(info Info, status int, body []byte) {
	x.commit()
	x.recExchange.Respond(info, status, body)
}
func (x *writeOnce) RespondError(info Info, e *Error) {
	x.commit()
	x.recExchange.RespondError(info, e)
}
func (x *writeOnce) StartStream(info Info) error {
	x.commit()
	return x.recExchange.StartStream(info)
}

// TestHedgeOneWriter is the race's stress test: both lanes reach their
// commit point within microseconds of each other (released by one
// channel), and exactly one writes, everything the client gets coming
// from the provider the headers name. Run it with -race -count=50.
func TestHedgeOneWriter(t *testing.T) {
	answer := func(p string) step {
		return step{
			body:   `{"id":"` + p + `","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"` + p + `"},"finish_reason":"stop"}]}`,
			chunks: []string{`{"id":"` + p + `","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + p + `"}}]}`},
		}
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			e := newHedgeEnv(t, "1ms", func(h *config.HedgingPolicy) { h.BudgetRatio = 1 })
			for range 20 {
				release := make(chan struct{})
				sa, sb := answer("a"), answer("b")
				sa.hold, sb.hold = release, release
				e.a.script(sa)
				e.b.script(sb)
				go func() {
					for e.a.inFlightNow() == 0 || e.b.inFlightNow() == 0 {
						time.Sleep(50 * time.Microsecond)
					}
					close(release)
				}()
				ctx, _ := annotated(e.logs)
				x := &writeOnce{t: t, recExchange: recExchange{body: []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream))}}
				e.g.ChatCompletions(ctx, x)
				res := x.res
				if res.status != 200 || x.commits != 1 {
					t.Fatalf("status %d, %d commits", res.status, x.commits)
				}
				p := res.info.Provider
				want := `"content":"` + p + `"`
				got := res.body
				if stream {
					got = strings.Join(res.events, "\n")
				}
				if !strings.Contains(got, want) || strings.Contains(got, `"id":"`+other(p)+`"`) {
					t.Fatalf("provider %s, client got %s", p, got)
				}
				e.slotsFree(t)
			}
			won := hedgeCount(t, e, "m@a", hedgeWonPrimary) + hedgeCount(t, e, "m@a", hedgeWonHedge)
			if launched := hedgeCount(t, e, "m@a", hedgeLaunched); won != launched {
				t.Errorf("%v races won of %v launched", won, launched)
			}
		})
	}
}

func other(p string) string {
	if p == "a" {
		return "b"
	}
	return "a"
}

// TestHedgeAutoDelay: delay auto follows the primary's measured p95 time
// to first token, for streams and non-streaming answers apart, at least
// min_delay, and the catalog hint until enough are measured.
func TestHedgeAutoDelay(t *testing.T) {
	e := newHedgeEnv(t, "auto", func(h *config.HedgingPolicy) { d := config.Duration(20 * time.Millisecond); h.MinDelay = &d })
	d := e.g.current().deps["m@a"]
	// A known distribution: 1ms to 100ms, once each, in shuffled order.
	for i := range 100 {
		v := (i*37)%100 + 1
		adm, _ := d.Admit(false)
		d.Commit(adm, time.Duration(v)*time.Millisecond, true)
		d.Finish(health.Result{Stream: true})
	}
	floor := config.Duration(20 * time.Millisecond)
	pol := config.HedgingPolicyWithDefaults(config.HedgingPolicy{Enabled: true, MinDelay: &floor})
	if got, source, ok := hedgeDelay(pol, d, true, 500); !ok || got != 95*time.Millisecond || source != delayMeasured {
		t.Errorf("stream delay %v from %s (%v), want the p95, 95ms", got, source, ok)
	}
	// Non-streaming answers have no measurements and a has no hint.
	if _, _, ok := hedgeDelay(pol, d, false, 500); ok {
		t.Error("a delay without a measurement or a hint")
	}
	// A fast deployment is hedged no sooner than min_delay.
	fast := e.g.current().deps["m@b"]
	for range 30 {
		adm, _ := fast.Admit(false)
		fast.Commit(adm, time.Millisecond, true)
		fast.Finish(health.Result{Stream: true})
	}
	if got, _, _ := hedgeDelay(pol, fast, true, 500); got != 20*time.Millisecond {
		t.Errorf("fast deployment's delay %v, want min_delay", got)
	}
	// Through a request: the hedge starts after the measured p95.
	never := make(chan struct{})
	defer close(never)
	e.a.script(step{hold: never})
	res := e.chatH(true, bounded)
	if res.info.Hedge != usage.HedgeHedge || res.ann["hedge_delay_ms"] != float64(95) {
		t.Errorf("info %+v, hedge_delay_ms %v", res.info, res.ann["hedge_delay_ms"])
	}
	if c := histogramCount(t, e, "switchyard_hedge_delay_seconds", "m@a"); c != 1 {
		t.Errorf("hedge_delay_seconds count %v", c)
	}
}

// histogramCount returns the sample count of a histogram with labels.
func histogramCount(t *testing.T, e *execEnv, name string, labels ...string) uint64 {
	t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	next:
		for _, m := range mf.GetMetric() {
			for i, l := range m.GetLabel() {
				if i >= len(labels) || l.GetValue() != labels[i] {
					continue next
				}
			}
			return m.GetHistogram().GetSampleCount()
		}
	}
	return 0
}

// TestHedgeAccounting: the budget reservation covers both lanes while they
// run; the winner is charged as usual and the canceled loser's input
// estimate as estimated overhead; the usage event records the hedge.
func TestHedgeAccounting(t *testing.T) {
	in := int64(len(chatBody) / 4)
	estA, estB := (in+defaultEstOut)*1, (in+defaultEstOut)*2
	big := mustPrice(t, "10")
	e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: big}}, nil,
		hedgePolicy("5ms", nil))
	scope := e.g.current().testScopes("t1", "k1")[0]
	never := make(chan struct{})
	defer close(never)
	releaseB := make(chan struct{})
	e.a.script(step{hold: never})
	e.b.script(step{hold: releaseB})
	done := make(chan exchangeResult, 1)
	go func() { done <- e.do(EndpointChatCompletions, chatBody, bounded) }()
	waitFor(t, "the hedge to start", func() bool { return e.b.inFlightNow() == 1 })
	if spent, _ := e.store.Spent(context.Background(), scope, e.now); spent != estA+estB {
		t.Errorf("reserved %d while both lanes run, want %d + %d", spent, estA, estB)
	}
	close(releaseB)
	res := <-done
	if res.status != 200 || res.info.Hedge != usage.HedgeHedge {
		t.Fatalf("status %d, info %+v", res.status, res.info)
	}
	ev := e.sink.only(t)
	wantOverhead := money(t, fmt.Sprintf("0.%06d", in)) // a's input at 1 micro-USD per token
	if ev.Hedge != usage.HedgeHedge || ev.HedgeDelayMS != 5 || ev.Deployment != "m@b" ||
		ev.HedgeOverheadCost.Cmp(wantOverhead) != 0 || ev.OverheadCost.Cmp(wantOverhead) != 0 || !ev.UsageKnown || !ev.CostKnown {
		t.Errorf("event hedge %q delay %v deployment %s overhead %s (hedge %s), want %s", ev.Hedge, ev.HedgeDelayMS, ev.Deployment,
			ev.OverheadCost, ev.HedgeOverheadCost, wantOverhead)
	}
	spent, _ := e.store.Spent(context.Background(), scope, e.now)
	if want := ev.Cost.MicroUSDCeil() + ev.OverheadCost.MicroUSDCeil(); spent != want {
		t.Errorf("settled %d, want the winner's %s plus the overhead %s", spent, ev.Cost, ev.OverheadCost)
	}

	t.Run("a budget without room for the hedge", func(t *testing.T) {
		limit := mustPrice(t, fmt.Sprintf("0.%06d", estA+estB-1))
		e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: limit}}, nil,
			hedgePolicy("5ms", nil))
		e.a.script(step{delay: 40 * time.Millisecond})
		res := e.do(EndpointChatCompletions, chatBody, bounded)
		if res.status != 200 || res.info.Provider != "a" || res.info.Hedge != "" || e.calls() != "a=1 b=0 c=0" {
			t.Fatalf("status %d, info %+v, calls %s", res.status, res.info, e.calls())
		}
		if got := hedgeCount(t, e.execEnv, "m@a", hedgeSkippedSpend); got != 1 {
			t.Errorf("skipped_spend = %v", got)
		}
		if ev := e.sink.only(t); ev.Hedge != "" || !ev.HedgeOverheadCost.IsZero() {
			t.Errorf("event %+v", ev)
		}
	})
}

// TestHedgeLoserNotSentIsFree: a loser canceled before its request
// reached the upstream costs nothing.
func TestHedgeLoserNotSentIsFree(t *testing.T) {
	e := newAcctEnv(t, nil, budget.NewMemoryStore(), hedgePolicy("5ms", nil))
	e.a.script(step{delay: 40 * time.Millisecond})
	e.b.script(step{unsent: true, hang: true})
	res := e.do(EndpointChatCompletions, chatBody, bounded)
	if res.status != 200 || res.info.Hedge != usage.HedgePrimary {
		t.Fatalf("status %d, info %+v", res.status, res.info)
	}
	if ev := e.sink.only(t); !ev.OverheadCost.IsZero() || !ev.HedgeOverheadCost.IsZero() {
		t.Errorf("overhead %s, hedge overhead %s, want 0", ev.OverheadCost, ev.HedgeOverheadCost)
	}
}

// TestHedgeOffUnchanged: without hedging, the executor takes no hedge
// path: nothing is counted and nothing extra is logged.
func TestHedgeOffUnchanged(t *testing.T) {
	e := newExecEnv(t, fastRouting(), nil)
	e.a.script(step{delay: 20 * time.Millisecond})
	res := e.chat(true)
	if res.status != 200 || res.info.Hedge != "" || res.ann["attempt_chain"] != "m@a:ok" {
		t.Fatalf("status %d, info %+v, annotations %v", res.status, res.info, res.ann)
	}
	mfs, _ := e.reg.Gather()
	for _, mf := range mfs {
		if strings.HasPrefix(mf.GetName(), "switchyard_hedge") && len(mf.GetMetric()) > 0 {
			t.Errorf("%s has samples without hedging", mf.GetName())
		}
	}
}

// TestExplainHedging: the explanation shows the hedge plan of a policy
// that hedges: the primary, the delay and its source, the candidate.
func TestExplainHedging(t *testing.T) {
	e := newAcctEnv(t, nil, nil, hedgePolicy("auto", nil))
	explain := func() *router.HedgingInfo {
		t.Helper()
		res := e.do(EndpointExplain, chatBody, nil)
		if res.status != 200 {
			t.Fatalf("status %d %+v", res.status, res.err)
		}
		var exp router.Explanation
		if err := json.Unmarshal([]byte(res.body), &exp); err != nil {
			t.Fatal(err)
		}
		return exp.Hedging
	}
	if h := explain(); h == nil || h.Primary != "m@a" || h.Candidate != "m@b" || h.Skip != explainNoEstimate {
		t.Errorf("without latency data: %+v", h)
	}
	d := e.g.current().deps["m@a"]
	for range 20 {
		adm, _ := d.Admit(false)
		d.Commit(adm, 300*time.Millisecond, false)
		d.Finish(health.Result{})
	}
	if h := explain(); h == nil || h.DelayMs != 300 || h.DelaySource != delayMeasured || h.Skip != "" {
		t.Errorf("with latency data: %+v", h)
	}
	trip(t, e.g.current().deps["m@b"])
	if h := explain(); h == nil || h.Candidate != "m@c" {
		t.Errorf("b's breaker open: %+v", h)
	}

	off := newAcctEnv(t, nil, nil, nil)
	res := off.do(EndpointExplain, chatBody, nil)
	if strings.Contains(res.body, `"hedging"`) {
		t.Errorf("hedging explained without it: %s", res.body)
	}
}

// TestHedgeConcurrentRequests runs many hedged requests at once, the
// primaries slow: every request is served once and every slot freed.
func TestHedgeConcurrentRequests(t *testing.T) {
	e := newHedgeEnv(t, "2ms", func(h *config.HedgingPolicy) { h.BudgetRatio = 1 })
	e.a.script(step{delay: 30 * time.Millisecond})
	e.b.script(step{delay: 5 * time.Millisecond})
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			if res := e.chatH(i%2 == 0, bounded); res.status != 200 {
				t.Errorf("status %d %+v", res.status, res.err)
			}
		})
	}
	wg.Wait()
	e.slotsFree(t)
}

// TestHedgeKeepaliveAfterPrimaryFailed: when the primary fails just as a
// keep-alive falls due, the keep-alive never commits the response to the
// failed primary: the hook holds the keep-alive until the primary's
// failure is waiting, then the race handles it first, and the keep-alive
// commits to the hedge, which serves.
func TestHedgeKeepaliveAfterPrimaryFailed(t *testing.T) {
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	r.StreamKeepalive = config.Duration(40 * time.Millisecond)
	e := newExecEnv(t, r, hedgePolicy("5ms", nil))
	e.a.script(step{delay: 45 * time.Millisecond, err: err503})
	e.b.script(step{delay: 100 * time.Millisecond})
	keepaliveHook = func(r *hedgeRace) {
		deadline := time.Now().Add(5 * time.Second)
		for len(r.results) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	t.Cleanup(func() { keepaliveHook = nil })
	res := e.chat(true)
	if res.status != 200 || res.info.Provider != "b" || res.info.Hedge != usage.HedgeHedge {
		t.Fatalf("status %d, info %+v, events %v", res.status, res.info, res.events)
	}
	if last := res.events[len(res.events)-1]; last != "[DONE]" {
		t.Errorf("events %v, want b's stream", res.events)
	}
	if got := hedgeCount(t, e, "m@a", hedgeCutKeepalive); got != 0 {
		t.Errorf("cut_keepalive = %v: the healthy hedge was canceled", got)
	}
	e.slotsFree(t)
}

// TestLaneLateFailureIsNotNeutral: a lane whose own call failed with an
// upstream error before it was canceled is left for the handler to record
// as a failure (recordLate), even when the race was decided for the other
// lane meanwhile; a failure caused by the cancellation releases the lane
// as neutral at once (lose).
func TestLaneLateFailureIsNotNeutral(t *testing.T) {
	e := newHedgeEnv(t, "5ms", nil)
	g := e.g.current()
	entry := &planEntry{d: nil, health: g.deps["m@a"], prov: g.provs["a"]}
	for _, canceled := range []bool{false, true} {
		var decided atomic.Int32
		decided.Store(laneHedge)
		if !entry.prov.Acquire() {
			t.Fatal("acquire")
		}
		adm, _ := entry.health.Admit(false)
		ctx, cancel := context.WithCancel(context.Background())
		if canceled {
			cancel()
		}
		l := &lane{id: lanePrimary, e: entry, adm: adm, ctx: ctx, cancel: cancel, start: time.Now(),
			st: staged{call: func(context.Context) (*providers.Response, error) { return nil, err503 }}}
		results := make(chan *lane, 1)
		l.run(&decided, results)
		<-results
		if l.lost != canceled {
			t.Errorf("canceled=%v: lost %v", canceled, l.lost)
		}
		if !l.lost {
			// What recordLate does with it.
			l.cancel()
			entry.prov.Release()
			entry.health.Done(l.adm, health.Result{Kind: outcome(l.err)})
		}
		cancel()
		if n := entry.prov.InFlight(); n != 0 {
			t.Errorf("canceled=%v: %d slots taken", canceled, n)
		}
	}
}
