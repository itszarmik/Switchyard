// Package router chooses where a chat request goes (DESIGN §9): it builds
// the candidate deployments for the request's mode, applies the hard
// filters (policy, tags, capabilities, context, model type, cost caps,
// health), estimates quality, cost and latency, applies the soft checks
// with relaxation, ranks by preference tier and objective, and plans the
// primary deployment and its fallbacks. Every decision comes with a
// deterministic Explanation.
//
// A Router is built once per catalog snapshot and is safe for concurrent
// use.
package router

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/health"
	"switchyard/internal/policy"
	"switchyard/internal/quality"
	"switchyard/internal/schema"
)

// Candidate modes, as in Explanation.Mode.
const (
	// ModeAuto routes an auto request across every allowed chat model.
	ModeAuto = "auto"
	// ModePinned considers only the requested model's deployments, or
	// the single model@provider deployment.
	ModePinned = "pinned"
	// ModeEquivalent routes a concrete model name across every allowed
	// chat model whose q̂ is within MaxQualityDrop of the requested one's,
	// and at least the policy's quality floor.
	ModeEquivalent = "equivalent"
)

// Relaxations, as in Decision.Relaxed.
const (
	RelaxedLatency = "latency"
	RelaxedQuality = "quality"
)

// noPrior is q for a model with no quality prior for the category or for
// general.
const noPrior = 0.5

// defaultTTFT is est_ttft for a deployment with neither measurements nor a
// latency hint.
const defaultTTFT = 1000 * time.Millisecond

// qualityEpsilon absorbs float rounding in q̂ ≥ bar, so that a q̂ equal to
// the bar on paper is not excluded by 1e-16.
const qualityEpsilon = 1e-9

// ReasonTenantEndpointsDenied excludes a tenant endpoint's deployment
// under a policy with tenant_endpoints: deny.
const ReasonTenantEndpointsDenied = "denied by policy (tenant_endpoints: deny)"

// Plan lengths: the default and the most routing.fallback.max_deployments
// allows.
const (
	defaultMaxPlan = 3
	maxPlan        = 10
)

// Router plans requests over one catalog snapshot.
type Router struct {
	cat     *catalog.Catalog
	maxPlan int
	deps    []dep          // every deployment, in catalog order
	byID    map[string]int // index into deps
	// routed is how many deployments, from the first, auto and equivalent
	// requests route across: all of them but on a tenant overlay's view,
	// whose tenant-only models are reachable by name only.
	routed int
	// base, on a tenant overlay's view, is the Router it extends: its
	// deployments come first (indices below len(base.deps)), and deps and
	// byID hold only the tenant's, so that an overlay never copies the
	// catalog (P17 review C4).
	base *Router
}

// dep returns deployment i of r's view.
func (r *Router) dep(i int) *dep {
	if r.base != nil {
		if n := len(r.base.deps); i >= n {
			return &r.deps[i-n]
		}
		return &r.base.deps[i]
	}
	return &r.deps[i]
}

// index returns the index of deployment id in r's view.
func (r *Router) index(id string) (int, bool) {
	if r.base != nil {
		if i, ok := r.base.byID[id]; ok {
			return i, true
		}
	}
	i, ok := r.byID[id]
	return i, ok
}

// Overlay is a tenant's own deployments (its endpoints', DESIGN §17.3)
// joined to a Router's for that tenant's requests: Decide routes an Input
// with the Overlay as if its deployments were in the catalog. It is built
// once per change of the tenant's endpoints and per Router (a snapshot),
// never per request, and is immutable.
type Overlay struct {
	base *Router
	view Router
}

// NewOverlay returns r joined with extra, the tenant's deployments, whose
// ids must differ from the catalog's: those that serve a catalog model
// (routed) take part in auto and equivalent routing, the others only in
// requests that name their model. handles supplies each one's health and
// concurrency handles; nil ones count as healthy and unlimited.
func (r *Router) NewOverlay(routed, named []*catalog.Deployment, handles func(*catalog.Deployment) (*health.Deployment, *health.Provider)) *Overlay {
	o := &Overlay{base: r, view: Router{cat: r.cat, maxPlan: r.maxPlan, base: r}}
	o.view.deps = make([]dep, 0, len(routed)+len(named))
	o.view.byID = make(map[string]int, len(routed)+len(named))
	add := func(d *catalog.Deployment) {
		if _, dup := o.view.index(d.ID); dup {
			return
		}
		x := newDep(d)
		if handles != nil {
			x.health, x.provider = handles(d)
		}
		o.view.byID[d.ID] = len(r.deps) + len(o.view.deps)
		o.view.deps = append(o.view.deps, x)
	}
	for _, d := range routed {
		add(d)
	}
	o.view.routed = len(r.deps) + len(o.view.deps)
	for _, d := range named {
		add(d)
	}
	return o
}

// Len returns the number of the overlay's own deployments.
func (o *Overlay) Len() int { return len(o.view.deps) }

