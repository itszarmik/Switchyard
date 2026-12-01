package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestHedgingDefaults(t *testing.T) {
	cfg := mustLoad(t, cacheYAML(policiesYAML(
		"{id: none}",
		"{id: some, hedging: {enabled: true, delay: 300ms, budget_ratio: 0.1}}",
		"{id: ruled, rules: [{name: r, match: {key: k1}, set: {hedging: {enabled: true}}}, {name: q, match: {key: k2}, set: {min_quality: 0.9}}]}",
	)), nil, nil).Config()
	fifty := Duration(50 * time.Millisecond)
	def := HedgingPolicy{Delay: HedgeDelayAuto, MinDelay: &fifty, MaxExtraCostRatio: 1, BudgetRatio: 0.05}
	tests := []struct {
		name string
		got  any
		want any
	}{
		{"defaults", HedgingPolicyWithDefaults(HedgingPolicy{}), def},
		{"unset policy block", cfg.Policies[0].Hedging, def},
		{"partly set policy block", cfg.Policies[1].Hedging, HedgingPolicy{Enabled: true, Delay: "300ms",
			MinDelay: &fifty, MaxExtraCostRatio: 1, BudgetRatio: 0.1}},
		{"rule set.hedging", *cfg.Policies[2].Rules[0].Set.Hedging, HedgingPolicy{Enabled: true, Delay: HedgeDelayAuto,
			MinDelay: &fifty, MaxExtraCostRatio: 1, BudgetRatio: 0.05}},
		{"rule without set.hedging", cfg.Policies[2].Rules[1].Set.Hedging == nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, tt.got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func TestHedgeDelay(t *testing.T) {
	for _, tt := range []struct {
		delay string
		want  time.Duration
		fixed bool
	}{
		{"auto", 0, false},
		{"", 0, false},
		{"300ms", 300 * time.Millisecond, true},
		{"bogus", 0, false},
	} {
		if got, fixed := (HedgingPolicy{Delay: tt.delay}).HedgeDelay(); got != tt.want || fixed != tt.fixed {
			t.Errorf("HedgeDelay(%q) = %v, %v", tt.delay, got, fixed)
		}
	}
}

func TestHedgingValidation(t *testing.T) {
	pol := func(h string) string { return policiesYAML("{id: p, hedging: " + h + "}") }
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"defaults", cacheYAML(policiesYAML("{id: p}")), nil},
		{"every value", cacheYAML(pol("{enabled: true, delay: 250ms, min_delay: 10ms, max_extra_cost_ratio: 2.5, budget_ratio: 0.1}")), nil},
		{"bounds", cacheYAML(pol("{enabled: true, delay: 5m, min_delay: 1m, max_extra_cost_ratio: 100, budget_ratio: 1}")),
			[]want{warnAt("policies[0].hedging.delay", "at or above every provider's timeouts.first_token")}},
		{"lowest", cacheYAML(pol("{enabled: true, delay: 1ms, min_delay: 1ms, max_extra_cost_ratio: 0.01, budget_ratio: 0.001}")), nil},

		{"delay not a duration", cacheYAML(pol("{delay: soon}")),
			[]want{errAt("policies[0].hedging.delay", `must be auto or a duration such as "300ms", got "soon"`)}},
		{"delay too long", cacheYAML(pol("{delay: 6m}")),
			[]want{errAt("policies[0].hedging.delay", "must be auto or between 1ms and 5m0s, got 6m0s")}},
		{"delay too short", cacheYAML(pol("{delay: 100us}")),
			[]want{errAt("policies[0].hedging.delay", "got 100µs")}},
		{"min_delay too long", cacheYAML(pol("{min_delay: 2m}")),
			[]want{errAt("policies[0].hedging.min_delay", "must be between 0s and 1m0s, got 2m0s")}},
		{"min_delay 0 is no floor", cacheYAML(pol("{enabled: true, min_delay: 0s}")), nil},
		{"explicit budget_ratio 0", cacheYAML(pol("{enabled: true, budget_ratio: 0}")),
			[]want{errAt("policies[0].hedging.budget_ratio", "must be greater than 0 and at most 1, got 0; set enabled: false to turn hedging off")}},
		{"explicit max_extra_cost_ratio 0", cacheYAML(pol("{enabled: true, max_extra_cost_ratio: 0}")),
			[]want{errAt("policies[0].hedging.max_extra_cost_ratio", "got 0; set enabled: false to turn hedging off")}},
		{"explicit 0 in a rule", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {hedging: {budget_ratio: 0}}}]}")),
			[]want{errAt("policies[0].rules[0].set.hedging.budget_ratio", "set enabled: false")}},
		{"fixed delay at request_timeout", cacheYAML(pol("{enabled: true, delay: 5m}"), "routing: {request_timeout: 5m}\n"),
			[]want{warnAt("providers[0].timeouts.total", "longer than routing.request_timeout"), warnAt("providers[1].timeouts.total", "longer than routing.request_timeout"), warnAt("policies[0].hedging.delay", "at or above routing.request_timeout")}},
		{"fixed delay above first_token", cacheYAML(pol("{enabled: true, delay: 4m}"), "routing: {request_timeout: 10m}\n"),
			[]want{warnAt("policies[0].hedging.delay", "at or above every provider's timeouts.first_token")}},
		{"a disabled block is not warned about", cacheYAML(pol("{enabled: false, delay: 5m}"), "routing: {request_timeout: 5m}\n"),
			[]want{warnAt("providers[0].timeouts.total", "longer than routing.request_timeout"), warnAt("providers[1].timeouts.total", "longer than routing.request_timeout")}},
		{"cost ratio too high", cacheYAML(pol("{max_extra_cost_ratio: 101}")),
			[]want{errAt("policies[0].hedging.max_extra_cost_ratio", "must be greater than 0 and at most 100, got 101")}},
		{"cost ratio negative", cacheYAML(pol("{max_extra_cost_ratio: -1}")),
			[]want{errAt("policies[0].hedging.max_extra_cost_ratio", "got -1")}},
		{"budget_ratio above 1", cacheYAML(pol("{budget_ratio: 1.5}")),
			[]want{errAt("policies[0].hedging.budget_ratio", "must be greater than 0 and at most 1, got 1.5")}},

		{"governance rule may set hedging", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {hedging: {enabled: true}}}]}")), nil},
		{"governance rule hedging is validated", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {key: k1}, set: {hedging: {delay: never}}}]}")),
			[]want{errAt("policies[0].rules[0].set.hedging.delay", `got "never"`)}},
		{"quality rule may not set hedging", cacheYAML(policiesYAML("{id: p, rules: [{name: r, match: {task: coding}, set: {hedging: {enabled: true}}}]}")),
			[]want{errAt("policies[0].rules[0].set.hedging", msgQualityRuleSet)}},

		{"enabled with one deployment per plan", cacheYAML(pol("{enabled: true}"), "routing: {fallback: {max_deployments: 1}}\n"),
			[]want{warnAt("policies[0].hedging.enabled", "no plan has a deployment to hedge to")}},
		{"disabled with one deployment per plan", cacheYAML(pol("{enabled: false}"), "routing: {fallback: {max_deployments: 1}}\n"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, tt.yaml, nil, nil), tt.wants...)
		})
	}
}

// TestHedgingExplicitZero (the review's probe): an explicit 0 is never
// silently replaced by a default. min_delay 0s is honored (no floor);
// budget_ratio 0 and max_extra_cost_ratio 0 are refused.
func TestHedgingExplicitZero(t *testing.T) {
	pol := func(h string) string { return policiesYAML("{id: p, hedging: " + h + "}") }
	for _, h := range []string{
		"{enabled: true, max_extra_cost_ratio: 0}",
		"{enabled: true, budget_ratio: 0}",
	} {
		flagged := false
		for _, p := range problemsOf(t, cacheYAML(pol(h)), nil, nil) {
			if strings.Contains(fmt.Sprint(p), "hedging") {
				flagged = true
			}
		}
		if !flagged {
			t.Errorf("%s accepted silently", h)
		}
	}
	cfg := mustLoad(t, cacheYAML(pol("{enabled: true, min_delay: 0s}")), nil, nil).Config()
	if got := cfg.Policies[0].Hedging.MinDelayStd(); got != 0 {
		t.Errorf("min_delay: 0s loaded as %v, want 0 (no floor)", got)
	}
}
