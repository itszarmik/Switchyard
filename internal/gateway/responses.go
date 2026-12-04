package gateway

import (
	"context"
	"encoding/json"
	"errors"

	"switchyard/internal/catalog"
	"switchyard/internal/providers"
	"switchyard/internal/router"
	"switchyard/internal/schema"
)

// Responses serves one POST /v1/responses request, OpenAI's Responses API,
// statelessly: the gateway stores no responses, so the features that need
// stored state (previous_response_id, conversation, item_reference input
// items, background mode) and reusable prompts get a 400 naming the
// parameter when the request is decoded, before routing.
//
// The request is routed as its chat translation (see
// schema.ResponsesRequest.ChatRequest): policies, the assessor,
// capabilities, budgets, the soft-profile downgrade and prompt-cache
// affinity all read the chat request, as for chat completions, with one
// difference: a native deployment has the tool capabilities
// (nativeToolCapabilities) whatever its catalog list says. There is no
// response cache for this endpoint. Each attempt then takes the path its
// deployment needs, so a fallback may mix them:
//
//   - native, on a deployment with capability responses on an
//     OpenAI-wire provider: the client's body is forwarded as is, with
//     model replaced and store set to false, and the answer (JSON, or the
//     named-event stream) is passed through; usage is read from
//     Responses' input_tokens and output_tokens;
//   - the chat shim, on any other deployment: the chat translation is
//     sent, and the chat answer or stream is translated back into a
//     Responses object or event stream (see responsesShim), marked by
//     X-Switchyard-Shim: chat.
//
// A request the shim cannot serve (built-in tools, file inputs and the
// rest; see ChatRequest) plans only native deployments, and gets a 400
// unsupported_parameter naming the parameter when none can serve it.
func (g *snapshot) Responses(ctx context.Context, ex Exchange) {
	rec := g.newRecord(ctx, EndpointResponses)
	defer rec.done()
	if !g.knownCaller(ex, rec) || !g.readTags(ex, rec) {
		return
	}

	body, berr := ex.Body()
	if berr != nil {
		rec.respondError(ex, Info{}, berr)
		return
	}
	req, err := schema.DecodeResponsesRequest(body)
	if err != nil {
		rec.respondError(ex, Info{}, invalidRequest(err))
		return
	}
	rec.requestedModel = req.Model()
	rec.stream = req.Stream()
	tools, _ := req.Field("tools")
	rec.sideEffects = sideEffects(tools, false)
	markStream(ctx, req.Stream())
	chat, shimErr, terr := req.ChatRequest()
	if terr != nil {
		rec.respondError(ex, Info{}, invalidRequest(terr))
		return
	}
	if req.Stream() {
		release, ok := g.acquireStream(ctx, ex, rec)
		if !ok {
			return
		}
		defer release()
	}
	ctx, cancel, ok := g.withDeadline(ctx, ex, rec)
	defer cancel()
	if !ok {
		return
	}

	rr := g.responsesRoute(ex, rec, req, chat, shimErr)
	rt, e := g.route(ctx, rec.endpoint, &rr, &rec.rt)
	if e != nil {
		if shimErr != nil && e.Code == codeNoEligible {
			e = invalidRequest(shimErr)
		}
		g.failRoute(ex, rec, rt, e)
		return
	}
	g.usePlan(rec, rt)
	if shimErr != nil {
		chat = nil
	}
	g.execute(ctx, ex, rec, g.responsesStage(ex, rec, req, chat))
}

// responsesRoute describes a Responses request for routing: its chat
// translation, as chatRoute does, with three differences.
//
//   - The input estimate is the larger of the translation's and the native
//     body's (see schema.ResponsesRequest.InputSize: replayed encrypted
//     reasoning left out, input_file data counted at its size), and every
//     image part counts, file_id images and those only native can take
//     included: a request must be estimated at least as what it may send.
//   - Image parts require vision on every path.
//   - The capability view (responsesCapabilities) gives native deployments
//     the tool capabilities; when the shim cannot serve the request
//     (shimErr), only native deployments are kept.
//
// The explain endpoint routes Responses bodies through it too.
func (g *snapshot) responsesRoute(ex Exchange, rec *record, req *schema.ResponsesRequest, chat *schema.ChatRequest, shimErr *schema.RequestError) routeRequest {
	rr := chatRoute(ex, rec, chat, chat.Size())
	size, images, inline := req.InputSize()
	if size-inline > rr.size-rr.inline {
		rr.size, rr.inline = size, inline
	}
	rr.images = max(rr.images, images)
	if rr.images > 0 {
		rr.required[schema.CapVision] = struct{}{}
	}
	rr.extra = &router.ExtraCapabilities{Of: g.responsesCapabilities, Why: "native Responses API"}
	if shimErr != nil {
		// Only a native deployment can serve this request.
		rr.required[schema.CapResponses] = struct{}{}
		rr.keep = func(d *catalog.Deployment) string {
			if !g.nativeResponses(d) {
				return "lacks capability responses"
			}
			return ""
		}
	}
	return rr
}

// nativeToolCapabilities are what a native Responses deployment serves
// whatever its catalog capabilities, which describe Chat Completions: the
// API's function tools (GPT-6 calls tools only through it), in parallel
// and forced. Other capabilities, such as json_schema or vision, are the
// model's own and stay as the catalog says.
var nativeToolCapabilities = schema.CapabilitySet{
	schema.CapTools: {}, schema.CapParallelTools: {}, schema.CapForcedTools: {},
}