// dep is a deployment with what Decide needs precomputed.
type dep struct {
	d               *catalog.Deployment
	chat            bool
	inNano, outNano uint64 // nano-USD per million tokens; 0 if unset
	// cachedNano, writeNano and write1hNano are the cache-read, cache-write
	// and 1-hour cache-write prices, falling back as cost accounting does
	// (usage.Cost): an unset cache_write_1h to cache_write, and any unset
	// one to input.
	cachedNano, writeNano, write1hNano uint64
	// breakpoint reports a deployment whose prompt cache works only at
	// breakpoints and that gets the client's markers
	// (catalog.Deployment.CachesAtBreakpoints); caching an Anthropic one
	// with the prompt_caching capability, which also gets the gateway's
	// automatic ones.
	breakpoint, caching bool
	health              *health.Deployment
	provider            *health.Provider
}

// MinBreakpointTokens is the input estimate from which the cost estimate
// prices uncached input at the cache-write price on a deployment where
// breakpoints will be placed. Below its model's minimum (512 tokens on
// Claude's 5-generation models, up to 4,096 on older ones) Anthropic
// writes nothing and bills input; 1,024 errs toward not charging a write
// that does not happen, without a per-model table.
const MinBreakpointTokens = 1024

// providerAnthropic is the provider type whose deployments take cache
// breakpoints.
const providerAnthropic = "anthropic"

// New returns a Router over cat. tracker supplies breaker, cooldown,
// concurrency and latency state: the gateway's Tracker, or a Batch of it
// for a snapshot not yet in force. New takes every deployment's and
// provider's handle from it, as the gateway does. A nil tracker means
// every deployment is healthy and latency estimates come from the
// catalog's hints, which suits offline explanations. cfg supplies
// fallback.max_deployments; 0 means 3.
func New(cat *catalog.Catalog, tracker health.Registry, cfg config.Routing) *Router {
	r := &Router{cat: cat, maxPlan: cfg.Fallback.MaxDeployments, byID: map[string]int{}}
	if r.maxPlan <= 0 {
		r.maxPlan = defaultMaxPlan
	}
	r.maxPlan = min(r.maxPlan, maxPlan)
	for _, m := range cat.Models() {
		for _, d := range m.Deployments {
			x := newDep(d)
			if tracker != nil {
				x.health = tracker.Deployment(d.ID, d.Provider,
					health.LatencyHint{TTFT: d.LatencyHint.TTFT, TokensPerSec: d.LatencyHint.TokensPerSec})
				x.provider = tracker.Provider(d.Provider, d.ProviderMaxConcurrency)
			}
			r.byID[d.ID] = len(r.deps)
			r.deps = append(r.deps, x)
		}
	}
	r.routed = len(r.deps)
	return r
}

// newDep returns d with what Decide needs precomputed, but its handles.
func newDep(d *catalog.Deployment) dep {
	x := dep{d: d, chat: d.Model.Type == config.ModelTypeChat}
	x.inNano, _ = nanoPerMillion(d.Prices.Input)
	x.outNano, _ = nanoPerMillion(d.Prices.Output)
	x.cachedNano = priceOr(d.Prices.CachedInput, x.inNano)
	x.writeNano = priceOr(d.Prices.CacheWrite, x.inNano)
	x.write1hNano = priceOr(d.Prices.CacheWrite1h, x.writeNano)
	x.breakpoint = d.CachesAtBreakpoints()
	x.caching = d.ProviderType == providerAnthropic && d.Capabilities.Has(schema.CapPromptCaching)
	return x
}

// ExtraCapabilities are capabilities a candidate has for one request
// beyond its catalog list, because the request's endpoint is served
// natively there: the catalog describes Chat Completions, and a deployment
// that speaks the Responses API natively serves its function tools even
// when its chat endpoint does not.
type ExtraCapabilities struct {
	// Of returns the extra capabilities of d, or nil for none.
	Of func(d *catalog.Deployment) schema.CapabilitySet
	// Why names the source for the explanation's note, such as "native
	// Responses API".
	Why string
}

