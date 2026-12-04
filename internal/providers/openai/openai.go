// Package openai is the adapter for OpenAI and every OpenAI-compatible
// upstream (vLLM, Together, Groq, Gemini's OpenAI endpoint and others).
//
// The wire format is already the gateway's canonical one, so the adapter
// forwards the client's request body losslessly (see
// schema.ChatRequest.Encode) and returns upstream bodies and stream events
// byte for byte. The one change is to tool-call ids longer than OpenAI
// accepts, such as the gemini adapter's, which are shortened
// deterministically (toolids.go). Its job is the HTTP call itself: one pooled client per
// provider, the provider's timeouts, header hygiene, and turning every
// failure into a *providers.Error.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/schema"
	"switchyard/internal/tracing"
	"switchyard/internal/version"
)

// Limits on what the adapter reads from an upstream.
const (
	// maxResponseBytes caps a non-streaming chat or completions response
	// body.
	maxResponseBytes = 64 << 20
	// maxEmbeddingResponseBytes caps an embeddings response body. It is
	// larger because embeddings are big: 2,048 inputs at 3,072 dimensions
	// in float format are about 88 MB.
	maxEmbeddingResponseBytes = 256 << 20
	// maxErrorBodyBytes caps an error response body.
	maxErrorBodyBytes = 1 << 20
)

// Connection pool settings. Idle connections are cheap, and a pool smaller
// than the request concurrency makes every burst open new connections.
const (
	maxIdleConnsPerHost = 512
	idleConnTimeout     = 90 * time.Second
	tcpKeepAlive        = 30 * time.Second
)

// upstreamRequestIDHeader is the response header OpenAI-wire upstreams use
// for their own request id.
const upstreamRequestIDHeader = "X-Request-Id"

// maxRequestIDLen bounds the upstream request id that is returned to the
// client and logged.
const maxRequestIDLen = 128

// neverForwarded are request headers the adapter sets itself, or that
// describe the client's own connection or encoding. They are dropped even
// if forward_headers lists them (config validation already rejects the
// credential headers).
var neverForwarded = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
	"Host":                true,
	"Content-Length":      true,
	"Content-Type":        true,
	"Accept":              true,
	"Accept-Encoding":     true,
	"User-Agent":          true,
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Connection":    true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// Timeouts bound each upstream call. Zero disables a bound.
type timeouts struct {
	firstToken time.Duration
	idle       time.Duration
	total      time.Duration
}

// Adapter calls one OpenAI-wire provider. It is safe for concurrent use.
type Adapter struct {
	id          string
	endpoint    string // chat/completions
	completions string // completions
	responses   string // responses
	embeddings  string // embeddings
	apiKey      string
	// authHeader carries the key, after authPrefix; "" sends none
	// (providers.Options.Auth).
	authHeader, authPrefix string
	// header is added to every request (providers.Options.Header).
	header http.Header
	// operatorKey is the provider's configured key on a view made for a
	// tenant's key (withKey), or "".
	operatorKey string
	forward     []string
	timeouts    timeouts
	client      *http.Client
	dialer      *net.Dialer // bounds connection setup by the connect timeout
	userAgent   string
	// forwardCacheControl is the provider's forward_cache_control.
	forwardCacheControl bool
}

var (
	_ providers.Adapter   = (*Adapter)(nil)
	_ providers.Completer = (*Adapter)(nil)
	_ providers.Responder = (*Adapter)(nil)
	_ providers.Embedder  = (*Adapter)(nil)
)

// New returns the adapter for provider p, which must be validated config
// with type openai. It builds the provider's own HTTP client and transport:
// connect bounds dialing and the TLS handshake, idle connections are pooled
// and kept alive, and redirects are not followed. With o.PropagateTrace
// the transport sends the W3C traceparent of the call's span.
func New(p config.Provider, o providers.Options) (*Adapter, error) {
	endpoint, err := url.JoinPath(p.BaseURL, "chat/completions")
	completions, err2 := url.JoinPath(p.BaseURL, "completions")
	embeddings, err3 := url.JoinPath(p.BaseURL, "embeddings")
	responses, err4 := url.JoinPath(p.BaseURL, "responses")
	if err = errors.Join(err, err2, err3, err4); err != nil {
		// The URL is not echoed: config validation guarantees it has no
		// credentials, but it is still the operator's to print.
		return nil, fmt.Errorf("openai: provider %s: invalid base_url", p.ID)
	}
	connect := p.Timeouts.Connect.Std()
	dialer := &net.Dialer{Timeout: connect, KeepAlive: tcpKeepAlive}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   connect,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		ExpectContinueTimeout: time.Second,
	}

	var forward []string
	for _, h := range p.ForwardHeaders {
		name := textproto.CanonicalMIMEHeaderKey(h)
		if !neverForwarded[name] {
			forward = append(forward, name)
		}
	}

	authHeader, authPrefix := o.AuthHeader("Authorization", "Bearer ")
	return &Adapter{
		authHeader: authHeader, authPrefix: authPrefix, header: o.Header.Clone(),
		id:                  p.ID,
		endpoint:            endpoint,
		completions:         completions,
		responses:           responses,
		embeddings:          embeddings,
		apiKey:              p.APIKey.Value(),
		forward:             forward,
		forwardCacheControl: p.ForwardCacheControl,
		timeouts: timeouts{
			firstToken: p.Timeouts.FirstToken.Std(),
			idle:       p.Timeouts.Idle.Std(),
			total:      p.Timeouts.Total.Std(),
		},
		client: &http.Client{
			// tracing.Transport returns transport itself unless the trace
			// context is propagated. A tenant endpoint's transport is the
			// egress policy's (providers.Options.Egress).
			Transport:     tracing.Transport(o.Transport(transport, connect), o.PropagateTrace),
			CheckRedirect: o.RedirectPolicy(),
		},
		dialer:    dialer,
		userAgent: "switchyard/" + version.Get().Version,
	}, nil
}

