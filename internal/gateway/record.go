package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"switchyard/internal/apierror"
	"switchyard/internal/budget"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/health"
	"switchyard/internal/policy"
	"switchyard/internal/providers"
	"switchyard/internal/reqctx"
	"switchyard/internal/router"
	"switchyard/internal/schema"
	"switchyard/internal/tracing"
	"switchyard/internal/usage"
)

// record collects what one request did, for its metrics and its
// access-log annotations.
type record struct {
	// pol is the policy engine of the request, from the directory it
	// authenticated against; nil before knownCaller.
	pol *policy.Engine
	// dir is the directory the request authenticated against, loaded once
	// (knownCaller); nil before knownCaller.
	dir      *controlplane.Directory
	g        *snapshot
	ctx      context.Context
	start    time.Time
	endpoint string

	requestedModel string
	stream         bool
	alias          string
	deployment     *catalog.Deployment // the deployment of the last attempt
	dropped        []string
	excluded       int
	errorCode      string
	errorMessage   string
	// deadline is the request's timeout, once known.
	deadline time.Duration
	// info is what the response headers say; plan is the request's plan.
	info Info
	plan plan

	upstreamWait time.Duration // time spent blocked on the upstream
	clientWait   time.Duration // time spent writing to the client
	backoff      time.Duration // time spent waiting before retries
	// served is set once the upstream accepted the request: a 2xx answer,
	// or a stream whose first event arrived. Tokens were spent from then
	// on, so a missing usage is unknown, not zero.
	served bool
	// sentTo is the deployment of the last attempt that reached the
	// upstream and may have been billed without serving the request (see
	// runAttempt), or nil. A request no upstream served is charged its
	// estimate if it is set, and nothing otherwise.
	sentTo *catalog.Deployment
	// sentPlain is set when an attempt other than a hedge set sentTo, so
	// that an unserved request is charged its admitted estimate (see
	// unservedCharge).
	sentPlain bool
	// sentPlainEst is the largest estimate among those attempts, so that
	// a fallback after a hedge race is charged for (see unservedCharge).
	sentPlainEst int64
	// billed lists the attempts the upstream answered and billed but that
	// failed, with the exact usage they reported (see noteBilled). They are
	// charged as overhead, on top of what served the request.
	billed []billedAttempt
	ttft   time.Duration
	usage  *schema.Usage
	// usagePartial is set when usage is what a stream reported before it
	// broke off, which may not count all its output.
	usagePartial      bool
	upstreamRequestID string

	// attempts counts the upstream attempts; chain lists the first
	// maxChain of them as deployment:outcome, comma-separated.
	attempts int
	chain    string
	nchain   int
	// fallbackReason is the failure kind that caused the first fallback,
	// or "".
	fallbackReason string
	// committed is set once a stream's response has started.
	committed bool
	// curHealth and curAdmission are the deployment and admission of the
	// attempt in progress; reported is set once the admission has been
	// ended (see reportHealth and commitHealth).
	curHealth    *health.Deployment
	curAdmission health.Admission
	reported     bool
	// keepaliveDue is when the next keep-alive is due, once keep-alives
	// have started.
	keepaliveDue time.Time

	// tenant and keyID identify the caller; authenticated is set when the
	// auth middleware did. tags are its attribution tags.
	tenant, keyID string
	authenticated bool
	tags          map[string]string
	// caller is the caller's view of its tenant and scopes its budget
	// scopes, from the directory entry it authenticated with (see
	// knownCaller); caller is never nil once knownCaller has passed.
	caller *config.Tenant
	scopes []budget.Scope
	// byok is the caller's own provider keys (bring your own key), or nil
	// when its byok is off.
	byok *byokState
	// status is the HTTP status the client was sent, once it was.
	status int
	// model is the resolved catalog model, the baseline of the savings.
	model *catalog.Model
	// inBytes and inImages are the request's input for the token
	// estimates (see inputSize); estIn gives the input estimate on a
	// model. estOut is the output token estimate for budget admission:
	// max_tokens when set.
	inBytes, inImages, estOut int64
	// adm is the request's budget admission, when admitted is set.
	adm      budget.Admission
	admitted bool
	// outBytes counts the output text relayed from a stream, for the
	// estimate when the upstream reports no usage.
	outBytes int64
	// acct is what the request used and cost, once computed (see account).
	acct *accounting

	// route is the routing outcome of a chat or legacy completion request,
	// once routed. profile and routingMode are what its usage event
	// records; baseReason is its route reason before any fallback.
	route                *routed
	rt                   routed // the storage of route
	profile, routingMode string
	baseReason           string
	// dryRun is set for the explain endpoint, which neither settles a
	// budget nor records usage.
	dryRun bool
	// shadow is what a request in its policy's shadow sample collects
	// (see decideShadow).
	shadow shadowState
	// cache is what the cache layer knows of a chat request.
	cache cacheState
	// hedge is what the hedge race of the request's first attempt did.
	hedge hedgeRecord
	// sideEffects is set when the request asks the provider to act on its
	// own (hosted tools; see sideEffects), so it is never hedged.
	sideEffects bool
}

