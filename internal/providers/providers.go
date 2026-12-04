// Package providers defines the contract between the gateway and the
// per-wire-protocol upstream adapters: the Adapter interface, the request
// and response values they exchange, and *Error, the normalized failure
// every adapter returns.
//
// Adapters live in subpackages (providers/openai). Each adapter value
// serves exactly one configured provider, with its own HTTP client.
package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"switchyard/internal/egress"
	"switchyard/internal/schema"
)

// Adapter calls one upstream provider.
type Adapter interface {
	// Chat sends a non-streaming chat completion. A 2xx answer is returned
	// as a *Response; anything else, including a non-2xx answer, as an
	// *Error.
	Chat(ctx context.Context, req *Request) (*Response, error)
	// ChatStream sends a streaming chat completion. It returns once the
	// first event has arrived, so a failure before that point is still an
	// ordinary *Error the caller can answer with an HTTP status. The caller
	// must Close the stream.
	ChatStream(ctx context.Context, req *Request) (Stream, error)
}

// Options are an adapter's settings that do not come from its provider's
// config.
type Options struct {
	// PropagateTrace sends the W3C traceparent of the request context's
	// span upstream (telemetry.tracing.propagate_upstream; see
	// tracing.Transport). Off, the adapter adds no trace headers.
	PropagateTrace bool
	// Egress, when set, is the egress policy every connection of the
	// adapter passes: a tenant endpoint's (DESIGN §17.3). The adapter then
	// uses the policy's guarded transport (no proxy from the environment,
	// each dialed address checked, response headers capped) instead of
	// its own, and its redirects are refused and counted. Operator
	// providers leave it nil.
	Egress *egress.Policy
	// EgressOptions are the guarded transport's limits with Egress: the
	// most connections to the endpoint, the most bytes of one response
	// (streams included) and the attributes its denial log lines carry.
	EgressOptions egress.TransportOptions
	// Header, when set, is added to every request the adapter sends (the
	// gateway's loop-protection hop header to tenant endpoints).
	Header http.Header
	// Auth, when set, is how the adapter sends its key instead of its
	// wire's own header: AuthBearer, AuthAPIKey, AuthXAPIKey,
	// AuthXGoogAPIKey or AuthNone (no key at all). Operator providers
	// leave it empty.
	Auth string
}

// Auth modes (Options.Auth): the header that carries the key.
const (
	AuthBearer      = "bearer"         // Authorization: Bearer <key>
	AuthAPIKey      = "api-key"        // api-key: <key> (Azure OpenAI)
	AuthXAPIKey     = "x-api-key"      // x-api-key: <key> (Anthropic)
	AuthXGoogAPIKey = "x-goog-api-key" //nolint:gosec // G101: a header name, not a credential
	AuthNone        = "none"           // no key
)

// AuthHeader returns the header that carries the key, and the prefix of
// its value, for o.Auth on a wire whose own header is native with
// nativePrefix; name "" sends no key.
func (o Options) AuthHeader(native, nativePrefix string) (name, prefix string) {
	switch o.Auth {
	case "":
		return native, nativePrefix
	case AuthBearer:
		return "Authorization", "Bearer "
	case AuthAPIKey:
		return "Api-Key", ""
	case AuthXAPIKey:
		return "X-Api-Key", ""
	case AuthXGoogAPIKey:
		return "X-Goog-Api-Key", ""
	}
	return "", "" // AuthNone, and anything validation refuses
}

// Transport returns the transport an adapter uses: the egress policy's
// guarded one, with connect bounding the resolution, dialing and the TLS
// handshake and o.EgressOptions' limits, when o.Egress is set, else def.
func (o Options) Transport(def *http.Transport, connect time.Duration) http.RoundTripper {
	if o.Egress != nil {
		return o.Egress.RoundTripper(connect, o.EgressOptions)
	}
	return def
}

// AddHeader adds every value of extra to h.
func AddHeader(h, extra http.Header) {
	for k, vs := range extra {
		for _, v := range vs {
			h.Add(k, v)
		}
	}
}

