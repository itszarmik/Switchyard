package controlplane

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"switchyard/internal/config"
)

// Tenant endpoints (DESIGN §17.3): a database tenant's own provider
// endpoint, which serves catalog models for that tenant only, or
// tenant-only models. The gateway reaches it through the egress policy
// (internal/egress); its key, when it needs one, is a credential whose
// provider is EndpointProvider(id).

// Endpoint wires.
const (
	WireOpenAI    = "openai"
	WireAnthropic = "anthropic"
	WireGemini    = "gemini"
)

// Endpoint auth modes: how the endpoint's key is sent.
const (
	// AuthBearer sends "Authorization: Bearer <key>" (the openai wire's
	// own header).
	AuthBearer = "bearer"
	// AuthAPIKey sends "api-key: <key>" (Azure OpenAI).
	AuthAPIKey = "api-key"
	// AuthXAPIKey sends "x-api-key: <key>" (the anthropic wire's own).
	AuthXAPIKey = "x-api-key"
	// AuthXGoogAPIKey sends "x-goog-api-key: <key>" (the gemini wire's
	// own).
	AuthXGoogAPIKey = "x-goog-api-key" //nolint:gosec // G101: a header name, not a credential
	// AuthNone sends no key: a private server.
	AuthNone = "none"
)

// endpointProviderPrefix starts the provider of an endpoint's credential.
const endpointProviderPrefix = "endpoint:"

// EndpointProvider returns the provider of the credential of the tenant's
// endpoint id: "endpoint:<id>".
func EndpointProvider(id string) string { return endpointProviderPrefix + id }

// EndpointOf returns the endpoint id a credential provider names, and
// whether it names one ("endpoint:<id>").
func EndpointOf(provider string) (string, bool) {
	return strings.CutPrefix(provider, endpointProviderPrefix)
}

// TenantProviderPrefix starts a tenant endpoint's provider id in routing,
// "~<tenant>.<endpoint>": no config provider id can contain "~" or ".".
const TenantProviderPrefix = "~" // catalog.TenantProviderPrefix

// IsTenantProvider reports whether a routing provider id is a tenant
// endpoint's.
func IsTenantProvider(id string) bool { return strings.HasPrefix(id, TenantProviderPrefix) }

// Endpoint is a tenant's own provider endpoint.
type Endpoint struct {
	// ID follows the config's id rules; it is unique within its tenant,
	// deleted endpoints included.
	ID string
	// TenantID is the control-plane tenant that owns the endpoint.
	TenantID string
	// Wire is the endpoint's wire protocol: openai, anthropic or gemini.
	Wire string
	// BaseURL is the endpoint's base URL, as a provider's base_url.
	BaseURL string
	// Auth is how its key is sent (AuthBearer and the others).
	Auth string
	// Timeouts are the endpoint's own; a zero one is the operator's
	// default.
	Timeouts EndpointTimeouts
	// MaxConcurrency is the most in-flight requests per replica the
	// tenant asked for, 0 for none (the operator's default and cap
	// apply).
	MaxConcurrency int
	// Tags are added to its deployments' tags, for policies'
	// require_tags. Only the operator sets them.
	Tags []string
	// Models are the models the endpoint serves.
	Models []EndpointModel
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// DeletedAt is when the endpoint was deleted, or zero.
	DeletedAt time.Time
	// Version is the global version of the endpoint's last change.
	Version int64
	// KeyRemoved is set on what UpdateEndpoint returns when its write
	// deleted and shredded the endpoint's credential (see Rebinds). It is
	// not stored.
	KeyRemoved bool
}

// EndpointTimeouts are an endpoint's timeouts; zero is the default.
type EndpointTimeouts struct {
	Connect, FirstToken, Idle, Total time.Duration
}

// EndpointModel is one model an endpoint serves: a catalog model (Serves)
// for its tenant only, or a tenant-only model (Name).
type EndpointModel struct {
	// Serves is the catalog model the endpoint becomes an extra
	// deployment of, or "".
	Serves string
	// Name is a tenant-only model's name, or "". Exactly one of Serves
	// and Name is set.
	Name string
	// UpstreamModel is the model name sent to the endpoint.
	UpstreamModel string
	// Pricing is the tenant's prices, exact; an unset one is unknown.
	Pricing EndpointPricing
	// Capabilities, when set, narrow a served model's capabilities (they
	// must be among them), or are a tenant-only model's. Nil means the
	// served model's, or none.
	Capabilities []string
	// ContextWindow and MaxOutputTokens are a tenant-only model's, 0 for
	// unknown; a served model has its catalog model's.
	ContextWindow, MaxOutputTokens int64
}

// ModelName returns the name clients send for m: Serves or Name.
func (m *EndpointModel) ModelName() string {
	if m.Serves != "" {
		return m.Serves
	}
	return m.Name
}

// EndpointPricing is an endpoint model's prices in USD per million
// tokens.
type EndpointPricing struct {
	Input, Output, CachedInput, CacheWrite config.Price
}

// Deleted reports whether the endpoint was deleted.
func (e *Endpoint) Deleted() bool { return !e.DeletedAt.IsZero() }

// Key is the endpoint's directory and sync key, "<tenant>/<id>".
func (e *Endpoint) Key() string { return e.TenantID + "/" + e.ID }

// ProviderID is the endpoint's provider id in routing,
// "~<tenant>.<endpoint>".
func (e *Endpoint) ProviderID() string { return TenantProviderPrefix + e.TenantID + "." + e.ID }

