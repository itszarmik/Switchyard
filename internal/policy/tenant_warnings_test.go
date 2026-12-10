package policy

import (
	"slices"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// Review round 2, A13 (reviewer A): the tenant resolution's warning that
// its rule replaced the requested profile was passed through although the
// base does not allow the rule's profile, so the profile stayed the
// requested one. Profile warnings of the tenant's resolution now pass only
// when the tenant's profile is the one in force.
func TestTenantProfileWarningOnlyWhenApplied(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~corp.q": `{"extends":"strict","allowed_profiles":[],"rules":[{"name":"go-quality","set":{"profile":"quality"}}]}`,
		"~corp.c": `{"extends":"strict","allowed_profiles":[],"rules":[{"name":"go-cheap","set":{"profile":"cheap"}}]}`,
	})
	tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "q", Policy: "~corp.q"}, {ID: "c", Policy: "~corp.c"}}}
	ruleWarning := func(eff Effective, rule string) bool {
		return slices.ContainsFunc(eff.Warnings, func(w string) bool { return strings.Contains(w, rule) })
	}
	// strict does not allow quality: the profile stays balanced, with no
	// warning that it was replaced.
	eff, err := o.Resolve(tn, "q", Request{Model: "auto:balanced", Profile: "balanced"})
	if err != nil {
		t.Fatal(err)
	}
	if eff.Profile != "balanced" || ruleWarning(eff, "go-quality") {
		t.Errorf("profile %q, warnings %q", eff.Profile, eff.Warnings)
	}
	// strict allows cheap: the tenant's rule replaces the profile, and says
	// so.
	eff, err = o.Resolve(tn, "c", Request{Model: "auto:balanced", Profile: "balanced"})
	if err != nil {
		t.Fatal(err)
	}
	if eff.Profile != "cheap" || !ruleWarning(eff, "go-cheap") {
		t.Errorf("profile %q, warnings %q", eff.Profile, eff.Warnings)
	}
}
