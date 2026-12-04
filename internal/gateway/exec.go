package gateway

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"switchyard/internal/catalog"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/schema"
	"switchyard/internal/tracing"
	"switchyard/internal/usage"
)

// Route reasons, for the X-Switchyard-Route-Reason header and the logs.
const (
	reasonCheapest = "cheapest_eligible"
	reasonPinned   = "pinned"
	reasonFallback = "fallback:"
)

// maxChain caps the attempt chain in the access log.
const maxChain = 10

// attempt is the result of one upstream attempt.
type attempt struct {
	// kind is "" for success, else the failure's kind; for a committed
	// stream, the kind of its end (canceled when the client went away).
	kind providers.Kind
	// err is the failure, if any.
	err error
	// committed is set once the client has been answered: a complete
	// response, or a stream that has started. Nothing is retried after
	// it.
	committed bool
	ttft      time.Duration
	usage     *schema.Usage
}

// staged is one attempt prepared for a plan entry: what its response
// headers say, and how its upstream call is made. Preparing it touches
// neither the record nor the exchange, so that the hedge race can prepare
// two attempts and run their calls at once (see race); apply makes it the
// request's attempt.
type staged struct {
	// provider, shim and dropped are the attempt's provider, shim and
	// dropped parameters, for the response headers.
	provider, shim string
	dropped        []string
	// chat is set when the attempt sends a chat request, shadowReq, which
	// may be compared with a shadow answer, made from shadowOrig, the
	// request as the client sent it (see shadowState); native marks an
	// answer that is not a chat answer, which is not compared.
	chat                  bool
	shadowReq, shadowOrig *schema.ChatRequest
	native                bool
	// open starts a stream, returning once its first event has arrived,
	// with wantUsage set when the client asked for usage; call makes a
	// non-streaming request. Exactly one is set, unless chatAdapter is:
	// then the attempt is a chat request, preq, to that adapter, made
	// without a closure on the hot path (see opener and caller).
	open        opener
	wantUsage   bool
	call        func(ctx context.Context) (*providers.Response, error)
	chatAdapter providers.Adapter
	preq        *providers.Request
	stream      bool
	// conv translates the answer for the client, or is nil.
	conv converter
}

// stageFunc prepares the attempt of a request on plan entry e.
type stageFunc func(e *planEntry) staged

// apply makes s the request's attempt: its headers in info, and what the
// record keeps of it.
func (s *staged) apply(rec *record, info *Info) {
	s.applyInfo(info)
	rec.dropped = s.dropped
	if s.chat {
		rec.shadow.req, rec.shadow.orig = s.shadowReq, s.shadowOrig
	}
	rec.shadow.native = s.native
}

// applyInfo sets the attempt's headers in info.
func (s *staged) applyInfo(info *Info) {
	info.Provider, info.Shim, info.DroppedParams = s.provider, s.shim, s.dropped
}

// try makes one attempt of a request on plan entry e, as the sequential
// executor makes it, and, when the upstream answers with something the
// client gets, answers the client: the attempt is prepared by stage and
// applied (the provider-specific fields of info: Provider, DroppedParams,
// Shim; UpstreamRequestID once known), then made. The executor has set
// the other fields of info.
func (g *snapshot) try(ctx context.Context, ex Exchange, rec *record, stage stageFunc, e *planEntry, info *Info) attempt {
	s := stage(e)
	s.apply(rec, info)
	if s.isStream() {
		return g.streamAttempt(ctx, ex, rec, info, s.wantUsage, s.conv, s.opener())
	}
	start := time.Now()
	resp, err := s.do(ctx)
	return g.responseAttempt(ex, rec, start, resp, err, info, s.conv)
}

// isStream reports whether the attempt opens a stream.
func (s *staged) isStream() bool { return s.open != nil || (s.chatAdapter != nil && s.stream) }

// opener returns the attempt's stream opener.
func (s *staged) opener() opener {
	if s.open != nil {
		return s.open
	}
	adapter, preq := s.chatAdapter, s.preq
	return func(ctx context.Context) (providers.Stream, error) { return adapter.ChatStream(ctx, preq) }
}

// openStream opens the attempt's stream.
func (s *staged) openStream(ctx context.Context) (providers.Stream, error) {
	if s.open != nil {
		return s.open(ctx)
	}
	return s.chatAdapter.ChatStream(ctx, s.preq)
}

