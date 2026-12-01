package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/cache"
	"switchyard/internal/config"
	"switchyard/internal/usage"
)

// withT1 authenticates ctx as t1's key k1.
func withT1(ctx context.Context) context.Context { return auth.WithPrincipal(ctx, t1) }

// streamCount returns the coalesced-stream outcomes counted.
func streamCount(t *testing.T, e *cacheEnv, outcome string) float64 {
	t.Helper()
	return metricValue(t, e.reg, "switchyard_cache_coalesced_streams_total", outcome)
}

// TestStreamCoalescing: N identical concurrent streaming misses make one
// upstream call, every client gets the same bytes, followers are
// accounted as coalesced hits, and a non-streaming request does not share
// with them.
func TestStreamCoalescing(t *testing.T) {
	const n = 12
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	release := make(chan struct{})
	e.a.script(step{hold: release})
	var wg sync.WaitGroup
	results := make([]exchangeResult, n)
	wg.Go(func() { results[0] = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.inFlightNow() == 1 })
	for i := 1; i < n; i++ {
		wg.Go(func() { results[i] = e.do(EndpointChatCompletions, streamReq, nil) })
	}
	waitFor(t, "the followers", func() bool { return e.g.cache.streams.Followers() == n-1 })
	// A non-streaming request with the same key does not share the stream.
	var json exchangeResult
	wg.Go(func() { json = e.do(EndpointChatCompletions, chatReq, nil) })
	waitFor(t, "the JSON request's call", func() bool { return e.a.inFlightNow() == 2 })
	close(release)
	wg.Wait()

	if calls := e.a.count(); calls != 2 {
		t.Errorf("%d upstream calls, want one for the streams and one for the JSON request", calls)
	}
	if json.status != 200 || json.info.Cache != cache.StatusMiss {
		t.Errorf("JSON request: status %d, info %+v", json.status, json.info)
	}
	want := strings.Join(results[0].events, "\n")
	if results[0].info.Cache != cache.StatusMiss || !strings.HasSuffix(want, "[DONE]") {
		t.Fatalf("leader: info %+v, events %v", results[0].info, results[0].events)
	}
	for i, r := range results[1:] {
		if got := strings.Join(r.events, "\n"); got != want {
			t.Errorf("follower %d got\n%s\nwant\n%s", i, got, want)
		}
		if r.status != 200 || r.info.Cache != cache.StatusCoalesced || r.info.Provider != "a" || r.info.Attempts != 0 ||
			r.info.RouteReason != reasonCacheCoalesced || r.info.UpstreamRequestID != "a-rid" {
			t.Errorf("follower %d info %+v", i, r.info)
		}
		if r.ann["cache"] != cache.StatusCoalesced || r.ann["deployment"] != "m@a" {
			t.Errorf("follower %d annotations %v", i, r.ann)
		}
	}
	if got := streamCount(t, e, coalesceServed); got != n-1 {
		t.Errorf("served = %v", got)
	}
	coalesced := 0
	for _, ev := range e.sink.events() {
		if ev.CacheStatus != usage.CacheStatusCoalesced {
			continue
		}
		coalesced++
		if !ev.Cost.IsZero() || !ev.CostKnown || ev.Deployment != "m@a" || ev.Tokens.Output != 2 || ev.Attempts != 0 {
			t.Errorf("follower event %+v", ev)
		}
	}
	if coalesced != n-1 {
		t.Errorf("%d coalesced usage events, want %d", coalesced, n-1)
	}
}

// TestStreamCoalescingLateFollower: a follower that joins once the
// leader's stream has started (here with keep-alives) replays it from the
// start, then follows it live: same bytes, keep-alives included.
func TestStreamCoalescingLateFollower(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, func(c *config.Config) {
		c.Routing.StreamKeepalive = config.Duration(5 * time.Millisecond)
	})
	release := make(chan struct{})
	e.a.script(step{hold: release})
	var leader, late exchangeResult
	var wg sync.WaitGroup
	wg.Go(func() { leader = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.inFlightNow() == 1 })
	time.Sleep(30 * time.Millisecond) // several keep-alives
	wg.Go(func() { late = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	close(release)
	wg.Wait()
	if e.a.count() != 1 {
		t.Errorf("calls %s", e.calls())
	}
	got, want := strings.Join(late.events, "\n"), strings.Join(leader.events, "\n")
	if got != want || !strings.HasPrefix(want, ": keep-alive") || !strings.HasSuffix(want, "[DONE]") {
		t.Errorf("follower got\n%s\nleader got\n%s", got, want)
	}
}

// TestStreamCoalescingOverflow: once the shared buffer passes
// cache.max_entry_bytes, a new identical request makes its own call.
func TestStreamCoalescingOverflow(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, func(c *config.Config) { c.Cache.MaxEntryBytes = 200 })
	pause := make(chan struct{})
	e.a.script(step{pause: pause, pauseAt: 3}, step{})
	var wg sync.WaitGroup
	var leader exchangeResult
	wg.Go(func() { leader = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 && e.a.inFlightNow() == 0 })
	time.Sleep(10 * time.Millisecond) // the leader sends its first 3 chunks, about 450 bytes
	own := e.do(EndpointChatCompletions, streamReq, nil)
	close(pause)
	wg.Wait()
	if leader.status != 200 || own.status != 200 || own.info.Cache != cache.StatusMiss || e.a.count() != 2 {
		t.Fatalf("leader %d, own %d %+v, calls %s", leader.status, own.status, own.info, e.calls())
	}
	if got := streamCount(t, e, coalesceOverflow); got != 1 {
		t.Errorf("overflow = %v", got)
	}
}