// Input is one request to route.
type Input struct {
	// Globs, when it indexes this Router's deployments, holds the matches
	// of the policy's globs (NewGlobIndex); a glob it lacks, or every glob
	// without it, is matched directly.
	Globs *GlobIndex
	// Requested is the client's model field after alias resolution, such
	// as "auto:cheap", "gpt-6-luna" or "m@p". It names the request in
	// errors.
	Requested string
	// Resolution is the catalog's resolution of a concrete model; zero for
	// auto.
	Resolution catalog.Resolution
	// Auto is true for "auto" and "auto:<profile>".
	Auto bool
	// Required are the capabilities the request needs.
	Required schema.CapabilitySet
	// InputBytes is the size of the request's input in bytes, without the
	// bytes of inline images, and ImageTokens the token estimate of its
	// images. A candidate's input estimate is InputTokens(InputBytes, the
	// model's token_ratio) + ImageTokens, for its cost and its context
	// check, so that each model is priced at its own tokenization.
	InputBytes, ImageTokens int64
	// EstOut is the output token estimate for the cost estimates (DESIGN
	// §9.1: the smaller of max_tokens and routing.expected_output_tokens).
	EstOut int64
	// ContextOut, when greater than EstOut, is the output the context
	// filter reserves room for instead: max_tokens when the request sets
	// it, so that a deployment whose context window cannot hold the
	// output the client allows is excluded.
	ContextOut int64
	// Drop lets deployments that lack droppable capabilities through, with
	// the parameters dropped (routing.drop_unsupported_params).
	Drop bool
	// Assessment is the request's category and difficulty.
	Assessment quality.Assessment
	// Policy is the effective policy, with Profile and Constraints final
	// (rules, headers and budget downgrade applied).
	Policy policy.Effective
	// BudgetRemainingMicro is the least remaining budget of the request's
	// scopes in micro-USD; -1 (any negative value) means unknown or no
	// budget. 0 means exhausted: only free deployments fit.
	BudgetRemainingMicro int64
	// Extra, if set, gives the capabilities candidates have for this
	// request beyond their catalog lists (see ExtraCapabilities). Nil for
	// every endpoint but the Responses API.
	Extra *ExtraCapabilities
	// Keep, if set, excludes deployments the gateway itself cannot use: it
	// returns the reason, or "" to keep the deployment. It runs before
	// every other filter.
	Keep func(d *catalog.Deployment) string
	// TenantKey, if set, reports whether the request would call d with a
	// tenant's own key (bring your own key): the operator key's rate-limit
	// cooldown and refusals do not apply to it (health.SkipFor). Nil means
	// the operator's key everywhere.
	TenantKey func(d *catalog.Deployment) bool
	// Downgrade, if set, explains a budget soft-threshold profile
	// downgrade; it is copied to Explanation.Downgrade.
	Downgrade string
	// Affinity, when set, is the deployment whose provider reported
	// caching a prefix of this request, for the cache-aware estimate
	// (DESIGN §11.4).
	Affinity *Affinity
	// BudgetOut is the output estimate budget admission charges (max_tokens
	// when the request sets it, else the gateway's default), which the
	// pessimistic estimate of the remaining-budget cap uses, so that the
	// two agree. 0 means EstOut, for inputs built without a gateway.
	BudgetOut int64
	// Overlay, when set, joins a tenant's own deployments to the
	// catalog's for this request (see Overlay). One built over another
	// Router is ignored.
	Overlay *Overlay
	// NoSubstitution routes a concrete model across its own deployments
	// only, whatever the policy's substitution (a tenant-only model,
	// which has no quality prior to compare with others).
	NoSubstitution bool
	// ClientBreakpoints reports that the request carries the client's
	// cache_control markers, which go to every deployment that caches at
	// breakpoints (catalog.Deployment.CachesAtBreakpoints);
	// AutoBreakpoints that the gateway places automatic ones on Anthropic
	// deployments with prompt_caching (the client having sent none).
	// Where markers go, the estimate prices the uncached input at
	// cache_write, or cache_write_1h with BreakpointsTTL1h, from
	// MinBreakpointTokens on, and the pessimistic estimate (budgets)
	// prices all input so.
	ClientBreakpoints, AutoBreakpoints, BreakpointsTTL1h bool
}

// Affinity is a prefix of the request that a deployment's provider holds
// in its cache, as the affinity store recorded it.
type Affinity struct {
	// Deployment is the deployment that served the prefix.
	Deployment string
	// Tokens is the cached plus written input tokens its provider
	// reported for it: the estimate takes up to that many of the
	// request's input tokens at the deployment's cached_input price.
	Tokens int64
	// Match is the kind of the matched position: promptcache.KindPrompt,
	// KindTurn or KindPrefix.
	Match string
	// ReadClient and ReadAuto report whether a deployment that caches at
	// breakpoints can read the matched position with the client's
	// markers, and with the automatic ones (promptcache.Readable). Other
	// providers cache implicitly and need neither.
	ReadClient, ReadAuto bool
}

// InputTokens is the input-token estimate of n bytes of text for a model
// with the given token_ratio (DESIGN §9.1): n/4, scaled by the ratio. The
// gateway's budget estimates use it too, so that they agree with the
// router's.
func InputTokens(n int64, ratio float64) int64 {
	return int64(float64(max(n, 0)) / 4 * ratio)
}

// ImageTokens is the input-token estimate of one image part, whatever its
// size: providers bill an image by its resolution (about 1,600 tokens for
// a large one), not by the bytes of its encoding. The gateway's estimates
// and InputTokenBound both use it.
const ImageTokens = 1600

// InputTokenBound bounds the input tokens of req for the cost caps of
// background calls (shadow sampling, switchyard eval and the judge): one
// token per byte of the encoded request, which no tokenizer exceeds for
// text and which leaves room for the per-message framing, plus
// ImageTokens per image part in place of its inline bytes. Provider-side
// tokens the request does not show, such as a hidden system prompt, are
// not counted.
func InputTokenBound(req *schema.ChatRequest) int64 {
	body := len(req.EncodeFor(req.Model(), false))
	images, inline := req.ImageParts()
	return int64(max(body-inline, 0)) + int64(images)*ImageTokens
}

// Decision is the outcome of Decide.
type Decision struct {
	// Plan is the deployments to try, primary first, each with the
	// capabilities whose parameters are dropped for it. Empty when
	// Unhealthy.
	Plan []catalog.Candidate
	// Relaxed lists the soft checks dropped to find a candidate:
	// RelaxedLatency, then RelaxedQuality.
	Relaxed []string
	// Explanation explains the decision.
	Explanation Explanation
	// Unhealthy reports that every candidate that passed the other hard
	// filters was skipped for health (breaker, cooldown or provider
	// concurrency): the gateway answers 503 no_healthy_upstream.
	Unhealthy bool
}