// do makes the attempt's non-streaming request.
func (s *staged) do(ctx context.Context) (*providers.Response, error) {
	if s.call != nil {
		return s.call(ctx)
	}
	return s.chatAdapter.Chat(ctx, s.preq)
}

// requestTimeout returns the request's deadline: routing.request_timeout,
// lowered by the client's X-Switchyard-Timeout-Ms header if it is shorter.
func (g *snapshot) requestTimeout(h http.Header) (time.Duration, *Error) {
	d := g.routing.RequestTimeout.Std()
	v := h.Get(HeaderTimeoutMs)
	if v == "" {
		return d, nil
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || ms <= 0 {
		return 0, invalidTimeout()
	}
	if ms < d.Milliseconds() {
		d = time.Duration(ms) * time.Millisecond
	}
	return d, nil
}

// withDeadline sets the request's deadline from its headers. When the
// header is unusable it answers the client and returns false.
func (g *snapshot) withDeadline(ctx context.Context, ex Exchange, rec *record) (context.Context, context.CancelFunc, bool) {
	timeout, e := g.requestTimeout(ex.Header())
	if e != nil {
		rec.respondError(ex, Info{}, e)
		return ctx, func() {}, false
	}
	rec.deadline = timeout
	ctx, cancel := context.WithDeadline(ctx, rec.start.Add(timeout))
	return ctx, cancel, true
}

// execute runs the plan: for each entry, up to 1 + retries_per_deployment
// attempts, then the next entry, until one answers the client.
//
// Before each attempt the deadline is checked, the provider's concurrency
// slot taken and the breaker asked; a deployment that is saturated or
// whose breaker refuses is passed over. A retry needs a retryable failure
// (see providers.Retryable: a non-streaming call's total timeout is not
// retried), room in the deployment's retry budget, and a wait that fits
// the remaining deadline: the upstream's Retry-After for a 429, else
// exponential backoff with full jitter. The retry is taken from the budget
// and counted only once the wait is over, so a client that goes away
// during it spends nothing. A failure that does not fall back (a 400, a
// content filter, a cancellation) is answered at once. Every attempt is
// recorded in the health tracker and the metrics.
//
// When every attempt failed, the answer is the most informative failure,
// with the headers (provider, upstream request id) of the attempt that
// failed so: 504 if the deadline expired, 429 if every failure was a rate
// limit, else the mapping of upstreamError for the best one (see
// failureRank), and 503 no_healthy_upstream if no attempt could be made
// at all.
//
// First, the request is admitted against its budgets (see admitBudget),
// and before an attempt on a deployment whose estimate is higher than the
// charge so far, the difference is admitted (see chargeFallback); a
// deployment the budgets have no room for is passed over.
//
// The plan is rec.plan, and the response headers start from rec.info.
//
// When the request's policy enables hedging, its first attempt may race a
// hedge on another entry of the plan (see race); the entries the race
// used are not tried again, and the plan carries on after it as it would
// after a failure.
func (g *snapshot) execute(ctx context.Context, ex Exchange, rec *record, stage stageFunc) {
	if !g.admitBudget(ctx, ex, rec) {
		return
	}
	p, info := &rec.plan, &rec.info
	st := execState{bestRank: math.MinInt, hedged: -1}
	retries := g.routing.Fallback.RetriesPerDeployment
	for i := range p.entries {
		if i == st.hedged {
			continue
		}
		e := &p.entries[i]
		for n := 0; n <= retries; n++ {
			retry := n > 0
			if retry {
				wait, ok := g.retryWait(ctx, st.lastErr, n-1)
				if !ok || !e.health.CanRetry() || !g.sleep(ctx, rec, wait) || !e.health.TryRetry() {
					break
				}
				g.metrics.retries.WithLabelValues(deploymentLabel(e.d), providers.Outcome(st.lastErr)).Inc()
			}
			if ctx.Err() != nil {
				g.answerFailure(ctx, ex, rec, failureState{})
				return
			}
			if reason := g.chargeFallback(ctx, rec, e); reason != "" {
				st.skipped = append(st.skipped, catalog.Exclusion{Deployment: e.d.ID, Reason: reason})
				break
			}
			if reason := e.acquire(); reason != "" {
				st.skipped = append(st.skipped, catalog.Exclusion{Deployment: e.d.ID, Reason: reason})
				break
			}
			adm, reason := e.health.AdmitFor(retry, rec.byok.usesTenantKey(e.d))
			if reason != "" {
				e.release()
				st.skipped = append(st.skipped, catalog.Exclusion{Deployment: e.d.ID, Reason: reason})
				break
			}
			if reason := rec.byok.claim(e.d); reason != "" {
				e.release()
				e.health.Done(adm, health.Result{Kind: providers.KindCanceled})
				st.skipped = append(st.skipped, catalog.Exclusion{Deployment: e.d.ID, Reason: reason})
				break
			}
			g.beginAttempt(rec, e, &st)

			var a attempt
			if h, ok := g.hedging(rec, i); ok {
				var raced, done bool
				a, raced, done = g.race(ctx, ex, rec, stage, h, adm, &st)
				if done {
					return
				}
				if raced {
					break
				}
			} else {
				retryReason := ""
				if retry {
					retryReason = providers.Outcome(st.lastErr)
				}
				a = g.runAttempt(ctx, ex, rec, stage, e, adm, info, retryReason)
				if a.committed || a.kind == "" {
					return
				}
			}
			if !g.attemptFailed(ctx, ex, rec, e, a, *info, &st) {
				return
			}
			if !providers.Retryable(a.err, rec.stream) {
				break
			}
		}
	}
	g.answerFailure(ctx, ex, rec, st.failureState())
}

// execState is what the executor knows of a request's failed attempts.
type execState struct {
	last      *planEntry // the deployment of the last failure
	lastErr   error
	best      failure
	bestRank  int
	failures  int
	limited   int // rate-limited failures
	lastLimit failure
	skipped   []catalog.Exclusion
	// hedged is the plan index of the entry a hedge race used besides the
	// first attempt's, or -1.
	hedged int
}

// failureState is the answer state of st once no attempt answered.
func (st *execState) failureState() failureState {
	return failureState{
		failures: st.failures, best: st.best, allLimited: st.failures > 0 && st.limited == st.failures,
		lastLimit: st.lastLimit, skipped: st.skipped,
	}
}

// beginAttempt counts an admitted attempt on e and sets the response
// headers it is made with: the attempt count, the model (a cross-model
// fallback is served by another model) and the route reason, after a
// fallback when the last failure was another deployment's.
func (g *snapshot) beginAttempt(rec *record, e *planEntry, st *execState) {
	if st.last != nil && st.last != e {
		kind := providers.Outcome(st.lastErr)
		g.metrics.fallbacks.WithLabelValues(deploymentLabel(st.last.d), deploymentLabel(e.d), kind).Inc()
		if rec.fallbackReason == "" {
			rec.fallbackReason = kind
		}
	}
	rec.attempts++
	info := &rec.info
	info.Attempts = rec.attempts
	info.Model = e.d.Model.ID
	info.RouteReason = rec.routeReason(&rec.plan)
	rec.deployment = e.d
}

// hedging returns how the request's attempt on plan entry i races a
// hedge, when it is the request's first attempt and its policy enables
// hedging (see planHedge). It is false at once otherwise, so a request
// without hedging takes the sequential path unchanged.
func (g *snapshot) hedging(rec *record, i int) (hedgePlan, bool) {
	if rec.attempts != 1 || rec.route == nil || !rec.route.eff.Hedging.Enabled {
		return hedgePlan{}, false
	}
	return g.planHedge(rec, i)
}

// attemptFailed records attempt a on e, which failed before answering the
// client, with info the headers it would be answered with (see
// recordFailure). A failure that does not fall back is answered at once,
// and attemptFailed returns false; otherwise the plan carries on.
func (g *snapshot) attemptFailed(ctx context.Context, ex Exchange, rec *record, e *planEntry, a attempt, info Info, st *execState) bool {
	g.recordFailure(ctx, rec, e, a, st)
	if !a.kind.FallsBack() {
		rec.respondError(ex, info, upstreamError(a.err))
		return false
	}
	return true
}

// recordFailure adds attempt a on e, which failed before answering the
// client, to st, with the request's headers as they are now, for the
// answer when every attempt fails (see answerFailure). A provider that
// rejected its credential is logged.
func (g *snapshot) recordFailure(ctx context.Context, rec *record, e *planEntry, a attempt, st *execState) {
	info := rec.info
	st.last, st.lastErr = e, a.err
	st.failures++
	f := failure{err: a.err, info: info}
	if r := failureRank(a.kind); r >= st.bestRank {
		st.best, st.bestRank = f, r
	}
	if a.kind == providers.KindRateLimited {
		st.limited++
		st.lastLimit = f
	}
	if a.kind == providers.KindAuth {
		if s := rec.byok.tenantSlot(e.d.Provider); s != nil {
			reqctx.Logger(ctx).WarnContext(ctx, "upstream rejected a tenant's own credential",
				"provider", e.d.Provider, "deployment", e.d.ID, "credential_id", s.id, "error", upstreamMessage(a.err))
			return
		}
		reqctx.Logger(ctx).ErrorContext(ctx, "upstream rejected the provider credential",
			"provider", e.d.Provider, "deployment", e.d.ID, "error", upstreamMessage(a.err))
	}
}

// failure is a failed attempt: its error, and the response headers it
// would have been answered with.
type failure struct {
	err  error
	info Info
}

// failureState is what execute knows when no attempt answered.
type failureState struct {
	failures   int
	best       failure
	allLimited bool
	lastLimit  failure
	skipped    []catalog.Exclusion
}

// answerFailure answers a request that no attempt answered. When the
// answer is one attempt's failure, the provider, upstream request id,
// dropped parameters and shim headers are that attempt's; the attempt
// count and route reason are the request's.
func (g *snapshot) answerFailure(ctx context.Context, ex Exchange, rec *record, f failureState) {
	var (
		e      *Error
		answer *failure
	)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		e = deadlineExceeded(rec.deadline)
	case ctx.Err() != nil:
		e = upstreamError(&providers.Error{Kind: providers.KindCanceled})
		rec.errorCode = codeCanceled
	case f.failures == 0:
		// Every entry was skipped. When the request's own credentials are
		// all that kept it out (a rejected credential's probe taken by
		// another request, P16 review B31), the answer is the one routing
		// gives for that state, not the gateway's 503.
		e = credentialAnswer(rec.plan.model, append(slices.Clip(rec.plan.exclusions), f.skipped...), rec.byok)
		if e == nil {
			e = noHealthyUpstream(rec.plan.model, f.skipped)
		}
	case f.allLimited:
		answer = &f.lastLimit
	default:
		answer = &f.best
	}
	info := rec.info
	if answer != nil {
		e = upstreamError(answer.err)
		info = answer.info
		info.Attempts, info.RouteReason = rec.info.Attempts, rec.info.RouteReason
		rec.upstreamFailed(answer.err)
	}
	rec.respondError(ex, info, e)
}

