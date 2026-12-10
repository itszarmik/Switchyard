package router

import (
	"math"
	"strconv"

	"switchyard/internal/policy"
)

// Explanation is the routing decision and its reasons, in the DESIGN §9.7
// shape. It is JSON-serializable and deterministic: the same Input and the
// same catalog and health snapshot give byte-identical JSON. Money is a
// decimal string of USD; quality figures are rounded to 4 decimal places.
// Slices are never nil, so they encode as [] rather than null.
type Explanation struct {
	// Policy is the base policy's ID ("" for the built-in defaults).
	Policy string `json:"policy"`
	// PolicyChain is the policy's inheritance chain, its own id first,
	// when it extends another; PolicyHash its content hash; BasePolicy, for
	// a tenant policy, the operator's policy for the tenant that it
	// tightens; and RuleTrace every rule's outcome (DESIGN §13). The router
	// leaves them empty; the gateway's explain endpoint fills them in.
	PolicyChain []string           `json:"policy_chain,omitempty"`
	PolicyHash  string             `json:"policy_hash,omitempty"`
	BasePolicy  string             `json:"base_policy,omitempty"`
	RuleTrace   []policy.RuleTrace `json:"rule_trace,omitempty"`
	// TenantRule and TenantQualityRule are, under a tenant policy, the
	// tenant policy's rules that applied; MatchedRule and
	// MatchedQualityRule are then its base's.
	TenantRule        string `json:"tenant_rule,omitempty"`
	TenantQualityRule string `json:"tenant_quality_rule,omitempty"`
	// MatchedRule is the governance rule that applied, or "".
	MatchedRule string `json:"matched_rule"`
	// MatchedQualityRule is the quality rule that applied on top of it,
	// or "".
	MatchedQualityRule string `json:"matched_quality_rule"`
	// Profile is the profile in force.
	Profile string `json:"profile"`
	// Mode is how candidates were chosen: ModeAuto, ModePinned or
	// ModeEquivalent.
	Mode string `json:"mode"`
	// Downgrade explains a budget soft-threshold profile downgrade, such
	// as "budget acme/month soft threshold crossed; profile cheap", or "".
	Downgrade string `json:"downgrade,omitempty"`
	// Assessment is the request's assessment.
	Assessment AssessmentInfo `json:"assessment"`
	// Estimates are the token estimates used for cost and context. The
	// input is at the requested model's token_ratio, or 1 for auto; each
	// candidate's cost uses its own model's.
	Estimates Estimates `json:"estimates"`
	// PromptCache is the request's prompt-cache affinity match, or nil
	// (omitted) when it had none or affinity is off (DESIGN §11.4).
	PromptCache *PromptCacheInfo `json:"prompt_cache,omitempty"`
	// QualityBar is the bar every eligible candidate's q̂ met, before any
	// relaxation: the profile's min_quality as adjusted by rules and
	// headers in auto mode; in equivalent mode the requested model's q̂
	// minus max_quality_drop, or the quality floor of rules and headers if
	// higher; 0 in pinned mode, which does not filter on quality.
	QualityBar float64 `json:"quality_bar"`
	// Candidates are every candidate considered, in catalog order.
	Candidates []CandidateInfo `json:"candidates"`
	// Plan is the deployments the request may be sent to, primary first.
	Plan []string `json:"plan"`
	// Relaxed lists the soft checks dropped, in order: RelaxedLatency,
	// RelaxedQuality.
	Relaxed []string `json:"relaxed"`
	// DroppedParams lists, sorted, the capabilities whose parameters are
	// removed for the primary deployment.
	DroppedParams []string `json:"dropped_params"`
	// Warnings are the policy's warnings about ignored request headers.
	Warnings []string `json:"warnings"`
	// Hedging is how the request's first attempt would be hedged when its
	// policy enables hedging (DESIGN §14.9), or nil (omitted). The router
	// leaves it nil; the gateway's explain endpoint fills it in.
	Hedging *HedgingInfo `json:"hedging,omitempty"`
}

// HedgingInfo explains the hedge of a request's first attempt, as the
// replica's live health would plan it now.
type HedgingInfo struct {
	// Primary is the deployment of the first attempt, and Candidate the
	// deployment the hedge would start on, or "" when none can take it.
	Primary   string `json:"primary"`
	Candidate string `json:"candidate,omitempty"`
	// DelayMs is the delay after which the hedge would start, and
	// DelaySource where it comes from: fixed (hedging.delay), p95 (the
	// primary's measured p95 time to first token) or hint (its catalog
	// latency hint, until enough are measured).
	DelayMs     float64 `json:"delay_ms"`
	DelaySource string  `json:"delay_source,omitempty"`
	// Skip is why the request would not be hedged now, or "": tools (it
	// has a hosted or server-side tool, which a second attempt could run
	// twice), no estimate (delay auto without a measurement or a usable
	// hint), keepalive (a keep-alive is due before the delay ends, which
	// would commit the response first), or no candidate (the plan has no
	// other deployment that can take it: behind an open breaker, at
	// max_concurrency, or pricier than max_extra_cost_ratio allows).
	Skip string `json:"skip,omitempty"`
}

