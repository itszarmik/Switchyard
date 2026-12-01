package gateway

import (
	"context"
	"fmt"
	"net/http/httptrace"
	"testing"
	"time"

	"switchyard/internal/budget"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/schema"
	"switchyard/internal/usage"
)

// Regression tests from the P15 review: hedge accounting.

// ctxBlind is a chat adapter whose non-streaming call ignores its context
// (as a response already read in full can no longer be canceled): it
// marks the request sent, waits for rel, then answers in full with u.
type ctxBlind struct {
	*scripted
	rel chan struct{}
	u   schema.Usage
}

func (a *ctxBlind) Chat(ctx context.Context, _ *providers.Request) (*providers.Response, error) {
	if tr := httptrace.ContextClientTrace(ctx); tr != nil && tr.WroteRequest != nil {
		tr.WroteRequest(httptrace.WroteRequestInfo{})
	}
	<-a.rel
	u := a.u
	return &providers.Response{Status: 200, Body: []byte(defaultChat), UpstreamRequestID: "a-rid", TTFT: time.Millisecond, Usage: &u}, nil
}

// TestHedgeJSONLoserChargedExactUsage: when both JSON lanes
// complete (the commit point of JSON is the whole answer) and the primary
// loses the compare-and-swap, the primary's full answer was billed by its
// provider and its exact usage is in hand (l.resp.Usage), yet recordLoser
// charges only its estimated input as overhead.
func TestHedgeJSONLoserChargedExactUsage(t *testing.T) {
	e := newAcctEnv(t, nil, budget.NewMemoryStore(), hedgePolicy("5ms", nil))
	blind := &ctxBlind{scripted: e.a, rel: make(chan struct{}), u: schema.Usage{PromptTokens: 1000, CompletionTokens: 5000, TotalTokens: 6000}}
	e.g.current().adapters["a"] = blind
	done := make(chan exchangeResult, 1)
	go func() { done <- e.do(EndpointChatCompletions, chatBody, bounded) }()
	waitFor(t, "the hedge's answer", func() bool { return e.b.count() == 1 })
	time.Sleep(50 * time.Millisecond) // b has won the race
	close(blind.rel)                  // a's full answer arrives: it loses
	res := <-done
	if res.status != 200 || res.info.Hedge != usage.HedgeHedge {
		t.Fatalf("status %d, info %+v", res.status, res.info)
	}
	ev := e.sink.only(t)
	// a's prices are 1 USD per million tokens in and out.
	actual := money(t, "0.006000")
	if ev.OverheadCost.Cmp(actual) != 0 {
		t.Errorf("loser that answered in full (1000 in + 5000 out at m@a) charged overhead %s (hedge overhead %s), want its exact cost %s",
			ev.OverheadCost, ev.HedgeOverheadCost, actual)
	}
}

// TestHedgeUnsentHedgeFreeWhenUnserved: a hedge that failed
// before reaching its upstream (a dial failure) must cost nothing, as
// TestHedgeLoserNotSentIsFree asserts for a served request. When the
// request is then not served (the primary times out after reaching its
// upstream), settle charges adm.Charged(), which holds the primary's and
// the hedge's estimates summed, so the unsent hedge's whole estimate is
// spent.
func TestHedgeUnsentHedgeFreeWhenUnserved(t *testing.T) {
	in := int64(len(chatBody) / 4)
	estA, estB := (in+defaultEstOut)*1, (in+defaultEstOut)*2
	big := mustPrice(t, "10")
	e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: big}}, nil,
		hedgePolicy("5ms", nil))
	scope := e.g.current().testScopes("t1", "k1")[0]
	e.a.script(step{hang: true})
	e.b.script(step{unsent: true, err: errTransport})
	res := e.do(EndpointChatCompletions, chatBody, hdr(HeaderTimeoutMs, "300"))
	if res.status != 504 {
		t.Fatalf("status %d, info %+v, calls %s", res.status, res.info, e.calls())
	}
	spent, _ := e.store.Spent(context.Background(), scope, e.now)
	if spent != estA {
		t.Errorf("settled %d micro-USD, want %d (the primary's estimate; the hedge never reached its upstream, est %d)", spent, estA, estB)
	}
}

