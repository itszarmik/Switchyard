package config

import "time"

// Hedging defaults (DESIGN §14.9), documented on the fields in types.go.
const (
	// DefaultHedgeDelay is hedging.delay.
	DefaultHedgeDelay = HedgeDelayAuto
	// DefaultHedgeMinDelay is hedging.min_delay.
	DefaultHedgeMinDelay = 50 * time.Millisecond
	// DefaultHedgeMaxExtraCostRatio is hedging.max_extra_cost_ratio.
	DefaultHedgeMaxExtraCostRatio = 1.0
	// DefaultHedgeBudgetRatio is hedging.budget_ratio.
	DefaultHedgeBudgetRatio = 0.05
)

// HedgingPolicyWithDefaults returns p with its unset fields set to their
// defaults: delay auto, min_delay 50ms, max_extra_cost_ratio 1 and
// budget_ratio 0.05. An unset min_delay is nil (0s is a valid floor); the
// two ratios may not be 0, so a zero ratio takes the default here. The
// policy engine applies it too, for configurations built by hand; the
// loader keeps a ratio set explicitly to 0, which validation then refuses.
func HedgingPolicyWithDefaults(p HedgingPolicy) HedgingPolicy {
	return hedgingWithDefaults(p, nil)
}

// hedgingWithDefaults is HedgingPolicyWithDefaults, leaving a ratio alone
// when set reports that the file set it (by its key).
func hedgingWithDefaults(p HedgingPolicy, set func(key string) bool) HedgingPolicy {
	isSet := func(key string) bool { return set != nil && set(key) }
	setDefault(&p.Delay, DefaultHedgeDelay)
	if p.MinDelay == nil {
		d := Duration(DefaultHedgeMinDelay)
		p.MinDelay = &d
	}
	if !isSet("max_extra_cost_ratio") {
		setDefault(&p.MaxExtraCostRatio, DefaultHedgeMaxExtraCostRatio)
	}
	if !isSet("budget_ratio") {
		setDefault(&p.BudgetRatio, DefaultHedgeBudgetRatio)
	}
	return p
}

// MinDelayStd returns min_delay, or its default when unset.
func (p HedgingPolicy) MinDelayStd() time.Duration {
	if p.MinDelay == nil {
		return DefaultHedgeMinDelay
	}
	return p.MinDelay.Std()
}

// applyHedgingDefaults fills every policy's hedging block and every rule's
// set.hedging block. A ratio the file sets explicitly, to 0 included, is
// kept, so that validation can refuse a 0 instead of it silently becoming
// the default.
func applyHedgingDefaults(c *Config, explicit func(path string) bool) {
	at := func(base string) func(string) bool {
		return func(key string) bool { return explicit != nil && explicit(base+"."+key) }
	}
	for i := range c.Policies {
		p := &c.Policies[i]
		base := indexPath("policies", i)
		p.Hedging = hedgingWithDefaults(p.Hedging, at(base+".hedging"))
		for j := range p.Rules {
			if s := p.Rules[j].Set.Hedging; s != nil {
				*s = hedgingWithDefaults(*s, at(indexPath(base+".rules", j)+".set.hedging"))
			}
		}
	}
}
