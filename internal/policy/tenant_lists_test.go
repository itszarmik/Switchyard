package policy

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
)

// Review round 2, A14 (reviewer A): a tenant's lists were bounded only by
// the 64 KiB body, and tightening took their union in quadratic time: a
// deny list of about 6,000 globs cost tens of milliseconds per Resolve.
// A list a tenant writes now has at most 64 entries (each counted into
// the chain's evaluation units), and the union is linear in the lists'
// lengths, so even such a policy stored before the cap resolves fast.
func TestLongTenantListsAreRefusedAndLinear(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	var deny []string
	for i := 0; ; i++ {
		deny = append(deny, strconv.Quote("x@"+strconv.Itoa(i)))
		if len(strings.Join(deny, ",")) > 60<<10 {
			break
		}
	}
	bodies := map[string]string{"~corp.d": `{"extends":"strict","deny":[` + strings.Join(deny, ",") + `]}`}
	for _, p := range dbPolicies(t, cfg, bodies) {
		errs := config.Errors(config.CheckPolicy(cfg, p))
		if !slices.ContainsFunc(errs, func(e config.Problem) bool { return strings.Contains(e.Message, "at most 64 entries") }) {
			t.Errorf("a deny list of %d entries validates: %v", len(deny), errs)
		}
	}
	o := overlay(t, e, cfg, bodies)
	tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: "~corp.d"}}}
	d := medianResolve(t, o, tn, "k", Request{Model: "auto"}, 11)
	t.Logf("%d deny globs stored without validation: %v per Resolve", len(deny), d)
	bound := 2 * time.Millisecond
	// The bound holds without the race detector; under it, timings vary
	// too much with parallel packages to assert (they are logged above).
	if !raceEnabled && d > bound {
		t.Errorf("a tenant deny list of %d entries: %v per Resolve, over %v", len(deny), d, bound)
	}
}

// Rule set lists and the other top-level lists are capped too; 64
// entries validate.
func TestTenantListCap(t *testing.T) {
	_, cfg := newEngine(t, mainConfig)
	list := func(n int) string {
		var l []string
		for i := range n {
			l = append(l, strconv.Quote("x@"+strconv.Itoa(i)))
		}
		return "[" + strings.Join(l, ",") + "]"
	}
	tags := func(n int) string {
		var l []string
		for i := range n {
			l = append(l, strconv.Quote("t"+strconv.Itoa(i)))
		}
		return "[" + strings.Join(l, ",") + "]"
	}
	for _, tt := range []struct {
		body, path string
	}{
		{`{"extends":"strict","deny":` + list(65) + `}`, "deny"},
		{`{"extends":"strict","prefer":` + list(65) + `}`, "prefer"},
		{`{"extends":"strict","allow":` + list(65) + `}`, "allow"},
		{`{"extends":"strict","require_tags":` + tags(65) + `}`, "require_tags"},
		{`{"extends":"strict","rules":[{"name":"r","when":"stream","set":{"deny":` + list(65) + `}}]}`, "rules[0].set.deny"},
		{`{"extends":"strict","rules":[{"name":"r","when":"stream","set":{"require_tags":` + tags(65) + `}}]}`, "rules[0].set.require_tags"},
		{`{"extends":"strict","deny":` + list(64) + `,"rules":[{"name":"r","when":"stream","set":{"deny":` + list(64) + `}}]}`, ""},
	} {
		for _, p := range dbPolicies(t, cfg, map[string]string{"~corp.a": tt.body}) {
			errs := config.Errors(config.CheckPolicy(cfg, p))
			switch {
			case tt.path == "" && len(errs) > 0:
				t.Errorf("64 entries: %v", errs)
			case tt.path != "" && !slices.ContainsFunc(errs, func(e config.Problem) bool {
				return e.Path == tt.path && strings.Contains(e.Message, "at most 64 entries")
			}):
				t.Errorf("%s: 65 entries: %v", tt.path, errs)
			}
		}
	}
}

func TestUnionAgrees(t *testing.T) {
	seq := func(p string, n int) []string {
		var out []string
		for i := range n {
			out = append(out, p+strconv.Itoa(i))
		}
		return out
	}
	for _, tt := range [][2][]string{
		{nil, nil}, {{"a"}, nil}, {nil, {"a", "a"}}, {{"a", "b"}, {"b", "c", "c"}}, {{"a", "a"}, {"a"}},
		{seq("p", 40), append(seq("p", 20), seq("q", 40)...)}, {nil, append(seq("q", 40), seq("q", 40)...)},
	} {
		list, set := unionList(tt[0], tt[1]), unionSet(tt[0], tt[1])
		if !slices.Equal(list, set) {
			t.Errorf("union(%q, %q): list %q, set %q", tt[0], tt[1], list, set)
		}
		if !slices.Equal(union(tt[0], tt[1]), list) {
			t.Errorf("union(%q, %q) = %q", tt[0], tt[1], union(tt[0], tt[1]))
		}
	}
}
