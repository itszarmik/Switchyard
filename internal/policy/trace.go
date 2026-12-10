package policy

import (
	"slices"

	"switchyard/internal/config"
	"switchyard/internal/policy/expr"
)

// Rule layers in a trace.
const (
	LayerGovernance = "governance"
	LayerQuality    = "quality"
)

// RuleTrace is one rule's outcome for a request, for route explain
// (DESIGN §9.7, §13): whether its conditions held, whether it applied
// (the first match of its layer), and otherwise the first condition or
// sub-expression that failed.
type RuleTrace struct {
	// Policy is the policy whose resolution the rule took part in: the
	// request's policy, or for a tenant policy also its base.
	Policy string `json:"policy"`
	// Rule is the rule's name, and From the ancestor policy it is
	// inherited from ("" for the policy's own).
	Rule string `json:"rule"`
	From string `json:"from,omitempty"`
	// Layer is LayerGovernance or LayerQuality.
	Layer string `json:"layer"`
	// Matched reports whether every condition held; Applied whether the
	// rule was the first of its layer to match.
	Matched bool `json:"matched"`
	Applied bool `json:"applied"`
	// Failed names the first condition that failed, such as
	// "match.key_tags" or "when: time.hour >= 22", or "".
	Failed string `json:"failed,omitempty"`
}

// Trace returns, for route explain, the rule trace of the request r from
// the key keyID of tenant, as Resolve and ResolveDowngraded resolve it
// (a budget's soft profile changes no rule's outcome): every rule of the request's policy in order, and
// for a tenant policy then every rule of its base. It is built only when
// explaining; Resolve does none of this work. It returns nil when the
// policy cannot be resolved.
//
// The trace is for an API key's caller: rules its tenant wrote (its own
// policies') show the failing condition or sub-expression; every other
// rule, the operator's, shows only its name, where it comes from and its
// outcome, with "condition not met" for a rule that did not match, so
// that no operator expression (and no identifier or value in it) reaches
// a tenant (review round 1, A4). TraceFull shows everything, for the
// operator.
func (e *Engine) Trace(tenant config.Tenant, keyID string, r Request) []RuleTrace {
	return e.traceAll(tenant, keyID, r, false)
}

// TraceFull is Trace with every rule's failing condition or
// sub-expression: for the operator's callers only (switchyard route
// explain, the admin listener).
func (e *Engine) TraceFull(tenant config.Tenant, keyID string, r Request) []RuleTrace {
	return e.traceAll(tenant, keyID, r, true)
}

// ConditionNotMet is what a trace shows of a rule the caller did not write
// that did not match.
const ConditionNotMet = "condition not met"

func (e *Engine) traceAll(tenant config.Tenant, keyID string, r Request, full bool) []RuleTrace {
	pol, err := e.base(tenant, keyID)
	if err != nil {
		return nil
	}
	if keyID == "" {
		keyID = r.KeyID
	}
	out := e.trace(nil, pol, keyID, &r, full)
	if pol.owner != "" {
		if parent, err := e.tenantBase(tenant); err == nil {
			out = e.trace(out, parent, keyID, &r, full)
		}
	}
	if out == nil {
		out = []RuleTrace{}
	}
	return out
}

// trace appends the trace of pol's rules for r to out.
func (e *Engine) trace(out []RuleTrace, pol *compiled, keyID string, r *Request, full bool) []RuleTrace {
	requested := r.Profile
	if requested == "" {
		if hv, err := parseHeaders(r.Headers); err == nil && hv.hasProfile {
			if _, ok := e.selectable(pol, hv.profile); ok {
				requested = hv.profile
			}
		}
	}
	m := matcher{pol: pol, keyID: keyID, requested: requested}
	defer m.release()
	gov, qual := m.first(pol.governance, r), m.first(pol.quality, r)
	var env expr.Env
	fillEnv(&env, pol, r, keyID, requested)
	all := make([]*rule, 0, len(pol.governance)+len(pol.quality))
	for i := range pol.governance {
		all = append(all, &pol.governance[i])
	}
	for i := range pol.quality {
		all = append(all, &pol.quality[i])
	}
	// Rules in the policy's order, as written.
	slices.SortStableFunc(all, func(a, b *rule) int { return ruleIndex(pol, a) - ruleIndex(pol, b) })
	for _, ru := range all {
		t := RuleTrace{Policy: pol.id, Rule: ru.Name, From: ru.From, Layer: LayerGovernance}
		if slices.ContainsFunc(pol.quality, func(q rule) bool { return q.Rule == ru.Rule }) {
			t.Layer = LayerQuality
		}
		t.Failed = ru.matchFailure(r, keyID, requested)
		if t.Failed == "" && ru.prog != nil {
			if ok, sub := ru.prog.Explain(&env); !ok {
				t.Failed = "when: " + sub
			}
		}
		t.Matched = t.Failed == ""
		t.Applied = ru == gov || ru == qual
		if !full && !ru.tenant && !t.Matched {
			t.Failed = ConditionNotMet
		}
		out = append(out, t)
	}
	return out
}

// ruleIndex returns the index of ru among the rules of pol's source, or
// -1 for a policy built without one.
func ruleIndex(pol *compiled, ru *rule) int {
	if pol.src == nil {
		return -1
	}
	for i := range pol.src.Rules {
		if &pol.src.Rules[i] == ru.Rule {
			return i
		}
	}
	return -1
}
