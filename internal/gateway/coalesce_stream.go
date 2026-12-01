package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"switchyard/internal/apierror"
	"switchyard/internal/cache"
	"switchyard/internal/catalog"
	"switchyard/internal/providers"
	"switchyard/internal/schema"
)

// Streaming coalescing (DESIGN §11.2): identical concurrent streaming
// misses share one upstream stream. The first leads, as any miss, through
// an Exchange that keeps every event it sends in the flight; the others
// follow, replaying the flight from its first event, then following it
// live, so every client receives the same bytes. Followers are answered
// like cache hits: no budget, no upstream attempt of their own, cost 0,
// cache status coalesced.
//
// A flight lasts at most as long as its leader's request: the leader's
// deadline is the flight's cap, at which every stream of the flight ends
// with the leader's timeout error event. Any request may lead; a request
// follows only when being bound to the leader's deadline costs it at most
// a tenth of its own timeout (see cache.StreamCoalescer.Join), so that
// identical requests from clients that set their own timeout share, and
// no client waits past its own deadline for others.
//
// The leader's request executes under a context of its own: its values
// and deadline are the leader's request's, but it does not end when the
// leader's client goes away while followers are attached to a stream that
// has started: then the leader hands the stream over (see
// leadState.parentDone). Nothing more is written to the gone client, and the leader's request goes on reading
// the upstream into the flight until the stream ends, the last follower
// leaves or the cap passes. The leader's request is the one that pays
// for the stream, once, when it ends.

// Outcomes of switchyard_cache_coalesced_streams_total.
const (
	coalesceServed       = "served"
	coalesceOverflow     = "overflow"
	coalesceLagged       = "lagged"
	coalesceLeaderFailed = "leader_failed"
	coalescePolicy       = "policy"
	coalesceLeaderGone   = "leader_gone"
	coalesceHandedOff    = "handed_off"
	coalesceDeadline     = "deadline"
)

// reasonCacheCoalesced is the route reason of a coalesced stream.
const reasonCacheCoalesced = "cache_coalesced"

// codeCoalescedInterrupted is the error code of a coalesced stream that
// ended early: the shared stream stopped, or the follower fell behind.
const codeCoalescedInterrupted = "coalesced_stream_interrupted"

// streamKey is the coalescing key of the stream req with exact key key:
// two streams share only when their stream_options are the same as sent,
// so that their bytes are the same. A non-streaming request never shares
// with a stream.
func streamKey(key string, req *schema.ChatRequest) cache.StreamKey {
	k := cache.StreamKey{Exact: key}
	if raw, ok := req.Field("stream_options"); ok && string(raw) != "null" {
		k.Options = string(raw)
	}
	return k
}

// streamMeta is what a follower needs from the leader to start its own
// stream: the leader's response headers, and the deployment that serves
// and the parameters it dropped.
type streamMeta struct {
	info    Info
	d       *catalog.Deployment
	dropped []string
}

// leadState is what a coalescing leader keeps, in its record, so that
// leading costs no allocation of its own: the flight, the Exchange that
// fills it, the meta its followers read, and the context its request
// runs under.
type leadState struct {
	f    *cache.StreamFlight
	tee  teeExchange
	meta streamMeta
	// parent is the leader's request context, and ctx the context its
	// request executes under (see leadCtx).
	parent context.Context
	ctx    leadCtx
	// handedOff is set once the leader's client went away with followers
	// attached; from then on nothing is written to the leader's client.
	// handOffMu makes the hand-over happen once (see handOff).
	handedOff  atomic.Bool
	handOffMu  sync.Mutex
	handOffOK  bool
	handOffRan bool
}

