package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"switchyard/internal/config"
)

// KMS wraps and unwraps data keys with a key-encryption key it holds.
// Implementations are safe for concurrent use, and their errors never
// include a token, key material, a signed header or a response body.
type KMS interface {
	// Name is the backend: config.KMSLocal, KMSVault, KMSAWS or KMSGCP.
	Name() string
	// ActiveKeyID is the configured key-encryption key that wraps new
	// data keys, as the configuration names it (an AWS alias, a Vault
	// key name, a Cloud KMS key without its version).
	ActiveKeyID() string
	// Wrap wraps dek under the active key, bound to b where the backend
	// supports it, and returns the wrapped key with the id of the key
	// version that wrapped it, which Unwrap needs.
	Wrap(ctx context.Context, dek []byte, b Binding) (wrapped []byte, keyID string, err error)
	// Unwrap returns the data key that Wrap wrapped under keyID, bound to
	// b. The caller owns, and should clear, the result.
	Unwrap(ctx context.Context, wrapped []byte, keyID string, b Binding) ([]byte, error)
}

// ActiveKeyResolver is implemented by a KMS whose configured key may name
// different keys over time (an AWS alias): ResolveActiveKey returns the
// key id new data keys are wrapped under now, as Wrap reports it, so that
// a rewrap can tell the credentials already under it.
type ActiveKeyResolver interface {
	ResolveActiveKey(ctx context.Context) (string, error)
}

// ActiveKey returns the key id kms wraps new data keys under now: kms's
// ResolveActiveKey when it has one and it answers, else ActiveKeyID.
func ActiveKey(ctx context.Context, kms KMS) string {
	if r, ok := kms.(ActiveKeyResolver); ok {
		if id, err := r.ResolveActiveKey(ctx); err == nil && id != "" {
			return id
		}
	}
	return kms.ActiveKeyID()
}

// KMS operations, the op label of the metrics.
const (
	OpWrap   = "wrap"
	OpUnwrap = "unwrap"
	// OpToken is a call for an access token or temporary credentials:
	// STS web identity, the GCP metadata server or token endpoint.
	OpToken = "token"
)

// maxResponse bounds a KMS response body: every answer is a few hundred
// bytes.
const maxResponse = 64 << 10

// Error is a failed KMS call. It names the backend, the operation, the
// HTTP status (0 when none arrived) and a fixed reason, and never
// anything the KMS sent or anything secret.
type Error struct {
	Backend, Op string
	Status      int
	// Reason is a fixed description, or a provider error code that
	// matched a safe pattern (such as AWS's AccessDeniedException).
	Reason string
	// Timeout is set when the call ran out of time.
	Timeout bool
	err     error
}

func (e *Error) Error() string {
	msg := "secrets: " + e.Backend + " kms " + e.Op + ": " + e.Reason
	if e.Status != 0 {
		msg += " (HTTP " + strconv.Itoa(e.Status) + ")"
	}
	return msg
}

// Unwrap returns the context error of a call that was canceled or timed
// out, ErrUnknownKey for a key id the KMS may not use, and nil otherwise:
// transport errors can embed URLs, which stay out of the chain.
func (e *Error) Unwrap() error { return e.err }

// Options are a KMS's settings that do not come from the configuration.
type Options struct {
	// Metrics, if set, counts the KMS's calls.
	Metrics *Metrics
	// Client is the HTTP client of the KMS's calls; nil means a client of
	// its own that never follows a redirect. Tests pass a fake's.
	Client *http.Client
	// Now is the clock of token expiries and request signatures. Nil
	// means time.Now.
	Now func() time.Time
	// Getenv reads the environment (AWS credentials). Nil means
	// os.Getenv.
	Getenv func(string) string
	// ReadFile reads token and key files. Nil means os.ReadFile.
	ReadFile func(string) ([]byte, error)
	// OnSecret, when set, is told every KMS credential the backend reads
	// outside the configuration (a Vault token_file's token, AWS
	// credentials from the environment), each once, for the log scrubber.
	OnSecret func(string)
}

// New returns the KMS of cfg, or nil when cfg.Backend is empty. cfg has
// been validated.
func New(cfg config.KMS, o Options) (KMS, error) {
	o = o.withDefaults()
	h := &httpCaller{backend: cfg.Backend, client: o.Client, timeout: cfg.Timeout.Std(), metrics: o.Metrics}
	switch cfg.Backend {
	case "":
		return nil, nil
	case config.KMSLocal:
		return NewLocal(cfg.Local, o.Metrics)
	case config.KMSVault:
		return newVault(cfg.Vault, h, o), nil
	case config.KMSAWS:
		for _, k := range cfg.AWS.PreviousKeyIDs {
			if strings.HasPrefix(k, "alias/") || strings.Contains(k, ":alias/") {
				// Config validation refuses it too (P16 review A31).
				return nil, errors.New("secrets: aws previous_key_ids must list key ARNs or key ids, not aliases")
			}
		}
		return newAWS(cfg.AWS, h, o), nil
	case config.KMSGCP:
		return newGCP(cfg.GCP, h, o)
	}
	return nil, fmt.Errorf("secrets: unknown KMS backend %q", cfg.Backend)
}