// startAttempt makes the admitted attempt adm on d the attempt in
// progress.
func (r *record) startAttempt(d *health.Deployment, adm health.Admission) {
	r.curHealth, r.curAdmission, r.reported = d, adm, false
}

// reportHealth ends the admission of the attempt in progress with its
// result, unless it has been ended already: an admission is ended exactly
// once.
func (r *record) reportHealth(res health.Result) {
	if r.reported || r.curHealth == nil {
		return
	}
	r.reported = true
	r.curHealth.Done(r.curAdmission, res)
}

// commitHealth ends the admission of the attempt in progress at its commit
// point, once the upstream has answered after ttft (see
// health.Deployment.Commit). Its outcome is recorded when it ends.
func (r *record) commitHealth(ttft time.Duration) {
	if r.reported || r.curHealth == nil {
		return
	}
	r.reported = true
	r.curHealth.Commit(r.curAdmission, ttft, r.stream)
}

// routeReason is the X-Switchyard-Route-Reason of an attempt on plan p:
// fallback:<kind> once a fallback happened, else the routing decision's
// reason (see baseReason), else pinned or cheapest_eligible.
func (r *record) routeReason(p *plan) string {
	switch {
	case r.fallbackReason != "":
		return reasonFallback + r.fallbackReason
	case r.baseReason != "":
		return r.baseReason
	case p.pinned:
		return reasonPinned
	}
	return reasonCheapest
}

// addChain appends an attempt to the chain, up to maxChain of them.
func (r *record) addChain(deployment, outcome string) {
	switch {
	case r.nchain >= maxChain:
		return
	case r.nchain == 0:
		r.chain = deployment + ":" + outcome
	default:
		r.chain += "," + deployment + ":" + outcome
	}
	r.nchain++
}

func (g *snapshot) newRecord(ctx context.Context, endpoint string) *record {
	r := &record{g: g, ctx: ctx, start: time.Now(), endpoint: endpoint}
	r.identify()
	return r
}

// noTenant is the tenant of a request without a Principal: no policy,
// budgets or rate limit of its own.
var noTenant = &config.Tenant{}

