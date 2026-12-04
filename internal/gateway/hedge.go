package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"switchyard/internal/budget"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/schema"
	"switchyard/internal/tracing"
	"switchyard/internal/usage"
)

// Hedged requests (DESIGN §14.9). When a request's policy enables
// hedging, its first attempt runs as the primary lane of a race: if it has
// not reached its commit point (a stream's first event, or a whole
// non-streaming answer) after the hedge delay, a second attempt, the
// hedge, starts on another deployment of the plan. The first lane to
// reach its commit point serves the request and the other is canceled.
// Only the handler's goroutine ever writes to the client, and only once
// the race is decided, so no byte of the loser's can reach it.

// Outcomes of switchyard_hedges_total. A request counts launched when its
// hedge starts, then one of won_primary, won_hedge, both_failed, canceled
// (the deadline expired or the client went away first) or cut_keepalive
// (a keep-alive fell due, and the race was decided for the primary). A
// request whose primary was slower than the delay but that could not be
// hedged counts the reason: skipped_budget (budget_ratio spent),
// skipped_cost (max_extra_cost_ratio), skipped_saturated, skipped_breaker
// (open, half-open with its probes in flight, or a rate-limit cooldown),
// skipped_spend (a blocking budget has no room for the hedge's estimate)
// or skipped_no_candidate (no other deployment of the plan can take it).
// A request that cannot race at all counts skipped_no_candidate (a plan
// of one), skipped_no_estimate (delay auto without a measurement or a
// hint) or skipped_keepalive (a keep-alive is due before the delay ends).
const (
	hedgeLaunched           = "launched"
	hedgeWonPrimary         = "won_primary"
	hedgeWonHedge           = "won_hedge"
	hedgeBothFailed         = "both_failed"
	hedgeCanceled           = "canceled"
	hedgeCutKeepalive       = "cut_keepalive"
	hedgeSkippedBudget      = "skipped_budget"
	hedgeSkippedCost        = "skipped_cost"
	hedgeSkippedSaturated   = "skipped_saturated"
	hedgeSkippedBreaker     = "skipped_breaker"
	hedgeSkippedSpend       = "skipped_spend"
	hedgeSkippedNoCandidate = "skipped_no_candidate"
	hedgeSkippedNoEstimate  = "skipped_no_estimate"
	hedgeSkippedKeepalive   = "skipped_keepalive"
	hedgeSkippedTools       = "skipped_tools"
)

// sideEffects reports whether a request asks the provider to act on its
// own, so that sending it twice could act twice: a tool other than a
// function tool (hosted or server-side tools such as mcp,
// code_interpreter, image_generation, web_search, file_search,
// computer_use, or any type the gateway does not know), or chat's
// web_search_options. Function tools are only described to the model,
// which answers with calls the client makes, so a hedge of them is safe.
// tools is the raw tools array, or nil.
func sideEffects(tools json.RawMessage, webSearch bool) bool {
	if webSearch {
		return true
	}
	if len(tools) == 0 {
		return false
	}
	var entries []json.RawMessage
	if json.Unmarshal(tools, &entries) != nil {
		return false // not an array: the request is refused elsewhere
	}
	for _, raw := range entries {
		var t struct {
			Type *string `json:"type"`
		}
		if json.Unmarshal(raw, &t) != nil || t.Type == nil || *t.Type != "function" {
			return true
		}
	}
	return false
}

// Lane ids: the decided value of a race is the id of the lane that may
// write to the client, 0 while undecided.
const (
	lanePrimary int32 = 1
	laneHedge   int32 = 2
)

// hedgePlan is how a request's first attempt races: on plan entry
// primary, with the hedge starting after delay.
type hedgePlan struct {
	primary int
	delay   time.Duration
	pol     config.HedgingPolicy
}

// hedgeRecord is what a request's race did, for its headers, access log,
// usage event and settlement.
type hedgeRecord struct {
	// lane is set once a hedge started: usage.HedgePrimary or
	// usage.HedgeHedge, the lane that answered, or usage.HedgeFailed
	// when both failed first; "" when no hedge started.
	lane string
	// delay is the delay the hedge started after.
	delay time.Duration
	// reserved is what the hedge reserved against the request's budgets,
	// and billable is set when the hedge failed after reaching its
	// upstream, so that it may have been billed (see record.unservedCharge).
	reserved int64
	billable bool
}

