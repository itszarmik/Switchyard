package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/cache"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/schema"
	"switchyard/internal/usage"
)

// Regression tests from the P15 review: streaming coalescing hand-over.

// ctxStream is a scripted stream whose second chunk waits for gate or the
// call's context, failing as the adapters do (timeout on a deadline,
// canceled otherwise).
type ctxStream struct {
	scriptStream
	a    *scripted
	ctx  context.Context
	gate <-chan struct{}
}

func (s *ctxStream) Next() (*schema.ChatChunk, error) {
	if s.i == 1 {
		select {
		case <-s.gate:
		case <-s.ctx.Done():
			s.a.mu.Lock()
			s.a.canceled++
			s.a.mu.Unlock()
			kind := providers.KindCanceled
			if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
				kind = providers.KindTimeout
			}
			return nil, &providers.Error{Kind: kind, Message: "context done"}
		}
	}
	return s.scriptStream.Next()
}

// ctxStreamer serves chat streams as ctxStream.
type ctxStreamer struct {
	*scripted
	gate <-chan struct{}
}

func (a *ctxStreamer) ChatStream(ctx context.Context, _ *providers.Request) (providers.Stream, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return &ctxStream{scriptStream: scriptStream{chunks: defaultChunks}, a: a.scripted, ctx: ctx, gate: a.gate}, nil
}

// ctxStreamer also counts the streams whose context ended.
func (a *ctxStreamer) canceledStreams() int { return a.cancels() }