// AssessmentInfo is the assessment as explained. It never holds request
// content.
type AssessmentInfo struct {
	Category   string   `json:"category"`
	Difficulty float64  `json:"difficulty"`
	Signals    []string `json:"signals"`
	Hinted     bool     `json:"hinted"`
}

// Estimates are the token estimates of the request.
type Estimates struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// PromptCacheInfo explains a prompt-cache affinity match: which position
// of the request's prefix chain matched (prompt: the whole prompt; turn:
// an earlier turn of the conversation; prefix: the tools and system
// messages), the deployment that served it and the cached plus written
// tokens its provider reported. It never holds content.
type PromptCacheInfo struct {
	Match      string `json:"match"`
	Deployment string `json:"deployment"`
	Tokens     int64  `json:"tokens"`
}

// CandidateInfo explains one candidate deployment.
type CandidateInfo struct {
	// Deployment is the deployment ID, model@provider.
	Deployment string `json:"deployment"`
	// Model is the catalog model ID.
	Model string `json:"model"`
	// Q is q̂ for the request; 0 for a candidate that is not a chat model.
	Q float64 `json:"q"`
	// EstCostUSD is the estimated cost, or "" when pricing is unknown.
	EstCostUSD string `json:"est_cost_usd,omitempty"`
	// EstCachedTokens is the input tokens the estimate takes as read
	// from the provider's cache, at cached_input; 0 (omitted) for every
	// candidate but the affinity match.
	EstCachedTokens int64 `json:"est_cached_tokens,omitempty"`
	// EstTTFTMs is the estimated time to first token in milliseconds.
	EstTTFTMs int64 `json:"est_ttft_ms"`
	// Tier is the index of the first policy prefer glob that matches the
	// deployment, or the number of globs when none does.
	Tier int `json:"tier"`
	// Eligible reports that the candidate passed every hard filter and the
	// soft checks in force after relaxation.
	Eligible bool `json:"eligible"`
	// ExcludedBy is why an ineligible candidate was excluded.
	ExcludedBy string `json:"excluded_by,omitempty"`
	// Rank is the 1-based position of an eligible candidate in the
	// ranking; 0 (omitted) for an ineligible one.
	Rank int `json:"rank,omitempty"`
	// Credential is whose provider key the candidate would be called
	// with: operator, or tenant for the caller's own (bring your own key,
	// DESIGN §16.2). Never a key or a credential id. The router leaves it
	// empty; the gateway's explain fills it in.
	Credential string `json:"credential,omitempty"`
	// Source is tenant_endpoint for a deployment of the caller's own
	// endpoint (DESIGN §17.3), and empty for the catalog's. The gateway's
	// explain fills it in.
	Source string `json:"source,omitempty"`
	// Notes flag estimates that used a fallback (NoteNoQualityPrior,
	// NoteNoLatency, NotePricingUnknown), the prompt cache's part in
	// the cost (NotePromptCacheWarm, NoteCacheWrite), and capabilities
	// the endpoint gave (NoteExtraCapabilities).
	Notes []string `json:"notes,omitempty"`
}

// Candidate notes.
const (
	// NoteNoQualityPrior: the model has no prior for the category or for
	// general, so q = 0.5 was used.
	NoteNoQualityPrior = "no quality prior"
	// NoteNoLatency: neither measurements nor a latency hint exist, so
	// est_ttft = 1000 ms was assumed.
	NoteNoLatency = "no latency estimate; assumed 1000ms"
	// NotePricingUnknown: the deployment's prices are not set.
	NotePricingUnknown = "pricing unknown"
	// NotePromptCacheWarm: the deployment's provider holds a prefix of
	// the request, so est_cached_tokens are priced at cached_input.
	NotePromptCacheWarm = "prompt cache warm; est_cached_tokens at cached_input"
	// NoteCacheWrite: the request carries cache breakpoints on this
	// deployment, so its uncached input is priced at cache_write.
	NoteCacheWrite = "uncached input priced as a cache write"
	// NoteExtraCapabilities prefixes the note of a candidate that met
	// required capabilities its catalog list lacks through
	// Input.Extra: the source, then the capabilities, such as
	// "capabilities from the native Responses API: tools".
	NoteExtraCapabilities = "capabilities from the "
)

// round4 rounds v to 4 decimal places for display.
func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

// formatPair formats two quality figures, a < b, for a reason: rounded to
// 4 decimal places, or in full when rounding would make them look equal.
func formatPair(a, b float64) (string, string) {
	ra, rb := round4(a), round4(b)
	if ra >= rb {
		return strconv.FormatFloat(a, 'f', -1, 64), strconv.FormatFloat(b, 'f', -1, 64)
	}
	return strconv.FormatFloat(ra, 'f', -1, 64), strconv.FormatFloat(rb, 'f', -1, 64)
}