// state is the working state of one candidate.
type state struct {
	dep     int // index into Router.deps
	reason  string
	hard    bool // passed every hard filter
	q       float64
	noPrior bool
	ttft    time.Duration
	noTTFT  bool
	cost    femto
	// pessimistic is the estimate the remaining-budget cap uses, as
	// budget admission prices the request: no cached discount, and all
	// input at the cache-write price where breakpoints go.
	pessimistic femto
	// cached is the input tokens estimated as read from the provider's
	// cache, and written that the uncached ones are priced as cache
	// writes.
	cached  int64
	written bool
	// extra lists, sorted, the required capabilities only Input.Extra
	// gave the candidate.
	extra  []schema.Capability
	tier   int
	ranked catalog.Candidate
	rank   int
}

// Decide routes in. It returns the decision, whose Explanation is filled
// even when it returns an error.
//
// When no candidate passes the hard filters, or none meets the soft
// constraints and the policy's on_unmet is reject, the error is a
// *catalog.NoEligibleError with one exclusion per candidate (the gateway
// answers 400 no_eligible_model). When candidates pass every hard filter
// but health, the decision is Unhealthy and the error nil.
func (r *Router) Decide(in Input) (Decision, error) {
	if o := in.Overlay; o != nil && o.base == r {
		r = &o.view
	}
	pol := &in.Policy
	mode := ModeAuto
	switch {
	case in.Auto:
	case in.Resolution.Model == nil:
		return Decision{}, errors.New("router: a concrete request needs a catalog resolution")
	case !in.Resolution.Pinned && !in.NoSubstitution && pol.Substitution == policy.SubstitutionEquivalent:
		mode = ModeEquivalent
	default:
		mode = ModePinned
	}

	// 1. Candidates.
	var cands []state
	if mode == ModePinned {
		cands = make([]state, 0, len(in.Resolution.Candidates))
		for _, d := range in.Resolution.Candidates {
			i, ok := r.index(d.ID)
			if !ok {
				return Decision{}, fmt.Errorf("router: deployment %q is not in the catalog", d.ID)
			}
			cands = append(cands, state{dep: i})
		}
	} else {
		cands = make([]state, r.routed)
		for i := range cands {
			cands[i].dep = i
		}
	}

	estOut := max(in.EstOut, 0)
	budgetOut := max(in.BudgetOut, 0)
	if budgetOut == 0 {
		budgetOut = estOut
	}
	imageTokens := max(in.ImageTokens, 0)
	estIn := func(ratio float64) int64 { return InputTokens(in.InputBytes, ratio) + imageTokens }
	a := in.Assessment
	bar := 0.0
	switch mode {
	case ModeAuto:
		bar = pol.Constraints.MinQuality
	case ModeEquivalent:
		// The profile's bar does not apply, but a rule's or a header's
		// min_quality does.
		q, _ := prior(in.Resolution.Model, a.Category)
		bar = max(quality.Estimate(q, 0, a)-pol.MaxQualityDrop, pol.Constraints.QualityFloor, 0)
	}

	// 2. Hard filters before the catalog's: the gateway's own, model type,
	// policy allow and deny, required tags. 3. Estimates, for every
	// candidate, so that the explanation shows them for excluded ones too.
	survivors := make([]*catalog.Deployment, 0, len(cands))
	lb := r.listsFor(in.Globs, pol)
	defer lb.put()
	for k := range cands {
		c := &cands[k]
		x := r.dep(c.dep)
		m := depMatch{lb: lb, i: c.dep, id: x.d.ID}
		c.tier = tier(pol.Prefer, &m)
		if in.Keep != nil {
			c.reason = in.Keep(x.d)
		}
		if c.reason == "" {
			c.reason = policyReasonOf(x, pol, &m)
		}
		if c.reason == "" {
			survivors = append(survivors, x.d)
		}
		if in.Extra != nil && in.Extra.Of != nil {
			more := in.Extra.Of(x.d)
			for _, need := range in.Required.Sorted() {
				if more.Has(need) && !x.d.Capabilities.Has(need) {
					c.extra = append(c.extra, need)
				}
			}
		}
		c.estimate(x, a, estIn(x.d.Model.TokenRatio), estOut, budgetOut, &in)
	}

	// The catalog's capability and context filters, once per token ratio
	// among the survivors, since the context check needs each model's own
	// input estimate.
	var ratios [4]float64
	distinct := ratios[:0]
	for _, d := range survivors {
		if !slices.Contains(distinct, d.Model.TokenRatio) {
			distinct = append(distinct, d.Model.TokenRatio)
		}
	}
	// In auto and equivalent mode a candidate's position is its
	// deployment's index; a pinned request has few candidates.
	pos := func(id string) *state {
		i, _ := r.index(id)
		if mode != ModePinned {
			return &cands[i]
		}
		for k := range cands {
			if cands[k].dep == i {
				return &cands[k]
			}
		}
		return nil // unreachable: Rank returns only the survivors
	}
	for _, ratio := range distinct {
		group := survivors
		if len(distinct) > 1 {
			group = make([]*catalog.Deployment, 0, len(survivors))
			for _, d := range survivors {
				if d.Model.TokenRatio == ratio {
					group = append(group, d)
				}
			}
		}
		var extra func(*catalog.Deployment) schema.CapabilitySet
		if in.Extra != nil {
			extra = in.Extra.Of
		}
		ranking, err := r.cat.RankWith(catalog.Resolution{Model: in.Resolution.Model, Candidates: group}, in.Required, estIn(ratio), max(estOut, in.ContextOut), in.Drop, extra)
		var ne *catalog.NoEligibleError
		switch {
		case errors.As(err, &ne):
			ranking.Exclusions = ne.Exclusions
		case err != nil:
			return Decision{}, fmt.Errorf("router: %w", err)
		}
		for _, x := range ranking.Exclusions {
			if c := pos(x.Deployment); c != nil {
				c.reason = x.Reason
			}
		}
		for _, rc := range ranking.Candidates {
			if c := pos(rc.Deployment.ID); c != nil {
				c.ranked, c.hard = rc, true
			}
		}
	}

	// Cost caps, then health, which comes last so that it is read only for
	// candidates that could otherwise take the request. The per-request
	// cap bounds the expected spend, so it reads the cache-aware
	// estimate; the remaining budget reads the pessimistic one, as budget
	// admission does, so that a candidate it keeps is never refused for
	// budget once chosen. The lower cap is checked first, to name it.
	caps := costCaps(pol.MaxCostPerRequestNano, in.BudgetRemainingMicro)
	anyHealthOnly := false
	for k := range cands {
		c := &cands[k]
		if !c.hard {
			continue
		}
		x := r.dep(c.dep)
		for _, cp := range caps {
			cost := c.cost
			if cp.budget {
				cost = c.pessimistic
			}
			if c.reason = capReason(x.d.Pricing.Known, cost, cp.limit, cp.text); c.reason != "" {
				c.hard = false
				break
			}
		}
		if !c.hard {
			continue
		}
		if reason := healthReason(x, in.TenantKey != nil && in.TenantKey(x.d)); reason != "" {
			c.reason, c.hard = reason, false
			anyHealthOnly = true
		}
	}

	dec := Decision{}
	exp := &dec.Explanation
	*exp = Explanation{
		Policy:             pol.PolicyID,
		MatchedRule:        pol.MatchedRule,
		MatchedQualityRule: pol.MatchedQualityRule,
		TenantRule:         pol.TenantRule,
		TenantQualityRule:  pol.TenantQualityRule,
		Profile:            pol.Profile,
		Mode:               mode,
		Downgrade:          in.Downgrade,
		Assessment: AssessmentInfo{
			Category:   a.Category,
			Difficulty: round4(a.Difficulty),
			Signals:    nonNil(a.Signals),
			Hinted:     a.Hinted,
		},
		Estimates:     Estimates{InputTokens: estIn(requestedRatio(in)), OutputTokens: estOut},
		PromptCache:   promptCacheInfo(in.Affinity),
		QualityBar:    round4(bar),
		Plan:          []string{},
		Relaxed:       []string{},
		DroppedParams: []string{},
		Warnings:      nonNil(pol.Warnings),
	}

	hard := 0
	for k := range cands {
		if cands[k].hard {
			hard++
		}
	}
	if hard == 0 {
		r.explainCandidates(exp, cands, in.Extra)
		if anyHealthOnly {
			dec.Unhealthy = true
			return dec, nil
		}
		return dec, r.noEligible(in, cands)
	}

	// 4. Soft checks.
	passQ := func(c *state) bool { return mode == ModePinned || c.q >= bar-qualityEpsilon }
	maxTTFT := pol.Constraints.MaxTTFT
	passL := func(c *state) bool { return maxTTFT <= 0 || c.ttft <= maxTTFT }
	eligible := make([]int, 0, hard)
	collect := func(ok func(*state) bool) {
		eligible = eligible[:0]
		for k := range cands {
			if cands[k].hard && ok(&cands[k]) {
				eligible = append(eligible, k)
			}
		}
	}
	collect(func(c *state) bool { return passQ(c) && passL(c) })
	qualityRelaxed := false
	if len(eligible) == 0 {
		if pol.OnUnmet == policy.OnUnmetReject {
			for k := range cands {
				if c := &cands[k]; c.hard {
					c.reason = softReason(c, passQ(c), bar, maxTTFT)
				}
			}
			r.explainCandidates(exp, cands, in.Extra)
			return dec, r.noEligible(in, cands)
		}
		latencyFailed := false
		for k := range cands {
			if c := &cands[k]; c.hard && !passL(c) {
				latencyFailed = true
			}
		}
		if latencyFailed {
			dec.Relaxed = append(dec.Relaxed, RelaxedLatency)
		}
		collect(passQ)
		if len(eligible) == 0 {
			dec.Relaxed = append(dec.Relaxed, RelaxedQuality)
			qualityRelaxed = true
			collect(func(*state) bool { return true })
		}
	}
	relaxedLatency := slices.Contains(dec.Relaxed, RelaxedLatency)
	for k := range cands {
		c := &cands[k]
		if !c.hard {
			continue
		}
		okQ, okL := passQ(c) || qualityRelaxed, passL(c) || relaxedLatency
		if !okQ || !okL {
			c.reason = softReason(c, okQ, bar, maxTTFT)
		}
	}

	// 5. Ranking.
	latency := pol.Constraints.Objective == policy.ObjectiveLatency
	slices.SortFunc(eligible, func(i, j int) int {
		a, b := &cands[i], &cands[j]
		if qualityRelaxed {
			if a.q != b.q {
				if a.q > b.q {
					return -1
				}
				return 1
			}
		} else if a.tier != b.tier {
			return a.tier - b.tier
		}
		byCost, byTTFT := r.costOrder(a, b), compareDuration(a.ttft, b.ttft)
		if latency {
			byCost, byTTFT = byTTFT, byCost
		}
		if byCost != 0 {
			return byCost
		}
		if byTTFT != 0 {
			return byTTFT
		}
		return a.dep - b.dep
	})
	for n, k := range eligible {
		cands[k].rank = n + 1
	}

	// 6. Plan, preferring provider diversity.
	limit := min(r.maxPlan, len(eligible))
	if mode == ModePinned && in.Resolution.Pinned {
		limit = 1
	}
	dec.Plan = make([]catalog.Candidate, 0, limit)
	for len(dec.Plan) < limit {
		pick := -1
		for _, k := range eligible {
			d := cands[k].ranked.Deployment
			if planHas(dec.Plan, func(p *catalog.Candidate) bool { return p.Deployment == d }) {
				continue
			}
			if pick < 0 {
				pick = k // the best remaining, if no provider is new
			}
			if !planHas(dec.Plan, func(p *catalog.Candidate) bool { return p.Deployment.Provider == d.Provider }) {
				pick = k
				break
			}
		}
		if pick < 0 {
			break
		}
		dec.Plan = append(dec.Plan, cands[pick].ranked)
	}

	// 7. Explanation.
	r.explainCandidates(exp, cands, in.Extra)
	for _, p := range dec.Plan {
		exp.Plan = append(exp.Plan, p.Deployment.ID)
	}
	exp.Relaxed = append(exp.Relaxed, dec.Relaxed...)
	for _, c := range dec.Plan[0].Dropped {
		exp.DroppedParams = append(exp.DroppedParams, string(c))
	}
	return dec, nil
}

