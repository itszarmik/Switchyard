package policy

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// Review round 1, A2: a tenant policy may raise the quality bar, but never
// above the highest bar among the profiles its base allows, nor above a
// budget's soft profile's bar under a downgrade.
func TestTenantQualityBarWithinBaseCeiling(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~corp.wide": `{"extends":"strict","allowed_profiles":[]}`,
		"~corp.rule": `{"extends":"strict","rules":[{"name":"hi","set":{"min_quality":0.99}}]}`,
	})
	h := http.Header{}
	h.Set(HeaderMinQuality, "0.92")
	r := Request{Model: "auto", Headers: h}
	pe, err := o.Resolve(config.Tenant{ID: "corp", Policy: "strict"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	ceiling := o.policies["strict"].maxSelectableQuality
	for _, id := range []string{"~corp.wide", "~corp.rule"} {
		tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: id}}}
		got, err := o.Resolve(tn, "k", r)
		if err != nil {
			t.Fatal(err)
		}
		if got.Constraints.MinQuality > max(pe.Constraints.MinQuality, ceiling) {
			t.Errorf("%s: quality bar %v above the base's %v and its ceiling %v", id, got.Constraints.MinQuality, pe.Constraints.MinQuality, ceiling)
		}
		// The header was not applied (0.92 is over the ceiling 0.8), and
		// the warning says so once.
		n := 0
		for _, w := range got.Warnings {
			if strings.HasPrefix(w, HeaderMinQuality) {
				n++
			}
		}
		if got.Constraints.MinQuality == 0.92 || n != 1 {
			t.Errorf("%s: bar %v, warnings %v", id, got.Constraints.MinQuality, got.Warnings)
		}
	}
}

func TestTenantRuleCannotDefeatBudgetDowngrade(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~corp.rule": `{"extends":"strict","rules":[{"name":"hi","set":{"min_quality":0.99}}]}`,
	})
	r := Request{Model: "auto"}
	pe, err := o.ResolveDowngraded(config.Tenant{ID: "corp", Policy: "strict"}, "", r, "cheap")
	if err != nil {
		t.Fatal(err)
	}
	tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: "~corp.rule"}}}
	got, err := o.ResolveDowngraded(tn, "k", r, "cheap")
	if err != nil {
		t.Fatal(err)
	}
	if got.Constraints.MinQuality > pe.Constraints.MinQuality {
		t.Errorf("downgraded to cheap: tenant policy bar %v, base %v", got.Constraints.MinQuality, pe.Constraints.MinQuality)
	}
}

// TestTenantHeaderWarningsMatchWhatApplied: a header the tightened policy
// applied carries no warning, even when one of the two resolutions
// ignored it; one it did not apply carries exactly one.
func TestTenantHeaderWarningsMatchWhatApplied(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		// The tenant's cap (0.01) is below the header's 0.05.
		"~acme.cheap": `{"extends":"default","max_cost_per_request_usd":"0.01"}`,
	})
	tn := config.Tenant{ID: "acme", Keys: []config.APIKey{{ID: "k", Policy: "~acme.cheap"}}}
	for _, tt := range []struct {
		header string
		warn   bool
	}{{"0.05", true}, {"0.005", false}} {
		h := http.Header{}
		h.Set(HeaderMaxCostUSD, tt.header)
		got, err := o.Resolve(tn, "k", Request{Model: "auto", Headers: h})
		if err != nil {
			t.Fatal(err)
		}
		if has := slices.Contains(got.Warnings, warnMaxCost); has != tt.warn {
			t.Errorf("cap header %s: cap %d, warnings %v", tt.header, got.MaxCostPerRequestNano, got.Warnings)
		}
	}
}

// TestTenantPreferFirstThenBase: the tenant's preferences come first, the
// base's it does not repeat after them.
func TestTenantPreferFirstThenBase(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{"~acme.p": `{"extends":"default","prefer":["m@b"]}`})
	tn := config.Tenant{ID: "acme", Keys: []config.APIKey{{ID: "k", Policy: "~acme.p"}}}
	got, err := o.Resolve(tn, "k", Request{Model: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Prefer, []string{"m@b", "m@a"}) {
		t.Errorf("prefer = %v, want the tenant's m@b then the base's m@a", got.Prefer)
	}
}

// TestTenantRulesReportedApart: the base's matched rule stays
// MatchedRule; the tenant's is TenantRule.
func TestTenantRulesReportedApart(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{"~acme.p": `{"extends":"default","rules":[{"name":"mine","set":{"min_quality":0.7}}]}`})
	tn := config.Tenant{ID: "acme", Keys: []config.APIKey{{ID: "k", Policy: "~acme.p", Tags: []string{"eu"}}}}
	got, err := o.Resolve(tn, "k", Request{Model: "auto", KeyTags: []string{"eu"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.MatchedRule != "eu-keys-stay-in-eu" || got.TenantRule != "mine" {
		t.Errorf("matched_rule %q, tenant_rule %q", got.MatchedRule, got.TenantRule)
	}
}