// planHedge decides whether the request's first attempt, on plan entry i,
// races a hedge (see race), and with which delay (see hedgeDelay). It
// does not when the request has side effects at the provider (see
// sideEffects), when the plan has no other entry, when delay auto has no
// estimate, or, for a stream with keep-alives, when a keep-alive is due
// before the delay ends: a keep-alive commits the response, after which
// no other deployment may answer. Each is counted.
func (g *snapshot) planHedge(rec *record, i int) (hedgePlan, bool) {
	pol := rec.route.eff.Hedging
	e := &rec.plan.entries[i]
	if rec.sideEffects {
		g.metrics.hedges.WithLabelValues(deploymentLabel(e.d), hedgeSkippedTools).Inc()
		return hedgePlan{}, false
	}
	if i+1 >= len(rec.plan.entries) {
		g.metrics.hedges.WithLabelValues(deploymentLabel(e.d), hedgeSkippedNoCandidate).Inc()
		return hedgePlan{}, false
	}
	delay, _, ok := hedgeDelay(pol, e.health, rec.stream, rec.estOut)
	if !ok {
		g.metrics.hedges.WithLabelValues(deploymentLabel(e.d), hedgeSkippedNoEstimate).Inc()
		return hedgePlan{}, false
	}
	if ka := g.routing.StreamKeepalive.Std(); rec.stream && ka > 0 {
		due := rec.keepaliveDue
		if due.IsZero() {
			due = rec.start.Add(ka)
		}
		if !time.Now().Add(delay).Before(due) {
			g.metrics.hedges.WithLabelValues(deploymentLabel(e.d), hedgeSkippedKeepalive).Inc()
			return hedgePlan{}, false
		}
	}
	return hedgePlan{primary: i, delay: delay, pol: pol}, true
}

// Sources of a hedge delay, for the explanation.
const (
	delayFixed    = "fixed"
	delayMeasured = "p95"
	delayHint     = "hint"
)

// hedgeDelay returns the hedge delay of pol for a first attempt on the
// deployment h, a stream or not, of a request expected to produce estOut
// output tokens, and where it comes from: the fixed delay, or for auto
// the deployment's p95 time to first token (see
// health.Deployment.FirstTokenP95), at least min_delay. Until a
// deployment has enough measurements, auto uses its catalog hint: for a
// stream the hint's time to first token; for a non-streaming request,
// whose commit point is the whole answer, the hint's time to first token
// plus estOut at the hint's tokens per second, when the hint has both.
// It returns false for auto without an estimate.
func hedgeDelay(pol config.HedgingPolicy, h *health.Deployment, stream bool, estOut int64) (time.Duration, string, bool) {
	if d, ok := pol.HedgeDelay(); ok {
		return d, delayFixed, true
	}
	p95, measured := h.FirstTokenP95(stream)
	if !measured && !stream {
		hint := h.Hint()
		if hint.TTFT > 0 && hint.TokensPerSec > 0 && estOut > 0 {
			p95 = hint.TTFT + time.Duration(float64(estOut)/hint.TokensPerSec*float64(time.Second))
		}
	}
	if p95 <= 0 {
		return 0, "", false
	}
	source := delayHint
	if measured {
		source = delayMeasured
	}
	return max(p95, pol.MinDelayStd()), source, true
}

// hedgeCandidate returns the plan index of the hedge for the first
// attempt on entry primary: the first later entry of another provider
// that is neither in its breaker's or a cooldown's way (health Skip), nor
// at its provider's max_concurrency, nor refused by fits (the cost
// ratio), else the first such entry of the same provider. With none, it
// returns -1 and the outcome to count: skipped_breaker,
// skipped_saturated or skipped_cost for the first entry passed over so,
// or skipped_no_candidate.
func hedgeCandidate(p *plan, primary int, fits func(*planEntry) bool, byok *byokState) (int, string) {
	pd := p.entries[primary].d
	same, reason := -1, hedgeSkippedNoCandidate
	for j := primary + 1; j < len(p.entries); j++ {
		e := &p.entries[j]
		if e.d.ID == pd.ID {
			continue
		}
		why := ""
		switch {
		case e.health.SkipFor(byok.usesTenantKey(e.d)) != "":
			why = hedgeSkippedBreaker
		case e.saturated():
			why = hedgeSkippedSaturated
		case fits != nil && !fits(e):
			why = hedgeSkippedCost
		}
		if why != "" {
			if reason == hedgeSkippedNoCandidate {
				reason = why
			}
			continue
		}
		if e.d.Provider != pd.Provider {
			return j, ""
		}
		if same < 0 {
			same = j
		}
	}
	if same >= 0 {
		return same, ""
	}
	return -1, reason
}

// costFits returns the cost gate of a hedge on the request of rec, whose
// primary's estimate is primaryEst: a candidate's estimate may be at most
// max_extra_cost_ratio times it.
func (g *snapshot) costFits(rec *record, pol config.HedgingPolicy, primaryEst int64) func(*planEntry) bool {
	return func(e *planEntry) bool {
		return float64(g.estimate(rec, e.d)) <= float64(primaryEst)*pol.MaxExtraCostRatio
	}
}