// failureRank orders failure kinds by how much their error tells the
// client, for the answer when every attempt failed. Later failures win
// ties.
//
// An adapter's local rejection (unsupported) ranks below every other
// kind: it is the answer only when every attempt was rejected so. Once
// another deployment has tried the request, its failure explains the
// outcome better than a 400 that says the request itself is wrong when
// another provider would have accepted it.
func failureRank(k providers.Kind) int {
	switch k {
	case providers.KindContextLength:
		return 6
	case providers.KindNotFound:
		return 5
	case providers.KindServerError:
		return 4
	case providers.KindTimeout:
		return 3
	case providers.KindAuth:
		return 2
	case providers.KindTransport:
		return 1
	case providers.KindUnsupported:
		return -1
	}
	return 0
}

// retryWait returns how long to wait before retry n (0 for the first) of
// a failure err, and false when the failure may not be retried within the
// deadline: a 429 waits for its Retry-After, which must fit the remaining
// time (a 429 without one is not retried); anything else waits a full
// jitter backoff, which must fit too.
func (g *snapshot) retryWait(ctx context.Context, err error, n int) (time.Duration, bool) {
	remaining := time.Duration(1<<63 - 1)
	if dl, ok := ctx.Deadline(); ok {
		remaining = time.Until(dl)
	}
	var pe *providers.Error
	if errors.As(err, &pe) && pe.Kind == providers.KindRateLimited {
		if pe.RetryAfter <= 0 || pe.RetryAfter >= remaining {
			return 0, false
		}
		return pe.RetryAfter, true
	}
	w := g.jitter(backoffCap(g.routing.Fallback.BackoffBase.Std(), g.routing.Fallback.BackoffMax.Std(), n))
	if w >= remaining {
		return 0, false
	}
	return w, true
}