// knownCaller resolves the request's caller and reports whether the
// snapshot can serve it. A request keeps the directory entry it
// authenticated with (auth.Principal.Tenant and Budgets), so it sees one
// consistent tenant for its whole life, even if a reload or the control
// plane changes or removes the tenant or key meanwhile: a revocation stops
// new requests, and those in flight finish. A Principal made by hand,
// without an entry, is looked up in the directory in force, and refused
// when the directory does not know it.
//
// The caller's policy must be one the snapshot defines. A request
// authenticates before it loads the gateway's snapshot, and a reload
// commits the snapshot before it swaps the directory, so a request that
// authenticated just before a reload with a key whose policy the reload
// removed can meet a snapshot without that policy. Such a request, like
// an unknown one, is answered 401 invalid_api_key, as the auth middleware
// answers an unknown key, before it is routed or charged, and records no
// usage event. A request without a Principal (the gateway used without
// the auth middleware) is not checked.
func (g *snapshot) knownCaller(ex Exchange, rec *record) bool {
	if e := g.checkHops(ex); e != nil {
		rec.respondError(ex, Info{}, e)
		return false
	}
	if !rec.authenticated {
		rec.caller = noTenant
		return true
	}
	// One directory load for the whole request: its caller, its policy
	// engine and its endpoints and credentials (review round 1).
	dir := g.directory()
	rec.dir = dir
	if rec.caller == nil {
		if p, ok := dir.Caller(rec.tenant, rec.keyID); ok {
			rec.caller, rec.scopes = p.Tenant, p.Budgets
		}
	}
	rec.pol = g.engineIn(dir)
	if rec.caller != nil && rec.pol.Known(*rec.caller, rec.keyID) {
		rec.byok = g.newByok(rec.ctx, rec, dir)
		return true
	}
	rec.authenticated = false
	rec.respondError(ex, Info{}, unknownKey())
	return false
}

// respondError sends e and records it.
func (r *record) respondError(ex Exchange, info Info, e *Error) {
	if r.errorCode == "" {
		r.errorCode = e.Code
		if e.Code == "" && e.Body != nil {
			r.errorCode = codeUpstreamError
		}
	}
	r.status = e.Status
	start := time.Now()
	ex.RespondError(info, e)
	r.wroteClient(start)
}

// wroteClient records a write to the client that began at start. That
// time is the client's, not the gateway's overhead.
func (r *record) wroteClient(start time.Time) {
	r.clientWait += time.Since(start)
}

// upstreamFailed records the details of an adapter error.
func (r *record) upstreamFailed(err error) {
	var pe *providers.Error
	if errors.As(err, &pe) {
		r.upstreamRequestID = pe.UpstreamRequestID
		r.errorMessage = pe.Message
		if pe.Kind == providers.KindCanceled {
			r.errorCode = codeCanceled
		}
	}
}

// done is deferred by each endpoint's handler: it finishes the record (see
// finish) and, when the handler is panicking, first records the 500 that
// the server's recovery answers, then lets the panic go on. A deliberate
// abort (http.ErrAbortHandler) keeps the status already sent.
func (r *record) done() {
	if v := recover(); v != nil {
		if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			r.status = http.StatusInternalServerError
		}
		r.finish()
		panic(v)
	}
	r.finish()
}