// estimate fills the cost estimate, and for a chat model q̂ and est_ttft.
//
// The cost is cache-aware (DESIGN §9.1, §11.4): on the deployment of the
// request's affinity match, up to the tokens its provider reported for
// the prefix are priced at cached_input, provided the request can read
// them (a deployment that caches at breakpoints only through a breakpoint
// at or after the matched position; others always); on a deployment the request carries
// breakpoints to, the uncached input of a request of at least
// MinBreakpointTokens is priced as a cache write; everything else is
// priced at input, and the output at output.
//
// The pessimistic estimate, which the remaining-budget cap reads, is the
// one budget admission computes: no cached discount, all input at the
// cache-write price where breakpoints go (with no minimum), and the
// output at outBudget, admission's own output estimate (Input.BudgetOut).
func (c *state) estimate(x *dep, a quality.Assessment, estIn, estOut, outBudget int64, in *Input) {
	estIn = max(estIn, 0)
	sent := x.breakpoint && (in.ClientBreakpoints || in.AutoBreakpoints && x.caching)
	if af := in.Affinity; af != nil && af.Deployment == x.d.ID {
		readable := !x.breakpoint || in.ClientBreakpoints && af.ReadClient || in.AutoBreakpoints && x.caching && af.ReadAuto
		if readable {
			c.cached = min(max(af.Tokens, 0), estIn)
		}
	}
	writeNano := x.writeNano
	if in.BreakpointsTTL1h {
		writeNano = x.write1hNano
	}
	inPrice, pessIn := x.inNano, x.inNano
	if sent {
		pessIn = max(writeNano, x.inNano)
		if estIn >= MinBreakpointTokens && estIn > c.cached {
			inPrice, c.written = writeNano, true
		}
	}
	if x.d.Pricing.Known {
		c.cost = mulFemto(uint64(max(c.cached, 0)), x.cachedNano).
			add(mulFemto(uint64(max(estIn-c.cached, 0)), inPrice)).
			add(mulFemto(uint64(max(estOut, 0)), x.outNano))
		c.pessimistic = mulFemto(uint64(estIn), pessIn).add(mulFemto(uint64(max(outBudget, 0)), x.outNano))
	}
	if !x.chat {
		return
	}
	q, ok := prior(x.d.Model, a.Category)
	c.q, c.noPrior = quality.Estimate(q, x.d.QualityOffset, a), !ok
	if x.health != nil {
		c.ttft = x.health.EstimatedTTFT()
	} else {
		c.ttft = x.d.LatencyHint.TTFT
	}
	if c.ttft <= 0 {
		c.ttft, c.noTTFT = defaultTTFT, true
	}
}