// backoffCap is the upper bound of the full-jitter sleep before retry n:
// min(max, base×2^n).
func backoffCap(base, maxWait time.Duration, n int) time.Duration {
	d := base
	for range n {
		if d >= maxWait {
			break
		}
		d *= 2
	}
	return min(d, maxWait)
}

// sleep waits for d, or until ctx is done, and reports whether it waited
// the whole time. The wait counts as neither overhead nor upstream time.
func (g *snapshot) sleep(ctx context.Context, rec *record, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	start := time.Now()
	t := time.NewTimer(d)
	defer t.Stop()
	defer func() { rec.backoff += time.Since(start) }()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// runAttempt makes one admitted attempt on e (see try), which holds a
// concurrency slot of its provider, and records it. If the attempt panics, the slot is
// released and the admission ended, as neutral for the breaker, before the
// panic goes on: neither may leak.
//
// It also notes whether the attempt reached the upstream (see sentTrace)
// and was or may have been billed without serving the request (see
// record.noteBilled): such an attempt is charged its exact usage when the
// upstream reported it, and a request no upstream served is otherwise
// charged its estimate (see record.account).
//
// The attempt is traced as a tracing.SpanUpstreamAttempt span (see
// endAttemptSpan), the parent of the adapter's HTTP call; retryReason is
// the failure kind a retry follows, or "" for a first attempt.
func (g *snapshot) runAttempt(ctx context.Context, ex Exchange, rec *record, stage stageFunc, e *planEntry, adm health.Admission, info *Info, retryReason string) attempt {
	rec.startAttempt(e.health, adm)
	ctx, span := tracing.Start(ctx, tracing.SpanUpstreamAttempt)
	ended := false
	defer func() {
		if !ended {
			e.release()
			rec.reportHealth(health.Result{Kind: providers.KindCanceled})
			span.End()
		}
	}()
	var sent atomic.Bool
	start, startedAt := time.Now(), g.now()
	a := g.try(sentTrace(ctx, &sent), ex, rec, stage, e, info)
	dur := time.Since(start)
	ended = true
	e.release()
	if !rec.served && sent.Load() && rec.noteBilled(e.d, a) {
		rec.sentPlain = true
		rec.sentPlainEst = max(rec.sentPlainEst, g.estimate(rec, e.d))
	}
	g.recordAttempt(ctx, rec, e, a, startedAt, dur, "")
	endAttemptSpan(span, rec.attempts, e.d, a, retryReason)
	return a
}

// endAttemptSpan ends the span of attempt number n on d, which ended with
// a: its number, provider, deployment and outcome, the retry reason when
// it is a retry, the GenAI system, the upstream model and the token
// counts, and an error status when it failed. Never content.
func endAttemptSpan(span trace.Span, n int, d *catalog.Deployment, a attempt, retryReason string) {
	if span.IsRecording() {
		outcome := providers.OutcomeOK
		if a.kind != "" {
			outcome = string(a.kind)
			span.SetStatus(codes.Error, outcome)
		}
		span.SetAttributes(
			tracing.AttrAttemptNumber.Int(n),
			tracing.AttrProvider.String(d.Provider),
			tracing.AttrDeployment.String(d.ID),
			tracing.AttrOutcome.String(outcome),
		)
		if retryReason != "" {
			span.SetAttributes(tracing.AttrRetryReason.String(retryReason))
		}
		ga := tracing.GenAI{System: tracing.GenAISystem(d.ProviderType), RequestModel: d.UpstreamModel}
		if u := a.usage; u != nil {
			ga.InputTokens, ga.OutputTokens = u.PromptTokens, u.CompletionTokens
		}
		tracing.SetGenAI(span, ga)
	}
	span.End()
}

// sentTrace returns ctx with an HTTP client trace that sets sent once the
// upstream request has been written in full, or the upstream has begun to
// answer: from then on the upstream may process, and bill, the request
// whatever happens to the attempt. A request that failed before, such as
// on a dial failure, never reached it.
func sentTrace(ctx context.Context, sent *atomic.Bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				sent.Store(true)
			}
		},
		GotFirstResponseByte: func() { sent.Store(true) },
	})
}

