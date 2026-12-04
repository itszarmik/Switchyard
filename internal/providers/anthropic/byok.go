package anthropic

import (
	"context"
	"io"
	"net/http"
	"strings"

	"switchyard/internal/providers"
)

// Bring your own key (DESIGN §16.2): a request may carry a tenant's own
// API key (providers.Request.APIKey), which replaces the provider's
// configured one for that call only.

var _ providers.Verifier = (*Adapter)(nil)

// withKey returns the adapter to call with key: a itself when key is
// empty (no allocation), else a shallow copy that shares a's client and
// connection pool, sends key, and scrubs both key and the configured key
// from everything it reports (containsKey).
func (a *Adapter) withKey(key string) *Adapter {
	if key == "" || key == a.apiKey {
		return a
	}
	v := *a
	v.apiKey, v.operatorKey = key, a.apiKey
	return &v
}

// maxVerifyBody bounds what VerifyKey reads of the answer, which it
// discards.
const maxVerifyBody = 1 << 20

// VerifyKey implements providers.Verifier: GET the provider's model list
// with apiKey, the cheapest authenticated call of its API. The answer's
// body is discarded; a refusal is classified as any upstream error is, so
// a 401 or 403 is KindAuth.
func (a *Adapter) VerifyKey(ctx context.Context, apiKey string) error {
	a = a.withKey(apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(a.endpoint, "messages")+"models", nil)
	if err != nil {
		return &providers.Error{Kind: providers.KindTransport, Provider: a.id, Message: "could not build the upstream request", Err: err}
	}
	h := req.Header
	h.Set("Accept", "application/json")
	h.Set("User-Agent", a.userAgent)
	h.Set("Anthropic-Version", APIVersion)
	if apiKey != "" && a.authHeader != "" {
		h.Set(a.authHeader, a.authPrefix+apiKey)
	}
	providers.AddHeader(h, a.header)
	resp, err := a.client.Do(req)
	if err != nil {
		kind := providers.KindTransport
		if ctx.Err() != nil {
			kind = providers.KindTimeout
		}
		return &providers.Error{Kind: kind, Provider: a.id, Message: "the provider could not be reached"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return a.statusError(resp, a.requestID(resp.Header))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxVerifyBody))
	return nil
}
