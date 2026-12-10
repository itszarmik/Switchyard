package config

import (
	"fmt"
	"strconv"
	"time"
)

// Bounds of the hedging settings (DESIGN §14.9).
const (
	minHedgeDelay             = time.Millisecond
	maxHedgeDelay             = 5 * time.Minute
	maxHedgeMinDelay          = time.Minute
	maxHedgeMaxExtraCostRatio = 100.0
)

// validateHedging checks every policy's hedging block and every rule's
// set.hedging block. As for set.cache, only governance rules may set
// set.hedging: spending on a second attempt is a governance decision, not
// one for a rule that matches on content. Hedging enabled anywhere while
// routing.fallback.max_deployments is 1 is warned about, since a plan of
// one deployment has no hedge candidate.
func (st *loadState) validateHedging(c *Config) {
	enabledAt := ""
	for i := range c.Policies {
		if at := st.checkPolicyHedging(c, indexPath("policies", i), &c.Policies[i]); enabledAt == "" {
			enabledAt = at
		}
	}
	if enabledAt != "" && c.Routing.Fallback.MaxDeployments == 1 {
		st.warnAt(enabledAt+".enabled", "hedging is enabled but routing.fallback.max_deployments is 1, so no plan has a deployment to hedge to")
	}
}

// checkPolicyHedging checks the hedging blocks of the policy at base and
// of its own rules, warns about fixed delays that can never take effect
// under c's timeouts, and returns the path of the first block that enables
// hedging, or "".
func (st *loadState) checkPolicyHedging(c *Config, base string, p *Policy) string {
	enabledAt := ""
	st.checkHedgingPolicy(base+".hedging", &p.Hedging)
	st.checkDeadDelay(c, base+".hedging", &p.Hedging)
	if p.Hedging.Enabled {
		enabledAt = base + ".hedging"
	}
	for j, r := range p.OwnRules() {
		if r.Set.Hedging == nil {
			continue
		}
		sp := indexPath(base+".rules", j) + ".set.hedging"
		if RuleIsQuality(&r) {
			st.errorAt(sp, msgQualityRuleSet)
			continue
		}
		st.checkHedgingPolicy(sp, r.Set.Hedging)
		st.checkDeadDelay(c, sp, r.Set.Hedging)
		if r.Set.Hedging.Enabled && enabledAt == "" {
			enabledAt = sp
		}
	}
	return enabledAt
}

// checkDeadDelay warns about an enabled hedging block at path whose fixed delay
// can never end before the attempt does: at or above
// routing.request_timeout, or at or above the first_token timeout of every
// provider (a stream that slow has already failed). Such a block hedges
// nothing.
func (st *loadState) checkDeadDelay(c *Config, path string, h *HedgingPolicy) {
	d, ok := h.HedgeDelay()
	if !h.Enabled || !ok {
		return
	}
	if rt := c.Routing.RequestTimeout.Std(); rt > 0 && d >= rt {
		st.warnAt(path+".delay", fmt.Sprintf("%s is at or above routing.request_timeout (%s), so no hedge ever starts", d, rt))
		return
	}
	maxFT := time.Duration(0)
	for i := range c.Providers {
		maxFT = max(maxFT, c.Providers[i].Timeouts.FirstToken.Std())
	}
	if maxFT > 0 && d >= maxFT {
		st.warnAt(path+".delay", fmt.Sprintf("%s is at or above every provider's timeouts.first_token (at most %s), so a stream fails before its hedge starts", d, maxFT))
	}
}

// checkHedgingPolicy validates a hedging block, with its defaults
// applied, at path.
func (st *loadState) checkHedgingPolicy(path string, p *HedgingPolicy) {
	if p.Delay != HedgeDelayAuto {
		d, err := time.ParseDuration(p.Delay)
		switch {
		case err != nil:
			st.errorAt(path+".delay", "must be auto or a duration such as \"300ms\", got "+st.describe(path+".delay", p.Delay))
		case d < minHedgeDelay || d > maxHedgeDelay:
			st.errorAt(path+".delay", fmt.Sprintf("must be auto or between %s and %s, got %s", minHedgeDelay, maxHedgeDelay, d))
		}
	}
	if d := p.MinDelayStd(); d > maxHedgeMinDelay {
		st.errorAt(path+".min_delay", fmt.Sprintf("must be between 0s and %s, got %s", maxHedgeMinDelay, d))
	}
	const off = "; set enabled: false to turn hedging off"
	if v := p.MaxExtraCostRatio; !(v > 0 && v <= maxHedgeMaxExtraCostRatio) { // NaN fails too
		msg := "must be greater than 0 and at most 100, got " + strconv.FormatFloat(v, 'g', -1, 64)
		if v == 0 {
			msg += off
		}
		st.errorAt(path+".max_extra_cost_ratio", msg)
	}
	if v := p.BudgetRatio; !(v > 0 && v <= 1) {
		msg := "must be greater than 0 and at most 1, got " + strconv.FormatFloat(v, 'g', -1, 64)
		if v == 0 {
			msg += off
		}
		st.errorAt(path+".budget_ratio", msg)
	}
}

// HedgeDelay returns the fixed delay of a validated hedging block, and
// false when its delay is auto.
func (p HedgingPolicy) HedgeDelay() (time.Duration, bool) {
	if p.Delay == HedgeDelayAuto || p.Delay == "" {
		return 0, false
	}
	d, err := time.ParseDuration(p.Delay)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}