// CloseIdleConnections closes the provider's idle pooled connections.
func (a *Adapter) CloseIdleConnections() { a.client.CloseIdleConnections() }

// Chat implements providers.Adapter. total bounds the whole call
// including the body; first_token does not apply (see post). Tool-call ids
// longer than OpenAI accepts are shortened (see withShortToolCallIDs), and
// cache_control markers removed unless the provider sets
// forward_cache_control (see withoutCacheControl).
func (a *Adapter) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	a = a.withKey(req.APIKey)
	return a.post(ctx, a.endpoint, a.outgoing(req.Chat).EncodeFor(req.UpstreamModel, !req.NoStreamUsage), req.Header, maxResponseBytes, chatUsage)
}

// ChatStream implements providers.Adapter. first_token bounds the wait for
// the first event, idle each gap between events, and total the whole call.
func (a *Adapter) ChatStream(ctx context.Context, req *providers.Request) (providers.Stream, error) {
	a = a.withKey(req.APIKey)
	return a.stream(ctx, a.endpoint, a.outgoing(req.Chat).EncodeFor(req.UpstreamModel, !req.NoStreamUsage), req.Header, false)
}

// Completion implements providers.Completer: POST {base_url}/completions,
// forwarded losslessly as Chat is.
func (a *Adapter) Completion(ctx context.Context, req *providers.CompletionRequest) (*providers.Response, error) {
	a = a.withKey(req.APIKey)
	return a.post(ctx, a.completions, req.Completion.Encode(req.UpstreamModel, !req.NoStreamUsage), req.Header, maxResponseBytes, chatUsage)
}

// CompletionStream implements providers.Completer.
func (a *Adapter) CompletionStream(ctx context.Context, req *providers.CompletionRequest) (providers.Stream, error) {
	a = a.withKey(req.APIKey)
	return a.stream(ctx, a.completions, req.Completion.Encode(req.UpstreamModel, !req.NoStreamUsage), req.Header, false)
}

// Responses implements providers.Responder: POST {base_url}/responses,
// forwarded losslessly with model replaced and store set to false (see
// schema.ResponsesRequest.Encode), and cache_control markers removed
// unless the provider sets forward_cache_control.
func (a *Adapter) Responses(ctx context.Context, req *providers.ResponsesRequest) (*providers.Response, error) {
	a = a.withKey(req.APIKey)
	return a.post(ctx, a.responses, a.outgoingResponses(req.Responses).Encode(req.UpstreamModel), req.Header, maxResponseBytes, schema.ResponseUsageOf)
}

// ResponsesStream implements providers.Responder. The timeouts apply as
// for ChatStream; every event counts as one.
func (a *Adapter) ResponsesStream(ctx context.Context, req *providers.ResponsesRequest) (providers.Stream, error) {
	a = a.withKey(req.APIKey)
	return a.stream(ctx, a.responses, a.outgoingResponses(req.Responses).Encode(req.UpstreamModel), req.Header, true)
}

// Embed implements providers.Embedder: POST {base_url}/embeddings,
// forwarded losslessly with the model replaced.
func (a *Adapter) Embed(ctx context.Context, req *providers.EmbedRequest) (*providers.Response, error) {
	a = a.withKey(req.APIKey)
	return a.post(ctx, a.embeddings, req.Embedding.Encode(req.UpstreamModel), req.Header, maxEmbeddingResponseBytes, chatUsage)
}