// prior returns the model's quality prior for category, falling back to
// general, then to noPrior; ok is false for the last.
func prior(m *catalog.Model, category string) (q float64, ok bool) {
	if q, ok := m.Quality[category]; ok {
		return q, true
	}
	if q, ok := m.Quality[quality.CategoryGeneral]; ok {
		return q, true
	}
	return noPrior, false
}

// policyReasonOf applies the model-type, deny, allow and require_tags
// filters to x, matching globs with m, returning the first reason x is
// excluded, or "".
func policyReasonOf(x *dep, pol *policy.Effective, m *depMatch) string {
	if !x.chat {
		return "not a chat model"
	}
	return policyReason(pol, x.d, m)
}

// PolicyReason applies the policy's deny, allow and require_tags filters
// to d, returning the first reason it is excluded, or "" if the policy
// lets it serve. The gateway applies it to embedding deployments, which
// are never routed across models.
func PolicyReason(pol *policy.Effective, d *catalog.Deployment) string {
	return policyReason(pol, d, &depMatch{id: d.ID})
}

// policyReason is PolicyReason with globs matched by m.
func policyReason(pol *policy.Effective, d *catalog.Deployment, m *depMatch) string {
	if pol.NoTenantEndpoints && d.TenantOwned() {
		return ReasonTenantEndpointsDenied
	}
	bits := &noBits
	if m.lb != nil {
		bits = m.lb
	}
	for k, g := range pol.Deny {
		if m.match(pol.Deny, bits.deny, k) {
			return "denied by policy (deny " + strconv.Quote(g) + ")"
		}
	}
	if len(pol.Allow) > 0 && !anyMatch(pol.Allow, bits.allow, m) {
		return "not allowed by policy"
	}
	if len(pol.TenantAllow) > 0 && !anyMatch(pol.TenantAllow, bits.tenantAllow, m) {
		return "not allowed by the tenant's policy"
	}
	var missing []string
	for _, t := range pol.RequireTags {
		if !slices.Contains(d.Tags, t) {
			missing = append(missing, t)
		}
	}
	switch len(missing) {
	case 0:
		return ""
	case 1:
		return "lacks required tag " + missing[0]
	default:
		return "lacks required tags " + strings.Join(missing, ", ")
	}
}