// lane is one attempt of a hedge race. Its upstream call runs on a
// goroutine of its own (run), up to its commit point; everything else
// happens on the handler's goroutine, except for a loser's release (see
// lose).
type lane struct {
	id  int32
	e   *planEntry
	adm health.Admission
	st  staged
	// info is the response headers the lane would answer with; n is its
	// attempt number.
	info Info
	n    int

	ctx    context.Context
	cancel context.CancelFunc
	span   trace.Span
	start  time.Time
	// startedAt is start on the gateway's clock (Options.Clock), which
	// orders the credential health updates (P16 review B25).
	startedAt time.Time
	sent      atomic.Bool

	// Set by run before the lane is sent to the race: the stream or
	// response, or the failure; wait is the time to it.
	s    providers.Stream
	resp *providers.Response
	err  error
	wait time.Duration
	// won is set when the lane may write to the client; lost when the
	// other lane may, by which time the lane has released itself.
	won, lost bool
	// panicked is set, with the panic's value, when the call panicked;
	// the panic is raised again on the handler's goroutine.
	panicked bool
	value    any
	// ended is set on the handler's goroutine once it has received the
	// lane's result; the fields above may be read only from then on.
	ended bool
}

// run makes the lane's upstream call and sends the lane to results once it
// has reached its commit point or failed. Reaching the commit point, it
// takes the race (decided), unless the other lane has: then it has lost,
// and releases itself at once rather than wait for the handler, which is
// busy serving the winner (see lose). A lane the race was decided for
// beforehand, by a keep-alive (see hedgeRace.keepalive), has won.
func (l *lane) run(decided *atomic.Int32, results chan<- *lane) {
	defer func() {
		if v := recover(); v != nil {
			l.panicked, l.value = true, v
		}
		results <- l
	}()
	ctx := sentTrace(l.ctx, &l.sent)
	if l.st.isStream() {
		l.s, l.err = l.st.openStream(ctx)
	} else {
		l.resp, l.err = l.st.do(ctx)
	}
	l.wait = time.Since(l.start)
	if l.err == nil && (decided.CompareAndSwap(0, l.id) || decided.Load() == l.id) {
		l.won = true
		return
	}
	// The race was decided for the other lane. A failure that came before
	// this lane was canceled is a real one, left for the handler to record
	// as such (see recordLate); anything else is the cancellation's.
	if d := decided.Load(); d != 0 && d != l.id && (l.err == nil || l.ctx.Err() != nil) {
		l.lose()
	}
}

// lose releases a lane the race was decided against: it closes its stream,
// if it opened one, cancels its call, gives back its provider slot and
// ends its admission as neutral (health.Deployment.Cancel): its time to
// first token when it answered, else, for the primary, the time it had
// waited, a lower bound of it, so that the attempts hedging cuts short
// still count in the p95 it hedges by.
func (l *lane) lose() {
	l.lost = true
	ttft := time.Duration(0)
	switch {
	case l.s != nil:
		ttft = l.s.TTFT()
		_ = l.s.Close()
	case l.resp != nil:
		ttft = l.resp.TTFT
	case l.id == lanePrimary:
		ttft = l.wait
	}
	l.cancel()
	l.e.release()
	l.e.health.Cancel(l.adm, ttft, l.st.isStream())
}

// name is the lane's usage.HedgePrimary or usage.HedgeHedge.
func (l *lane) name() string {
	if l.id == lanePrimary {
		return usage.HedgePrimary
	}
	return usage.HedgeHedge
}

// hedgeRace is the state of one race, held by the handler's goroutine.
type hedgeRace struct {
	g   *snapshot
	ctx context.Context
	ex  Exchange
	rec *record
	h   hedgePlan
	// st is the executor's state, copied in and back out (see race), so
	// that the executor's own stays on its stack.
	st execState

	// decided is the id of the lane that may write to the client, 0 until
	// one reaches its commit point or a keep-alive commits the response.
	decided atomic.Int32
	results chan *lane
	lanes   [2]*lane
	running int
	start   time.Time
	// launched is set once the hedge started; committed is the lane a
	// keep-alive committed the response to, or nil.
	launched  bool
	committed *lane
	// cut is set when a keep-alive decided the race, counted at once.
	cut bool
	// stop is the first failure that does not fall back, answered once
	// no lane is left; losers are the lanes that lost, recorded once the
	// winner has served.
	stop     *lane
	stopA    attempt
	stopInfo Info
	losers   []*lane
}