// serveStreamMiss serves a streaming miss with an exact key: it leads the
// flight of its key (see leadStream), or follows the one in flight (see
// followStream), or, when it cannot follow, serves itself with run, as
// any miss. A request whose flight can no longer be joined (its buffer
// dropped its first events, its answer is known not to be cacheable, or
// its leader's client went away) serves itself at once, counted overflow.
// A request for which the flight's leader's deadline would cost more than
// a tenth of its own timeout serves itself, counted deadline.
func (g *snapshot) serveStreamMiss(ctx context.Context, ex Exchange, rec *record, req *schema.ChatRequest, rt *routed, run func(ctx, execCtx context.Context, ex Exchange)) {
	deadline, _ := ctx.Deadline()
	f, leader, late := g.cache.streams.Join(streamKey(rec.cache.key, req), g.cache.maxEntryBytes, deadline, rec.deadline)
	switch {
	case leader:
		g.leadStream(ctx, ex, rec, f, run)
	case f == nil:
		outcome := coalesceOverflow
		if late {
			outcome = coalesceDeadline
		}
		g.metrics.cacheCoalescedStreams.WithLabelValues(outcome).Inc()
		run(ctx, ctx, ex)
	default:
		if g.followStream(ctx, ex, rec, rt, f) {
			return
		}
		run(ctx, ctx, ex)
	}
	g.writeCache(rec)
}

// leadStream serves the leader of flight f with run, keeping what it
// sends in f, then ends f as its stream ended: Done when it completed,
// Failed when it ended with an error event, Expired when that was the
// leader's deadline's (the flight's cap), Gone when it stopped otherwise
// (its client went away without followers, or the last follower of a
// handed-over stream left), and Abandoned when it never started
// (followers then serve themselves).
// f is ended even if run panics.
func (g *snapshot) leadStream(ctx context.Context, ex Exchange, rec *record, f *cache.StreamFlight, run func(ctx, execCtx context.Context, ex Exchange)) {
	l := &rec.cache.lead
	l.f = f
	l.tee = teeExchange{Exchange: ex, l: l, rec: rec}
	l.parent = ctx
	l.ctx.parent, l.ctx.onParentDone = ctx, l.parentDone
	ended := false
	defer func() {
		l.ctx.end()
		if !ended {
			f.End(cache.Gone, nil)
		}
	}()
	run(ctx, &l.ctx, &l.tee)
	end := cache.Gone
	switch {
	case l.tee.done:
		end = cache.Done
	case rec.errorCode == codeUpstreamError && errors.Is(l.ctx.Err(), context.DeadlineExceeded):
		// The flight's cap: the leader's deadline's error event was its
		// last event.
		end = cache.Expired
	case rec.errorCode == codeUpstreamError:
		// The stream ended with an error event, which followers got as
		// its last event.
		end = cache.Failed
	}
	if l.handedOff.Load() {
		g.metrics.cacheCoalescedStreams.WithLabelValues(coalesceHandedOff).Inc()
		// The leader's own request ended when its client went away.
		rec.errorCode = codeClientGone
	}
	f.End(end, rec.usage)
	ended = true
}

// parentDone runs, on a goroutine of its own, when the leader's request
// context ends before its request returned. At its deadline, nothing is
// done: the leader's own context has the same deadline, the flight's cap,
// and ends with it, with every stream of the flight. When its client went
// away with a started stream and followers attached, the leader hands the
// stream over (see handOff); otherwise its context ends at once, as
// without coalescing.
func (l *leadState) parentDone() {
	if errors.Is(l.parent.Err(), context.DeadlineExceeded) || l.handOff() {
		return
	}
	l.ctx.cancel()
}

// handOff hands the leader's stream over to its followers, once, when it
// has started and followers are attached, and reports whether it did: the
// flight is sealed, nothing more is written to the leader's gone client,
// and the leader's context ends when the last follower leaves, or at its
// deadline, the flight's cap, whichever comes first. A failed write and
// the leader's context ending may both ask; the first decides.
func (l *leadState) handOff() bool {
	l.handOffMu.Lock()
	defer l.handOffMu.Unlock()
	if !l.handOffRan {
		l.handOffRan = true
		l.handOffOK = l.f.HandOff(l.ctx.cancel)
		if l.handOffOK {
			l.ctx.detach()
			l.handedOff.Store(true)
		}
	}
	return l.handOffOK
}

// teeExchange is the leader's Exchange: what it sends its client is kept
// in its flight too. Once the leader handed its stream over, nothing more
// reaches the leader's client but, at its deadline, one error event.
type teeExchange struct {
	Exchange
	l   *leadState
	rec *record
	// done is set once the stream ended with [DONE].
	done bool
}