// noteBilled records attempt a on d, which reached the upstream without
// serving the request, when it was or may have been billed. An answer the
// upstream billed and the adapter failed (providers.Error.Billed, such as
// Gemini's MALFORMED_FUNCTION_CALL) with its usage reported, at known
// prices, is charged exactly, whether or not a later attempt serves the
// request (see record.billed). Any other billed or billable failure makes
// d the deployment a request no upstream served is charged its estimate
// at (sentTo); noteBilled then reports true.
func (r *record) noteBilled(d *catalog.Deployment, a attempt) bool {
	var pe *providers.Error
	isErr := errors.As(a.err, &pe)
	if u := providers.BilledUsage(a.err); u != nil {
		t := usage.FromUsage(u)
		if c, ok := usage.CostFor(d.Model.Type, t, d.Prices); ok {
			r.billed = append(r.billed, billedAttempt{d: d, tokens: t, cost: c})
			return false
		}
	}
	if billable(a.kind) || (isErr && pe.Billed) {
		r.sentTo = d
		return true
	}
	return false
}

// billable reports whether an attempt that reached the upstream and ended
// with kind, without serving the request, may have been billed: anything
// but an upstream refusal (a 4xx answer), which is not, and the adapter's
// own rejection, which never reaches the upstream. A cancellation, a
// timeout, a broken connection and a 5xx may all come after the upstream
// did the work. An *Error whose Billed is set was billed whatever its kind
// (see noteBilled).
func billable(k providers.Kind) bool {
	switch k {
	case providers.KindClientError, providers.KindAuth, providers.KindNotFound, providers.KindContextLength,
		providers.KindContentFilter, providers.KindRateLimited, providers.KindUnsupported:
		return false
	}
	return true
}