// CheckRedirect is an adapter's redirect policy: no redirect is ever
// followed; with o.Egress, each one is counted as an egress refusal.
func (o Options) CheckRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// RedirectPolicy returns the http.Client.CheckRedirect of an adapter.
func (o Options) RedirectPolicy() func(*http.Request, []*http.Request) error {
	if o.Egress != nil {
		return o.Egress.CheckRedirect
	}
	return o.CheckRedirect
}

// Request is one upstream call.
type Request struct {
	// Chat is the client's request.
	Chat *schema.ChatRequest
	// UpstreamModel replaces the request's model field.
	UpstreamModel string
	// Header holds the client's request headers. Adapters copy only those
	// the provider's forward_headers allow, and never Authorization.
	Header http.Header
	// MaxOutputTokens is the catalog model's output limit, or 0 if unknown.
	// Adapters whose API requires max_tokens use it as the default.
	MaxOutputTokens int64
	// Capabilities is what the chosen deployment supports, as declared in
	// the catalog. Adapters check it before using a feature (for example
	// native structured output) and reject a request that needs one the
	// deployment lacks.
	Capabilities schema.CapabilitySet
	// NoStreamUsage is set when the deployment lacks capability
	// stream_usage. An OpenAI-wire adapter then forwards stream_options as
	// the client sent it instead of setting include_usage, so the stream
	// may carry no usage.
	NoStreamUsage bool
	// PromptCache is the request's prompt-cache options, from its
	// effective policy (DESIGN §11.4). The zero value places no automatic
	// cache breakpoints; the client's own markers are forwarded to
	// Anthropic either way.
	PromptCache PromptCache
	// Breakpoints, when set, is told how many cache breakpoints an
	// adapter sent and whose they were (BreakpointsClient or
	// BreakpointsAuto), for switchyard_prompt_cache_breakpoints_total.
	Breakpoints func(source string, n int)
	// APIKey, when set, is the tenant's own API key for the provider
	// (bring your own key, DESIGN §16.2): the adapter sends it instead of
	// the provider's configured key, and scrubs it from what it reports
	// as it scrubs its own.
	APIKey string
}

// PromptCache is a request's prompt-cache options (config
// prompt_cache.breakpoints and ttl).
type PromptCache struct {
	// Auto places breakpoints on a request that has no markers of its
	// own, where the adapter supports them (Anthropic).
	Auto bool
	// TTL1h gives the automatic breakpoints the 1-hour lifetime.
	TTL1h bool
}

// Breakpoint sources, as Request.Breakpoints reports them.
const (
	BreakpointsClient = "client"
	BreakpointsAuto   = "auto"
)

// Completer is implemented by adapters that can serve the legacy
// /v1/completions endpoint natively. Deployments of other adapters are
// served through the gateway's chat shim.
type Completer interface {
	// Completion sends a non-streaming legacy completion, with the same
	// contract as Adapter.Chat.
	Completion(ctx context.Context, req *CompletionRequest) (*Response, error)
	// CompletionStream sends a streaming legacy completion, with the same
	// contract as Adapter.ChatStream. Its chunks are text_completion
	// objects.
	CompletionStream(ctx context.Context, req *CompletionRequest) (Stream, error)
}

// CompletionRequest is one native legacy completion call.
type CompletionRequest struct {
	// Completion is the client's request.
	Completion *schema.CompletionRequest
	// UpstreamModel replaces the request's model field.
	UpstreamModel string
	// Header holds the client's request headers, as in Request.
	Header http.Header
	// NoStreamUsage is as in Request.
	NoStreamUsage bool
	// APIKey is as in Request.
	APIKey string
}

// Responder is implemented by adapters that can serve the Responses API
// (/v1/responses) natively. Deployments of other adapters are served
// through the gateway's chat shim.
type Responder interface {
	// Responses sends a non-streaming Responses request, with the same
	// contract as Adapter.Chat. Response.Usage is the response's usage,
	// normalized (see schema.ResponsesUsage).
	Responses(ctx context.Context, req *ResponsesRequest) (*Response, error)
	// ResponsesStream sends a streaming Responses request, with the same
	// contract as Adapter.ChatStream. Its chunks are the upstream's named
	// events, with only Event and Raw set. It ends (io.EOF) after the
	// terminal event, response.completed, response.incomplete or
	// response.failed, whose usage Usage returns; an upstream that ends
	// the stream before one has failed, and so has one that sends an
	// error event.
	ResponsesStream(ctx context.Context, req *ResponsesRequest) (Stream, error)
}