// StartStream implements Exchange: the flight starts with the leader's
// headers and serving deployment, before the leader's client is written.
// A leader whose route a budget downgraded declines to share, since its
// answer is not the one the key names: its followers serve themselves.
func (t *teeExchange) StartStream(info Info) error {
	l := t.l
	if rt := t.rec.route; rt != nil && rt.downgraded != "" {
		l.f.End(cache.Declined, nil)
	} else {
		l.meta = streamMeta{info: info, d: t.rec.deployment, dropped: slices.Clone(t.rec.dropped)}
		l.f.Start(&l.meta)
	}
	return t.Exchange.StartStream(info)
}

// filtered reports whether chunk data marks a choice content-filtered:
// "finish_reason": "content_filter", with any JSON whitespace around the
// colon. It costs one byte search for chunks that do not mention
// content_filter at all.
func filtered(data []byte) bool {
	if !bytes.Contains(data, []byte("content_filter")) {
		return false
	}
	const key = `"finish_reason"`
	for rest := data; ; {
		i := bytes.Index(rest, []byte(key))
		if i < 0 {
			return false
		}
		rest = rest[i+len(key):]
		v := bytes.TrimLeft(rest, " \t\r\n")
		if len(v) == 0 || v[0] != ':' {
			continue
		}
		if bytes.HasPrefix(bytes.TrimLeft(v[1:], " \t\r\n"), []byte(`"content_filter"`)) {
			return true
		}
	}
}

// Send implements Exchange. An answer marked content-filtered is not
// cacheable, so the flight is sealed: nobody joins it any more (those
// attached get the same bytes as the leader, as they would have from
// their own identical request).
func (t *teeExchange) Send(data []byte) error {
	t.l.f.Send(data)
	if filtered(data) {
		t.l.f.Seal()
	}
	if t.l.handedOff.Load() {
		return t.leaderGone()
	}
	return t.wrote(t.Exchange.Send(data))
}

// Comment implements Exchange.
func (t *teeExchange) Comment(text string) error {
	t.l.f.Comment(text)
	if t.l.handedOff.Load() {
		return t.leaderGone()
	}
	return t.wrote(t.Exchange.Comment(text))
}

// Done implements Exchange.
func (t *teeExchange) Done() error {
	t.done = true
	if t.l.handedOff.Load() {
		return t.leaderGone()
	}
	return t.Exchange.Done()
}

// wrote handles the result of a write to the leader's client: a failed
// write means the client went away, and with followers attached the
// leader hands the stream over instead of stopping it.
func (t *teeExchange) wrote(err error) error {
	if err == nil {
		return nil
	}
	if t.l.handOff() {
		return nil
	}
	return err
}

// leaderGone is what a write to the leader's client does once the leader
// handed its stream over: nothing, its client being gone. (Why the
// leader's request ended is recorded when it ends; see leadStream.)
func (t *teeExchange) leaderGone() error { return nil }

