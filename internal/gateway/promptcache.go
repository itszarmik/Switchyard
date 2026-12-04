package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/promptcache"
	"switchyard/internal/providers"
	"switchyard/internal/router"
	"switchyard/internal/schema"
)

// Prompt-cache affinity (DESIGN §11.4): which deployment's provider holds
// a prefix of a chat request in its prompt cache, looked up before the
// router decides and recorded after the response, so that the router's
// cost estimate can price the cached tokens at cached_input.

// Prompt-cache affinity lookup results, for
// switchyard_prompt_cache_affinity_total and the request line.
const (
	affinityHit   = "hit"
	affinityMiss  = "miss"
	affinityError = "error"
	// affinitySkipped is a lookup the store's circuit skipped, after
	// failures (promptcache.Circuit).
	affinitySkipped = "skipped"
)

// reasonPrefixAffinity is the route reason of a request whose primary
// deployment is the affinity match, estimated with cached tokens.
const reasonPrefixAffinity = "prefix_affinity"

// defaultAffinityWriters bounds the affinity writes in flight; a record
// that finds the pool full is dropped.
const defaultAffinityWriters = 64

// AffinityWriteTimeout bounds one asynchronous affinity record.
const AffinityWriteTimeout = 2 * time.Second

// hourTTL is the lifetime of the entries of a request with 1-hour cache
// breakpoints.
const hourTTL = time.Hour

// PromptCacheOptions are the gateway's prompt-cache affinity store.
type PromptCacheOptions struct {
	// Store holds the affinity entries: the state Redis instance, or in
	// memory. Nil means a new in-memory store of prompt_cache.max_entries
	// entries.
	Store promptcache.Store
	// Writers bounds the asynchronous records in flight; 0 means 64.
	Writers int
}

// affinityLayer is the affinity store and its settings. It is part of
// the gateway's long-lived state, so entries survive reloads.
type affinityLayer struct {
	store         promptcache.Store
	lookupTimeout time.Duration
	lookback      int
	ttl           time.Duration
	writes        writePool
	// warnAt is the Unix time in nanoseconds before which a store failure
	// is not logged again.
	warnAt atomic.Int64
}

// newAffinityLayer returns the affinity store of opts, with cfg's
// settings, defaults for zero values.
func newAffinityLayer(cfg config.PromptCacheConfig, opts PromptCacheOptions, now func() time.Time) *affinityLayer {
	a := &affinityLayer{
		store:         opts.Store,
		lookupTimeout: cfg.LookupTimeout.Std(),
		lookback:      cfg.Lookback,
		ttl:           cfg.AffinityTTL.Std(),
	}
	if a.lookupTimeout <= 0 {
		a.lookupTimeout = config.DefaultAffinityLookupTimeout
	}
	if a.lookback <= 0 {
		a.lookback = config.DefaultAffinityLookback
	}
	if a.ttl <= 0 {
		a.ttl = config.DefaultAffinityTTL
	}
	if a.store == nil {
		n := cfg.MaxEntries
		if n <= 0 {
			n = config.DefaultAffinityMaxEntries
		}
		a.store = promptcache.NewMemoryStore(n, now)
	}
	writers := opts.Writers
	if writers <= 0 {
		writers = defaultAffinityWriters
	}
	a.writes.slots = make(chan struct{}, writers)
	return a
}

// promptState is what routing knows about a chat request's use of the
// providers' prompt caches.
type promptState struct {
	// markers are the client's cache_control markers and where the
	// automatic ones would go (promptcache.ClientMarkers); auto reports
	// that the policy places automatic markers, the client having sent
	// none; hour that the markers sent have the 1-hour lifetime.
	markers    promptcache.Markers
	auto, hour bool
	// chain is the request's prefix chain, set when affinity is on;
	// tenant scopes its keys.
	chain  *promptcache.Chain
	tenant string
	// match is the lookup's longest match, or nil; result is the
	// lookup's result (affinityHit, affinityMiss, affinityError,
	// affinitySkipped), or "" when no lookup ran.
	match  *promptcache.Match
	result string
}