// slowExchange blocks its first Send until gate is closed.
type slowExchange struct {
	hdrExchange
	gate  chan struct{}
	sends int
}

func (x *slowExchange) Send(data []byte) error {
	if x.sends++; x.sends == 1 {
		<-x.gate
	}
	return x.hdrExchange.Send(data)
}

// TestStreamCoalescingLag: a follower whose client reads too slowly falls
// behind the shared buffer's window, and its stream ends with an error
// event.
func TestStreamCoalescingLag(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, func(c *config.Config) { c.Cache.MaxEntryBytes = 200 })
	release := make(chan struct{})
	pause := make(chan struct{})
	e.a.script(step{hold: release, pause: pause, pauseAt: 1})
	var wg sync.WaitGroup
	wg.Go(func() { e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.inFlightNow() == 1 })
	gate := make(chan struct{})
	slow := &slowExchange{hdrExchange: hdrExchange{recExchange: recExchange{body: []byte(streamReq)}}, gate: gate}
	wg.Go(func() {
		ctx, _ := annotated(e.logs)
		e.g.ChatCompletions(withT1(ctx), slow)
	})
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	close(release)
	time.Sleep(10 * time.Millisecond) // the follower is blocked on its first event
	close(pause)
	time.Sleep(10 * time.Millisecond) // the leader's stream overflows the window
	close(gate)
	wg.Wait()
	evs := slow.res.events
	if len(evs) == 0 || !strings.Contains(evs[len(evs)-1], codeCoalescedInterrupted) {
		t.Fatalf("follower events %v", evs)
	}
	if got := streamCount(t, e, coalesceLagged); got != 1 {
		t.Errorf("lagged = %v", got)
	}
}

// TestStreamCoalescingLeaderFails: when the leader is answered with an
// error before its stream starts, each follower makes its own call.
func TestStreamCoalescingLeaderFails(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	release := make(chan struct{})
	e.a.script(step{hold: release, err: err400}, step{})
	var wg sync.WaitGroup
	results := make([]exchangeResult, 3)
	wg.Go(func() { results[0] = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.inFlightNow() == 1 })
	for i := 1; i < 3; i++ {
		wg.Go(func() { results[i] = e.do(EndpointChatCompletions, streamReq, nil) })
	}
	waitFor(t, "the followers", func() bool { return e.g.cache.streams.Followers() == 2 })
	close(release)
	wg.Wait()
	if results[0].status != 400 || results[1].status != 200 || results[2].status != 200 || e.a.count() != 3 {
		t.Fatalf("statuses %d %d %d, calls %s", results[0].status, results[1].status, results[2].status, e.calls())
	}
	if got := streamCount(t, e, coalesceLeaderFailed); got != 2 {
		t.Errorf("leader_failed = %v", got)
	}
}

// goneExchange fails every Send after the first.
type goneExchange struct {
	hdrExchange
	sends int
}

func (x *goneExchange) Send(data []byte) error {
	if x.sends++; x.sends > 1 {
		return errors.New("client gone")
	}
	return x.hdrExchange.Send(data)
}

// TestStreamCoalescingLeaderGone: the leader's client going away
// mid-stream (a failed write) with a follower attached hands the stream
// over: the follower gets the whole stream, and the leader's request ends
// as client_disconnected.
func TestStreamCoalescingLeaderGone(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	release := make(chan struct{})
	e.a.script(step{hold: release})
	var wg sync.WaitGroup
	gone := &goneExchange{hdrExchange: hdrExchange{recExchange: recExchange{body: []byte(streamReq)}}}
	wg.Go(func() {
		ctx, _ := annotated(e.logs)
		e.g.ChatCompletions(withT1(ctx), gone)
	})
	waitFor(t, "the leader's call", func() bool { return e.a.inFlightNow() == 1 })
	var follower exchangeResult
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	close(release)
	wg.Wait()
	if got := strings.Join(follower.events, "\n"); !strings.HasSuffix(got, "[DONE]") || len(follower.events) != 4 {
		t.Fatalf("follower events %v, want the whole stream", follower.events)
	}
	if got := streamCount(t, e, coalesceHandedOff); got != 1 {
		t.Errorf("handed_off = %v", got)
	}
	if got := streamCount(t, e, coalesceServed); got != 1 {
		t.Errorf("served = %v", got)
	}
	e.slotsFree(t)
}
