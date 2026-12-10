package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/egress"
	"switchyard/internal/health"
	"switchyard/internal/providers"
	"switchyard/internal/providers/anthropic"
	"switchyard/internal/providers/gemini"
	"switchyard/internal/providers/openai"
	"switchyard/internal/router"
	"switchyard/internal/schema"
)

// Tenant endpoints (DESIGN §17.3). A database tenant's own endpoint (its
// Azure OpenAI resource, a self-hosted vLLM server) is, for that tenant's
// requests only, one more provider: provider id "~<tenant>.<endpoint>",
// with a deployment "<model>@~<tenant>.<endpoint>" per model it serves.
// Those deployments live in the tenant's overlay, never in the catalog,
// so other tenants, the operator's shadow sampling, the judge, the
// semantic cache's embedder and the savings baselines never see them.
//
// Each endpoint's adapter (with the egress policy's guarded transport and
// the endpoint's auth mode) and health handles are built once per
// version of its row and kept in the endpoint layer, which survives
// reloads; the overlay, which ties them to a snapshot's catalog and
// router, is built once per tenant, snapshot and change of its
// endpoints, never per request. A tenant without endpoints pays one map
// lookup per request (Directory.Endpoints) and nothing else.

// Labels that stand for every tenant endpoint in metrics, which never
// carry tenant-chosen strings.
const (
	labelTenantEndpoint = config.LabelTenantEndpoint
	labelTenantModel    = config.LabelTenantModel
	// labelTenantCredential is the provider label a saturated
	// credential's concurrency handle reports.
	labelTenantCredential = config.LabelTenantCredential
)

// Reasons a tenant endpoint's deployment is ineligible.
const (
	reasonCredentialSaturated = "credential_saturated" //nolint:gosec // G101: a reason, not a credential
	reasonEndpointRefused     = "endpoint_refused_by_egress_policy"
)

// endpointLayer is the replica's tenant endpoints: their adapters and
// health handles by provider id, and each tenant's overlay. It survives
// reloads. It is safe for concurrent use.
type endpointLayer struct {
	enabled bool
	cfg     config.TenantEndpoints
	egress  *egress.Policy
	tracker *health.Tracker
	log     *slog.Logger
	// newAdapter, when set, replaces the adapter of every endpoint: tests
	// set it to a fake.
	newAdapter func(ep *controlplane.Endpoint) providers.Adapter

	// hop is the value of HeaderHop this gateway adds to its requests to
	// tenant endpoints (loop protection), or "".
	hop string
	// current returns the snapshot in force: an overlay built on another
	// one serves its request but is not cached (P17 review B24). Nil
	// caches every overlay.
	current func() *snapshot

	mu      sync.RWMutex
	eps     map[string]*endpointEntry // by provider id
	tenants map[string]*tenantOverlay // by tenant
	// provs are the endpoints' concurrency handles, by provider id: one
	// per endpoint across its versions, so that replacing an endpoint
	// never resets the attempts it counts (P17 review B1). Dropped when
	// the endpoint is deleted.
	provs map[string]*health.Provider
}

// endpointEntry is one version of a tenant endpoint: what the gateway
// built from its row, kept until the row changes or goes.
type endpointEntry struct {
	ep       *controlplane.Endpoint
	provider string
	// adapter calls the endpoint, or is nil when it cannot (reason says
	// why: the egress policy refuses its URL, or it is malformed).
	adapter providers.Adapter
	reason  string
	// prov is the endpoint's concurrency handle, its limit the endpoint's
	// effective max_concurrency; deps its deployments' health, by model
	// name. All are detached from the tracker: dropping the entry forgets
	// them.
	prov *health.Provider
	deps map[string]*health.Deployment
}