// ResponsesRequest is one native Responses API call.
type ResponsesRequest struct {
	// Responses is the client's request.
	Responses *schema.ResponsesRequest
	// UpstreamModel replaces the request's model field.
	UpstreamModel string
	// Header holds the client's request headers, as in Request.
	Header http.Header
	// APIKey is as in Request.
	APIKey string
}

// Embedder is implemented by adapters whose provider serves /v1/embeddings.
// A deployment whose adapter is not an Embedder cannot serve embeddings.
type Embedder interface {
	// Embed sends an embeddings request, with the same contract as
	// Adapter.Chat. Response.Usage carries the prompt tokens.
	Embed(ctx context.Context, req *EmbedRequest) (*Response, error)
}

// EmbedRequest is one embeddings call.
type EmbedRequest struct {
	// Embedding is the client's request.
	Embedding *schema.EmbeddingRequest
	// UpstreamModel replaces the request's model field.
	UpstreamModel string
	// Header holds the client's request headers, as in Request.
	Header http.Header
	// APIKey is as in Request.
	APIKey string
}

// Verifier is implemented by adapters that can check an API key with one
// cheap authenticated call (listing the provider's models), for the admin
// API's ?verify=true on a tenant credential.
type Verifier interface {
	// VerifyKey calls the provider with apiKey instead of the configured
	// key: nil when the provider accepted it, else an *Error (KindAuth
	// when it refused the key).
	VerifyKey(ctx context.Context, apiKey string) error
}

// Response is a successful non-streaming upstream answer.
type Response struct {
	// Status is the upstream's 2xx status code.
	Status int
	// Body is the upstream body, byte for byte.
	Body []byte
	// UpstreamRequestID is the upstream's x-request-id header.
	UpstreamRequestID string
	// Usage is parsed from Body, or nil if the body carries none.
	Usage *schema.Usage
	// TTFT is the time from sending the request until the response headers
	// arrived.
	TTFT time.Duration
}

// Stream is a streaming upstream answer. It is not safe for concurrent use.
type Stream interface {
	// Next returns the next chunk. It returns io.EOF once the stream has
	// ended (after the upstream's [DONE] event, or a Responses stream's
	// terminal event), and an *Error on any failure.
	Next() (*schema.ChatChunk, error)
	// Usage returns the last usage the stream reported, or nil if none has
	// arrived (yet).
	Usage() *schema.Usage
	// UpstreamRequestID is the upstream's x-request-id header.
	UpstreamRequestID() string
	// TTFT is the time from sending the request until the first event.
	TTFT() time.Duration
	// Close releases the stream; if it has not ended, the upstream request
	// is canceled. It is safe to call more than once.
	Close() error
}

// Kind classifies an upstream failure (DESIGN §14.1). The values double as
// the outcome label of the upstream request metrics. What the gateway does
// with each kind (retry the same deployment, fall back to the next one,
// count it toward the circuit breaker) is given by the Retryable,
// FallsBack and CountsTowardBreaker methods.
type Kind string