// sendsMarkers reports whether the request carries cache breakpoints to
// d: the client's markers reach every deployment that caches at
// breakpoints (catalog.Deployment.CachesAtBreakpoints: Anthropic, and an
// openai provider with forward_cache_control), the automatic ones only
// Anthropic deployments with prompt_caching (writesCache).
func (pc *promptState) sendsMarkers(d *catalog.Deployment) bool {
	return d.CachesAtBreakpoints() && (pc.markers.Count > 0 || pc.auto && writesCache(d))
}

// sentPositions returns the chain positions of the breakpoints the
// request carries to d, ascending, or none.
func (pc *promptState) sentPositions(d *catalog.Deployment) []int {
	switch {
	case !d.CachesAtBreakpoints():
		return nil
	case pc.markers.Count > 0:
		return pc.markers.Positions
	case pc.auto && writesCache(d):
		return pc.markers.AutoPositions()
	}
	return nil
}

// providerAnthropic is the provider type whose deployments take cache
// breakpoints.
const providerAnthropic = "anthropic"

// lookupAffinity fills rt.pc: the client's cache_control markers of a
// chat request (or of the legacy completions shim's) and whether
// automatic ones apply, and, for a chat completion whose policy has
// affinity on, its prefix chain and the longest match in the store, read
// in one batch within prompt_cache.lookup_timeout. A store failure or
// timeout is a miss, counted as an error; one skipped because the store's
// circuit is open is counted as skipped. A dry run (the explain endpoint)
// reads the store but counts nothing.
func (g *snapshot) lookupAffinity(ctx context.Context, rr *routeRequest, rt *routed) {
	pc := &rt.pc
	*pc = promptState{}
	if rr.chat == nil {
		return
	}
	pol := rt.eff.PromptCache
	pc.markers = promptcache.ClientMarkers(rr.chat)
	pc.auto = pol.Breakpoints == config.BreakpointsAuto && pc.markers.Count == 0
	pc.hour = pc.markers.Hour || pc.auto && pol.TTL == config.PromptCacheTTL1h
	if !rr.promptCache || !pol.AffinityOn() {
		return
	}
	chain, ok := promptcache.NewChain(rr.chat)
	if !ok {
		return
	}
	pc.chain, pc.tenant = chain, rr.tenant
	positions := chain.Positions(g.affinity.lookback)
	keys := make([]string, len(positions))
	for i, p := range positions {
		keys[i] = chain.Key(rr.tenant, p)
	}
	lctx, cancel := context.WithTimeout(ctx, g.affinity.lookupTimeout)
	start := time.Now()
	entries, err := g.affinity.store.Get(lctx, keys)
	elapsed := time.Since(start)
	cancel()
	switch {
	case errors.Is(err, promptcache.ErrCircuitOpen):
		pc.result = affinitySkipped
	case err != nil:
		pc.result = affinityError
		if !rr.dryRun && ctx.Err() == nil {
			g.affinityFailed(ctx, "prompt-cache affinity lookup failed; routing without it", err)
		}
	default:
		if m, ok := chain.Best(rr.tenant, positions, entries); ok {
			pc.match, pc.result = &m, affinityHit
		} else {
			pc.result = affinityMiss
		}
	}
	if !rr.dryRun {
		g.metrics.affinityLookups.WithLabelValues(pc.result).Inc()
		if pc.result != affinitySkipped {
			g.metrics.affinityLookupSeconds.Observe(elapsed.Seconds())
		}
	}
}