// tenantOverlay is a tenant's endpoints joined to one snapshot: their
// deployments, by the names the tenant sends, and the router's overlay.
// It is immutable.
type tenantOverlay struct {
	snap *snapshot
	// rows are the directory's endpoints it was built from, to tell
	// whether it is current.
	rows []*controlplane.Endpoint
	// entries are the endpoint entries, by provider id.
	entries map[string]*endpointEntry
	// byID holds every deployment by id; serves the deployments that
	// serve a catalog model, by its id; models the tenant-only models, by
	// name.
	byID   map[string]*catalog.Deployment
	serves map[string][]*catalog.Deployment
	models map[string]*catalog.Model
	// handles are each deployment's health handles, by id.
	handles map[string]depHandles
	router  *router.Overlay
}

// depHandles are a tenant deployment's health and concurrency handles.
type depHandles struct {
	health *health.Deployment
	prov   *health.Provider
}

// newEndpointLayer returns the endpoint layer of cfg. hop is the value of
// HeaderHop its adapters send.
func newEndpointLayer(cfg config.TenantEndpoints, pol *egress.Policy, tracker *health.Tracker, hop string, log *slog.Logger) *endpointLayer {
	return &endpointLayer{
		enabled: cfg.Enabled && pol != nil, cfg: cfg, egress: pol, tracker: tracker, hop: hop, log: log,
		eps: map[string]*endpointEntry{}, tenants: map[string]*tenantOverlay{}, provs: map[string]*health.Provider{},
	}
}

// overlay returns tenant's overlay on g, building it when its endpoints
// or the snapshot changed, or nil when the tenant has no endpoints (or
// they are off).
func (g *snapshot) overlay(tenant string) *tenantOverlay {
	ov, _ := g.overlayIn(g.directory(), tenant)
	return ov
}

// overlayIn is overlay for the directory dir, which the request loaded,
// also returning the directory the overlay's
// endpoints come from (the directory in force when there is none), so
// that a request takes its endpoints and their credentials from one
// directory load.
func (g *snapshot) overlayIn(dir *controlplane.Directory, tenant string) (*tenantOverlay, *controlplane.Directory) {
	l := g.endpoints
	if l == nil || !l.enabled {
		return nil, dir
	}
	rows := dir.Endpoints(tenant)
	if len(rows) == 0 {
		return nil, dir
	}
	l.mu.RLock()
	t := l.tenants[tenant]
	l.mu.RUnlock()
	if t != nil && t.snap == g && sameRows(t.rows, rows) {
		return t, dir
	}
	return l.build(g, tenant)
}

// sameRows reports whether a and b are the same endpoints at the same
// versions.
func sameRows(a, b []*controlplane.Endpoint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] && (a[i].ID != b[i].ID || a[i].Version != b[i].Version) {
			return false
		}
	}
	return true
}

// build (re)builds tenant's entries and its overlay on g. It reads the
// tenant's endpoints from the directory again under l.mu, which prune
// holds too, so a request that read them before a delete and its prune
// never brings a deleted endpoint back (P17 review B5); and an entry is
// never replaced by one of a lower version.
func (l *endpointLayer) build(g *snapshot, tenant string) (*tenantOverlay, *controlplane.Directory) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dir := g.directory()
	rows := dir.Endpoints(tenant)
	if len(rows) == 0 {
		return nil, dir
	}
	if t := l.tenants[tenant]; t != nil && t.snap == g && sameRows(t.rows, rows) {
		return t, dir // another request built it meanwhile
	}
	keep := make(map[string]bool, len(rows))
	entries := make(map[string]*endpointEntry, len(rows))
	for _, ep := range rows {
		id := ep.ProviderID()
		keep[id] = true
		e := l.eps[id]
		if e == nil || e.ep.Version < ep.Version {
			if e != nil {
				e.close()
			}
			e = l.newEntry(ep)
			l.eps[id] = e
		}
		entries[id] = e
	}
	for id, e := range l.eps {
		if e.ep.TenantID == tenant && !keep[id] {
			e.close()
			delete(l.eps, id)
			delete(l.provs, id)
		}
	}
	t := l.newOverlay(g, rows, entries)
	if l.current == nil || l.current() == g {
		l.tenants[tenant] = t
	}
	return t, dir
}

