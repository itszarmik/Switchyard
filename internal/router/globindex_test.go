package router

import (
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
)

// The index's matches agree with path.Match for every deployment of a
// Router and of an overlay's view (whose own deployments are matched
// directly), for globs it holds and globs it lacks.
func TestGlobIndexAgreesWithMatch(t *testing.T) {
	r := New(benchCatalog(t), nil, config.Routing{})
	var extra []*catalog.Deployment
	for _, m := range r.cat.Models()[:2] {
		extra = append(extra, &catalog.Deployment{ID: m.ID + "@~t.e", Model: m, Provider: "~t.e", ProviderType: "openai", Capabilities: m.Capabilities})
	}
	o := r.NewOverlay(extra, nil, nil)
	indexed := []string{"*", "model-1*@*", "*@prov3", "*@~*", "model-0?@prov[0-3]", "[", "model-42@prov7", "x", strings.Repeat("*-", 15) + "*" + strings.Repeat("e", 200)}
	ix := r.indexGlobs(listGlobs(indexed), nil)
	if ox := o.view.indexGlobs(listGlobs(indexed), nil); ox.router != r {
		t.Fatal("an overlay's view indexes its own deployments")
	}
	globs := append(slices.Clone(indexed), "model-2*@*", "*@prov[4-7]") // not indexed
	for _, view := range []*Router{r, &o.view} {
		n := len(r.deps)
		if view != r {
			n += len(view.deps)
		}
		lb := &listBits{base: len(r.deps)}
		for _, g := range globs {
			lb.deny = append(lb.deny, ix.bits(g))
		}
		for i := range n {
			id := view.dep(i).d.ID
			m := depMatch{lb: lb, i: i, id: id}
			for k, g := range globs {
				if got, want := m.match(globs, lb.deny, k), match(g, id); got != want {
					t.Errorf("glob %q, deployment %d %q: %v, want %v", g, i, id, got, want)
				}
			}
		}
	}
	// Reuse: a new index over the same deployments keeps prev's sets.
	if ix2 := r.indexGlobs(listGlobs(indexed), ix); ix2.Len() != ix.Len() {
		t.Errorf("reindexed %d globs, had %d", ix2.Len(), ix.Len())
	}
	// An index of another Router is not used.
	other := New(benchCatalog(t), nil, config.Routing{})
	in := benchInput()
	in.Globs = ix
	if lb := other.listsFor(ix, &in.Policy); lb != nil {
		t.Error("another Router's index was used")
	}
}

// policyLists returns n tenant policies' deny and prefer lists, each 64
// distinct patterns within the tenant caps, distinct across policies: 20
// policies (control_plane.policies.max_per_tenant) give 2,560 globs.
func policyLists(n int) [][2][]string {
	out := make([][2][]string, n)
	for p := range n {
		for i := range config.MaxTenantListLen {
			tail := strconv.Itoa(p) + "-" + strconv.Itoa(i)
			out[p][0] = append(out[p][0], strings.Repeat("*-", 15)+"*"+strings.Repeat("e", 200)+tail)
			out[p][1] = append(out[p][1], strings.Repeat("*-", 15)+"*"+strings.Repeat("f", 200)+tail)
		}
	}
	return out
}

// listsIndex indexes every list of lists on r.
func listsIndex(r *Router, lists [][2][]string) *GlobIndex {
	return r.indexGlobs(func(f func(string)) {
		for _, l := range lists {
			for _, g := range append(l[0], l[1]...) {
				f(g)
			}
		}
		for _, g := range benchInput().Policy.Deny {
			f(g)
		}
	}, nil)
}