// recordAttempt records one attempt in the health tracker, the metrics and
// the request's record.
//
// A half-open probe ends at the attempt's commit point, when the upstream
// has answered (see responseAttempt and streamAttempt), so a probe that is
// a long stream closes the breaker at once. The attempt's outcome is
// recorded here, when it ends: a failure before the commit point ends its
// admission (health.Deployment.Done); after it, health.Deployment.Finish
// records a success, or an upstream failure mid-stream (an idle timeout,
// a dropped connection, an error event), which counts toward the breaker
// as any failure does.
//
// Some failures are not the deployment's fault and are recorded as
// neutral (canceled): a timeout or connection failure caused by the
// request's own deadline or by the client going away, and, after the
// commit point, the provider's total timeout, which is the request's own
// budget running out. A client that went away or stopped reading
// (server.write_timeout) is canceled already.
//
// startedAt is when the attempt started, on the gateway's clock
// (Options.Clock), the one the credential health is ordered by. mark,
// when set, is appended to the attempt's outcome in the attempt chain
// (the hedge's ":hedge").
func (g *snapshot) recordAttempt(ctx context.Context, rec *record, e *planEntry, a attempt, startedAt time.Time, dur time.Duration, mark string) {
	healthKind := a.kind
	switch {
	case ctx.Err() != nil && (a.kind == providers.KindTimeout || a.kind == providers.KindTransport):
		healthKind = providers.KindCanceled
	case rec.reported && a.kind == providers.KindTimeout && isTotalTimeout(a.err):
		healthKind = providers.KindCanceled
	}
	res := health.Result{Kind: healthKind, Stream: rec.stream}
	if a.kind == providers.KindRateLimited {
		var pe *providers.Error
		if errors.As(a.err, &pe) {
			res.RetryAfter = pe.RetryAfter
		}
	}
	// Refusals and rate limits are the key's that got them (keyOutcome).
	g.keyOutcome(rec, e.d, a.kind, a.err, startedAt, &res)
	outcome := string(a.kind)
	if a.kind == "" {
		outcome = providers.OutcomeOK
		res.TTFT = a.ttft
		if a.ttft > 0 && a.usage != nil && a.usage.CompletionTokens > 0 && dur > a.ttft {
			res.TokensPerSec = float64(a.usage.CompletionTokens) / (dur - a.ttft).Seconds()
		}
	}
	if rec.reported {
		e.health.Finish(res)
	} else {
		rec.reportHealth(res)
	}
	m := g.metrics
	d := e.d
	m.upstreamRequests.WithLabelValues(providerLabel(d.Provider), modelLabel(d), outcome, rec.byok.keyLabel(d.Provider)).Inc()
	m.upstreamDuration.WithLabelValues(providerLabel(d.Provider), modelLabel(d)).Observe(dur.Seconds())
	if a.kind == "" && a.ttft > 0 {
		m.upstreamTTFT.WithLabelValues(providerLabel(d.Provider), modelLabel(d)).Observe(a.ttft.Seconds())
	}
	rec.addChain(d.ID, outcome+mark)
}