// dropStale forgets the overlays built on another snapshot than cur, so
// that an idle tenant's overlay does not keep a replaced snapshot alive
// (P17 review B6). Commit calls it.
func (l *endpointLayer) dropStale(cur *snapshot) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for tenant, t := range l.tenants {
		if t.snap != cur {
			delete(l.tenants, tenant)
		}
	}
}

// prune forgets the entries of endpoints that dir no longer holds at
// their version, closing their idle connections, and the overlays of
// tenants whose endpoints changed. The app calls it after each directory
// change, so that a deleted endpoint's health state and connections go at
// once, not when its tenant's next request comes.
func (l *endpointLayer) prune(dir *controlplane.Directory) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, e := range l.eps {
		rows := dir.Endpoints(e.ep.TenantID)
		if !hasRow(rows, e.ep) {
			e.close()
			delete(l.eps, id)
		}
	}
	for id := range l.provs {
		tenant, ep, _ := strings.Cut(strings.TrimPrefix(id, catalog.TenantProviderPrefix), ".")
		if !slices.ContainsFunc(dir.Endpoints(tenant), func(r *controlplane.Endpoint) bool { return r.ID == ep }) {
			delete(l.provs, id) // deleted: attempts in flight keep their handle
		}
	}
	for tenant, t := range l.tenants {
		if !sameRows(t.rows, dir.Endpoints(tenant)) {
			delete(l.tenants, tenant)
		}
	}
}

// hasRow reports whether rows holds ep at its version.
func hasRow(rows []*controlplane.Endpoint, ep *controlplane.Endpoint) bool {
	for _, r := range rows {
		if r.ID == ep.ID {
			return r.Version == ep.Version
		}
	}
	return false
}