// race runs the request's first attempt, on plan entry h.primary, which
// holds its provider slot and the breaker's admission adm, as the primary
// of a hedge race (see the package comment above). It returns done when
// the request has been answered. Otherwise, when no hedge started (the
// primary failed before the delay, or the hedge could not start), it
// returns raced false and the primary's attempt, which the executor
// handles as any first attempt, retries included; when a hedge started
// and both lanes failed, it returns raced true, the failures recorded,
// and the plan carries on with its unused entries.
//
// At the delay, the hedge starts when every gate passes: budget_ratio
// (health.Deployment.CanHedge), a candidate (see hedgeCandidate), the
// cost ratio, the candidate's provider slot and breaker, and the request's
// budgets, which must have room for the hedge's estimate on top of what
// was reserved (see reserveHedge). A lane that fails while the other runs
// is recorded and the request waits for the other; retries are not made
// within a race. A failure that does not fall back (a 400, a content
// filter) is answered once no lane is left.
//
// Keep-alives are a commit, so a race never sends one while two lanes
// run: when one falls due, the race is decided for the primary, the hedge
// is canceled (counted cut_keepalive) and the keep-alives go on as usual.
func (g *snapshot) race(ctx context.Context, ex Exchange, rec *record, stage stageFunc, h hedgePlan, adm health.Admission, st *execState) (a attempt, raced, done bool) {
	r := &hedgeRace{g: g, ctx: ctx, ex: ex, rec: rec, h: h, st: *st, results: make(chan *lane, 2), start: time.Now()}
	defer func() { *st = r.st }()
	primary := &rec.plan.entries[h.primary]
	g.metrics.hedgeDelay.WithLabelValues(deploymentLabel(primary.d)).Observe(h.delay.Seconds())
	r.launch(stage, lanePrimary, h.primary, adm)

	hedgeTimer := time.NewTimer(h.delay)
	defer hedgeTimer.Stop()
	hedgeC := hedgeTimer.C
	// A nil channel never fires: without keep-alives, kaC stays nil.
	var kaC <-chan time.Time
	ka := g.routing.StreamKeepalive.Std()
	if rec.stream && ka > 0 {
		if rec.keepaliveDue.IsZero() {
			rec.keepaliveDue = rec.start.Add(ka)
		}
		kaTimer := time.NewTimer(time.Until(rec.keepaliveDue))
		defer kaTimer.Stop()
		kaC = kaTimer.C
		for r.running > 0 {
			select {
			case l := <-r.results:
				if a, raced, done, end := r.ended(l); end {
					return a, raced, done
				}
			case <-hedgeC:
				hedgeC = nil
				r.tryHedge(stage)
			case <-kaC:
				if keepaliveHook != nil {
					keepaliveHook(r)
				}
				// A lane may have ended at the same moment: handle it
				// first, so that a keep-alive never commits the response
				// to a lane that has already failed.
				if a, raced, done, end := r.drainReady(); end {
					return a, raced, done
				}
				if r.running == 0 {
					return r.allFailed()
				}
				if r.keepalive() {
					hedgeC = nil
				}
				rec.keepaliveDue = rec.keepaliveDue.Add(ka)
				kaTimer.Reset(time.Until(rec.keepaliveDue))
			}
		}
		return r.allFailed()
	}
	for r.running > 0 {
		select {
		case l := <-r.results:
			if a, raced, done, end := r.ended(l); end {
				return a, raced, done
			}
		case <-hedgeC:
			hedgeC = nil
			r.tryHedge(stage)
		}
	}
	return r.allFailed()
}

// keepaliveHook, when set (by tests), runs when a keep-alive falls due
// during a race, before the race looks at lanes that have ended.
var keepaliveHook func(r *hedgeRace)

// drainReady handles every lane whose result is already waiting, without
// blocking, and reports end when the race is over (see ended).
func (r *hedgeRace) drainReady() (a attempt, raced, done, end bool) {
	for {
		select {
		case l := <-r.results:
			if a, raced, done, end := r.ended(l); end {
				return a, raced, done, true
			}
		default:
			return attempt{}, false, false, false
		}
	}
}

// launch starts the lane id on plan entry idx, admitted as adm with its
// slot taken, prepared by stage. (The race does not keep stage, so that a
// request without hedging keeps its stage function on its stack.)
func (r *hedgeRace) launch(stage stageFunc, id int32, idx int, adm health.Admission) {
	rec := r.rec
	e := &rec.plan.entries[idx]
	l := &lane{id: id, e: e, adm: adm, n: rec.attempts, st: stage(e)}
	l.info = rec.info
	l.info.Model, l.info.Attempts = e.d.Model.ID, rec.attempts
	l.st.applyInfo(&l.info)
	ctx, cancel := context.WithCancel(r.ctx)
	l.ctx, l.span = tracing.Start(ctx, tracing.SpanUpstreamAttempt)
	l.cancel = cancel
	l.start, l.startedAt = time.Now(), r.g.now()
	r.lanes[id-1] = l
	r.running++
	go l.run(&r.decided, r.results)
}