// isTotalTimeout reports whether err is a provider's total timeout.
func isTotalTimeout(err error) bool {
	var pe *providers.Error
	return errors.As(err, &pe) && pe.Timeout == providers.TimeoutTotal
}

// upstreamMessage is the loggable message of an adapter error.
func upstreamMessage(err error) string {
	var pe *providers.Error
	if errors.As(err, &pe) {
		return pe.Message
	}
	return "connection to the upstream failed"
}

// responseAttempt finishes a non-streaming attempt that started at start:
// a failure is returned for the executor to handle, and a success is
// committed in the deployment's health, the attempt's commit point (see
// recordAttempt), then answered (translated by conv, if set).
func (g *snapshot) responseAttempt(ex Exchange, rec *record, start time.Time, resp *providers.Response, err error, info *Info, conv converter) attempt {
	rec.upstreamWait += time.Since(start)
	if err != nil {
		rec.upstreamFailed(err)
		info.UpstreamRequestID = rec.upstreamRequestID
		return attempt{kind: outcome(err), err: err}
	}
	rec.commitHealth(resp.TTFT)
	rec.served = true
	rec.ttft = resp.TTFT
	rec.usage = resp.Usage
	rec.upstreamRequestID = resp.UpstreamRequestID
	rec.errorMessage = ""
	info.UpstreamRequestID = resp.UpstreamRequestID
	a := attempt{committed: true, ttft: resp.TTFT, usage: resp.Usage}
	body := resp.Body
	if rec.shadow.sampled {
		rec.shadow.body = body
	}
	if rec.cache.eligible && conv == nil {
		rec.cache.body = body
	}
	if resp.Usage == nil {
		rec.outBytes = responseOutputBytes(body)
	}
	if conv != nil {
		out, cerr := conv.response(body)
		if cerr != nil {
			rec.errorMessage = "could not translate the upstream response"
			rec.respondError(ex, *info, badUpstreamResponse())
			return a
		}
		body = out
	}
	info.CostUSD = rec.costHeader()
	rec.status = resp.Status
	wstart := time.Now()
	ex.Respond(*info, resp.Status, body)
	rec.wroteClient(wstart)
	return a
}

// opener starts an upstream stream; it returns once the first event has
// arrived.
type opener func(ctx context.Context) (providers.Stream, error)

// streamAttempt makes a streaming attempt. Until the first upstream event
// nothing is sent, so a failure is returned for the executor to retry or
// fall back, unless keep-alives have already committed the response.
// The first event is the attempt's commit point, for its deployment's
// health too (see recordAttempt); from then on the stream is forwarded
// (see pump) and the attempt is committed.
func (g *snapshot) streamAttempt(ctx context.Context, ex Exchange, rec *record, info *Info, wantUsage bool, conv converter, open opener) attempt {
	start := time.Now()
	var (
		s   providers.Stream
		err error
	)
	if ka := g.routing.StreamKeepalive.Std(); ka > 0 {
		s, err = g.openWithKeepalive(ctx, ex, rec, info, ka, open)
	} else {
		s, err = open(ctx)
	}
	wait := time.Since(start)
	if err != nil {
		rec.upstreamWait += wait
		return streamFailed(ex, rec, info, conv, err)
	}
	return deliverStream(ex, rec, info, wantUsage, conv, s, wait)
}