// followStream serves a follower of flight f, which it joined, and
// reports whether it answered the client. It waits for the leader to
// start and for the flight's first event, then replays and follows its
// stream with the leader's model, provider, dropped parameters and
// upstream request id, attempts 0, route reason cache_coalesced and
// X-Switchyard-Cache coalesced. It answers nothing, and the follower
// serves itself, when the leader never started (counted leader_failed),
// declined to share or serves a deployment the follower's policy does not
// permit (policy, as for any cached answer; see entryAllowed), or when the
// flight's buffer dropped its first events before the follower sent
// anything (overflow). A follower whose own context ends while it waits
// is answered as the executor would (504 at the deadline); once it
// streams, its deadline ends its stream with an error event, as any
// stream's does. Its stream ends as the leader's did: [DONE], or the
// leader's error event; or with an error event of its own when the stream
// stopped early (leader_gone) or the follower fell behind the buffer's
// window (lagged).
func (g *snapshot) followStream(ctx context.Context, ex Exchange, rec *record, rt *routed, f *cache.StreamFlight) bool {
	r := f.Follow()
	defer r.Close()
	waitStart := time.Now()
	meta, end := r.Start(ctx)
	count := func(outcome string) { g.metrics.cacheCoalescedStreams.WithLabelValues(outcome).Inc() }
	switch end {
	case cache.Overflow:
		count(coalesceOverflow)
		return false
	case cache.Abandoned:
		count(coalesceLeaderFailed)
		return false
	case cache.Declined:
		count(coalescePolicy)
		return false
	case cache.Canceled:
		rec.upstreamWait += time.Since(waitStart)
		rec.useRoute(rt)
		g.answerFailure(ctx, ex, rec, failureState{})
		return true
	}
	m := meta.(*streamMeta)
	if !g.entryAllowed(rt, &cache.Entry{Deployment: m.d.ID}) {
		count(coalescePolicy)
		return false
	}
	// The first event, before anything is written: a follower already
	// behind the window serves itself.
	data, comment, end, result := r.Next(ctx)
	rec.upstreamWait += time.Since(waitStart)
	switch end {
	case cache.Lagged:
		count(coalesceOverflow)
		return false
	case cache.Canceled:
		rec.useRoute(rt)
		g.answerFailure(ctx, ex, rec, failureState{})
		return true
	}
	rec.useRoute(rt)
	st := &rec.cache
	st.status = cache.StatusCoalesced
	st.entry = &cache.Entry{Deployment: m.d.ID, Model: m.d.Model.ID, DroppedParams: m.dropped}
	info := &rec.info
	info.Model, info.Provider = m.d.Model.ID, m.d.Provider
	info.DroppedParams, rec.dropped = m.dropped, m.dropped
	info.UpstreamRequestID = m.info.UpstreamRequestID
	info.RouteReason, info.Cache = reasonCacheCoalesced, cache.StatusCoalesced
	rec.baseReason = info.RouteReason
	rec.upstreamRequestID = m.info.UpstreamRequestID
	rec.status = http.StatusOK
	rec.committed = true

	wstart := time.Now()
	err := ex.StartStream(*info)
	rec.wroteClient(wstart)
	if err != nil {
		rec.errorCode = codeClientGone
		return true
	}
	first := true
	for {
		wstart := time.Now()
		switch end {
		case cache.Running:
			if comment {
				err = ex.Comment(string(data))
			} else {
				if first {
					rec.ttft, first = time.Since(rec.start), false
				}
				err = ex.Send(data)
			}
			rec.wroteClient(wstart)
			if err != nil {
				rec.errorCode = codeClientGone
				return true
			}
			waitStart := time.Now()
			data, comment, end, result = r.Next(ctx)
			rec.upstreamWait += time.Since(waitStart)
			continue
		case cache.Done:
			st.sharedUsage, _ = result.(*schema.Usage)
			if ex.Done() != nil {
				rec.errorCode = codeClientGone
			}
			count(coalesceServed)
		case cache.Failed:
			// The leader's error event was the stream's last event.
			st.sharedUsage, _ = result.(*schema.Usage)
			rec.errorCode = codeUpstreamError
			count(coalesceServed)
		case cache.Expired:
			// The flight's cap, its leader's deadline: the leader's
			// timeout error event, the one a stream gets at its deadline,
			// was the stream's last event.
			st.sharedUsage, _ = result.(*schema.Usage)
			rec.errorCode = codeTimeout
			count(coalesceServed)
		case cache.Gone:
			_ = ex.Send(coalescedErrorEvent("The shared upstream stream ended early."))
			rec.errorCode = codeCoalescedInterrupted
			count(coalesceLeaderGone)
		case cache.Lagged:
			_ = ex.Send(coalescedErrorEvent("The stream fell behind the shared upstream stream it was replaying."))
			rec.errorCode = codeCoalescedInterrupted
			count(coalesceLagged)
		default: // canceled: the deadline expired or the client went away
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				_ = ex.Send(streamErrorEvent(&providers.Error{Kind: providers.KindTimeout, Message: "the request's deadline expired"}))
				rec.errorCode = codeTimeout
			} else {
				rec.errorCode = codeClientGone
			}
		}
		rec.wroteClient(wstart)
		return true
	}
}

