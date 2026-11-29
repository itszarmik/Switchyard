package config

import "time"

// Prompt-cache defaults (DESIGN §11.4), documented on the fields in
// types.go.
const (
	// DefaultPromptCacheBreakpoints is prompt_cache.breakpoints: off, since
	// a write costs more than input until a read pays it back.
	DefaultPromptCacheBreakpoints = BreakpointsOff
	// DefaultPromptCacheTTL is prompt_cache.ttl.
	DefaultPromptCacheTTL = PromptCacheTTL5m
	// DefaultAffinityTTL is the top-level prompt_cache.affinity_ttl, the
	// providers' default cache lifetime.
	DefaultAffinityTTL = 5 * time.Minute
	// DefaultAffinityLookback is prompt_cache.lookback.
	DefaultAffinityLookback = 8
	// DefaultAffinityLookupTimeout is prompt_cache.lookup_timeout.
	DefaultAffinityLookupTimeout = 20 * time.Millisecond
	// DefaultAffinityMaxEntries is prompt_cache.max_entries.
	DefaultAffinityMaxEntries = 100_000
)

// PromptCachePolicyWithDefaults returns p with its unset fields set to
// their defaults: affinity on, breakpoints off, ttl 5m. The policy engine
// applies it too, for configurations built by hand.
func PromptCachePolicyWithDefaults(p PromptCachePolicy) PromptCachePolicy {
	if p.Affinity == nil {
		on := true
		p.Affinity = &on
	}
	setDefault(&p.Breakpoints, DefaultPromptCacheBreakpoints)
	setDefault(&p.TTL, DefaultPromptCacheTTL)
	return p
}

// applyPromptCacheDefaults fills every policy's prompt_cache block, every
// rule's set.prompt_cache block, and the top-level prompt_cache.
func applyPromptCacheDefaults(c *Config) {
	for i := range c.Policies {
		p := &c.Policies[i]
		p.PromptCache = PromptCachePolicyWithDefaults(p.PromptCache)
		for j := range p.Rules {
			if s := p.Rules[j].Set.PromptCache; s != nil {
				*s = PromptCachePolicyWithDefaults(*s)
			}
		}
	}
	pc := &c.PromptCache
	setDefault(&pc.AffinityTTL, Duration(DefaultAffinityTTL))
	setDefault(&pc.Lookback, DefaultAffinityLookback)
	setDefault(&pc.LookupTimeout, Duration(DefaultAffinityLookupTimeout))
	setDefault(&pc.MaxEntries, DefaultAffinityMaxEntries)
}