// close closes the entry's idle connections.
func (e *endpointEntry) close() {
	if c, ok := e.adapter.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// adapter returns the adapter of the tenant endpoint provider, or one
// that fails every call when it is gone (deleted while a request that
// planned it was in flight) or unusable.
func (l *endpointLayer) adapter(provider string) providers.Adapter {
	if l == nil {
		return goneAdapter{}
	}
	l.mu.RLock()
	e := l.eps[provider]
	l.mu.RUnlock()
	if e == nil || e.adapter == nil {
		return goneAdapter{}
	}
	return e.adapter
}

// newEntry builds the entry of ep, with l.mu held: its adapter, unless
// the egress policy refuses its URL, its health handles (fresh for each
// version) and its concurrency handle (the endpoint's, across versions,
// with the version's limit).
func (l *endpointLayer) newEntry(ep *controlplane.Endpoint) *endpointEntry {
	limit := l.cfg.MaxConcurrency.Effective(ep.MaxConcurrency)
	id := ep.ProviderID()
	prov := l.provs[id]
	if prov == nil {
		prov = l.tracker.DetachedProvider(labelTenantEndpoint, limit)
		l.provs[id] = prov
	} else {
		prov.SetMax(limit)
	}
	e := &endpointEntry{ep: ep, provider: id, prov: prov, deps: make(map[string]*health.Deployment, len(ep.Models))}
	for i := range ep.Models {
		name := ep.Models[i].ModelName()
		if e.deps[name] == nil {
			e.deps[name] = l.tracker.Detached(labelTenantEndpoint, labelTenantEndpoint, health.LatencyHint{})
		}
	}
	// The URL passed this check when it was stored; the policy may have
	// been tightened since.
	if d := l.egress.CheckURL(ep.BaseURL); d != nil {
		e.reason = reasonEndpointRefused
		l.log.Warn("the egress policy refuses a tenant endpoint's URL; its deployments are ineligible",
			"tenant", ep.TenantID, "endpoint", ep.ID, "reason", string(d.Reason))
		return e
	}
	if l.newAdapter != nil {
		e.adapter = l.newAdapter(ep)
		return e
	}
	var err error
	e.adapter, err = l.adapterFor(ep, limit)
	if err != nil {
		e.adapter, e.reason = nil, reasonEndpointRefused
		l.log.Warn("a tenant endpoint cannot be used; its deployments are ineligible",
			"tenant", ep.TenantID, "endpoint", ep.ID, "error", err)
	}
	return e
}

// adapterFor builds ep's adapter: the egress policy's guarded transport,
// with at most limit connections (0: no limit) and the operator's
// response cap; its auth mode; the gateway's hop header, after the hops
// the client's request already carries (loop protection); and no trace
// context, which a tenant's server has no business with (P17 review C7).
func (l *endpointLayer) adapterFor(ep *controlplane.Endpoint, limit int) (providers.Adapter, error) {
	p := config.Provider{ID: ep.ProviderID(), Type: ep.Wire, BaseURL: ep.BaseURL, Timeouts: l.timeouts(ep.Timeouts)}
	o := providers.Options{Egress: l.egress, Auth: ep.Auth, EgressOptions: egress.TransportOptions{
		MaxConnsPerHost: limit, MaxResponseBytes: int64(l.cfg.MaxResponseBytes),
		LogAttrs: []slog.Attr{slog.String("tenant", ep.TenantID), slog.String("endpoint", ep.ID)},
	}}
	if l.hop != "" {
		p.ForwardHeaders = []string{HeaderHop}
		o.Header = http.Header{HeaderHop: {l.hop}}
	}
	switch ep.Wire {
	case controlplane.WireOpenAI:
		return openai.New(p, o)
	case controlplane.WireAnthropic:
		return anthropic.New(p, o)
	case controlplane.WireGemini:
		return gemini.New(p, o)
	}
	return nil, errUnknownWire
}

// errUnknownWire is an endpoint whose wire is not one of the adapters'.
var errUnknownWire = &providers.Error{Kind: providers.KindUnsupported, Message: "unknown wire"}

// timeouts returns an endpoint's timeouts: its own, at most the
// operator's, which are also the defaults.
func (l *endpointLayer) timeouts(t controlplane.EndpointTimeouts) config.ProviderTimeouts {
	pick := func(v time.Duration, op config.Duration) config.Duration {
		if v <= 0 || v > op.Std() {
			return op
		}
		return config.Duration(v)
	}
	m := l.cfg.Timeouts
	return config.ProviderTimeouts{
		Connect: pick(t.Connect, m.Connect), FirstToken: pick(t.FirstToken, m.FirstToken),
		Idle: pick(t.Idle, m.Idle), Total: pick(t.Total, m.Total),
	}
}

// newOverlay builds the overlay of a tenant's entries on g: a deployment
// per endpoint model, in endpoint order. A model that serves a catalog
// model copies its catalog model (capabilities, context, quality),
// with the capabilities narrowed to the endpoint's list; a tenant-only
// model whose name the catalog now resolves (a model or alias added
// since it was stored) is left out, as is one whose served model is gone.
func (l *endpointLayer) newOverlay(g *snapshot, rows []*controlplane.Endpoint, entries map[string]*endpointEntry) *tenantOverlay {
	t := &tenantOverlay{
		snap: g, rows: rows, entries: entries,
		byID: map[string]*catalog.Deployment{}, serves: map[string][]*catalog.Deployment{},
		models: map[string]*catalog.Model{}, handles: map[string]depHandles{},
	}
	var routed, named []*catalog.Deployment
	for _, ep := range rows {
		e := entries[ep.ProviderID()]
		for i := range ep.Models {
			m := &ep.Models[i]
			if !controlplane.UpstreamModelPathSafe(ep.Wire, m.UpstreamModel) {
				continue // stored before the check: never sent
			}
			d := &catalog.Deployment{
				Provider: e.provider, ProviderType: ep.Wire, UpstreamModel: m.UpstreamModel,
				Tags: slices.Clone(ep.Tags), ProviderMaxConcurrency: e.prov.Max(),
			}
			prices := config.Pricing{Input: m.Pricing.Input, Output: m.Pricing.Output, CachedInput: m.Pricing.CachedInput, CacheWrite: m.Pricing.CacheWrite}
			d.Prices = prices
			if m.Serves != "" {
				res, err := g.catalog.Resolve(m.Serves)
				if err != nil || res.Pinned || res.Alias != "" || res.Model.Type != config.ModelTypeChat {
					continue
				}
				d.Model = res.Model
				d.Capabilities = narrow(res.Model.Capabilities, m.Capabilities)
			} else {
				// The tenant's own model keeps its name for the tenant even
				// when the operator later gives it to a catalog model or
				// alias (the admin API shows the conflict; P17 review C2):
				// its traffic never moves to the operator's providers
				// unannounced. A virtual name, or one with a '/' (stored
				// before names were refused one), is left out.
				if catalog.IsVirtual(m.Name) || strings.Contains(m.Name, "/") {
					continue
				}
				tm := t.models[m.Name]
				if tm == nil {
					tm = &catalog.Model{
						ID: m.Name, Type: config.ModelTypeChat, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens,
						Capabilities: capabilities(m.Capabilities), TokenRatio: 1,
					}
					t.models[m.Name] = tm
				}
				d.Model = tm
				d.Capabilities = tm.Capabilities
				if m.Capabilities != nil {
					d.Capabilities = capabilities(m.Capabilities)
				}
			}
			d.ID = d.Model.ID + "@" + e.provider
			if t.byID[d.ID] != nil {
				continue
			}
			d.Pricing = catalog.Pricing{
				Input: prices.Input.Float64(), Output: prices.Output.Float64(),
				CachedInput: prices.CachedInput.Float64(), CacheWrite: prices.CacheWrite.Float64(),
				Known: config.PricingKnown(config.ModelTypeChat, prices),
			}
			t.byID[d.ID] = d
			t.handles[d.ID] = depHandles{health: e.deps[m.ModelName()], prov: e.prov}
			if m.Serves != "" {
				t.serves[d.Model.ID] = append(t.serves[d.Model.ID], d)
				routed = append(routed, d)
			} else {
				d.Model.Deployments = append(d.Model.Deployments, d)
				named = append(named, d)
			}
		}
	}
	var handles func(*catalog.Deployment) (*health.Deployment, *health.Provider)
	if !g.offline {
		handles = func(d *catalog.Deployment) (*health.Deployment, *health.Provider) {
			h := t.handles[d.ID]
			return h.health, h.prov
		}
	}
	t.router = g.router.NewOverlay(routed, named, handles)
	return t
}

// narrow returns the capabilities of model that the endpoint's list
// keeps: all of them when the list is nil.
func narrow(model schema.CapabilitySet, list []string) schema.CapabilitySet {
	if list == nil {
		return model
	}
	out := make(schema.CapabilitySet, len(list))
	for _, c := range list {
		if model.Has(schema.Capability(c)) {
			out[schema.Capability(c)] = struct{}{}
		}
	}
	return out
}

// capabilities returns list as a set.
func capabilities(list []string) schema.CapabilitySet {
	out := make(schema.CapabilitySet, len(list))
	for _, c := range list {
		out[schema.Capability(c)] = struct{}{}
	}
	return out
}

// resolve resolves a model field for the overlay's tenant: a tenant-only
// model or one of its deployments ("<model>@~<tenant>.<endpoint>")
// first, then the catalog, whose concrete models gain the endpoints'
// deployments that serve them. ok is false when the overlay does not
// know the name and the catalog decides alone.
func (t *tenantOverlay) resolve(name string) (catalog.Resolution, bool) {
	if t == nil {
		return catalog.Resolution{}, false
	}
	if m := t.models[name]; m != nil {
		return catalog.Resolution{Model: m, Candidates: slices.Clone(m.Deployments)}, true
	}
	if d := t.byID[name]; d != nil {
		return catalog.Resolution{Model: d.Model, Candidates: []*catalog.Deployment{d}, Pinned: true}, true
	}
	return catalog.Resolution{}, false
}

// extend adds to res, a catalog resolution of a model (not a pinned
// deployment), the tenant's deployments that serve it.
func (t *tenantOverlay) extend(res catalog.Resolution) catalog.Resolution {
	if t == nil || res.Pinned || res.Model == nil {
		return res
	}
	if extra := t.serves[res.Model.ID]; len(extra) > 0 {
		res.Candidates = append(res.Candidates, extra...)
	}
	return res
}

// tenantOnly reports whether res is a tenant-only model's.
func (t *tenantOverlay) tenantOnly(res catalog.Resolution) bool {
	return t != nil && res.Model != nil && t.models[res.Model.ID] == res.Model
}

// routerOverlay returns the router's overlay, or nil.
func (t *tenantOverlay) routerOverlay() *router.Overlay {
	if t == nil {
		return nil
	}
	return t.router
}

// deployment returns the tenant deployment id, or nil.
func (t *tenantOverlay) deployment(id string) *catalog.Deployment {
	if t == nil {
		return nil
	}
	return t.byID[id]
}

// adapterOf returns the adapter of provider: a configured provider's, or
// a tenant endpoint's (one that fails every call when the endpoint is
// gone).
func (g *snapshot) adapterOf(provider string) providers.Adapter {
	if !strings.HasPrefix(provider, catalog.TenantProviderPrefix) {
		return g.adapters[provider]
	}
	return g.endpoints.adapter(provider)
}

// entryAdapter returns the adapter of plan entry e: the snapshot's for a
// catalog deployment, the planned endpoint version's for a tenant's.
func (g *snapshot) entryAdapter(e *planEntry) providers.Adapter {
	if e.adapter != nil {
		return e.adapter
	}
	return g.adapterOf(e.d.Provider)
}

// endpointAdapter returns the adapter of tenant deployment d in the
// request's overlay, or nil for a catalog deployment (or one the overlay
// cannot use, whose adapter fails every call).
func (b *byokState) endpointAdapter(d *catalog.Deployment) providers.Adapter {
	if !d.TenantOwned() {
		return nil
	}
	if ov := b.overlay(); ov != nil {
		if e := ov.entries[d.Provider]; e != nil && e.adapter != nil {
			return e.adapter
		}
	}
	return goneAdapter{}
}

// handlesOf returns d's health and concurrency handles: the tracker's for
// a catalog deployment, the overlay's for a tenant's.
func (g *snapshot) handlesOf(b *byokState, d *catalog.Deployment) (*health.Deployment, *health.Provider) {
	if !d.TenantOwned() {
		return g.deps[d.ID], g.provs[d.Provider]
	}
	if b != nil && b.ov != nil {
		if h, ok := b.ov.handles[d.ID]; ok {
			return h.health, h.prov
		}
	}
	// Unreachable: a tenant deployment comes from its request's overlay.
	// Handles that refuse every attempt keep the executor from
	// dereferencing nil without lifting any limit (P17 review C9).
	refuse := g.health.DetachedProvider(labelTenantEndpoint, 1)
	refuse.Acquire()
	return g.health.Detached(labelTenantEndpoint, labelTenantEndpoint, health.LatencyHint{}), refuse
}

// goneAdapter answers for a tenant endpoint that was deleted or cannot be
// used: every call fails as an unreachable host would.
type goneAdapter struct{}

func (goneAdapter) Chat(context.Context, *providers.Request) (*providers.Response, error) {
	return nil, errEndpointGone
}

func (goneAdapter) ChatStream(context.Context, *providers.Request) (providers.Stream, error) {
	return nil, errEndpointGone
}

// errEndpointGone is a call to a tenant endpoint that is gone.
var errEndpointGone = &providers.Error{Kind: providers.KindTransport, Message: "the tenant endpoint is not available"}

// HeaderHop is the request header that carries the gateways a request to
// a tenant endpoint went through (loop protection, P17 review C1): each
// gateway adds its hop id, a hash of its control plane's installation
// id, and refuses a request that already carries its own (508
// loop_detected), or more than maxHops.
const HeaderHop = "X-Switchyard-Hop"

// maxHops is the most gateways a request may have gone through.
const maxHops = 8

// HopID is the hop id of a gateway whose control plane's installation id
// is installation: the first 16 bytes of its SHA-256, in hex, so that a
// tenant endpoint never learns the installation id itself.
func HopID(installation string) string {
	if installation == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("switchyard-hop\x00" + installation))
	return hex.EncodeToString(sum[:16])
}