// streamFailed returns the attempt of a stream that failed with err before
// its first event. Unless keep-alives committed the response, it is a
// failure for the executor to retry or fall back; once they have, no
// fallback is possible and the stream ends with an error event.
func streamFailed(ex Exchange, rec *record, info *Info, conv converter, err error) attempt {
	rec.upstreamFailed(err)
	info.UpstreamRequestID = rec.upstreamRequestID
	kind := outcome(err)
	if !rec.committed {
		return attempt{kind: kind, err: err}
	}
	// Keep-alives committed the response: no fallback is possible.
	if kind == providers.KindCanceled {
		rec.errorCode = codeClientGone
	} else {
		rec.errorCode = codeUpstreamError
		wstart := time.Now()
		sendStreamError(ex, conv, err)
		rec.wroteClient(wstart)
	}
	return attempt{kind: kind, err: err, committed: true}
}

// deliverStream forwards stream s, whose first event arrived after wait,
// to the client: its commit point (see recordAttempt), then pump. It closes
// s.
func deliverStream(ex Exchange, rec *record, info *Info, wantUsage bool, conv converter, s providers.Stream, wait time.Duration) attempt {
	defer func() { _ = s.Close() }()
	// The commit point: the upstream has answered.
	rec.commitHealth(s.TTFT())
	rec.served = true
	rec.ttft = s.TTFT()
	rec.upstreamRequestID = s.UpstreamRequestID()
	rec.errorMessage = ""
	info.UpstreamRequestID = s.UpstreamRequestID()

	kind, serr := pump(ex, rec, s, *info, wantUsage, &wait, conv)
	// A stream that did not complete may have reported only part of its
	// usage, such as Anthropic's message_start (see record.account). One
	// that ended with an answer the upstream billed (providers.Error.Billed,
	// such as Gemini's MALFORMED_FUNCTION_CALL) reported its final usage,
	// which is charged as is, once, as the served deployment's.
	rec.usage, rec.usagePartial = s.Usage(), kind != ""
	if u := providers.BilledUsage(serr); u != nil {
		rec.usage, rec.usagePartial = u, false
	}
	rec.upstreamWait += wait
	return attempt{kind: kind, err: serr, committed: true, ttft: s.TTFT(), usage: rec.usage}
}

// openWithKeepalive opens a stream while sending keep-alives: once the
// request has waited interval for a first event, the response is
// committed (200 and the SSE headers) and a ": keep-alive" comment is
// sent every interval until the stream opens or fails. A client that goes
// away cancels the attempt.
func (g *snapshot) openWithKeepalive(ctx context.Context, ex Exchange, rec *record, info *Info, interval time.Duration, open opener) (providers.Stream, error) {
	type result struct {
		s   providers.Stream
		err error
		// panicked is set, with the panic's value, when open panicked; the
		// panic is raised again on the handler's goroutine, for the
		// server's recovery to handle.
		panicked bool
		value    any
	}
	actx, cancel := context.WithCancel(ctx)
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if v := recover(); v != nil {
				r = result{panicked: true, value: v}
			}
			done <- r
		}()
		r.s, r.err = open(actx)
	}()
	if rec.keepaliveDue.IsZero() {
		rec.keepaliveDue = rec.start.Add(interval)
	}
	timer := time.NewTimer(time.Until(rec.keepaliveDue))
	defer timer.Stop()
	for {
		select {
		case r := <-done:
			if r.panicked {
				cancel()
				panic(r.value)
			}
			if r.err != nil {
				cancel()
				return nil, r.err
			}
			return cancelOnClose{Stream: r.s, cancel: cancel}, nil
		case <-timer.C:
		}
		wstart := time.Now()
		err := error(nil)
		if !rec.committed {
			err = ex.StartStream(*info)
			rec.committed = true
			rec.status = http.StatusOK
		}
		if err == nil {
			err = ex.Comment("keep-alive")
		}
		rec.wroteClient(wstart)
		if err != nil {
			// The client is gone: stop the attempt.
			cancel()
			switch r := <-done; {
			case r.panicked:
				panic(r.value)
			case r.s != nil:
				_ = r.s.Close()
			}
			return nil, &providers.Error{Kind: providers.KindCanceled, Provider: info.Provider, Message: "the client went away"}
		}
		rec.keepaliveDue = rec.keepaliveDue.Add(interval)
		timer.Reset(time.Until(rec.keepaliveDue))
	}
}

// cancelOnClose is a stream whose Close also cancels its context.
type cancelOnClose struct {
	providers.Stream
	cancel context.CancelFunc
}

// Close implements providers.Stream.
func (s cancelOnClose) Close() error {
	err := s.Stream.Close()
	s.cancel()
	return err
}
