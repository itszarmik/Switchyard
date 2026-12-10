package gateway

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
)

// Review round 3 (reviewer B's concern): what a reload holds the
// directory lock for, with 500 operator policies and 2,000 tenant
// policies (100 tenants x 20) with maximal deny lists: the directory
// build and the priming (compiling every policy and indexing its globs).
func TestPrimeLockTime(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 2,500 policies")
	}
	e := newPolicyEnv(t)
	d := *e.data
	d.Tenants = map[string]*controlplane.Tenant{}
	d.Keys = map[string]*controlplane.Key{}
	d.Policies = map[string]*controlplane.Policy{}
	add := func(id, tenant, extends, body string) {
		d.Policies[id] = &controlplane.Policy{ID: id, TenantID: tenant, Extends: extends, Body: []byte(body), Version: 1}
	}
	for i := range 500 {
		add("op"+strconv.Itoa(i), "", "gold", `{"extends":"gold","deny":["m@a","x`+strconv.Itoa(i)+`-*"],"rules":[{"name":"r","when":"stream && difficulty > 0.5","set":{"prefer":["m@b"]}}]}`)
	}
	for tn := range 100 {
		id := "t" + strconv.Itoa(tn)
		d.Tenants[id] = &controlplane.Tenant{ID: id, Policy: "op" + strconv.Itoa(tn), Version: 1}
		for p := range 20 {
			var deny []string
			for i := range config.MaxTenantListLen {
				deny = append(deny, strconv.Quote(strings.Repeat("*-", 15)+"*"+strings.Repeat("e", 180)+id+"-"+strconv.Itoa(p)+"-"+strconv.Itoa(i)))
			}
			pid := config.TenantPolicyID(id, "p"+strconv.Itoa(p))
			add(pid, id, "op"+strconv.Itoa(tn), `{"extends":"op`+strconv.Itoa(tn)+`","deny":[`+strings.Join(deny, ",")+`],"rules":[{"name":"q","match":{"header":{"x-team":"pay*"}},"set":{"max_cost_per_request_usd":"0.5"}}]}`)
		}
	}
	cfg2 := *e.cfg
	cfg2.Policies = slices.Clone(e.cfg.Policies)
	start := time.Now()
	next := controlplane.Build(controlplane.BuildOptions{Config: &cfg2, Data: &d, Previous: e.dir.Load()})
	build := time.Since(start)
	if n := len(next.Policies().Policies()); n != 2500 {
		t.Fatalf("%d policies valid", n)
	}
	st, err := e.g.Stage(&cfg2, "v2")
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	st.PrimePolicies(next.Policies())
	prime := time.Since(start)
	t.Logf("directory build %v, priming %v (%d globs indexed): %v under the directory lock", build, prime,
		st.s.policyCache.primed.Load().globs.Len(), build+prime)
}