// PruneEndpoints forgets the tenant endpoints dir no longer holds (or
// holds at a newer version): their health state and pooled connections.
// The app calls it after each change of the directory.
func (g *Gateway) PruneEndpoints(dir *controlplane.Directory) { g.endpoints.prune(dir) }

// endpointCount returns how many endpoint entries the replica holds, for
// tests.
func (l *endpointLayer) endpointCount() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.eps)
}

// providerIDs returns the providers of the entries, sorted, for tests.
func (l *endpointLayer) providerIDs() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Sorted(maps.Keys(l.eps))
}

// goneCompleter and goneResponder are goneAdapter for the native legacy
// completions and Responses calls.
type (
	goneCompleter struct{}
	goneResponder struct{}
)

func (goneCompleter) Completion(context.Context, *providers.CompletionRequest) (*providers.Response, error) {
	return nil, errEndpointGone
}

func (goneCompleter) CompletionStream(context.Context, *providers.CompletionRequest) (providers.Stream, error) {
	return nil, errEndpointGone
}

func (goneResponder) Responses(context.Context, *providers.ResponsesRequest) (*providers.Response, error) {
	return nil, errEndpointGone
}

func (goneResponder) ResponsesStream(context.Context, *providers.ResponsesRequest) (providers.Stream, error) {
	return nil, errEndpointGone
}

