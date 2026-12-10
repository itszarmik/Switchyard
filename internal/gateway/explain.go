package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"switchyard/internal/catalog"
	"switchyard/internal/controlplane"
	"switchyard/internal/router"
	"switchyard/internal/schema"
)

// EndpointExplain is the explain endpoint (DESIGN §9.7).
const EndpointExplain = "/switchyard/v1/route/explain"

// Explain serves one POST /switchyard/v1/route/explain request: a dry run
// of a chat completions request with the same body and headers, or of a
// Responses request when the body is one (it has input and no messages).
// It routes the request as ChatCompletions (or Responses) would, with the replica's live health and
// budget state, and answers 200 with the router's Explanation as indented
// JSON (see ExplainRequest). It calls no upstream, charges no budget and
// records no usage event; a request ChatCompletions would reject before
// calling an upstream gets the same error.
func (g *snapshot) Explain(ctx context.Context, ex Exchange) {
	rec := g.newRecord(ctx, EndpointExplain)
	rec.dryRun = true
	defer rec.done()
	if !g.knownCaller(ex, rec) {
		return
	}
	body, berr := ex.Body()
	if berr != nil {
		rec.respondError(ex, Info{}, berr)
		return
	}
	// An API key's caller sees the conditions of its own tenant's rules
	// only (review round 1, A4/B3).
	data, rt, e := g.explain(ctx, rec, rec.dir, ex.Header(), body, false)
	if rt != nil {
		rec.route, rec.requestedModel = rt, rt.requested
	}
	if e != nil {
		rec.respondError(ex, Info{}, e)
		return
	}
	rec.status = http.StatusOK
	ex.Respond(routeInfo(rt), http.StatusOK, data)
}

// ExplainRequest explains how the chat completions (or Responses) request body, with the
// request headers header, from the key keyID of tenant, would be routed:
// the Explanation as indented JSON followed by a newline, or the error
// ChatCompletions would answer with. It is the operator's explanation,
// which switchyard route explain asks for on an Options.Offline gateway:
// its rule trace shows every rule's failing condition (TraceFull), where
// the explain endpoint shows an API key only its own tenant's rules'.
//
// The caller is the key keyID of tenant in the directory in force; a key
// the directory does not know is explained as a caller of tenant without
// key settings or budgets, and an unknown tenant as one with the default
// policy.
func (g *snapshot) ExplainRequest(ctx context.Context, tenant, keyID string, header http.Header, body []byte) ([]byte, *Error) {
	rec := &record{tenant: tenant, keyID: keyID, caller: noTenant}
	dir := g.directory()
	if p, ok := dir.Caller(tenant, keyID); ok {
		rec.caller, rec.scopes = p.Tenant, p.Budgets
	} else if t, _, ok := dir.Tenant(tenant); ok {
		rec.caller = t
	}
	data, _, e := g.explain(ctx, rec, dir, header, body, true)
	return data, e
}