// coalescedErrorEvent is the error event that ends a coalesced stream
// interrupted by the coalescing itself, with message msg.
func coalescedErrorEvent(msg string) []byte {
	var ev struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	ev.Error.Message = msg
	ev.Error.Type = apierror.TypeServer
	ev.Error.Code = codeCoalescedInterrupted
	data, _ := json.Marshal(ev) // only strings; cannot fail
	return data
}

// leadCtx is the context a coalescing leader's request executes under. Its
// values and deadline are the leader's request context's, and so is its
// end, except that the leader's client going away does not end it while
// the leader's stream is handed over (see leadState.parentDone).
//
// It costs nothing until something watches it (Done), as an upstream call
// does: until then nothing could see it end, and its error is its
// parent's. The first watcher makes its working context: a standard
// library one, detached from the parent's cancelation (WithoutCancel) and
// ending at the parent's deadline, the flight's cap (WithDeadline), whose
// Done and cancel registration Value and Done hand to derived contexts, so
// that they register with it as with any context, without a goroutine;
// and it starts watching the parent (context.AfterFunc).
type leadCtx struct {
	parent       context.Context
	onParentDone func()

	mu sync.Mutex
	// work is the working context once watched, ended by workCancel;
	// stop unregisters the parent's watch. canceled records a cancel
	// before anything watched.
	work       context.Context
	workCancel context.CancelFunc
	stop       func() bool
	canceled   bool
	// detached is set once the leader's stream is handed over: the
	// parent's end no longer ends c, but its deadline still does.
	detached bool
}

// watch returns the working context, making it on first use.
func (c *leadCtx) watch() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.work == nil {
		base := context.WithoutCancel(c.parent)
		if dl, ok := c.parent.Deadline(); ok {
			c.work, c.workCancel = context.WithDeadline(base, dl)
		} else {
			c.work, c.workCancel = context.WithCancel(base)
		}
		if c.canceled {
			c.workCancel()
		} else {
			c.stop = context.AfterFunc(c.parent, c.onParentDone)
		}
	}
	return c.work
}

// cancel ends c, as the leader's client going away does.
func (c *leadCtx) cancel() {
	c.mu.Lock()
	c.canceled = true
	cancel := c.workCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// end ends c with the leader's request, and stops watching the parent. It
// also marks c canceled, so that a use after the request ended, even one
// that watches c for the first time, sees it ended rather than alive.
func (c *leadCtx) end() {
	c.mu.Lock()
	c.canceled = true
	stop, cancel := c.stop, c.workCancel
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	if cancel != nil {
		cancel()
	}
}

// Deadline implements context.Context: the leader's.
func (c *leadCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }

// Done implements context.Context.
func (c *leadCtx) Done() <-chan struct{} { return c.watch().Done() }

// Err implements context.Context: the working context's once watched,
// else the parent's (or Canceled after a cancel).
func (c *leadCtx) Err() error {
	c.mu.Lock()
	work, canceled := c.work, c.canceled
	c.mu.Unlock()
	switch {
	case work != nil:
		return work.Err()
	case canceled:
		return context.Canceled
	case c.isDetached():
		if dl, ok := c.parent.Deadline(); ok && !time.Now().Before(dl) {
			return context.DeadlineExceeded
		}
		return nil
	}
	return c.parent.Err()
}

// detach marks the leader's stream handed over.
func (c *leadCtx) detach() {
	c.mu.Lock()
	c.detached = true
	c.mu.Unlock()
}

// isDetached reports whether detach was called.
func (c *leadCtx) isDetached() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detached
}

// Value implements context.Context: the working context's values once
// watched (the parent's, and its own cancel registration), else the
// parent's. The context package calls Done before it looks for a cancel
// registration, so a derived context always finds the working one.
func (c *leadCtx) Value(key any) any {
	c.mu.Lock()
	work := c.work
	c.mu.Unlock()
	if work != nil {
		return work.Value(key)
	}
	return c.parent.Value(key)
}
