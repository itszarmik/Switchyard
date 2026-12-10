package policy

import (
	"math/rand/v2"
	"net/http"
	"slices"
	"testing"

	"switchyard/internal/config"
)

// Review round 1 (reviewer A): the property test with what its generator leaves out: the
// X-Switchyard-Profile and X-Switchyard-Max-TTFT-Ms headers, budget
// downgrades and key tags; also checks the allowed profiles.
func TestTenantPolicyNeverLooserWiderGenerator(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	rng := rand.New(rand.NewPCG(99, 7))
	bad := 0
	for i := range 3000 {
		bodies := map[string]string{"base": randomPolicy(rng, "")}
		bodies["~t.child"] = randomPolicy(rng, "base")
		o, errs := e.WithPolicies(dbPolicies(t, cfg, bodies), nil)
		if len(errs) > 0 {
			t.Fatalf("%v", errs)
		}
		tn := config.Tenant{ID: "t", Policy: "base", Keys: []config.APIKey{{ID: "k1", Policy: "~t.child"}, {ID: "k2", Policy: "~t.child"}}}
		for range 5 {
			r := randomRequest(rng)
			if rng.IntN(2) == 0 {
				http.Header(r.Headers).Set(HeaderProfile, []string{"cheap", "balanced", "quality", "fast"}[rng.IntN(4)])
			}
			if rng.IntN(2) == 0 {
				http.Header(r.Headers).Set(HeaderMaxTTFTMs, []string{"100", "5000"}[rng.IntN(2)])
			}
			if rng.IntN(2) == 0 {
				r.KeyTags = []string{"eu"}
			}
			soft := ""
			if rng.IntN(4) == 0 {
				soft = []string{"cheap", "balanced"}[rng.IntN(2)]
			}
			res := func(tt config.Tenant) (Effective, error) {
				if soft != "" {
					return o.ResolveDowngraded(tt, r.KeyID, r, soft)
				}
				return o.Resolve(tt, r.KeyID, r)
			}
			pe, perr := res(config.Tenant{ID: "t", Policy: "base"})
			got, err := res(tn)
			if perr != nil || err != nil {
				if perr != nil && err == nil {
					t.Fatalf("base refuses, tenant resolves")
				}
				continue
			}
			fail := func(what string) {
				bad++
				if bad < 4 {
					t.Errorf("case %d: %s\nbodies %v\nreq %+v soft %q\nbase %+v\ngot %+v", i, what, bodies, r, soft, pe, got)
				}
			}
			if pe.MaxCostPerRequestNano > 0 && (got.MaxCostPerRequestNano <= 0 || got.MaxCostPerRequestNano > pe.MaxCostPerRequestNano) {
				fail("cap")
			}
			if pe.Constraints.MaxTTFT > 0 && (got.Constraints.MaxTTFT <= 0 || got.Constraints.MaxTTFT > pe.Constraints.MaxTTFT) {
				fail("ttft")
			}
			if got.Constraints.MinQuality < pe.Constraints.MinQuality {
				fail("quality")
			}
			if soft != "" && got.Profile != pe.Profile {
				fail("profile under a budget downgrade")
			}
			if len(pe.AllowedProfiles) > 0 {
				for _, p := range got.AllowedProfiles {
					if !slices.Contains(pe.AllowedProfiles, p) {
						fail("allowed profiles")
					}
				}
				if len(got.AllowedProfiles) == 0 {
					fail("allowed profiles empty")
				}
			}
			for _, d := range []struct {
				id   string
				tags []string
			}{{"m@a", nil}, {"m@b", []string{"zdr"}}, {"m@c", []string{"zdr", "eu", "region_eu"}}, {"x@a", []string{"eu"}}} {
				if permits(&got, d.id, d.tags) && !permits(&pe, d.id, d.tags) {
					fail("permits " + d.id)
				}
			}
		}
	}
	if bad > 0 {
		t.Errorf("%d violations", bad)
	}
}