// other returns the lane of the race that is not l, or nil.
func (r *hedgeRace) other(l *lane) *lane {
	if l.id == lanePrimary {
		return r.lanes[1]
	}
	return r.lanes[0]
}

// ended handles a lane that sent its result, and reports end when the
// race is over with the values race returns.
func (r *hedgeRace) ended(l *lane) (a attempt, raced, done, end bool) {
	r.running--
	l.ended = true
	switch {
	case l.panicked:
		r.abort(l)
		panic(l.value)
	case l.won:
		return r.serve(l), true, true, true
	case l.lost:
		r.losers = append(r.losers, l)
		return attempt{}, false, false, false
	case r.committed != nil && l != r.committed:
		// A keep-alive committed the response to the other lane, and
		// this one failed on its own just before it was canceled.
		r.recordLate(l)
		return attempt{}, false, false, false
	case l == r.committed:
		// A keep-alive committed the response to this lane, which
		// failed: the stream ends with an error event.
		a := r.fail(l)
		r.drain()
		r.finish(r.outcome(l))
		return a, true, true, true
	case !r.launched:
		// The primary failed before any hedge started: an ordinary
		// first attempt, which the executor may retry.
		return r.fail(l), false, false, true
	}
	a = r.fail(l)
	r.g.recordFailure(r.ctx, r.rec, l.e, a, &r.st)
	if r.stop == nil && !a.kind.FallsBack() {
		r.stop, r.stopA, r.stopInfo = l, a, r.rec.info
	}
	return attempt{}, false, false, false
}

// fail records lane l, which failed before its commit point, as runAttempt
// records a failed attempt: it gives back its slot, ends its admission,
// notes whether it may have been billed, and counts and traces it. Its
// response headers become the request's; for the primary before a hedge
// started, as the sequential executor would have them.
func (r *hedgeRace) fail(l *lane) attempt {
	g, rec := r.g, r.rec
	info := &rec.info
	if r.launched || l == r.committed {
		*info = l.info
		info.Attempts = rec.attempts
	}
	if l == r.committed {
		r.markHedge(info, l)
	}
	l.st.apply(rec, info)
	rec.deployment = l.e.d
	rec.upstreamWait += time.Since(r.start)
	r.start = time.Now()
	var a attempt
	if l.st.isStream() {
		a = streamFailed(r.ex, rec, info, l.st.conv, l.err)
	} else {
		rec.upstreamFailed(l.err)
		info.UpstreamRequestID = rec.upstreamRequestID
		a = attempt{kind: outcome(l.err), err: l.err}
	}
	rec.startAttempt(l.e.health, l.adm)
	l.e.release()
	l.cancel()
	if !rec.served && l.sent.Load() && rec.noteBilled(l.e.d, a) {
		if l.id == laneHedge {
			rec.hedge.billable = true
		} else {
			rec.sentPlain = true
			rec.sentPlainEst = max(rec.sentPlainEst, g.estimate(rec, l.e.d))
		}
	}
	g.recordAttempt(r.ctx, rec, l.e, a, l.startedAt, time.Since(l.start), r.chainOutcome(l, ""))
	r.endSpan(l, a)
	return a
}

// markHedge sets the X-Switchyard-Hedge header of lane l, which answers
// the client, in info, and the lane the request is served by, once a
// hedge has started.
func (r *hedgeRace) markHedge(info *Info, l *lane) {
	if r.launched {
		info.Hedge = l.name()
		r.rec.hedge.lane = l.name()
	}
}