// affinityInput sets what the router needs of rt.pc on in: which
// breakpoints the request carries, and its affinity match with whether a
// deployment that caches at breakpoints can read it through them.
// Anthropic looks back at most promptcache.LookbackBlocks blocks from
// each breakpoint, so the match is readable when a breakpoint sits at its
// position, or after it with fewer blocks between (promptcache.Readable);
// prompt_cache.lookback is only how deep the chain lookup goes.
func affinityInput(in *router.Input, pc *promptState, req *schema.ChatRequest) {
	in.ClientBreakpoints, in.AutoBreakpoints, in.BreakpointsTTL1h = pc.markers.Count > 0, pc.auto, pc.hour
	if m := pc.match; m != nil {
		in.Affinity = &router.Affinity{
			Deployment: m.Entry.Deployment, Tokens: m.Entry.Tokens, Match: m.Kind,
			ReadClient: promptcache.Readable(req, pc.markers.Positions, m.Position),
			ReadAuto:   promptcache.Readable(req, pc.markers.AutoPositions(), m.Position),
		}
	}
}

// prefixAffinity reports whether the served decision's primary is the
// deployment that served this prefix, with its estimate including the
// cached discount (route reason prefix_affinity). It says nothing about
// whether the discount decided the ranking.
func prefixAffinity(rt *routed) bool {
	m, dec := rt.pc.match, rt.served
	if m == nil || len(dec.Plan) == 0 || dec.Plan[0].Deployment.ID != m.Entry.Deployment {
		return false
	}
	for i := range dec.Explanation.Candidates {
		if c := &dec.Explanation.Candidates[i]; c.Deployment == m.Entry.Deployment {
			return c.EstCachedTokens > 0
		}
	}
	return false
}

// Affinity record results, for switchyard_prompt_cache_records_total.
const (
	recordWritten = "written"
	recordDeleted = "deleted"
	recordDropped = "dropped"
	recordError   = "error"
)

// recordAffinity records, asynchronously, the positions of a served chat
// request's prefix chain that its provider can serve from cache on the
// next request, with T the cached plus written input tokens the served
// attempt's provider reported:
//
//   - on a deployment that caches only at breakpoints
//     (catalog.Deployment.CachesAtBreakpoints), the position of each
//     breakpoint the request carried that ends a chain position (the
//     client's, or the automatic ones; see sentPositions and
//     promptcache.Markers.Positions), whose estimate is at least
//     router.MinBreakpointTokens (below a model's minimum nothing is
//     cached; the floor errs toward recording nothing);
//   - on any other deployment, which caches prefixes on its own, the whole
//     prompt h_n and the prefix h_0 when the request has tools or system
//     messages.
//
// Each position p gets (deployment, min(T, the estimate of the input up
// to p)), for prompt_cache.affinity_ttl, or an hour when the request
// carried 1-hour breakpoints or the provider reported 1-hour writes. A
// provider that reported no cached or written tokens cached nothing:
// nothing is recorded, and an entry the lookup matched on this same
// deployment is deleted, since the provider does not hold that prefix
// (any more). Nothing is recorded for a response-cache hit, a dry run, a
// request whose usage is unknown, or one without affinity.
func (r *record) recordAffinity() {
	rt := r.route
	if rt == nil || rt.pc.chain == nil || r.dryRun || !r.served || r.cache.entry != nil || r.deployment == nil || r.usage == nil {
		return
	}
	pc, d, a := &rt.pc, r.deployment, r.g.affinity
	var cached, written, hour int64
	if pd := r.usage.PromptTokensDetails; pd != nil {
		cached, written, hour = pd.CachedTokens, pd.CacheWriteTokens, pd.CacheWrite1hTokens
	}
	t := max(cached, 0) + max(written, 0)
	if t <= 0 {
		if m := pc.match; m != nil && m.Entry.Deployment == d.ID {
			key := m.Key
			r.g.submitAffinity(recordDeleted, func(ctx context.Context) error { return a.store.Delete(ctx, []string{key}) })
		}
		return
	}
	chain := pc.chain
	breakpoint := d.CachesAtBreakpoints()
	var positions []int
	switch {
	case breakpoint:
		positions = pc.sentPositions(d)
	case chain.HasPrefix():
		positions = []int{0, chain.Len()}
	default:
		positions = []int{chain.Len()}
	}
	now := r.g.now().Unix()
	var keys []string
	var entries []promptcache.Entry
	prev := -1
	for _, p := range positions {
		if p == prev || p > chain.Len() || p == 0 && !chain.HasPrefix() {
			continue
		}
		prev = p
		est := router.InputTokens(chain.Bytes(p), d.Model.TokenRatio)
		if est <= 0 || breakpoint && est < router.MinBreakpointTokens {
			continue
		}
		keys = append(keys, chain.Key(pc.tenant, p))
		entries = append(entries, promptcache.Entry{Deployment: d.ID, Tokens: min(t, est), Unix: now})
	}
	if len(keys) == 0 {
		return
	}
	ttl := a.ttl
	if pc.hour || hour > 0 {
		ttl = max(ttl, hourTTL)
	}
	r.g.submitAffinity(recordWritten, func(ctx context.Context) error { return a.store.Set(ctx, keys, entries, ttl) })
}