// responsesCapabilities returns the capabilities d has for a Responses
// request beyond its catalog list: the tool capabilities on a native
// deployment, none on a shim one.
func (g *snapshot) responsesCapabilities(d *catalog.Deployment) schema.CapabilitySet {
	if g.nativeResponses(d) {
		return nativeToolCapabilities
	}
	return nil
}

// nativeResponses reports whether d serves the Responses API natively.
func (g *snapshot) nativeResponses(d *catalog.Deployment) bool {
	_, ok := g.adapterOf(d.Provider).(providers.Responder)
	return ok && d.ProviderType == "openai" && d.Capabilities.Has(schema.CapResponses)
}

// responsesStage returns the stage function of a Responses request: a
// native call on a deployment that serves the API, else the chat shim with
// chat, the request translated (nil when only native deployments are
// planned). Both paths share one shim converter and one passthrough, made
// here, once per request.
//
// A streamed shim request asks for usage (stream_options.include_usage),
// which the Anthropic and Gemini adapters need to report it; an
// OpenAI-wire deployment without capability stream_usage gets the request
// without stream_options, as a chat request would reach it, and its
// stream may then carry no usage.
func (g *snapshot) responsesStage(ex Exchange, rec *record, req *schema.ResponsesRequest, chat *schema.ChatRequest) stageFunc {
	conv := newResponsesShim(req, rec.requestedModel)
	shim := g.chatStage(ex, rec, chat, conv)
	noUsage := shim
	if chat != nil && chat.Stream() {
		bare, _ := chat.Without("stream_options")
		noUsage = g.chatStage(ex, rec, bare, conv)
	}
	pass := &responsesPassthrough{}
	return func(e *planEntry) staged {
		d := e.d
		if !g.nativeResponses(d) {
			stage := shim
			if d.ProviderType == "openai" && !d.Capabilities.Has(schema.CapStreamUsage) {
				stage = noUsage
			}
			s := stage(e)
			s.shim = ShimChat
			return s
		}
		r, dropped := req.Without(dropFields(e.dropped)...)
		adapter, ok := g.entryAdapter(e).(providers.Responder)
		if !ok {
			// A tenant endpoint removed since native was checked.
			adapter = goneResponder{}
		}
		rreq := &providers.ResponsesRequest{Responses: r, UpstreamModel: d.UpstreamModel, Header: ex.Header(), APIKey: rec.byok.keyFor(d)}
		// The answer is not a chat answer, so it is not offered for
		// shadow comparison.
		s := staged{provider: d.Provider, dropped: dropped, native: true, conv: pass}
		if r.Stream() {
			s.wantUsage = true
			s.open = func(ctx context.Context) (providers.Stream, error) { return adapter.ResponsesStream(ctx, rreq) }
		} else {
			s.call = func(ctx context.Context) (*providers.Response, error) { return adapter.Responses(ctx, rreq) }
		}
		return s
	}
}

// responsesPassthrough forwards a native Responses answer as is: the JSON
// body byte for byte, and each stream event with its name. The API sends no
// [DONE]. A stream that fails after the commit ends with an error event,
// the API's own form for a stream failure: the upstream's own (its code
// and message, scrubbed by the adapter) when it sent one, else the
// gateway's, whose sequence_number follows the last one forwarded.
type responsesPassthrough struct {
	// seq is the highest sequence_number forwarded, and seen whether any
	// was. ended is set once a terminal event was forwarded: the client
	// has its answer (response.failed included), so a failure reported
	// after it adds nothing.
	seq         int64
	seen, ended bool
}

var _ converter = (*responsesPassthrough)(nil)

// response implements converter.
func (*responsesPassthrough) response(body []byte) ([]byte, error) { return body, nil }

// chunk implements converter.
func (p *responsesPassthrough) chunk(ex Exchange, c *schema.ChatChunk) error {
	var head struct {
		SequenceNumber *int64 `json:"sequence_number"`
	}
	if json.Unmarshal(c.Raw, &head) == nil && head.SequenceNumber != nil && (!p.seen || *head.SequenceNumber > p.seq) {
		p.seq, p.seen = *head.SequenceNumber, true
	}
	switch c.Event {
	case eventCompleted, eventIncomplete, eventFailed:
		p.ended = true
	}
	return ex.SendEvent(c.Event, c.Raw)
}

// finish implements converter: the terminal event has been forwarded.
func (*responsesPassthrough) finish(Exchange) error { return nil }

// fail implements converter.
func (p *responsesPassthrough) fail(ex Exchange, err error) error {
	if p.ended {
		return nil
	}
	var pe *providers.Error
	if errors.As(err, &pe) && len(pe.Event) > 0 {
		return ex.SendEvent(eventError, pe.Event)
	}
	next := int64(0)
	if p.seen {
		next = p.seq + 1
	}
	return ex.SendEvent(eventError, errorEvent(next, streamFailure(err)))
}

// errorEvent is the data of a Responses error event.
func errorEvent(seq int64, message string) []byte {
	return encodeJSON(struct {
		Type           string  `json:"type"`
		SequenceNumber int64   `json:"sequence_number"`
		Code           string  `json:"code"`
		Message        string  `json:"message"`
		Param          *string `json:"param"`
	}{Type: eventError, SequenceNumber: seq, Code: codeUpstreamError, Message: message})
}