// finish records the overhead metric and annotates the access-log line
// with the completion fields. The status is the access line's own.
// Overhead is the request's time minus the time spent waiting on the
// upstream, writing to the client and waiting before retries. Instrument
// records the request count and duration; the executor records each
// upstream attempt.
//
// alias and dropped_params (the removed parameters, comma-separated) are
// logged only when set; excluded counts the deployments that could not
// serve the request. attempts counts the upstream attempts, attempt_chain
// lists them (deployment:outcome, comma-separated, at most ten) when there
// were any, and fallback_reason is the failure kind that caused the first
// fallback, when one happened. deadline_ms is the request's deadline once
// known.
//
// hedge (primary or hedge, the attempt that answered, or failed when both
// failed first) and hedge_delay_ms are logged for a request whose hedge
// started (DESIGN §14.9); in the attempt chain, which lists attempts as
// they end, the hedge's attempt is deployment:outcome:hedge.
//
// prompt_tokens and completion_tokens are the usage the upstream
// reported, and cached_tokens and cache_write_tokens the prompt tokens it
// reported as read from and written to its prompt cache. They are 0 when
// the upstream never accepted the request (it was rejected before or by
// the upstream), and omitted when the upstream served it but reported no
// usage, for example a stream from a deployment without stream_usage: the
// count is then unknown, not zero.
//
// Before that it settles the request's budget admission and records its
// usage event and cost metrics (see settle and recordUsage); cost_usd is
// logged when the cost is known and the upstream accepted the request.
func (r *record) finish() {
	latency := time.Since(r.start)
	if !r.dryRun {
		r.settle()
		_, span := tracing.Start(r.ctx, tracing.SpanUsageRecord)
		r.recordUsage(latency)
		span.End()
		r.recordAffinity()
		r.offerShadow()
	}
	r.annotateSpan()
	overhead := max(latency-r.upstreamWait-r.clientWait-r.backoff, 0)
	r.g.metrics.overhead.WithLabelValues(r.endpoint).Observe(overhead.Seconds())

	deployment := ""
	switch {
	case r.deployment != nil:
		deployment = r.deployment.ID
	case r.cache.entry != nil:
		deployment = r.cache.entry.Deployment
	}

	attrs := make([]slog.Attr, 0, 32)
	attrs = append(attrs,
		slog.String("requested_model", r.requestedModel),
		slog.String("deployment", deployment),
		slog.Int("excluded", r.excluded),
		slog.Bool("stream", r.stream),
		slog.Int("attempts", r.attempts),
		slog.Float64("ttft_ms", ms(r.ttft)),
		slog.Float64("latency_ms", ms(latency)),
		slog.Float64("overhead_ms", ms(overhead)),
	)
	if r.deadline > 0 {
		attrs = append(attrs, slog.Int64("deadline_ms", r.deadline.Milliseconds()))
	}
	// The optional fields appear only when set: every attr costs the
	// redacting handler and the shared log writer on the hot path.
	if r.nchain > 0 {
		attrs = append(attrs, slog.String("attempt_chain", r.chain))
	}
	if r.fallbackReason != "" {
		attrs = append(attrs, slog.String("fallback_reason", r.fallbackReason))
	}
	if r.hedge.lane != "" {
		attrs = append(attrs, slog.String("hedge", r.hedge.lane), slog.Float64("hedge_delay_ms", ms(r.hedge.delay)))
	}
	if r.alias != "" {
		attrs = append(attrs, slog.String("alias", r.alias))
	}
	if len(r.dropped) > 0 {
		// A string, not a list: the redacting handler inspects every
		// KindAny value by reflection.
		attrs = append(attrs, slog.String("dropped_params", strings.Join(r.dropped, ",")))
	}
	switch {
	case r.usage != nil:
		var cached, written int64
		if pd := r.usage.PromptTokensDetails; pd != nil {
			cached, written = pd.CachedTokens, pd.CacheWriteTokens
		}
		attrs = append(attrs,
			slog.Int64("prompt_tokens", r.usage.PromptTokens),
			slog.Int64("completion_tokens", r.usage.CompletionTokens),
			slog.Int64("cached_tokens", cached),
			slog.Int64("cache_write_tokens", written))
	case !r.served:
		attrs = append(attrs, slog.Int64("prompt_tokens", 0), slog.Int64("completion_tokens", 0),
			slog.Int64("cached_tokens", 0), slog.Int64("cache_write_tokens", 0))
	}
	if a := r.account(); (r.served || r.cache.entry != nil) && a.costKnown {
		attrs = append(attrs, slog.String("cost_usd", a.cost.String()))
	}
	if r.cache.status != "" {
		attrs = append(attrs, slog.String("cache", r.cache.status))
	}
	attrs = append(attrs,
		slog.String("upstream_request_id", r.upstreamRequestID),
		slog.String("error_code", r.errorCode),
	)
	if r.errorMessage != "" {
		attrs = append(attrs, slog.String("error", r.errorMessage))
	}
	if r.route != nil {
		attrs = r.routeAttrs(attrs)
	}
	reqctx.Annotate(r.ctx, attrs...)
}