// submitAffinity runs write in the affinity write pool within
// AffinityWriteTimeout, and counts it in
// switchyard_prompt_cache_records_total under result when it succeeds. It
// never delays the response: a write that finds the pool full or closed,
// or the store's circuit open, is dropped, and one that fails is counted
// as an error (and logged, at most once a minute).
func (g *snapshot) submitAffinity(result string, write func(ctx context.Context) error) {
	ok := g.affinity.writes.submit(func() {
		ctx, cancel := context.WithTimeout(context.Background(), AffinityWriteTimeout)
		defer cancel()
		res := result
		switch err := write(ctx); {
		case errors.Is(err, promptcache.ErrCircuitOpen):
			res = recordDropped
		case err != nil:
			res = recordError
			g.affinityFailed(ctx, "prompt-cache affinity record failed", err)
		}
		g.metrics.affinityRecords.WithLabelValues(res).Inc()
	})
	if !ok {
		g.metrics.affinityRecords.WithLabelValues(recordDropped).Inc()
	}
}

// affinityFailed logs a store failure, at most once a minute.
func (g *snapshot) affinityFailed(ctx context.Context, msg string, err error) {
	now := time.Now().UnixNano()
	next := g.affinity.warnAt.Load()
	if now < next || !g.affinity.warnAt.CompareAndSwap(next, now+int64(time.Minute)) {
		return
	}
	warnStore(ctx, msg, err)
}

// breakpointCounter returns the providers.Request.Breakpoints callback of
// an attempt on provider.
func (g *snapshot) breakpointCounter(provider string) func(source string, n int) {
	return func(source string, n int) {
		if n > 0 {
			g.metrics.breakpoints.WithLabelValues(providerLabel(provider), source).Add(float64(n))
		}
	}
}

// promptCacheOptions returns the adapter's prompt-cache options for a
// request with the effective prompt_cache block pol on d: automatic
// breakpoints only on a deployment that writes the cache (writesCache).
func promptCacheOptions(pol config.PromptCachePolicy, d *catalog.Deployment) providers.PromptCache {
	return providers.PromptCache{
		Auto:  pol.Breakpoints == config.BreakpointsAuto && writesCache(d),
		TTL1h: pol.TTL == config.PromptCacheTTL1h,
	}
}

// writesCache reports whether the gateway places automatic breakpoints on
// d: an Anthropic deployment that the catalog says caches prompts
// (capability prompt_caching). The router applies the same rule.
func writesCache(d *catalog.Deployment) bool {
	return d.ProviderType == providerAnthropic && d.Capabilities.Has(schema.CapPromptCaching)
}

// CloseAffinity stops taking affinity records and waits for those in
// flight, until ctx is done.
func (g *Gateway) CloseAffinity(ctx context.Context) error { return g.affinity.writes.close(ctx) }
