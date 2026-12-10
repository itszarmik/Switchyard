package config

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Bounds of the prompt-cache settings (DESIGN §11.4).
const (
	minAffinityTTL           = time.Second
	maxAffinityTTL           = 24 * time.Hour
	maxAffinityLookback      = 64
	maxAffinityLookupTimeout = time.Second
	maxAffinityMaxEntries    = 10_000_000
	// maxListedDeployments is how many deployments a warning names.
	maxListedDeployments = 3
)

// validatePromptCache checks every policy's prompt_cache block, every
// rule's set.prompt_cache block and the top-level prompt_cache. As for
// set.cache, only governance rules may set set.prompt_cache: whether a
// request's prefix is recorded is a governance decision, not one for a
// rule that matches on content. A block with automatic 1-hour breakpoints
// is warned about when an Anthropic deployment the policy lets serve has
// no cache_write_1h price, since its 1-hour writes would then be costed
// at cache_write, half what Anthropic bills.
func (st *loadState) validatePromptCache(c *Config) {
	provs := make(map[string]*Provider, len(c.Providers))
	for i := range c.Providers {
		provs[c.Providers[i].ID] = &c.Providers[i]
	}
	for i := range c.Policies {
		st.checkPolicyPromptCache(indexPath("policies", i), &c.Policies[i], c.Models, provs)
	}
	pc := &c.PromptCache
	if d := time.Duration(pc.AffinityTTL); d < minAffinityTTL || d > maxAffinityTTL {
		st.errorAt("prompt_cache.affinity_ttl", "must be between "+minAffinityTTL.String()+" and "+maxAffinityTTL.String()+", got "+d.String())
	}
	st.checkIntRange("prompt_cache.lookback", pc.Lookback, 1, maxAffinityLookback)
	st.checkDurationRange("prompt_cache.lookup_timeout", pc.LookupTimeout, maxAffinityLookupTimeout)
	st.checkIntRange("prompt_cache.max_entries", pc.MaxEntries, 1, maxAffinityMaxEntries)
}

// checkPolicyPromptCache checks the prompt_cache blocks of the policy at
// base and of its own rules.
func (st *loadState) checkPolicyPromptCache(base string, p *Policy, models []Model, provs map[string]*Provider) {
	st.checkPromptCachePolicy(base+".prompt_cache", &p.PromptCache)
	st.checkHourPrices(base+".prompt_cache.ttl", p, &p.PromptCache, models, provs)
	for j, r := range p.OwnRules() {
		if r.Set.PromptCache == nil {
			continue
		}
		sp := indexPath(base+".rules", j) + ".set.prompt_cache"
		if RuleIsQuality(&r) {
			st.errorAt(sp, msgQualityRuleSet)
			continue
		}
		st.checkPromptCachePolicy(sp, r.Set.PromptCache)
		st.checkHourPrices(sp+".ttl", p, r.Set.PromptCache, models, provs)
	}
}

// checkPromptCachePolicy validates a prompt_cache block, with its
// defaults applied, at path.
func (st *loadState) checkPromptCachePolicy(path string, p *PromptCachePolicy) {
	st.checkOneOf(path+".breakpoints", p.Breakpoints, BreakpointsOff, BreakpointsAuto)
	st.checkOneOf(path+".ttl", p.TTL, PromptCacheTTL5m, PromptCacheTTL1h)
}

// checkHourPrices warns, at path, when pc places automatic 1-hour
// breakpoints and an Anthropic deployment that p's deny, allow and
// require_tags let serve has no cache_write_1h price in force now.
func (st *loadState) checkHourPrices(path string, p *Policy, pc *PromptCachePolicy, models []Model, provs map[string]*Provider) {
	if pc.Breakpoints != BreakpointsAuto || pc.TTL != PromptCacheTTL1h {
		return
	}
	var missing []string
	for i := range models {
		m := &models[i]
		if m.Type != ModelTypeChat {
			continue
		}
		for _, d := range m.Deployments {
			prov := provs[d.Provider]
			if prov == nil || prov.Type != "anthropic" || d.Pricing.At(st.now).CacheWrite1h.IsSet() {
				continue
			}
			nd := namedDeployment{id: m.ID + "@" + d.Provider, tags: append(slices.Clone(prov.Tags), d.Tags...)}
			if anyPermitted(p, []namedDeployment{nd}) && !slices.Contains(missing, nd.id) {
				missing = append(missing, nd.id)
			}
		}
	}
	if len(missing) == 0 {
		return
	}
	list := missing
	if len(list) > maxListedDeployments {
		list = list[:maxListedDeployments]
	}
	msg := "1h breakpoints with an Anthropic deployment that has no pricing.cache_write_1h (" + strings.Join(list, ", ")
	if n := len(missing) - len(list); n > 0 {
		msg += " and " + strconv.Itoa(n) + " more"
	}
	st.warnAt(path, msg+"); its 1-hour cache writes are costed at cache_write, below what Anthropic bills (2× input)")
}