// TestCoalescedFollowerOutlivesLeaderDeadline (the review's first-round
// probe, adapted): a request with a short deadline of its own leads, and
// an identical request with a much longer one arriving while its upstream
// stalls does not follow it (the leader's deadline would cost it far more
// than a tenth of its own time): it makes its own call and gets the whole
// stream, while the short request ends at its deadline with the error
// event, as without coalescing.
func TestCoalescedFollowerOutlivesLeaderDeadline(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	up := &ctxStreamer{scripted: e.a, gate: gate}
	e.g.current().adapters["a"] = up
	var wg sync.WaitGroup
	var short, other exchangeResult
	wg.Go(func() { short = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "200")) })
	waitFor(t, "the short request's call", func() bool { return e.a.count() == 1 })
	wg.Go(func() { other = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the other request's own call", func() bool { return e.a.count() == 2 })
	if n := e.g.cache.streams.Followers(); n != 0 {
		t.Errorf("%d followers of a leader whose deadline is far earlier than theirs", n)
	}
	time.Sleep(300 * time.Millisecond) // the short deadline passes while the upstream waits on gate
	close(gate)
	wg.Wait()
	if other.info.Cache != cache.StatusMiss || !strings.HasSuffix(strings.Join(other.events, "\n"), "[DONE]") {
		t.Errorf("other request events %v (cache %s), want its own whole stream", other.events, other.info.Cache)
	}
	if last := short.events[len(short.events)-1]; !strings.Contains(last, `"error"`) {
		t.Errorf("short request events %v, want its deadline's error event", short.events)
	}
}

// TestCoalescedLeaderDisconnectHandsOver: the leader's client going away
// mid-stream with a follower attached does not stop the stream: the
// follower completes, the upstream is not canceled before its end, and
// the leader's request, which pays, records the whole usage.
func TestCoalescedLeaderDisconnectHandsOver(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	up := &ctxStreamer{scripted: e.a, gate: gate}
	e.g.current().adapters["a"] = up
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var follower exchangeResult
	wg.Go(func() { e.doCtx(ctx, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	time.Sleep(20 * time.Millisecond)
	cancel() // the leader's client goes away
	time.Sleep(20 * time.Millisecond)
	if up.canceledStreams() != 0 {
		t.Fatal("the upstream was canceled with a follower attached")
	}
	close(gate)
	wg.Wait()
	if !strings.HasSuffix(strings.Join(follower.events, "\n"), "[DONE]") {
		t.Errorf("follower events %v", follower.events)
	}
	var leaderEv *usage.Event
	for _, ev := range e.sink.events() {
		if ev.CacheStatus == usage.CacheStatusMiss {
			leaderEv = ev
		}
	}
	if leaderEv == nil || leaderEv.Tokens.Output != 2 || !leaderEv.UsageKnown || !leaderEv.CostKnown {
		t.Errorf("leader's usage event %+v, want the whole stream's usage", leaderEv)
	}
	e.slotsFree(t)
}

// TestCoalescedLeaderDisconnectAlone: without a follower, a leader whose
// client goes away stops its upstream at once, as without coalescing.
func TestCoalescedLeaderDisconnectAlone(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	defer close(gate)
	up := &ctxStreamer{scripted: e.a, gate: gate}
	e.g.current().adapters["a"] = up
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.doCtx(ctx, streamReq, nil); close(done) }()
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the leader's request did not end when its client went away")
	}
	if up.canceledStreams() != 1 {
		t.Errorf("canceled upstream streams %d, want 1", up.canceledStreams())
	}
	e.slotsFree(t)
}

// TestCoalescedHandOffNoLeak: hand-overs whose followers all leave stop
// the upstream and leave no goroutine or slot behind.
func TestCoalescedHandOffNoLeak(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	defer close(gate)
	up := &ctxStreamer{scripted: e.a, gate: gate}
	e.g.current().adapters["a"] = up
	runtime.GC()
	before := runtime.NumGoroutine()
	for i := range 10 {
		body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi %d"}],"stream":true}`, i)
		lctx, lcancel := context.WithCancel(context.Background())
		fctx, fcancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { e.doCtxBody(lctx, body) })
		waitFor(t, "the leader's call", func() bool { return e.a.count() == i+1 })
		wg.Go(func() { e.doCtxBody(fctx, body) })
		waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
		lcancel() // hand over
		time.Sleep(10 * time.Millisecond)
		fcancel() // the last follower leaves: the upstream stops
		wg.Wait()
	}
	if up.canceledStreams() != 10 {
		t.Errorf("canceled upstream streams %d, want 10", up.canceledStreams())
	}
	waitFor(t, "goroutines to settle", func() bool { return runtime.NumGoroutine() <= before+2 })
	e.slotsFree(t)
}

// doCtx serves a chat request as t1 under ctx, as a client whose context
// is canceled when it goes away.
func (e *cacheEnv) doCtx(ctx context.Context, body string, h http.Header) exchangeResult {
	ann := &reqctx.Annotations{}
	ctx = reqctx.WithAnnotations(reqctx.WithLogger(ctx, slog.New(slog.NewJSONHandler(e.logs, nil))), ann)
	x := &hdrExchange{recExchange: recExchange{body: []byte(body)}, header: h}
	e.g.ChatCompletions(withT1(ctx), x)
	x.res.ann = annotations(ann)
	return x.res
}

// doCtxBody is doCtx without headers.
func (e *cacheEnv) doCtxBody(ctx context.Context, body string) exchangeResult {
	return e.doCtx(ctx, body, nil)
}

// TestCoalescedFollowerDeadline: a follower whose own deadline passes
// while it streams ends with the error event a stream gets at its
// deadline, logged as a timeout; the leader carries on.
func TestCoalescedFollowerDeadline(t *testing.T) {
	e := newCacheEnv(t, exactOn, nil, CacheOptions{}, nil)
	gate := make(chan struct{})
	e.g.current().adapters["a"] = &ctxStreamer{scripted: e.a, gate: gate}
	var wg sync.WaitGroup
	var leader, follower exchangeResult
	wg.Go(func() { leader = e.do(EndpointChatCompletions, streamReq, nil) })
	waitFor(t, "the leader's call", func() bool { return e.a.count() == 1 })
	wg.Go(func() { follower = e.do(EndpointChatCompletions, streamReq, hdr(HeaderTimeoutMs, "150")) })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	done := make(chan struct{})
	go func() {
		for e.g.cache.streams.Followers() != 0 {
			time.Sleep(time.Millisecond)
		}
		close(done)
	}()
	<-done // the follower's deadline passed
	close(gate)
	wg.Wait()
	if last := follower.events[len(follower.events)-1]; !strings.Contains(last, `"error"`) || follower.ann["error_code"] != codeTimeout {
		t.Errorf("follower events %v, error_code %v", follower.events, follower.ann["error_code"])
	}
	if !strings.HasSuffix(strings.Join(leader.events, "\n"), "[DONE]") {
		t.Errorf("leader events %v", leader.events)
	}
}