// match reports whether glob matches id. A malformed glob, which
// validation rejects, matches nothing. Every deployment id, the catalog's
// and tenants', follows path.Match: '*' never crosses a '/' (P17 review
// B22: one semantics, so an allow or deny list treats a model alike
// whoever serves it). Tenant-only model names cannot contain '/', so
// "*@~*" covers every tenant-only deployment; a served catalog model with
// a '/' in its id needs "*/*@~*", as its catalog deployments need
// "*/*@<provider>". tenant_endpoints: deny is the complete switch.
func match(glob, id string) bool {
	ok, err := path.Match(glob, id)
	return err == nil && ok
}

// anyMatch reports whether a glob of list, whose resolved bits are bits,
// matches m's deployment.
func anyMatch(list []string, bits [][]uint64, m *depMatch) bool {
	for k := range list {
		if m.match(list, bits, k) {
			return true
		}
	}
	return false
}

// tier returns the index of the first prefer glob matching m's
// deployment, or len(prefer).
func tier(prefer []string, m *depMatch) int {
	var bits [][]uint64
	if m.lb != nil {
		bits = m.lb.prefer
	}
	for k := range prefer {
		if m.match(prefer, bits, k) {
			return k
		}
	}
	return len(prefer)
}

// requestedRatio is the token_ratio of the input estimate the explanation
// shows: the requested model's, or 1 for auto.
func requestedRatio(in Input) float64 {
	if in.Auto || in.Resolution.Model == nil {
		return 1
	}
	return in.Resolution.Model.TokenRatio
}

// costCapItem is one cost cap: its limit, its text for reasons, and
// whether it is the remaining budget, which reads the pessimistic
// estimate.
type costCapItem struct {
	limit  femto
	text   string
	budget bool
}

// costCaps returns the cost caps in force, the lower first: the
// per-request cap in nano-USD (0 means none) and the remaining budget in
// micro-USD (negative means unknown), compared exactly.
func costCaps(maxCostNano, budgetMicro int64) []costCapItem {
	var out []costCapItem
	if maxCostNano > 0 {
		f := nanoToFemto(maxCostNano)
		out = append(out, costCapItem{limit: f, text: "max_cost_per_request " + f.String() + " USD"})
	}
	if budgetMicro >= 0 {
		f := microToFemto(budgetMicro)
		item := costCapItem{limit: f, text: "remaining budget " + f.String() + " USD", budget: true}
		if len(out) > 0 && f.cmp(out[0].limit) < 0 {
			out = append([]costCapItem{item}, out...)
		} else {
			out = append(out, item)
		}
	}
	return out
}

// costCap returns the cost cap in force and its name, or "" for none: the
// lower of the per-request cap in nano-USD (0 means none) and the remaining
// budget in micro-USD (negative means unknown), compared exactly.
func costCap(maxCostNano, budgetMicro int64) (femto, string) {
	capFemto := nanoToFemto(maxCostNano)
	budgetFemto := microToFemto(budgetMicro)
	switch {
	case maxCostNano > 0 && (budgetMicro < 0 || capFemto.cmp(budgetFemto) <= 0):
		return capFemto, "max_cost_per_request"
	case budgetMicro >= 0:
		return budgetFemto, "remaining budget"
	}
	return femto{}, ""
}

// capReason returns why a candidate whose estimated cost is cost (when its
// pricing is known) is excluded by the cost cap capFemto, named capText,
// or "" if it fits.
func capReason(known bool, cost, capFemto femto, capText string) string {
	switch {
	case !known:
		return "cost unknown (pricing not set) under " + capText
	case cost.cmp(capFemto) > 0:
		return "est cost " + cost.String() + " USD > " + capText
	}
	return ""
}