// The failure kinds.
const (
	// KindTransport is a connection failure: DNS, connect, TLS, reset, or
	// a body cut short.
	KindTransport Kind = "transport"
	// KindTimeout is a connect, first-token, idle or total timeout, or the
	// request's own deadline. Error.Timeout names the adapter timeout.
	KindTimeout Kind = "timeout"
	// KindServerError is a 5xx (Anthropic's 529 overloaded included), an
	// unexpected status, an error event in a stream, or a malformed
	// stream.
	KindServerError Kind = "server_error"
	// KindRateLimited is a 429.
	KindRateLimited Kind = "rate_limited"
	// KindAuth is a 401, 402 or 403: the upstream rejected our credential
	// or account.
	KindAuth Kind = "auth"
	// KindNotFound is a 404: the upstream does not know the model (or the
	// path).
	KindNotFound Kind = "not_found"
	// KindContextLength means the request does not fit the deployment's
	// context window: OpenAI's code context_length_exceeded, Anthropic's
	// "prompt is too long", or a 413.
	KindContextLength Kind = "context_length"
	// KindContentFilter is an upstream safety rejection: OpenAI's codes
	// content_policy_violation and content_filter. (A refusal that
	// arrives as a successful response is not an error.)
	KindContentFilter Kind = "content_filter"
	// KindClientError is any other 4xx, such as 400 or 422: the request
	// itself was rejected.
	KindClientError Kind = "client_error"
	// KindUnsupported is a request the adapter itself rejects, before any
	// upstream call, because it cannot translate it to its provider's API
	// (a content part, a tool type or a parameter the API cannot express).
	// Another deployment may serve the request, so it falls back; if none
	// does, the client gets the adapter's 400. The gemini adapter also uses
	// it for an answer the model could not produce for this request
	// (finish reason MALFORMED_FUNCTION_CALL), with status 502: it falls
	// back the same way, without a retry or a breaker count. That answer
	// was billed, which Error.Billed says: the kind alone does not.
	KindUnsupported Kind = "unsupported"
	// KindCanceled means the caller's context was canceled, usually
	// because the client went away.
	KindCanceled Kind = "canceled"
)

// MayHaveBilled reports whether an upstream call that failed with kind k
// may still have been billed: the upstream may have generated before the
// failure (a transport failure, a timeout, a 5xx, or a cancellation). The
// refusals (4xx statuses and the adapter's own rejections) were not. An
// *Error can say more: use the package's MayHaveBilled and BilledUsage,
// which also honor Error.Billed. Callers that cap spending charge such a
// call its estimate, or its BilledUsage when known.
func (k Kind) MayHaveBilled() bool {
	switch k {
	case KindTransport, KindTimeout, KindServerError, KindCanceled:
		return true
	}
	return false
}

// Retryable reports whether a failure of kind k may be retried on the same
// deployment. A rate-limited failure is retryable only when its
// Retry-After fits the remaining deadline, which the caller checks. A
// timeout is retryable except the total timeout of a non-streaming call,
// which falls back without a retry; Retryable (the function) applies that
// exception.
func (k Kind) Retryable() bool {
	switch k {
	case KindTransport, KindTimeout, KindServerError, KindRateLimited:
		return true
	}
	return false
}

// FallsBack reports whether a failure of kind k moves the request on to
// the next deployment of its plan. Other failures are answered to the
// client at once: another provider would reject the request too, or
// (content filter) must never be asked to.
func (k Kind) FallsBack() bool {
	switch k {
	case KindTransport, KindTimeout, KindServerError, KindRateLimited,
		KindAuth, KindNotFound, KindContextLength, KindUnsupported:
		return true
	}
	return false
}

// CountsTowardBreaker reports whether a failure of kind k counts as a
// failure for the deployment's circuit breaker. A rate-limited failure
// starts a cooldown instead.
func (k Kind) CountsTowardBreaker() bool {
	switch k {
	case KindTransport, KindTimeout, KindServerError, KindAuth:
		return true
	}
	return false
}

// PassesThrough reports whether the upstream's status, and its error body
// when safe, are sent to the client when a failure of kind k is the
// request's answer.
func (k Kind) PassesThrough() bool {
	switch k {
	case KindRateLimited, KindNotFound, KindContextLength, KindContentFilter, KindClientError, KindUnsupported:
		return true
	}
	return false
}

// Retryable reports whether the failure err of an upstream call may be
// retried on the same deployment; stream tells whether the call was
// streaming. It is the Kind's Retryable, except that the total timeout of
// a non-streaming call is not retried: such a response arrives only after
// the whole generation, so a retry would repeat a long, billed generation.
// It still falls back and counts toward the breaker.
func Retryable(err error, stream bool) bool {
	var e *Error
	if !errors.As(err, &e) {
		return KindTransport.Retryable()
	}
	if e.Kind == KindTimeout && e.Timeout == TimeoutTotal && !stream {
		return false
	}
	return e.Kind.Retryable()
}