// serve answers the client from w, which won the race: its headers become
// the request's, it is committed in its deployment's health, and its
// stream or response is forwarded (see deliverStream and
// responseAttempt). The other lane, already told to stop, is then waited
// for and recorded. If serving panics, w's slot is given back and its
// admission ended as neutral before the panic goes on, as runAttempt
// does.
func (r *hedgeRace) serve(w *lane) attempt {
	g, rec := r.g, r.rec
	if o := r.other(w); o != nil {
		o.cancel()
	}
	info := &rec.info
	*info = w.info
	info.Attempts = rec.attempts
	r.markHedge(info, w)
	w.st.apply(rec, info)
	rec.deployment = w.e.d
	rec.startAttempt(w.e.health, w.adm)
	served := false
	defer func() {
		if !served {
			w.e.release()
			w.cancel()
			rec.reportHealth(health.Result{Kind: providers.KindCanceled})
			w.span.End()
		}
	}()
	var a attempt
	if w.s != nil {
		a = deliverStream(r.ex, rec, info, w.st.wantUsage, w.st.conv, w.s, time.Since(r.start))
	} else {
		a = g.responseAttempt(r.ex, rec, r.start, w.resp, nil, info, w.st.conv)
	}
	served = true
	w.e.release()
	w.cancel()
	g.recordAttempt(r.ctx, rec, w.e, a, w.startedAt, time.Since(w.start), r.chainOutcome(w, ""))
	r.endSpan(w, a)
	r.drain()
	r.finish(r.outcome(w))
	return a
}

// drain waits for the lanes still running, which the race was decided
// against and have been canceled, then records every loser. A lane that
// failed on its own just before the race was decided is recorded as a
// failure (see recordLate). A lane whose call panicked is released, then
// its panic goes on.
func (r *hedgeRace) drain() {
	for r.running > 0 {
		l := <-r.results
		r.running--
		l.ended = true
		switch {
		case l.panicked:
			l.lose()
			r.recordLoser(l)
			panic(l.value)
		case l.lost:
			r.losers = append(r.losers, l)
		default:
			r.recordLate(l)
		}
	}
	for _, l := range r.losers {
		r.recordLoser(l)
	}
	r.losers = nil
}

// recordLate records lane l, which failed on its own once the request no
// longer needed it, before it was canceled: its slot is given back, its
// failure recorded in its deployment's health (neutral when the request's
// context caused it), the metrics and the attempt chain, and an answer
// its upstream billed (providers.BilledUsage) charged exactly, as fail
// does. It does not change what the request answers.
func (r *hedgeRace) recordLate(l *lane) {
	g, d := r.g, l.e.d
	if l.s != nil {
		_ = l.s.Close()
	}
	l.cancel()
	l.e.release()
	kind := outcome(l.err)
	res := health.Result{Kind: kind, Stream: l.st.isStream()}
	if r.ctx.Err() != nil && (kind == providers.KindTimeout || kind == providers.KindTransport) {
		res.Kind = providers.KindCanceled
	}
	if kind == providers.KindRateLimited {
		var pe *providers.Error
		if errors.As(l.err, &pe) {
			res.RetryAfter = pe.RetryAfter
		}
	}
	// As recordAttempt: refusals and rate limits are the key's (B1).
	g.keyOutcome(r.rec, d, kind, l.err, l.startedAt, &res)
	l.e.health.Done(l.adm, res)
	if u := providers.BilledUsage(l.err); u != nil && l.sent.Load() {
		t := usage.FromUsage(u)
		if c, ok := usage.CostFor(d.Model.Type, t, d.Prices); ok {
			r.rec.billed = append(r.rec.billed, billedAttempt{d: d, tokens: t, cost: c})
		}
	}
	g.metrics.upstreamRequests.WithLabelValues(providerLabel(d.Provider), modelLabel(d), string(kind), r.rec.byok.keyLabel(d.Provider)).Inc()
	g.metrics.upstreamDuration.WithLabelValues(providerLabel(d.Provider), modelLabel(d)).Observe(time.Since(l.start).Seconds())
	r.rec.addChain(d.ID, r.chainOutcome(l, string(kind)))
	r.endSpan(l, attempt{kind: kind, err: l.err})
}

// recordLoser records lane l, canceled because the other lane served (or a
// keep-alive committed to it): counted canceled in the metrics and the
// attempt chain, and, when its request reached the upstream, charged as
// hedge overhead: its exact usage at its deployment's prices when the
// upstream reported it (a non-streaming answer that arrived in full, or
// what a stream had reported, such as Anthropic's input), else its input
// estimate, marked estimated, since a provider may bill the input it had
// processed.
func (r *hedgeRace) recordLoser(l *lane) {
	g, rec := r.g, r.rec
	d := l.e.d
	dur := time.Since(l.start)
	g.metrics.upstreamRequests.WithLabelValues(providerLabel(d.Provider), modelLabel(d), string(providers.KindCanceled), rec.byok.keyLabel(d.Provider)).Inc()
	g.metrics.upstreamDuration.WithLabelValues(providerLabel(d.Provider), modelLabel(d)).Observe(dur.Seconds())
	rec.addChain(d.ID, r.chainOutcome(l, string(providers.KindCanceled)))
	if l.sent.Load() {
		rec.chargeLoser(d, loserUsage(l))
	}
	r.endSpan(l, attempt{kind: providers.KindCanceled})
}