// annotateSpan sets the request's outcome on its root span, when it is
// recorded: the switchyard.* attributes (tenant, the key's ID, profile,
// cache status, route reason, cost when known, attempts) and the GenAI
// ones (the provider type, the model asked for and the catalog model
// that answered, and the tokens). Never content.
func (r *record) annotateSpan() {
	span := trace.SpanFromContext(r.ctx)
	if !span.IsRecording() {
		return
	}
	attrs := make([]attribute.KeyValue, 0, 8)
	if r.authenticated {
		attrs = append(attrs, tracing.AttrTenant.String(r.tenant), tracing.AttrKeyID.String(r.keyID))
	}
	if r.route != nil && r.route.eff.Profile != "" {
		attrs = append(attrs, tracing.AttrProfile.String(r.route.eff.Profile))
	}
	if r.cache.status != "" {
		attrs = append(attrs, tracing.AttrCacheStatus.String(r.cache.status))
	}
	if r.info.RouteReason != "" {
		attrs = append(attrs, tracing.AttrRouteReason.String(r.info.RouteReason))
	}
	a := r.account()
	if (r.served || r.cache.entry != nil) && a.costKnown {
		attrs = append(attrs, tracing.AttrCostUSD.Float64(a.cost.Float64()))
	}
	attrs = append(attrs, tracing.AttrAttempts.Int(r.attempts))
	span.SetAttributes(attrs...)

	ga := tracing.GenAI{RequestModel: r.requestedModel}
	switch {
	case r.deployment != nil:
		ga.System, ga.ResponseModel = tracing.GenAISystem(r.deployment.ProviderType), r.deployment.Model.ID
	case r.cache.entry != nil:
		ga.ResponseModel = r.cache.entry.Model
	}
	if r.served || r.cache.entry != nil {
		ga.InputTokens = a.tokens.Input + a.tokens.CachedInput + a.tokens.CacheWrite + a.tokens.CacheWrite1h
		ga.OutputTokens = a.tokens.Output
	}
	tracing.SetGenAI(span, ga)
}

// routeAttrs appends the routing fields of the access log, and counts the
// served decision in route_decisions_total: policy, matched_rule and
// matched_quality_rule (when set), profile, routing_mode, the assessment's category and difficulty, quality_bar,
// served_q (the served deployment's q̂), relaxed (the relaxed soft checks,
// comma-separated), in observe mode shadow_deployment, and prompt_cache,
// the prompt-cache affinity lookup's result (hit, miss or error; omitted
// when the policy has affinity off), with prompt_cache_tokens, the
// tokens recorded for the match, on a hit.
func (r *record) routeAttrs(attrs []slog.Attr) []slog.Attr {
	rt := r.route
	exp := &rt.served.Explanation
	// The policy and the rule are logged only when set, as the other
	// optional fields are: each attr costs the redacting handler.
	if rt.eff.PolicyID != "" {
		attrs = append(attrs, slog.String("policy", rt.eff.PolicyID))
	}
	if rt.eff.MatchedRule != "" {
		attrs = append(attrs, slog.String("matched_rule", rt.eff.MatchedRule))
	}
	if rt.eff.MatchedQualityRule != "" {
		attrs = append(attrs, slog.String("matched_quality_rule", rt.eff.MatchedQualityRule))
	}
	if rt.eff.TenantRule != "" {
		attrs = append(attrs, slog.String("tenant_rule", rt.eff.TenantRule))
	}
	if rt.eff.TenantQualityRule != "" {
		attrs = append(attrs, slog.String("tenant_quality_rule", rt.eff.TenantQualityRule))
	}
	attrs = append(attrs,
		slog.String("profile", rt.eff.Profile),
		slog.String("routing_mode", rt.eff.RoutingMode),
		slog.String("category", rt.assessment.Category),
		slog.Float64("difficulty", exp.Assessment.Difficulty),
		slog.Float64("quality_bar", rt.full.Explanation.QualityBar),
	)
	if d := r.deployment; d != nil {
		for i := range exp.Candidates {
			if c := &exp.Candidates[i]; c.Deployment == d.ID {
				attrs = append(attrs, slog.Float64("served_q", c.Q))
				break
			}
		}
		if r.served && !r.dryRun {
			r.g.metrics.routeDecisions.WithLabelValues(rt.eff.Profile, modelLabel(d), r.info.RouteReason).Inc()
		}
	}
	if len(rt.full.Relaxed) > 0 {
		attrs = append(attrs, slog.String("relaxed", strings.Join(rt.full.Relaxed, ",")))
	}
	if rt.shadow != nil {
		attrs = append(attrs, slog.String("shadow_deployment", rt.shadow.ID))
	}
	if rt.pc.result != "" {
		attrs = append(attrs, slog.String("prompt_cache", rt.pc.result))
		if m := rt.pc.match; m != nil {
			attrs = append(attrs, slog.Int64("prompt_cache_tokens", m.Entry.Tokens))
		}
	}
	return attrs
}