// Rebinds reports whether replacing endpoint old with next moves where its
// key goes or how: any change of the base URL beyond spelling (another
// scheme, host, port, path or query: a path-routed gateway such as
// .../v1/{account}/{gateway}/openai is another destination; P17 review
// A22), of the wire or of the auth mode. Such a replace deletes and shreds
// the endpoint's credential in the same write (P17 review A5), so a stored
// key never follows an endpoint to a URL its owner did not store it for;
// the tenant stores the key again.
func Rebinds(old, next *Endpoint) bool {
	return old.Wire != next.Wire || old.Auth != next.Auth || normalURL(old.BaseURL) != normalURL(next.BaseURL)
}

// normalURL returns a base URL as compared by Rebinds: scheme and host
// lower-cased, the host's trailing dot and the scheme's default port made
// explicit, a trailing '/' of the path dropped; a URL that does not parse
// is compared as written.
func normalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(host, port) + strings.TrimSuffix(u.EscapedPath(), "/") + "?" + u.RawQuery
}

// UpstreamModelPathSafe reports whether an endpoint model's
// upstream_model may be used on wire: on the gemini wire, whose adapter
// puts it into the request's URL path, it may not contain ".." or a '/'
// other than a single leading "models/" (P17 review round 3), so that a
// tenant cannot reach another path of its endpoint's host; the other
// wires send it in the body, where anything goes.
func UpstreamModelPathSafe(wire, upstream string) bool {
	if wire != WireGemini {
		return true
	}
	name := strings.TrimPrefix(upstream, "models/")
	return !strings.Contains(name, "/") && !strings.Contains(upstream, "..")
}

// cloneEndpoint returns a copy of e that shares no slices with it.
func cloneEndpoint(e Endpoint) Endpoint {
	e.Tags = slices.Clone(e.Tags)
	e.Models = slices.Clone(e.Models)
	for i := range e.Models {
		e.Models[i].Capabilities = slices.Clone(e.Models[i].Capabilities)
	}
	return e
}

// endpointModelJSON is an endpoint model as stored and as the admin API
// spells it; prices are decimal strings, as in the config.
type endpointModelJSON struct {
	Serves          string            `json:"serves,omitempty"`
	Name            string            `json:"name,omitempty"`
	UpstreamModel   string            `json:"upstream_model"`
	Pricing         endpointPriceJSON `json:"pricing"`
	Capabilities    []string          `json:"capabilities,omitempty"`
	ContextWindow   int64             `json:"context_window,omitempty"`
	MaxOutputTokens int64             `json:"max_output_tokens,omitempty"`
}

// endpointPriceJSON is an endpoint model's prices: decimal strings, ""
// (left out) for unset.
type endpointPriceJSON struct {
	Input       string `json:"input,omitempty"`
	Output      string `json:"output,omitempty"`
	CachedInput string `json:"cached_input,omitempty"`
	CacheWrite  string `json:"cache_write,omitempty"`
}

// endpointModelsToJSON returns ms as stored and answered; never nil.
func endpointModelsToJSON(ms []EndpointModel) []endpointModelJSON {
	out := make([]endpointModelJSON, len(ms))
	for i, m := range ms {
		out[i] = endpointModelJSON{
			Serves: m.Serves, Name: m.Name, UpstreamModel: m.UpstreamModel,
			Pricing: endpointPriceJSON{
				Input: m.Pricing.Input.String(), Output: m.Pricing.Output.String(),
				CachedInput: m.Pricing.CachedInput.String(), CacheWrite: m.Pricing.CacheWrite.String(),
			},
			Capabilities: slices.Clone(m.Capabilities), ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens,
		}
	}
	return out
}

// endpointModelsFromJSON parses stored or requested models. A price that
// is not a decimal is an error naming its path.
func endpointModelsFromJSON(ms []endpointModelJSON) ([]EndpointModel, error) {
	out := make([]EndpointModel, len(ms))
	for i, m := range ms {
		out[i] = EndpointModel{
			Serves: m.Serves, Name: m.Name, UpstreamModel: m.UpstreamModel,
			Capabilities: slices.Clone(m.Capabilities), ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens,
		}
		for _, f := range []struct {
			name string
			text string
			dst  *config.Price
		}{
			{"input", m.Pricing.Input, &out[i].Pricing.Input},
			{"output", m.Pricing.Output, &out[i].Pricing.Output},
			{"cached_input", m.Pricing.CachedInput, &out[i].Pricing.CachedInput},
			{"cache_write", m.Pricing.CacheWrite, &out[i].Pricing.CacheWrite},
		} {
			if f.text == "" {
				continue
			}
			p, err := config.ParsePrice(f.text)
			if err != nil {
				return nil, &fieldError{path: fmt.Sprintf("models[%d].pricing.%s", i, f.name), msg: "must be a decimal number of USD per million tokens, such as \"0.15\""}
			}
			*f.dst = p
		}
	}
	return out, nil
}

// encodeEndpointModels returns the stored form of ms.
func encodeEndpointModels(ms []EndpointModel) ([]byte, error) {
	return json.Marshal(endpointModelsToJSON(ms))
}

// decodeEndpointModels parses stored models.
func decodeEndpointModels(b []byte) ([]EndpointModel, error) {
	var ms []endpointModelJSON
	if err := json.Unmarshal(b, &ms); err != nil {
		return nil, fmt.Errorf("controlplane: stored endpoint models: %w", err)
	}
	return endpointModelsFromJSON(ms)
}