// loserUsage returns the usage a loser's upstream reported, or nil.
func loserUsage(l *lane) *schema.Usage {
	switch {
	case l.resp != nil:
		return l.resp.Usage
	case l.s != nil:
		return l.s.Usage()
	}
	return nil
}

// chargeLoser charges a hedge race's loser on d, which reached its
// upstream, as overhead: u exactly when it is known and priced, else the
// request's input estimate on d, marked estimated.
func (r *record) chargeLoser(d *catalog.Deployment, u *schema.Usage) {
	if u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		t := usage.FromUsage(u)
		if c, ok := usage.CostFor(d.Model.Type, t, d.Prices); ok {
			r.billed = append(r.billed, billedAttempt{d: d, tokens: t, cost: c, hedge: true})
			return
		}
	}
	t := usage.Tokens{Input: r.estIn(d.Model)}
	if c, ok := usage.CostFor(d.Model.Type, t, d.Prices); ok && !c.IsZero() {
		r.billed = append(r.billed, billedAttempt{d: d, tokens: t, cost: c, estimated: true, hedge: true})
	}
}

// chainOutcome is the attempt chain's outcome of lane l: the hedge's is
// marked, as deployment:outcome:hedge.
func (r *hedgeRace) chainOutcome(l *lane, outcome string) string {
	if l.id == laneHedge {
		return outcome + ":" + usage.HedgeHedge
	}
	return outcome
}

// endSpan ends lane l's span with attempt a, marked primary or hedge once
// a hedge started.
func (r *hedgeRace) endSpan(l *lane, a attempt) {
	if r.launched && l.span.IsRecording() {
		l.span.SetAttributes(tracing.AttrHedge.String(l.name()))
	}
	endAttemptSpan(l.span, l.n, l.e.d, a, "")
}

// outcome is the race's outcome once lane l served or ended it.
func (r *hedgeRace) outcome(l *lane) string {
	switch {
	case r.ctx.Err() != nil && !r.rec.served:
		return hedgeCanceled
	case !r.rec.served:
		return hedgeBothFailed
	case l.id == laneHedge:
		return hedgeWonHedge
	}
	return hedgeWonPrimary
}

// finish counts the outcome of a race whose hedge started, unless a
// keep-alive cut it (counted then).
func (r *hedgeRace) finish(outcome string) {
	if r.launched && !r.cut {
		r.g.metrics.hedges.WithLabelValues(deploymentLabel(r.lanes[0].e.d), outcome).Inc()
	}
}

// allFailed ends a race whose lanes all failed, or lost to a keep-alive
// that then failed: the losers are recorded, a failure that does not fall
// back is answered, with the headers of the lane that failed so, and
// otherwise the plan carries on.
func (r *hedgeRace) allFailed() (attempt, bool, bool) {
	r.drain()
	if r.launched {
		r.rec.hedge.lane = usage.HedgeFailed
	}
	if r.stop != nil {
		r.finish(r.outcome(r.stop))
		r.rec.respondError(r.ex, r.stopInfo, upstreamError(r.stopA.err))
		return r.stopA, true, true
	}
	last := r.lanes[0]
	if r.lanes[1] != nil {
		last = r.lanes[1]
	}
	r.finish(r.outcome(last))
	return attempt{}, true, false
}

// abort ends a race whose lane p panicked: the other lane is canceled and
// waited for, and every lane released and its admission ended as neutral,
// before the panic goes on.
func (r *hedgeRace) abort(p *lane) {
	r.decided.CompareAndSwap(0, -1)
	for _, l := range r.lanes {
		if l != nil && l != p {
			l.cancel()
		}
	}
	for r.running > 0 {
		l := <-r.results
		r.running--
		l.ended = true
		if !l.lost {
			l.lose()
		}
	}
	p.lose()
	for _, l := range r.lanes {
		if l != nil {
			l.span.End()
		}
	}
}