// The adapter timeouts, as named in Error.Timeout.
const (
	TimeoutFirstToken = "first_token"
	TimeoutIdle       = "idle"
	TimeoutTotal      = "total"
)

// OutcomeOK is the metrics outcome of a successful upstream call.
const OutcomeOK = "ok"

// Outcome returns the metrics outcome for the result of an upstream call:
// OutcomeOK for nil, the Kind of an *Error, and KindTransport otherwise.
func Outcome(err error) string {
	if err == nil {
		return OutcomeOK
	}
	var e *Error
	if errors.As(err, &e) {
		return string(e.Kind)
	}
	return string(KindTransport)
}

// Error is an upstream failure. Its fields never hold the provider
// credential.
type Error struct {
	Kind Kind
	// Status is the upstream HTTP status, or 0 if no response arrived.
	Status int
	// RetryAfter is the upstream's Retry-After, or 0 if it sent none.
	RetryAfter time.Duration
	// Timeout names the adapter timeout that a KindTimeout failure hit
	// (TimeoutFirstToken, TimeoutIdle or TimeoutTotal), or is "" for any
	// other failure, the request's own deadline included.
	Timeout string
	// Provider is the provider id.
	Provider string
	// UpstreamRequestID is the upstream's x-request-id, if a response
	// arrived.
	UpstreamRequestID string
	// Message describes the failure. It is safe to log and to show the
	// client: it never contains upstream bodies or credentials.
	Message string
	// Body is the upstream's error body, set only for the kinds that pass
	// through (see Kind.PassesThrough) and only when it is an OpenAI error
	// envelope without the provider key. It is never set for KindAuth,
	// whose body may echo parts of our credential.
	Body []byte
	// Event is, for a Responses stream that failed with the upstream's
	// own error event, that event's data, scrubbed like Body (no
	// provider key; canonical encoding), for relaying to the client in
	// place of the gateway's own error event. It is never logged.
	Event []byte
	// Err is the underlying cause, if any. It may contain URLs (never
	// credentials) and is meant for logs, not clients.
	Err error
	// Billed is set when the upstream answered, and billed, a call the
	// adapter failed anyway because the answer is not one: Gemini's
	// MALFORMED_FUNCTION_CALL, MALFORMED_RESPONSE or
	// MISSING_THOUGHT_SIGNATURE finish reasons on a 200. The kind then
	// says how the gateway routes the failure, not whether it cost money.
	Billed bool
	// BilledUsage is the normalized usage that answer reported, or nil if
	// it reported none. It is set only with Billed.
	BilledUsage *schema.Usage
	// TenantKey is set, by the gateway, on the failure of an attempt made
	// with a tenant's own API key (bring your own key, DESIGN §16.2): a
	// KindAuth failure then tells the tenant its key was refused, rather
	// than blaming the gateway's.
	TenantKey bool
	// Keyless is set with TenantKey when the attempt went to a tenant's
	// own endpoint that takes no key (auth none): the refusal is the
	// endpoint's access rules, not a key to replace.
	Keyless bool
}

// MayHaveBilled reports whether the failed upstream call err may have
// been billed: when it is an *Error that says the upstream billed it
// (Billed), or whose kind may have (Kind.MayHaveBilled); and for any other
// error, as for a transport failure.
func MayHaveBilled(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return KindTransport.MayHaveBilled()
	}
	return e.Billed || e.Kind.MayHaveBilled()
}

// BilledUsage returns the usage of the answer the upstream billed for the
// failed call err (see Error.BilledUsage), or nil.
func BilledUsage(err error) *schema.Usage {
	var e *Error
	if errors.As(err, &e) && e.Billed {
		return e.BilledUsage
	}
	return nil
}

// Error returns "provider <id>: <kind>: <message>".
func (e *Error) Error() string {
	return fmt.Sprintf("provider %s: %s: %s", e.Provider, e.Kind, e.Message)
}

// Unwrap returns the underlying cause.
func (e *Error) Unwrap() error { return e.Err }
