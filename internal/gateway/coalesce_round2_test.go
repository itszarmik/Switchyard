package gateway

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/cache"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/providers/openai"
	"switchyard/test/fakeupstream"
)

// Regression tests from the P15 review, round 2.

// TestHedgeUnservedFallbackAfterRaceCharged: after a race whose
// lanes both failed (the hedge before reaching its upstream, the primary
// with a 429 that is not billable), the plan falls back to c, whose
// estimate (3 × the input and output estimate) equals the charge so far
// (a's estimate plus the hedge's reservation), so chargeFallback adds
// nothing. c times out after reaching its upstream; the request is not
// served. unservedCharge settles adm.Charged() minus the hedge's
// reservation, which is a's estimate, not c's, the attempt that may have
// been billed.
func TestHedgeUnservedFallbackAfterRaceCharged(t *testing.T) {
	in := int64(len(chatBody) / 4)
	estA, estC := (in+defaultEstOut)*1, (in+defaultEstOut)*3
	big := mustPrice(t, "10")
	e := newAcctEnv(t, []config.Budget{{Scope: config.BudgetScopeTenant, Window: config.BudgetWindowDay, LimitUSD: big}}, nil,
		hedgePolicy("5ms", nil))
	scope := e.g.current().testScopes("t1", "k1")[0]
	e.a.script(step{delay: 30 * time.Millisecond, err: rateLimited(0)})
	e.b.script(step{unsent: true, err: errTransport})
	e.c.script(step{hang: true})
	res := e.do(EndpointChatCompletions, chatBody, hdr(HeaderTimeoutMs, "300"))
	if res.status != 504 || e.calls() != "a=1 b=1 c=1" {
		t.Fatalf("status %d, calls %s, chain %v", res.status, e.calls(), res.ann["attempt_chain"])
	}
	spent, _ := e.store.Spent(context.Background(), scope, e.now)
	if spent < estC {
		t.Errorf("settled %d micro-USD (a's estimate is %d), want at least c's estimate %d: c reached its upstream and may have been billed", spent, estA, estC)
	}
}

// TestCoalescedFlightCappedAtLeaderDeadline (the review's round-2 R2
// probe, renamed: it involves no hand-over): a stream of identical
// requests arriving every 50ms, each with routing.request_timeout (1s),
// cannot keep a flight alive past its leader's deadline. Those arriving
// within a tenth of the timeout follow and are cut at the leader's
// deadline; later ones make their own calls (counted deadline). The
// leader's request ends at its deadline.
func TestCoalescedFlightCappedAtLeaderDeadline(t *testing.T) {
	const timeout = time.Second
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, func(c *config.Config) {
		c.Routing.RequestTimeout = config.Duration(timeout)
	})
	gate := make(chan struct{})
	defer close(gate)
	e.g.current().adapters["a"] = &ctxStreamer{scripted: e.a, gate: gate}
	start := time.Now()
	leaderDone := make(chan time.Duration, 1)
	go func() { e.do(EndpointChatCompletions, streamReq, nil); leaderDone <- time.Since(start) }()
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { e.do(EndpointChatCompletions, streamReq, nil) })
		time.Sleep(timeout / 20)
	}
	var d time.Duration
	select {
	case d = <-leaderDone:
	case <-time.After(4 * timeout):
		t.Fatalf("the leader's request is still running after %v, its deadline being %v", time.Since(start).Round(time.Millisecond), timeout)
	}
	if d > 2*timeout {
		t.Errorf("the leader's request ended after %v, past its deadline %v", d, timeout)
	}
	wg.Wait()
	if streamCount(t, e, coalesceDeadline) == 0 || streamCount(t, e, coalesceServed) == 0 {
		t.Errorf("served %v, deadline %v: want both early followers and late requests", streamCount(t, e, coalesceServed), streamCount(t, e, coalesceDeadline))
	}
}