// chatUsage reads the usage of a chat, legacy completion or embeddings
// response body, or nil.
func chatUsage(data []byte) *schema.Usage {
	var parsed struct {
		Usage *schema.Usage `json:"usage"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return nil
	}
	return parsed.Usage
}

// post sends a non-streaming request to endpoint and reads a response body
// of at most limit bytes, whose usage usageOf reads. total bounds the
// whole call including the body; first_token does not apply, because the
// response headers arrive only after the whole generation.
func (a *Adapter) post(ctx context.Context, endpoint string, body []byte, header http.Header, limit int, usageOf func([]byte) *schema.Usage) (*providers.Response, error) {
	c := a.newCall(ctx, false)
	defer c.stop()

	resp, err := a.do(c, endpoint, body, header, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	ttft := time.Since(c.start)
	rid := a.requestID(resp.Header)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, a.statusError(resp, rid)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, c.classify(err, rid)
	}
	if len(data) > limit {
		return nil, &providers.Error{
			Kind: providers.KindServerError, Status: resp.StatusCode, Provider: a.id, UpstreamRequestID: rid,
			Message: fmt.Sprintf("upstream response exceeds %d bytes", limit),
		}
	}
	return &providers.Response{Status: resp.StatusCode, Body: data, UpstreamRequestID: rid, TTFT: ttft, Usage: usageOf(data)}, nil
}

// stream sends a streaming request to endpoint and returns once the first
// event has arrived. first_token bounds the wait for the first event, idle
// each gap between events, and total the whole call. named selects a
// Responses API stream of named events instead of a chat-shaped one.
func (a *Adapter) stream(ctx context.Context, endpoint string, body []byte, header http.Header, named bool) (providers.Stream, error) {
	c := a.newCall(ctx, true)
	resp, err := a.do(c, endpoint, body, header, true)
	if err != nil {
		c.stop()
		return nil, err
	}
	rid := a.requestID(resp.Header)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer c.stop()
		defer func() { _ = resp.Body.Close() }()
		return nil, a.statusError(resp, rid)
	}
	s := newStream(a, c, resp.Body, rid)
	s.named = named
	first, err := s.read()
	c.pause() // until the caller asks for the next chunk
	s.ttft = time.Since(c.start)
	switch {
	case errors.Is(err, io.EOF):
		// [DONE] before any chunk: an empty but well-formed stream.
		s.done = true
		_ = s.Close()
	case err != nil:
		_ = s.Close()
		return nil, err
	default:
		s.pending = first
	}
	return s, nil
}

// do sends body to endpoint and returns the response once its headers
// arrive.
func (a *Adapter) do(c *call, endpoint string, body []byte, header http.Header, stream bool) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(c.ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &providers.Error{Kind: providers.KindTransport, Provider: a.id, Message: "could not build the upstream request", Err: err}
	}
	h := httpReq.Header
	for _, name := range a.forward {
		for _, v := range header.Values(name) {
			h.Add(name, v)
		}
	}
	h.Set("Content-Type", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
	h.Set("User-Agent", a.userAgent)
	if a.apiKey != "" && a.authHeader != "" {
		h.Set(a.authHeader, a.authPrefix+a.apiKey)
	}
	providers.AddHeader(h, a.header)

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, c.classify(err, "")
	}
	return resp, nil
}

// statusError turns a non-2xx response into an error, classified by
// status and, for a 400, by the OpenAI error code:
//
//   - 401, 402 and 403 are our credential or account (KindAuth);
//   - 429 is KindRateLimited, with Retry-After;
//   - 404 is KindNotFound;
//   - code context_length_exceeded is KindContextLength, and codes
//     content_policy_violation and content_filter are KindContentFilter;
//   - any other 4xx is KindClientError;
//   - 5xx and anything else are KindServerError.
//
// Only the 4xx kinds other than KindAuth keep the upstream body, and only
// when it is an OpenAI error envelope without the provider key (see
// clientErrorBody): a 401 or 403 body may echo parts of our credential,
// and 5xx bodies are the upstream's internals.
func (a *Adapter) statusError(resp *http.Response, rid string) *providers.Error {
	e := &providers.Error{Status: resp.StatusCode, Provider: a.id, UpstreamRequestID: rid}
	code := resp.StatusCode
	switch {
	case code == http.StatusUnauthorized || code == http.StatusPaymentRequired || code == http.StatusForbidden:
		e.Kind = providers.KindAuth
		e.Message = fmt.Sprintf("upstream rejected the provider credential or account (HTTP %d)", code)
		return e
	case code == http.StatusTooManyRequests:
		e.Kind = providers.KindRateLimited
		e.Message = "upstream rate limit reached (HTTP 429)"
		e.RetryAfter = retryAfter(resp.Header, time.Now())
	case code == http.StatusNotFound:
		e.Kind = providers.KindNotFound
		e.Message = "upstream does not know the model (HTTP 404)"
	case code >= 400 && code <= 499:
		e.Kind = providers.KindClientError
		e.Message = fmt.Sprintf("upstream rejected the request (HTTP %d)", code)
	case code >= 500 && code <= 599:
		e.Kind = providers.KindServerError
		e.Message = fmt.Sprintf("upstream returned HTTP %d", code)
		return e
	default:
		e.Kind = providers.KindServerError
		e.Message = fmt.Sprintf("upstream returned unexpected HTTP %d", code)
		return e
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
	if err != nil || len(body) > maxErrorBodyBytes {
		return e
	}
	e.Body = a.clientErrorBody(body)
	if e.Kind == providers.KindClientError {
		switch errorCode(body) {
		case "context_length_exceeded":
			e.Kind = providers.KindContextLength
			e.Message = fmt.Sprintf("request exceeds the model's context window (HTTP %d)", code)
		case "content_policy_violation", "content_filter":
			e.Kind = providers.KindContentFilter
			e.Message = fmt.Sprintf("upstream content filter rejected the request (HTTP %d)", code)
		}
	}
	return e
}

// errorCode returns the code of an OpenAI error envelope, or "" if body is
// not one or its code is not a string.
func errorCode(body []byte) string {
	var env struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return ""
	}
	var c string
	if json.Unmarshal(env.Error.Code, &c) != nil {
		return ""
	}
	return c
}

// clientErrorBody returns the client-error body to forward, or nil when
// the gateway should send its generic envelope instead. The body must be a
// JSON object whose error member is an object, as in
// {"error":{"message":…}}, and no string in it, object keys included, may
// contain the provider key once decoded: a JSON escape such as \u002d
// hides the key from the raw bytes, but the client decodes it. What is
// forwarded is a canonical re-encoding, token by token in the upstream's
// order: strings are re-escaped (without escaping <, > and &) and numbers
// keep their literal text, so no escape the check did not see can reach
// the client.
func (a *Adapter) clientErrorBody(body []byte) []byte {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return nil
	}
	if e := bytes.TrimSpace(top["error"]); len(e) == 0 || e[0] != '{' {
		return nil
	}
	return a.scrubbed(body)
}

// scrubbed returns the JSON value body re-encoded canonically, as
// clientErrorBody describes, or nil when it is not one JSON value or a
// string in it holds the provider key.
func (a *Adapter) scrubbed(body []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Each open object or array counts the tokens written into it: in an
	// object, keys are the even ones and values the odd ones.
	var open []struct {
		object bool
		n      int
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return buf.Bytes()
		}
		if err != nil {
			return nil
		}
		if d, ok := tok.(json.Delim); ok && (d == '}' || d == ']') {
			buf.WriteRune(rune(d))
			open = open[:len(open)-1]
			continue
		}
		if n := len(open); n > 0 {
			f := &open[n-1]
			switch {
			case f.object && f.n%2 == 1:
				buf.WriteByte(':')
			case f.n > 0:
				buf.WriteByte(',')
			}
			f.n++
		} else if buf.Len() > 0 {
			return nil // a second top-level value
		}
		switch v := tok.(type) {
		case json.Delim:
			buf.WriteRune(rune(v))
			open = append(open, struct {
				object bool
				n      int
			}{object: v == '{'})
		case string:
			if a.containsKey([]byte(v)) || enc.Encode(v) != nil {
				return nil
			}
			buf.Truncate(buf.Len() - 1) // Encode's newline
		case json.Number:
			buf.WriteString(v.String())
		case bool:
			buf.WriteString(strconv.FormatBool(v))
		case nil:
			buf.WriteString("null")
		}
	}
}

// requestID returns the upstream's x-request-id, or "" unless it is 1–128
// bytes of printable ASCII without the provider key: it goes to the client
// in a header and into the logs.
func (a *Adapter) requestID(h http.Header) string {
	rid := h.Get(upstreamRequestIDHeader)
	if len(rid) > maxRequestIDLen || a.containsKey([]byte(rid)) {
		return ""
	}
	for i := 0; i < len(rid); i++ {
		if rid[i] < ' ' || rid[i] > '~' {
			return ""
		}
	}
	return rid
}

// containsKey reports whether b contains the provider's API key, or, for
// a request with a tenant's key (see withKey), either key.
func (a *Adapter) containsKey(b []byte) bool {
	return a.apiKey != "" && bytes.Contains(b, []byte(a.apiKey)) ||
		a.operatorKey != "" && bytes.Contains(b, []byte(a.operatorKey))
}

// retryAfter parses Retry-After (delay seconds or an HTTP date), falling
// back to OpenAI's retry-after-ms. It returns 0 if neither is usable.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 && secs < 1e9 {
			return time.Duration(secs * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil {
			if d := t.Sub(now); d > 0 {
				return d
			}
			return 0
		}
	}
	if v := strings.TrimSpace(h.Get("Retry-After-Ms")); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil && ms > 0 && ms < 1e12 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	return 0
}
