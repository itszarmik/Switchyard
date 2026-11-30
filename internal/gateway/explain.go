package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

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
	data, rt, e := g.explain(ctx, rec, ex.Header(), body)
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
// ChatCompletions would answer with. It is the explain endpoint's answer;
// switchyard route explain calls it on an Options.Offline gateway.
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
	data, _, e := g.explain(ctx, rec, header, body)
	return data, e
}

// explain checks the request as ChatCompletions does before routing (tags,
// body, deadline header), routes it as a dry run and encodes the full
// decision's explanation. In observe mode that is the decision the
// gateway would make, not the pinned one it serves.
func (g *snapshot) explain(ctx context.Context, caller *record, header http.Header, body []byte) ([]byte, *routed, *Error) {
	tags, ok := parseTags(header)
	if !ok {
		return nil, nil, invalidTags()
	}
	ex := &headerOnly{h: header}
	rec := &record{tenant: caller.tenant, keyID: caller.keyID, tags: tags, caller: caller.caller, scopes: caller.scopes}
	var rr routeRequest
	endpoint := EndpointChatCompletions
	var shimErr *schema.RequestError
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
	} else {
		req, err := schema.DecodeChatRequest(body)
		if err != nil {
			return nil, nil, invalidRequest(err)
		}
		if _, e := g.requestTimeout(header); e != nil {
			return nil, nil, e
		}
		rr = chatRoute(ex, rec, req, len(body))
	}
	rr.dryRun = true
	rt, e := g.route(ctx, endpoint, &rr, &routed{})
	if e != nil {
		if shimErr != nil && e.Code == codeNoEligible {
			e = invalidRequest(shimErr)
		}
		return nil, rt, e
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // reasons such as "quality 0.6 < 0.8" stay readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(rt.full.Explanation); err != nil {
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