// TestCoalescedHandOffRealAdapter (the review's round-2 probe, adapted to
// a hand-over by disconnect): through the real OpenAI adapter (its own
// first-token and idle timeouts, the HTTP transport), the leader's client
// goes away mid-stream with a follower attached; the follower gets the
// whole stream and the upstream never sees its client go.
func TestCoalescedHandOffRealAdapter(t *testing.T) {
	f := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(f.Close)
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	ad, err := openai.New(config.Provider{ID: "a", Type: "openai", BaseURL: f.BaseURL(), APIKey: config.NewSecret("sk-test")}, providers.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ad.CloseIdleConnections)
	e.g.current().adapters["a"] = ad
	f.Script(fakeupstream.Behavior{TTFT: 20 * time.Millisecond, ChunkDelay: 100 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(150*time.Millisecond, cancel) // the client goes away
	var wg sync.WaitGroup
	var leader, follower exchangeResult
	wg.Go(func() { leader = e.doCtx(ctx, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return len(f.Requests()) == 1 })
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	wg.Wait()
	reqs := f.Requests()
	t.Logf("leader events %d (last %q), follower events %d (cache %s); upstream requests %d, client gone %v",
		len(leader.events), lastEvent(leader.events), len(follower.events), follower.info.Cache, len(reqs), !reqs[0].ClientGoneAt.IsZero())
	if follower.info.Cache != cache.StatusCoalesced || !strings.HasSuffix(strings.Join(follower.events, "\n"), "[DONE]") {
		t.Errorf("follower did not get the whole stream: %v", follower.events)
	}
	if len(reqs) != 1 || !reqs[0].ClientGoneAt.IsZero() {
		t.Error("the upstream saw its client go although a follower was attached")
	}
}

func lastEvent(evs []string) string {
	if len(evs) == 0 {
		return ""
	}
	s := evs[len(evs)-1]
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// stampExchange records when each Send happened.
type stampExchange struct {
	hdrExchange
	mu    sync.Mutex
	start time.Time
	at    []time.Duration
}

func (x *stampExchange) Send(data []byte) error {
	x.mu.Lock()
	x.at = append(x.at, time.Since(x.start))
	x.mu.Unlock()
	return x.hdrExchange.Send(data)
}

// TestCoalescedLeaderEndsAtItsDeadline (the review's round-2 R1 probe,
// adapted): a request whose 200ms deadline passes while the upstream
// stalls for a second ends at its deadline with its error event, even
// with an identical request arriving meanwhile: that request, with the
// whole request timeout, does not follow a leader whose deadline would
// cost it far more than a tenth of its time, so it serves itself (two
// upstream calls), and nothing can hold the short request's response
// open. Without coalescing the stream would end the same way.
func TestCoalescedLeaderEndsAtItsDeadline(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	e.g.current().adapters["a"] = &ctxStreamer{scripted: e.a, gate: gate}
	x := &stampExchange{hdrExchange: hdrExchange{recExchange: recExchange{body: []byte(streamReq)}, header: hdr(HeaderTimeoutMs, "200")}, start: time.Now()}
	leaderDone := make(chan time.Duration, 1)
	go func() {
		ctx, _ := annotated(e.logs)
		e.g.ChatCompletions(withT1(ctx), x)
		leaderDone <- time.Since(x.start)
	}()
	waitFor(t, "the first call", func() bool { return e.a.count() == 1 })
	var wg sync.WaitGroup
	var other exchangeResult
	wg.Go(func() { other = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the second call", func() bool { return e.a.count() == 2 })
	var d time.Duration
	select {
	case d = <-leaderDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the short request did not end")
	}
	close(gate)
	wg.Wait()
	x.mu.Lock()
	defer x.mu.Unlock()
	t.Logf("short request sends at %v; its response ended at %v (deadline 200ms)", x.at, d.Round(time.Millisecond))
	if d > 600*time.Millisecond {
		t.Errorf("the short request's response ended %v after it started, its deadline being 200ms", d.Round(time.Millisecond))
	}
	if evs := x.res.events; len(evs) == 0 || !strings.Contains(evs[len(evs)-1], `"error"`) {
		t.Errorf("short request events %v, want its deadline's error event", evs)
	}
	if !strings.HasSuffix(strings.Join(other.events, "\n"), "[DONE]") {
		t.Errorf("other request events %v", other.events)
	}
}

func TestFiltered(t *testing.T) {
	for _, tc := range []struct {
		data string
		want bool
	}{
		{`{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`, true},
		{`{"choices":[{"index":0,"delta":{},"finish_reason": "content_filter"}]}`, true},
		{"{\"choices\":[{\"finish_reason\" :\n\t\"content_filter\"}]}", true},
		{`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"delta":{"content":"about content_filter"},"finish_reason":null}]}`, false},
		{`{"choices":[{"delta":{"content":"\"finish_reason\" is"}, "finish_reason": "stop"}]}`, false},
	} {
		if got := filtered([]byte(tc.data)); got != tc.want {
			t.Errorf("filtered(%s) = %v, want %v", tc.data, got, tc.want)
		}
	}
}

// TestCoalescedHandOffEndsAtCap: a leader whose client went away hands
// its stream over, but the flight still ends at the leader's deadline,
// the cap: the follower gets the leader's timeout error event, the
// leader's request ends then, and each request records exactly one
// usage event.
func TestCoalescedHandOffEndsAtCap(t *testing.T) {
	const timeout = 300 * time.Millisecond
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, func(c *config.Config) {
		c.Routing.RequestTimeout = config.Duration(timeout)
	})
	gate := make(chan struct{})
	defer close(gate)
	e.g.current().adapters["a"] = &ctxStreamer{scripted: e.a, gate: gate}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	leaderDone := make(chan time.Duration, 1)
	go func() { e.doCtx(ctx, streamReq, nil); leaderDone <- time.Since(start) }()
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	var follower exchangeResult
	var wg sync.WaitGroup
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	cancel() // hand over
	var d time.Duration
	select {
	case d = <-leaderDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the handed-over leader's request never ended")
	}
	wg.Wait()
	if d > 2*timeout {
		t.Errorf("the handed-over flight ended after %v, past its cap %v", d, timeout)
	}
	if last := follower.events[len(follower.events)-1]; !strings.Contains(last, `"error"`) || strings.Contains(last, codeCoalescedInterrupted) {
		t.Errorf("follower events %v, want the leader's timeout error event last", follower.events)
	}
	if n := len(e.sink.events()); n != 2 {
		t.Errorf("%d usage events, want one per request", n)
	}
	if got := streamCount(t, e, coalesceHandedOff); got != 1 {
		t.Errorf("handed_off = %v", got)
	}
	e.slotsFree(t)
}

// TestCoalescedLeaderChoice (the review's round-3 probe, adapted to the
// decided rule): any request may lead, and a request follows only when
// the leader's deadline costs it at most a tenth of its own timeout.
func TestCoalescedLeaderChoice(t *testing.T) {
	t.Run("short first, then full", func(t *testing.T) {
		e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
		release := make(chan struct{})
		e.a.script(step{hold: release})
		var wg sync.WaitGroup
		res := make([]exchangeResult, 3)
		wg.Go(func() { res[0] = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "5000")) })
		waitFor(t, "the short request's call", func() bool { return e.a.inFlightNow() == 1 })
		wg.Go(func() { res[1] = e.do(EndpointChatCompletions, streamReq, nil) })
		waitFor(t, "the full request's call", func() bool { return e.a.inFlightNow() == 2 })
		wg.Go(func() { res[2] = e.do(EndpointChatCompletions, streamReq, nil) })
		waitFor(t, "the third request's call", func() bool { return e.a.inFlightNow() == 3 })
		close(release)
		wg.Wait()
		// The short request leads; the full ones, whose 10m would be cut
		// to 5s, serve themselves.
		if e.a.count() != 3 || streamCount(t, e, coalesceDeadline) != 2 {
			t.Errorf("calls %d, deadline %v; want 3 and 2", e.a.count(), streamCount(t, e, coalesceDeadline))
		}
	})
	t.Run("every client sends a shorter timeout", func(t *testing.T) {
		e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
		release := make(chan struct{})
		e.a.script(step{hold: release})
		var wg sync.WaitGroup
		res := make([]exchangeResult, 5)
		for i := range 5 {
			wg.Go(func() { res[i] = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "60000")) })
		}
		waitFor(t, "the followers", func() bool { return e.g.cache.streams.Followers() == 4 })
		close(release)
		wg.Wait()
		t.Logf("5 identical concurrent streams with X-Switchyard-Timeout-Ms 60000 (request_timeout %v): %d upstream calls",
			e.g.current().routing.RequestTimeout.Std(), e.a.count())
		if e.a.count() != 1 {
			t.Errorf("%d upstream calls, want 1", e.a.count())
		}
		for i, r := range res {
			if !strings.HasSuffix(strings.Join(r.events, "\n"), "[DONE]") {
				t.Errorf("request %d events %v", i, r.events)
			}
		}
	})
}

// TestCoalescedFollowerCutAtLeaderDeadline: a follower within the tenth's
// tolerance joins, and is cut at the leader's deadline (its own being a
// little later) with the timeout error event a stream gets at its
// deadline, logged as a timeout.
func TestCoalescedFollowerCutAtLeaderDeadline(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	defer close(gate)
	e.g.current().adapters["a"] = &ctxStreamer{scripted: e.a, gate: gate}
	var wg sync.WaitGroup
	var leader, follower exchangeResult
	wg.Go(func() { leader = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "1000")) })
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	time.Sleep(30 * time.Millisecond)
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "1000")) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	wg.Wait()
	if follower.info.Cache != cache.StatusCoalesced || follower.ann["error_code"] != codeTimeout {
		t.Errorf("follower cache %s, error_code %v", follower.info.Cache, follower.ann["error_code"])
	}
	fl, ll := follower.events[len(follower.events)-1], leader.events[len(leader.events)-1]
	if !strings.Contains(fl, `"error"`) || fl != ll {
		t.Errorf("follower's last event %s, leader's %s: want the leader's timeout error event", fl, ll)
	}
	if e.a.count() != 1 {
		t.Errorf("upstream calls %d", e.a.count())
	}
}

// TestLeadCtxNoGoroutine: contexts derived below the leader's context,
// through value contexts as the adapters and the HTTP transport derive
// them, register with it as with any standard context, without a
// goroutine of their own; and they end with the leader's own error.
func TestLeadCtxNoGoroutine(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c := &leadCtx{parent: parent, onParentDone: func() {}}
	defer c.end()
	type key struct{}
	runtime.GC()
	before := runtime.NumGoroutine()
	var children []context.Context
	for range 20 {
		child, cc := context.WithCancel(context.WithValue(c, key{}, 1))
		defer cc()
		children = append(children, child)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("%d goroutines for 20 derived contexts", after-before)
	}
	<-children[0].Done()
	if err := children[0].Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("derived context ended with %v, want the leader's deadline", err)
	}
	// Unwatched, it follows its parent at no cost.
	p2, cancel2 := context.WithCancel(context.Background())
	u := &leadCtx{parent: p2, onParentDone: func() {}}
	cancel2()
	if !errors.Is(u.Err(), context.Canceled) {
		t.Errorf("unwatched leader context: %v", u.Err())
	}
}