// tryHedge starts the hedge, at the delay, when every gate passes (see
// race), and counts the outcome: launched, or the reason it was skipped.
// Nothing starts once the race is decided or the request's context is
// done.
func (r *hedgeRace) tryHedge(stage stageFunc) {
	g, rec, p := r.g, r.rec, r.lanes[0]
	if r.ctx.Err() != nil || r.decided.Load() != 0 {
		return
	}
	pol := r.h.pol
	count := func(outcome string) { g.metrics.hedges.WithLabelValues(deploymentLabel(p.e.d), outcome).Inc() }
	if !p.e.health.CanHedge(pol.BudgetRatio) {
		count(hedgeSkippedBudget)
		return
	}
	j, reason := hedgeCandidate(&rec.plan, r.h.primary, g.costFits(rec, pol, g.estimate(rec, p.e.d)), rec.byok)
	if j < 0 {
		count(reason)
		return
	}
	e := &rec.plan.entries[j]
	est := g.estimate(rec, e.d)
	if e.acquire() != "" {
		count(hedgeSkippedSaturated)
		return
	}
	adm, why := e.health.AdmitFor(false, rec.byok.usesTenantKey(e.d))
	if why != "" {
		e.release()
		count(hedgeSkippedBreaker)
		return
	}
	neutral := health.Result{Kind: providers.KindCanceled}
	// The hedge budget is taken before the reservation, the last gate,
	// so that nothing is reserved for a hedge that does not start; a
	// refused reservation gives the hedge back.
	if !p.e.health.TryHedge(pol.BudgetRatio) {
		e.release()
		e.health.Done(adm, neutral)
		count(hedgeSkippedBudget)
		return
	}
	// A rejected tenant credential's one probe may be another request's.
	// It is taken once the hedge budget allowed the hedge, and given back
	// if the spend reservation refuses it, so a hedge that does not start
	// never holds it.
	if rec.byok.claim(e.d) != "" {
		p.e.health.ReturnHedge()
		e.release()
		e.health.Done(adm, neutral)
		count(hedgeSkippedBreaker)
		return
	}
	reserved, ok := g.reserveHedge(r.ctx, rec, est)
	if !ok {
		rec.byok.unclaim(e.d)
		p.e.health.ReturnHedge()
		e.release()
		e.health.Done(adm, neutral)
		count(hedgeSkippedSpend)
		return
	}
	rec.hedge.reserved = reserved
	r.launched = true
	r.st.hedged = j
	rec.hedge.delay = r.h.delay
	rec.hedge.lane = usage.HedgePrimary
	rec.attempts++
	count(hedgeLaunched)
	r.launch(stage, laneHedge, j, adm)
}

// reserveHedge reserves the hedge's estimate est against the request's
// budgets on top of what they hold, since both attempts may bill, and
// reports what it reserved and whether the hedge may start: not when a
// blocking budget has no room for it, nor when the store failed under
// fail_mode closed.
func (g *snapshot) reserveHedge(ctx context.Context, rec *record, est int64) (int64, bool) {
	if !rec.admitted || est <= 0 {
		return 0, true
	}
	err := g.budgets.Delta(ctx, &rec.adm, est, g.now())
	var ee *budget.ExhaustedError
	switch {
	case err == nil:
		g.notifyBudget(ctx, rec.adm)
		return est, true
	case errors.As(err, &ee), ctx.Err() != nil:
		return 0, false
	}
	g.metrics.budgetStoreErrors.Inc()
	if g.failClosed {
		warnStore(ctx, "budget store unavailable; not hedging (budgets.fail_mode closed)", err)
		return 0, false
	}
	warnStore(ctx, "budget store unavailable; hedging without budget checks (budgets.fail_mode open)", err)
	return 0, true
}

// keepalive sends a keep-alive while the race runs. The first commits the
// response (200 and the SSE headers) to one lane, deciding the race for
// it: the primary while it runs, the hedge being canceled, else the lane
// left. The race handles lanes that have ended first (see drainReady), so
// the lane kept has not failed. When a lane has just reached its commit
// point, nothing is sent: it is about to serve. A client that went away
// cancels the lane, which then ends as client_gone. It reports whether
// the response is committed.
func (r *hedgeRace) keepalive() bool {
	rec, ex := r.rec, r.ex
	if r.committed != nil {
		wstart := time.Now()
		err := ex.Comment("keep-alive")
		rec.wroteClient(wstart)
		if err != nil {
			r.committed.cancel()
		}
		return true
	}
	keep := r.lanes[0]
	if keep.ended {
		keep = r.lanes[1]
	}
	if keep == nil || keep.ended || !r.decided.CompareAndSwap(0, keep.id) {
		return false
	}
	if o := r.other(keep); o != nil && !o.ended {
		o.cancel()
		r.cut = true
		r.g.metrics.hedges.WithLabelValues(deploymentLabel(r.lanes[0].e.d), hedgeCutKeepalive).Inc()
	}
	r.committed = keep
	info := &rec.info
	*info = keep.info
	info.Attempts = rec.attempts
	r.markHedge(info, keep)
	keep.st.apply(rec, info)
	rec.deployment = keep.e.d
	wstart := time.Now()
	err := ex.StartStream(*info)
	rec.committed = true
	rec.status = http.StatusOK
	if err == nil {
		err = ex.Comment("keep-alive")
	}
	rec.wroteClient(wstart)
	if err != nil {
		keep.cancel()
	}
	return true
}