// billedAttempt is an attempt the upstream billed without serving the
// request: its deployment, its tokens and their cost at its prices.
// estimated marks tokens that are an input estimate (a hedge race's loser
// whose upstream reported nothing; see chargeLoser).
type billedAttempt struct {
	d         *catalog.Deployment
	tokens    usage.Tokens
	cost      usage.Money
	estimated bool
	// hedge marks a hedge race's canceled loser, charged exactly or
	// estimated (see record.chargeLoser).
	hedge bool
}

// billedCost is the cost of the request's billed attempts (see billed).
func (r *record) billedCost() usage.Money {
	var c usage.Money
	for _, b := range r.billed {
		c = c.Add(b.cost)
	}
	return c
}

// hedgeOverhead is the hedge race's canceled losers' part of the billed
// attempts' cost, exact or estimated.
func (r *record) hedgeOverhead() usage.Money {
	var c usage.Money
	for _, b := range r.billed {
		if b.hedge {
			c = c.Add(b.cost)
		}
	}
	return c
}

// overhead is the request's spend besides the deployment that served it:
// the semantic cache's embedding and the billed attempts.
func (r *record) overhead() usage.Money {
	return r.cache.overhead.Add(r.billedCost())
}

// estIn is the request's input-token estimate on a deployment of m, at m's
// token_ratio, as the router estimates it: a fallback to another model, or
// the usage estimated on the served one, uses that model's own estimate.
func (r *record) estIn(m *catalog.Model) int64 {
	return router.InputTokens(r.inBytes, m.TokenRatio) + r.inImages
}

// ms returns d in fractional milliseconds.
func ms(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// checkHops refuses a request that went through this gateway already, as a
// tenant endpoint's request comes back to it (an endpoint whose base URL
// is the gateway itself, or another gateway that routes back), or through
// more than maxHops gateways: 508 loop_detected, before anything is routed
// (P17 review C1). A gateway without a control plane (no hop id) checks
// nothing; a request without HeaderHop costs one header lookup.
func (g *snapshot) checkHops(ex Exchange) *Error {
	if g.hop == "" {
		return nil
	}
	vs := ex.Header().Values(HeaderHop)
	if len(vs) == 0 {
		return nil
	}
	n := 0
	for _, v := range vs {
		for hop := range strings.SplitSeq(v, ",") {
			n++
			if strings.TrimSpace(hop) == g.hop || n > maxHops {
				return &Error{Status: http.StatusLoopDetected, Type: apierror.TypeInvalidRequest, Code: codeLoopDetected,
					Message: "The request came back to this gateway through a tenant endpoint (or went through too many gateways); an endpoint must not point at the gateway itself."}
			}
		}
	}
	return nil
}

// codeLoopDetected is the error code of a request checkHops refuses.
const codeLoopDetected = "loop_detected"