// CostCapReason returns why the per-request cost cap of pol excludes d for
// a request of estIn input and estOut output tokens, in the words Decide
// uses, or "" when it fits or pol sets no cap. The gateway applies it to
// embedding deployments, which Decide does not route. It prices input at
// input only: embeddings have no prompt cache.
func CostCapReason(pol *policy.Effective, d *catalog.Deployment, estIn, estOut int64) string {
	capFemto, capKind := costCap(pol.MaxCostPerRequestNano, -1)
	if capKind == "" {
		return ""
	}
	var cost femto
	if d.Pricing.Known {
		in, _ := nanoPerMillion(d.Prices.Input)
		out, _ := nanoPerMillion(d.Prices.Output)
		cost = mulFemto(uint64(max(estIn, 0)), in).add(mulFemto(uint64(max(estOut, 0)), out))
	}
	return capReason(d.Pricing.Known, cost, capFemto, capKind+" "+capFemto.String()+" USD")
}

// healthReason returns why x cannot take a new request now, or "": with
// tenantKey, for a call with a tenant's own key.
func healthReason(x *dep, tenantKey bool) string {
	if x.health != nil {
		if reason := x.health.SkipFor(tenantKey); reason != "" {
			return reason
		}
	}
	if x.provider != nil && x.provider.IsSaturated() {
		return "provider at max_concurrency " + strconv.Itoa(x.provider.Max())
	}
	return ""
}

// softReason formats why c failed a soft check: quality when okQ is false,
// else latency.
func softReason(c *state, okQ bool, bar float64, maxTTFT time.Duration) string {
	if !okQ {
		q, b := formatPair(c.q, bar)
		return "quality " + q + " < " + b
	}
	return "est ttft " + strconv.FormatInt(c.ttft.Milliseconds(), 10) + "ms > " + strconv.FormatInt(maxTTFT.Milliseconds(), 10) + "ms"
}

// costOrder orders a before b by estimated cost: a known price before an
// unknown one, then the lower cost.
func (r *Router) costOrder(a, b *state) int {
	ka, kb := r.dep(a.dep).d.Pricing.Known, r.dep(b.dep).d.Pricing.Known
	switch {
	case ka != kb && ka:
		return -1
	case ka != kb:
		return 1
	case !ka:
		return 0
	}
	return a.cost.cmp(b.cost)
}

// compareDuration returns -1, 0 or +1 as a is shorter, equal or longer.
func compareDuration(a, b time.Duration) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// planHas reports whether a plan entry satisfies f.
func planHas(plan []catalog.Candidate, f func(*catalog.Candidate) bool) bool {
	for i := range plan {
		if f(&plan[i]) {
			return true
		}
	}
	return false
}

// explainCandidates fills exp.Candidates, in candidate (catalog) order.
func (r *Router) explainCandidates(exp *Explanation, cands []state, extra *ExtraCapabilities) {
	exp.Candidates = make([]CandidateInfo, len(cands))
	for k := range cands {
		c := &cands[k]
		x := r.dep(c.dep)
		info := CandidateInfo{
			Deployment: x.d.ID,
			Model:      x.d.Model.ID,
			Tier:       c.tier,
			Eligible:   c.rank > 0,
			Rank:       c.rank,
		}
		if !info.Eligible {
			info.ExcludedBy = c.reason
		}
		if x.chat {
			info.Q = round4(c.q)
			info.EstTTFTMs = c.ttft.Milliseconds()
			if c.noPrior {
				info.Notes = append(info.Notes, NoteNoQualityPrior)
			}
			if c.noTTFT {
				info.Notes = append(info.Notes, NoteNoLatency)
			}
		}
		if x.d.Pricing.Known {
			info.EstCostUSD = c.cost.String()
		} else {
			info.Notes = append(info.Notes, NotePricingUnknown)
		}
		info.EstCachedTokens = c.cached
		if c.cached > 0 {
			info.Notes = append(info.Notes, NotePromptCacheWarm)
		}
		if c.written {
			info.Notes = append(info.Notes, NoteCacheWrite)
		}
		if len(c.extra) > 0 && extra != nil {
			names := make([]string, len(c.extra))
			for i, e := range c.extra {
				names[i] = string(e)
			}
			info.Notes = append(info.Notes, NoteExtraCapabilities+extra.Why+": "+strings.Join(names, ", "))
		}
		exp.Candidates[k] = info
	}
}

// noEligible returns the error for a request no candidate may serve: one
// exclusion per candidate, in candidate order.
func (r *Router) noEligible(in Input, cands []state) error {
	name := in.Requested
	if name == "" && in.Resolution.Model != nil {
		name = in.Resolution.Model.ID
	}
	e := &catalog.NoEligibleError{Model: name, Exclusions: make([]catalog.Exclusion, len(cands))}
	for k := range cands {
		e.Exclusions[k] = catalog.Exclusion{Deployment: r.dep(cands[k].dep).d.ID, Reason: cands[k].reason}
	}
	return e
}

// priceOr returns p in nano-USD per million tokens, or def when it is
// unset.
func priceOr(p config.Price, def uint64) uint64 {
	if !p.IsSet() {
		return def
	}
	n, _ := nanoPerMillion(p)
	return n
}

// promptCacheInfo explains an affinity match, or returns nil for none.
func promptCacheInfo(af *Affinity) *PromptCacheInfo {
	if af == nil {
		return nil
	}
	return &PromptCacheInfo{Match: af.Match, Deployment: af.Deployment, Tokens: af.Tokens}
}

// nonNil returns s, or an empty slice for nil, so that JSON shows [].
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return slices.Clone(s)
}