// decisions runs rounds of decisions, one per policy in turn, from g
// goroutines, with ix, and returns the mean wall time per decision.
func decisions(t *testing.T, r *Router, ix *GlobIndex, lists [][2][]string, g, rounds int) time.Duration {
	in := benchInput()
	in.Globs = ix
	var wg sync.WaitGroup
	start := time.Now()
	for w := range g {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range rounds {
				l := lists[(k+w)%len(lists)]
				in := in
				in.Policy.Deny = append(append([]string{}, in.Policy.Deny...), l[0]...)
				in.Policy.Prefer = l[1]
				if _, err := r.Decide(in); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	return time.Since(start) / time.Duration(g*rounds)
}

// Review round 3, A20 (reviewer A): one tenant's 20 policies (2,560
// distinct globs) kept the round-2 glob cache thrashing, so decisions,
// rotating across them from 8 goroutines, were slower than with no cache
// at all. The index is built with the policies, and a decision only reads
// it.
func TestGlobIndexPolicyRotation(t *testing.T) {
	lists := policyLists(20)
	r := New(benchCatalog(t), newTracker(), config.Routing{})
	ix := listsIndex(r, lists)
	decisions(t, r, ix, lists, 1, 40) // warm up
	decisions(t, r, nil, lists, 1, 40)
	with := decisions(t, r, ix, lists, 8, 40)
	without := decisions(t, r, nil, lists, 8, 40)
	t.Logf("8 goroutines, rotating 20 tenant policies: %v per decision with the index, %v without", with, without)
	if with > without {
		t.Errorf("the index makes decisions slower: %v vs %v", with, without)
	}
}

// tenantDeny returns a maximal tenant deny list (64 patterns within the
// tenant caps, matching nothing) unique to tenant n.
func tenantDeny(n int) []string {
	var deny []string
	for i := range config.MaxTenantListLen {
		deny = append(deny, strings.Repeat("*-", 15)+"*"+strings.Repeat("e", 190)+"t"+strconv.Itoa(n)+"x"+strconv.Itoa(i))
	}
	return deny
}

// Review round 3, B21 (reviewer B): 17 or more tenants with maximal deny
// lists (64 x 17 = 1,088 globs) kept the round-2 cache thrashing, 5.9-6.5
// ms per decision for every tenant. With the index, a decision under any
// of 20 tenants' lists in turn stays under 0.5 ms.
func TestGlobIndexManyTenants(t *testing.T) {
	r := New(benchCatalog(t), newTracker(), config.Routing{})
	in := benchInput()
	base := in.Policy.Deny
	var all []string
	for n := range 20 {
		all = append(all, tenantDeny(n)...)
	}
	in.Globs = r.indexGlobs(listGlobs(base, in.Policy.Prefer, all), nil)
	decide := func(n int) time.Duration {
		in := in
		in.Policy.Deny = append(append([]string(nil), base...), tenantDeny(n)...)
		start := time.Now()
		if _, err := r.Decide(in); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	for n := range 20 {
		decide(n)
	}
	const rounds = 200
	ds := make([]time.Duration, rounds)
	for k := range ds {
		ds[k] = decide(k % 20)
	}
	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	mean := sum / rounds
	t.Logf("20 tenants' maximal deny lists in turn: %v per decision", mean)
	bound := 500 * time.Microsecond
	// The bound holds without the race detector; under it, timings vary
	// too much with parallel packages to assert (they are logged above).
	if !raceEnabled && mean > bound {
		t.Errorf("%v per decision, over %v", mean, bound)
	}
}

// TestGlobIndexSize reports what an index of 500 operator and 2,000 tenant
// policies (100 tenants x 20) costs over the 200-deployment catalog, each
// policy with maximal distinct lists (allow, deny and prefer, 64 entries
// each: 480,000 globs): its memory and build time, for long globs no
// deployment id is long enough for, and for short star- and class-heavy
// globs that must be matched against every id.
func TestGlobIndexSize(t *testing.T) {
	if testing.Short() {
		t.Skip("builds large indexes")
	}
	r := New(benchCatalog(t), nil, config.Routing{})
	shapes := map[string]func(p, l, i int) string{
		"long": func(p, l, i int) string {
			return strings.Repeat("*-", 15) + "*" + strings.Repeat("efg"[l:l+1], 200) + strconv.Itoa(p) + "-" + strconv.Itoa(i)
		},
		"short": func(p, l, i int) string {
			return strings.Repeat("*[a-z]", 8) + "*" + strconv.Itoa(p*1000+l*100+i)
		},
	}
	for _, name := range []string{"long", "short"} {
		shape := shapes[name]
		globs := func(f func(string)) {
			for p := range 2500 {
				for l := range 3 {
					for i := range config.MaxTenantListLen {
						f(shape(p, l, i))
					}
				}
			}
		}
		start := time.Now()
		ix := r.indexGlobs(globs, nil)
		build := time.Since(start)
		start = time.Now()
		ix2 := r.indexGlobs(globs, ix)
		rebuild := time.Since(start)
		t.Logf("%s globs: %d globs, %d distinct sets, about %d KiB beyond the glob strings; built in %v on %d CPUs, rebuilt from the previous index in %v",
			name, ix.Len(), len(ix.sets), ix.Bytes()>>10, build, runtime.GOMAXPROCS(0), rebuild)
		runtime.KeepAlive(ix2)
	}
}