// Egress returns the egress policy of tenant endpoints, or nil when they
// are off (control_plane.endpoints.enabled).
func (g *Gateway) Egress() *egress.Policy {
	if g.endpoints == nil || !g.endpoints.enabled {
		return nil
	}
	return g.endpoints.egress
}

// VerifyEndpoint calls ep's model list once, through the egress policy and
// with ep's auth mode, sending apiKey ("" for none), for the admin API's
// ?verify=true. It builds a throwaway adapter, whose connections are
// closed when it returns, and touches nothing of the live endpoints.
func (g *Gateway) VerifyEndpoint(ctx context.Context, ep *controlplane.Endpoint, apiKey string) error {
	l := g.endpoints
	if l == nil || !l.enabled {
		return &providers.Error{Kind: providers.KindUnsupported, Message: "tenant endpoints are disabled"}
	}
	// A throwaway adapter: its own guarded transport and limits, and none
	// of the layer's state (entries, concurrency or health handles), which
	// a verification of a body that may never be stored must not touch,
	// and which it would otherwise race with builds and prunes (P17
	// review B20). Only immutable layer settings are read.
	unreachable := &providers.Error{Kind: providers.KindTransport, Message: "the endpoint cannot be reached"}
	if d := l.egress.CheckURL(ep.BaseURL); d != nil {
		return unreachable
	}
	a, err := l.adapterFor(ep, l.cfg.MaxConcurrency.Effective(ep.MaxConcurrency))
	if err != nil {
		return unreachable
	}
	if c, ok := a.(interface{ CloseIdleConnections() }); ok {
		defer c.CloseIdleConnections()
	}
	v, ok := a.(providers.Verifier)
	if !ok {
		return unreachable
	}
	return v.VerifyKey(ctx, apiKey)
}