// withDefaults fills o's nil fields.
func (o Options) withDefaults() Options {
	if o.Client == nil {
		o.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Getenv == nil {
		o.Getenv = osGetenv
	}
	if o.ReadFile == nil {
		o.ReadFile = osReadFile
	}
	if o.OnSecret == nil {
		o.OnSecret = func(string) {}
	}
	return o
}

// secretSeen tells OnSecret about each value once.
type secretSeen struct {
	mu   sync.Mutex
	seen map[string]bool
	on   func(string)
}

// tell passes v to OnSecret the first time it sees it.
func (s *secretSeen) tell(v string) {
	if v == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[v] {
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[v] = true
	s.on(v)
}

// httpCaller makes a backend's HTTP calls: with the per-call timeout, a
// bounded body, no redirect, and the metrics.
type httpCaller struct {
	backend string
	client  *http.Client
	timeout time.Duration
	metrics *Metrics
}

// call is one KMS request.
type call struct {
	op, method, url string
	body            []byte
	header          http.Header
	// sign, when set, signs the request once it is built (SigV4).
	sign func(*http.Request, []byte) error
}

// do sends c and hands the response body of a 2xx answer to decode,
// then clears it; a body decode refuses is an *Error ("could not decode
// the answer"), counted as one. Any other status is an *Error with the
// status, and reason classifies its body into a safe reason (nil keeps a
// generic one). Errors never carry the URL, a header or the body.
func (h *httpCaller) do(ctx context.Context, c call, reason func(status int, body []byte) string, decode func([]byte) bool) error {
	start := time.Now()
	body, err := h.send(ctx, c, reason)
	if err == nil {
		if decode != nil && !decode(body) {
			err = h.failed(c.op, "could not decode the answer")
		}
		clear(body)
	}
	h.metrics.request(h.backend, c.op, err, time.Since(start))
	return err
}

func (h *httpCaller) send(ctx context.Context, c call, reason func(status int, body []byte) string) ([]byte, error) {
	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, c.method, c.url, bytes.NewReader(c.body))
	if err != nil {
		return nil, &Error{Backend: h.backend, Op: c.op, Reason: "could not build the request"}
	}
	for k, vs := range c.header {
		req.Header[k] = vs
	}
	if c.sign != nil {
		if err := c.sign(req, c.body); err != nil {
			return nil, err
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		e := &Error{Backend: h.backend, Op: c.op, Reason: "the request failed"}
		if ctxErr := ctx.Err(); ctxErr != nil {
			e.err, e.Timeout = ctxErr, errors.Is(ctxErr, context.DeadlineExceeded)
			e.Reason = "the request timed out"
			if !e.Timeout {
				e.Reason = "the request was canceled"
			}
		}
		return nil, e
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	switch {
	case err != nil:
		return nil, &Error{Backend: h.backend, Op: c.op, Status: resp.StatusCode, Reason: "could not read the response"}
	case len(data) > maxResponse:
		return nil, &Error{Backend: h.backend, Op: c.op, Status: resp.StatusCode, Reason: "the response is too large"}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		r := ""
		if reason != nil {
			r = reason(resp.StatusCode, data)
		}
		if r == "" {
			r = statusReason(resp.StatusCode)
		}
		clear(data)
		return nil, &Error{Backend: h.backend, Op: c.op, Status: resp.StatusCode, Reason: r}
	}
	return data, nil
}

// statusReason is the generic reason of a failed status.
func statusReason(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "the KMS refused the gateway's credentials or permissions"
	case status == http.StatusNotFound:
		return "the key or endpoint does not exist"
	case status == http.StatusBadRequest:
		return "the KMS refused the request"
	case status == http.StatusTooManyRequests:
		return "the KMS is throttling"
	case status >= 500:
		return "the KMS failed"
	}
	return "unexpected answer"
}

// failed is an *Error for a response that could not be used.
func (h *httpCaller) failed(op, reason string) *Error {
	return &Error{Backend: h.backend, Op: op, Reason: reason}
}

// safeCode returns code when it is a short identifier (letters, digits,
// '.', '_', '-', ':' and '#'), such as an AWS error type, and "" otherwise,
// so that nothing an error body echoes reaches a message.
func safeCode(code string) string {
	if code == "" || len(code) > 80 {
		return ""
	}
	for i := range len(code) {
		c := code[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-', c == ':', c == '#':
		default:
			return ""
		}
	}
	return code
}