// explain checks the request as ChatCompletions does before routing (tags,
// body, deadline header), routes it as a dry run and encodes the full
// decision's explanation. In observe mode that is the decision the
// gateway would make, not the pinned one it serves. dir is the directory
// the caller was found in, or nil to load the one in force: a request
// loads it once (review round 2).
func (g *snapshot) explain(ctx context.Context, caller *record, dir *controlplane.Directory, header http.Header, body []byte, operator bool) ([]byte, *routed, *Error) {
	tags, ok := parseTags(header)
	if !ok {
		return nil, nil, invalidTags()
	}
	ex := &headerOnly{h: header}
	rec := &record{ctx: ctx, tenant: caller.tenant, keyID: caller.keyID, tags: tags, caller: caller.caller, scopes: caller.scopes, dryRun: true}
	if dir == nil {
		dir = g.directory()
	}
	rec.dir = dir
	rec.pol = g.engineIn(dir)
	rec.byok = g.newByok(ctx, rec, dir)
	var rr routeRequest
	endpoint := EndpointChatCompletions
	var shimErr *schema.RequestError
	sideFx := false
	if schema.IsResponsesBody(body) {
		// A Responses body is explained as POST /v1/responses routes it,
		// capability view included (see responsesRoute).
		req, err := schema.DecodeResponsesRequest(body)
		if err != nil {
			return nil, nil, invalidRequest(err)
		}
		chat, serr, terr := req.ChatRequest()
		if terr != nil {
			return nil, nil, invalidRequest(terr)
		}
		if _, e := g.requestTimeout(header); e != nil {
			return nil, nil, e
		}
		endpoint, shimErr = EndpointResponses, serr
		rr = g.responsesRoute(ex, rec, req, chat, serr)
		tools, _ := req.Field("tools")
		sideFx = sideEffects(tools, false)
	} else {
		req, err := schema.DecodeChatRequest(body)
		if err != nil {
			return nil, nil, invalidRequest(err)
		}
		if _, e := g.requestTimeout(header); e != nil {
			return nil, nil, e
		}
		rr = chatRoute(ex, rec, req, len(body))
		sideFx = chatSideEffects(req)
	}
	rr.dryRun = true
	rt, e := g.route(ctx, endpoint, &rr, &routed{})
	if e != nil {
		if shimErr != nil && e.Code == codeNoEligible {
			e = invalidRequest(shimErr)
		}
		return nil, rt, e
	}
	exp := rt.full.Explanation
	// The policy's chain, content hash and rule trace (DESIGN §13): built
	// here only, never on a request's path.
	exp.PolicyChain, exp.PolicyHash, exp.BasePolicy = rt.eff.PolicyChain, rt.eff.PolicyHash, rt.eff.BasePolicyID
	if rt.pol != nil && rt.preq != nil && rec.caller != nil {
		if operator {
			exp.RuleTrace = rt.pol.TraceFull(*rec.caller, rec.keyID, *rt.preq)
		} else {
			exp.RuleTrace = rt.pol.Trace(*rec.caller, rec.keyID, *rt.preq)
		}
	}
	for i := range exp.Candidates {
		c := &exp.Candidates[i]
		if at := strings.LastIndexByte(c.Deployment, '@'); at >= 0 {
			c.Credential = rec.byok.source(c.Deployment[at+1:])
			if strings.HasPrefix(c.Deployment[at+1:], catalog.TenantProviderPrefix) {
				c.Source = sourceTenantEndpoint
			}
		}
	}
	if rt.eff.Hedging.Enabled {
		exp.Hedging = g.explainHedge(rt, rec.byok, rr.stream, sideFx)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // reasons such as "quality 0.6 < 0.8" stay readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(exp); err != nil {
		return nil, rt, internalError("Could not encode the explanation.")
	}
	return b.Bytes(), rt, nil
}

// headerOnly is an Exchange that only has request headers, for building a
// routeRequest outside a pipeline.
type headerOnly struct {
	Exchange
	h http.Header
}

// Header implements Exchange.
func (x *headerOnly) Header() http.Header { return x.h }

// sourceTenantEndpoint is an explained candidate's source when it is the
// caller's own endpoint's deployment.
const sourceTenantEndpoint = "tenant_endpoint"

// Reasons an explanation gives for not hedging (router.HedgingInfo.Skip).
const (
	explainNoCandidate = "no candidate"
	explainNoEstimate  = "no estimate"
	explainTools       = "tools"
	explainKeepalive   = "keepalive"
)

// explainHedge explains how the first attempt of the request routed as rt,
// a stream or not, with side effects at the provider or not (see
// sideEffects), would be hedged (see planHedge and tryHedge): on the
// served plan's first deployment, after the delay its policy gives with
// the replica's live latency statistics, to the candidate its live health
// and the cost ratio would choose. A request that would not race says
// why: tools, no estimate, keepalive (a keep-alive is due before the
// delay ends) or no candidate. The budget gates (budget_ratio, the
// request's budgets) are decided when the delay ends, so they are not
// shown.
func (g *snapshot) explainHedge(rt *routed, byok *byokState, stream, sideFx bool) *router.HedgingInfo {
	if len(rt.served.Plan) == 0 {
		return nil
	}
	var p plan
	for _, c := range rt.served.Plan {
		h, pv := g.handlesOf(byok, c.Deployment)
		p.entries = append(p.entries, planEntry{d: c.Deployment, health: h, prov: pv, cred: byok.limiter(c.Deployment)})
	}
	rec := &record{}
	rec.useRoute(rt)
	primary := p.entries[0]
	pol := rt.eff.Hedging
	info := &router.HedgingInfo{Primary: primary.d.ID}
	delay, source, ok := hedgeDelay(pol, primary.health, stream, rec.estOut)
	if ok {
		info.DelayMs, info.DelaySource = ms(delay), source
	}
	if j, _ := hedgeCandidate(&p, 0, g.costFits(rec, pol, g.estimate(rec, primary.d)), rec.byok); j >= 0 {
		info.Candidate = p.entries[j].d.ID
	}
	ka := g.routing.StreamKeepalive.Std()
	switch {
	case sideFx:
		info.Skip = explainTools
	case !ok:
		info.Skip = explainNoEstimate
	case stream && ka > 0 && delay >= ka:
		info.Skip = explainKeepalive
	case info.Candidate == "":
		info.Skip = explainNoCandidate
	}
	return info
}
