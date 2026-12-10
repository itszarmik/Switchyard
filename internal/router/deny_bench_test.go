package router

import (
	"strconv"
	"strings"
	"testing"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
)

// maxTenantDeny is the longest deny list a tenant may write (review round
// 2, A14): 64 patterns within the tenant caps (at most 256 bytes and 16
// stars) that path.Match tries at every position of a deployment id and
// that match none.
func maxTenantDeny() []string {
	var deny []string
	for i := range config.MaxTenantListLen {
		deny = append(deny, strings.Repeat("*-", 15)+"*"+strings.Repeat("e", 200)+strconv.Itoa(i))
	}
	return deny
}

// BenchmarkDecideMaxTenantDenyExampleCatalog is one auto decision over
// the example configuration's catalog under a maximal tenant deny list,
// which the router checks against every deployment.
func BenchmarkDecideMaxTenantDenyExampleCatalog(b *testing.B) {
	snap, err := config.Load("../../configs/switchyard.example.yaml", config.LoadOptions{SecretPlaceholders: true})
	if err != nil {
		b.Fatal(err)
	}
	cat, err := catalog.New(snap.Config())
	if err != nil {
		b.Fatal(err)
	}
	benchDeny(b, New(cat, newTracker(), config.Routing{}), autoInput())
}

// BenchmarkDecideMaxTenantDeny200 is the same over the 200-deployment
// benchmark catalog.
func BenchmarkDecideMaxTenantDeny200(b *testing.B) {
	benchDeny(b, New(benchCatalog(b), newTracker(), config.Routing{}), benchInput())
}

func benchDeny(b *testing.B, r *Router, in Input) {
	for _, tc := range []struct {
		name string
		deny []string
	}{{"base", in.Policy.Deny}, {"max-tenant-deny", append(in.Policy.Deny, maxTenantDeny()...)}} {
		in := in
		in.Policy.Deny = tc.deny
		in.Globs = r.indexGlobs(listGlobs(in.Policy.Deny, in.Policy.Prefer), nil)
		b.Run(tc.name, func(b *testing.B) {
			if _, err := r.Decide(in); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := r.Decide(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// listGlobs passes the globs of lists, as Engine.Globs does a policy's.
func listGlobs(lists ...[]string) func(func(string)) {
	return func(f func(string)) {
		for _, l := range lists {
			for _, g := range l {
				f(g)
			}
		}
	}
}