// TestHedgeKeepaliveCutNotChargedTwice: a keep-alive decides the race for
// the primary and cancels the hedge after it reached its upstream; the
// primary then fails, unserved. The hedge's input estimate is added as
// overhead (recordLoser) on top of adm.Charged(), which already holds the
// hedge's whole estimate: the hedge is charged twice.
func TestHedgeKeepaliveCutNotChargedTwice(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`
	in := int64(len(body) / 4)
	estA, estB := (in+defaultEstOut)*1, (in+defaultEstOut)*2
	big := mustPrice(t, "10")
	e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: big}}, nil,
		func(c *config.Config) {
			hedgePolicy("5ms", nil)(c)
			c.Routing.StreamKeepalive = config.Duration(40 * time.Millisecond)
		})
	scope := e.g.current().testScopes("t1", "k1")[0]
	e.a.script(step{hang: true})
	e.b.script(step{hang: true})
	res := e.do(EndpointChatCompletions, body, hdr(HeaderTimeoutMs, "300"))
	if hedgeCount(t, e.execEnv, "m@a", hedgeCutKeepalive) != 1 {
		t.Fatalf("no cut_keepalive: status %d, info %+v, events %v, calls %s", res.status, res.info, res.events, e.calls())
	}
	ev := e.sink.only(t)
	spent, _ := e.store.Spent(context.Background(), scope, e.now)
	inB := in * 2
	t.Logf("estA %d estB %d inB %d; settled %d; event overhead %s hedge overhead %s", estA, estB, inB, spent, ev.OverheadCost, ev.HedgeOverheadCost)
	if spent != estA+inB {
		t.Errorf("settled %d micro-USD, want %d: the primary's estimate %d plus the canceled hedge's input %d as overhead, once",
			spent, estA+inB, estA, inB)
	}
}

// TestHedgeReservationReleasedOnBudgetRace: the hedge budget is taken
// before the reservation, so a request that took the last hedge between
// this one's check and its take leaves nothing reserved (the review's
// race, made deterministic by taking the hedge from the budget store's
// Delta: it now runs after the take, so the steal finds the budget spent
// and the hedge starts). And a reservation the budget refuses gives the
// hedge back and reserves nothing, so an unserved request settles only
// the primary's estimate.
func TestHedgeReservationReleasedOnBudgetRace(t *testing.T) {
	in := int64(len(chatBody) / 4)
	estA, estB := (in+defaultEstOut)*1, (in+defaultEstOut)*2

	t.Run("steal after the take", func(t *testing.T) {
		big := mustPrice(t, "10")
		st := &stealingStore{Store: budget.NewMemoryStore()}
		e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: big}}, st,
			hedgePolicy("5ms", nil))
		stolen := true
		st.steal = func() { stolen = e.g.current().deps["m@a"].TryHedge(0.05) }
		never := make(chan struct{})
		defer close(never)
		e.a.script(step{hold: never})
		res := e.do(EndpointChatCompletions, chatBody, bounded)
		if res.status != 200 || res.info.Hedge != usage.HedgeHedge || stolen {
			t.Fatalf("status %d, info %+v, the concurrent take succeeded: %v", res.status, res.info, stolen)
		}
	})

	t.Run("refused reservation", func(t *testing.T) {
		limit := mustPrice(t, fmt.Sprintf("0.%06d", estA+estB-1))
		e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: limit}}, nil,
			hedgePolicy("5ms", nil))
		scope := e.g.current().testScopes("t1", "k1")[0]
		e.a.script(step{hang: true})
		res := e.do(EndpointChatCompletions, chatBody, hdr(HeaderTimeoutMs, "200"))
		if res.status != 504 || hedgeCount(t, e.execEnv, "m@a", hedgeSkippedSpend) != 1 {
			t.Fatalf("status %d, skipped_spend %v, calls %s", res.status, hedgeCount(t, e.execEnv, "m@a", hedgeSkippedSpend), e.calls())
		}
		spent, _ := e.store.Spent(context.Background(), scope, e.now)
		if spent != estA {
			t.Errorf("settled %d micro-USD, want %d: nothing is reserved for a hedge that did not start", spent, estA)
		}
		// The hedge the refused reservation took was given back: the
		// window's one hedge is still there.
		if !e.g.current().deps["m@a"].CanHedge(0.05) {
			t.Error("the refused hedge was not given back to the hedge budget")
		}
	})
}

// stealingStore calls steal before each Delta, once.
type stealingStore struct {
	budget.Store
	steal func()
	done  bool
}

func (s *stealingStore) Delta(ctx context.Context, adm *budget.Admission, extra int64, now time.Time) error {
	if !s.done && s.steal != nil {
		s.done = true
		s.steal()
	}
	return s.Store.Delta(ctx, adm, extra, now)
}
