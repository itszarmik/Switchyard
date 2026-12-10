package policy

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
)

// Review round 1, A3: what tenant-written rules cost on every request is
// bounded: patterns of at most 256 bytes and 16 stars, values over 4 KiB
// that never match a tenant's glob, a linear-time matcher, and a budget of
// glob conditions and evaluation units per chain checked when a policy is
// stored.

// reviewerA3Bodies are reviewer A's chain: three tenant policies of 58
// rules each globbing a header against a 992-byte pattern.
func reviewerA3Bodies(patLen int) map[string]string {
	pat := "*" + strings.Repeat("a", patLen-2) + "b"
	body := func(extends string) string {
		var rules []string
		for i := range 58 {
			rules = append(rules, `{"name":"r`+strconv.Itoa(len(extends))+`-`+strconv.Itoa(i)+`","when":"glob(header(\"x-a\"), \"`+pat+`\")","set":{"deny":["x@*"]}}`)
		}
		return `{"extends":"` + extends + `","rules":[` + strings.Join(rules, ",") + `]}`
	}
	return map[string]string{"~corp.a": body("strict"), "~corp.b": body("~corp.a"), "~corp.slow": body("~corp.b")}
}

// medianResolve returns the median time of n Resolves.
func medianResolve(t *testing.T, o *Engine, tn config.Tenant, key string, r Request, n int) time.Duration {
	t.Helper()
	ds := make([]time.Duration, n)
	for i := range ds {
		start := time.Now()
		if _, err := o.Resolve(tn, key, r); err != nil {
			t.Fatal(err)
		}
		ds[i] = time.Since(start)
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	return ds[n/2]
}

func TestTenantGlobCostIsBounded(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	// The reviewer's chain no longer validates: its patterns are too long
	// (and a tenant policy with one does not even compile).
	for _, p := range dbPolicies(t, cfg, reviewerA3Bodies(992)) {
		errs := config.Errors(config.CheckPolicy(cfg, p))
		if len(errs) == 0 || !strings.Contains(errs[0].Message, "at most 256 bytes") {
			t.Errorf("%s validates: %v", p.ID, errs)
		}
	}
	if _, errs := e.WithPolicies(dbPolicies(t, cfg, reviewerA3Bodies(992)), nil); len(errs) != 3 {
		t.Errorf("tenant policies with over-long patterns compile: %v", errs)
	}
	// With patterns at the limit, the chain is over the rule budget; even
	// stored without validation, a 60 KiB header is over what a tenant's
	// glob reads, so the chain resolves at once (it took 12.5 s).
	bodies := reviewerA3Bodies(256)
	for _, p := range dbPolicies(t, cfg, bodies) {
		if errs := config.Errors(config.CheckPolicy(cfg, p)); p.ID == "~corp.slow" && (len(errs) == 0 || errs[0].Path != "rules") {
			t.Errorf("%s is within the budget: %v", p.ID, errs)
		}
	}
	o := overlay(t, e, cfg, bodies)
	h := http.Header{}
	h.Set("X-A", strings.Repeat("a", 60<<10))
	tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: "~corp.slow"}}}
	if d := medianResolve(t, o, tn, "k", Request{Model: "auto", Headers: h}, 21); d > 20*time.Millisecond {
		t.Errorf("reviewer A's chain resolves in %v", d)
	} else {
		t.Logf("reviewer A's chain (174 rules, 60 KiB header): %v per Resolve", d)
	}
}

// Pattern shapes of the worst-case tests: each 256 bytes and within the
// tenant caps, and never matching the all-'a' 4 KiB header value.
var worstShapes = map[string]string{
	// One star, then a run the value almost matches.
	"literal": "*" + strings.Repeat("a", 254) + "b",
	// Sixteen stars between runs of the value's byte.
	"star": strings.Repeat("*"+strings.Repeat("a", 14), 16) + strings.Repeat("a", 15) + "b",
	// Sixteen classes of two ranges (32 ranges), matching the value's
	// byte, then the byte that fails.
	"class": "*" + strings.Repeat("[a-ce-g]", 16) + strings.Repeat("a", 126) + "b",
	// Sixteen classes of two non-ASCII ranges, for the non-ASCII
	// subjects (review round 3, A21).
	"nonascii": "*" + strings.Repeat("[ā-ăĄ-ą]", 16) + strings.Repeat("a", 62) + "b",
	// A mix of classes, '?', stars and literals.
	"mixed": "*" + strings.Repeat("[a-c]?a*", 15) + strings.Repeat("a", 134) + "b",
}

// worstChain returns the most expensive tenant chain of the shape that
// validates: four tenant policies over strict whose rules use the whole
// budget (32 glob conditions of the shape, alternating when globs and
// match.header globs, all failing), each with a maximal deny list (64
// entries of 256-byte patterns of the shape), and the rest of the
// evaluation units in long when expressions.
func worstChain(t testing.TB, cfg *config.Config, shape string) map[string]string {
	pat := worstShapes[shape]
	var rules [4][]string
	for i := range config.MaxTenantChainGlobs {
		cond := `"when":"glob(header(\"x-a\"), \"` + pat + `\")"`
		if i%2 == 1 {
			cond = `"match":{"header":{"x-a":"` + pat + `"}}`
		}
		rules[i%4] = append(rules[i%4], `{"name":"g`+strconv.Itoa(i)+`",`+cond+`}`)
	}
	deny := make([]string, config.MaxTenantListLen)
	denyOf := func(pat string) {
		for i := range deny {
			deny[i] = strconv.Quote(pat[:250] + strconv.Itoa(i))
		}
	}
	denyOf(pat)
	body := func(level int, extends string) string {
		list := ""
		if level == 0 {
			list = `"deny":[` + strings.Join(deny, ",") + `],`
		}
		return `{"extends":"` + extends + `",` + list + `"rules":[` + strings.Join(rules[level], ",") + `]}`
	}
	bodies := func() map[string]string {
		return map[string]string{
			"~corp.a": body(0, "strict"), "~corp.b": body(1, "~corp.a"),
			"~corp.c": body(2, "~corp.b"), "~corp.d": body(3, "~corp.c"),
		}
	}
	cost := func() int {
		for _, p := range dbPolicies(t, cfg, bodies()) {
			if p.ID == "~corp.d" {
				_, u := config.TenantRuleCost(p)
				return u
			}
		}
		return 0
	}
	if cost() > config.MaxTenantChainUnits {
		// Class ranges count into the budget: 64 class-heavy entries do
		// not fit beside 32 class-heavy globs, so the list is literal.
		denyOf(worstShapes["literal"])
	}
	long := strings.TrimSuffix(strings.Repeat("stream && ", 63), " && ") // 125 nodes, false when not streaming
	for i := 0; len(rules[i%4]) < 64; i++ {
		level := i % 4
		rules[level] = append(rules[level], `{"name":"u`+strconv.Itoa(i)+`","when":"`+long+`"}`)
		if cost() > config.MaxTenantChainUnits {
			rules[level] = rules[level][:len(rules[level])-1]
			break
		}
	}
	return bodies()
}

func TestWorstTenantChainResolvesFast(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	// Subjects of 4 KiB, the longest a tenant glob reads: ASCII, a
	// non-ASCII rune, mixed scripts, and invalid UTF-8 (review round 3,
	// A21: every non-ASCII byte decodes a rune and checks the classes).
	subjects := map[string]string{
		"ascii":   strings.Repeat("a", 4<<10),
		"é":       strings.Repeat("é", 2<<10),
		"mixed":   strings.Repeat("aé日😀", 4<<10/10),
		"invalid": strings.Repeat("\xff\xc3", 2<<10),
	}
	for _, shape := range []string{"literal", "star", "class", "mixed", "nonascii"} {
		bodies := worstChain(t, cfg, shape)
		for _, p := range dbPolicies(t, cfg, bodies) {
			if errs := config.Errors(config.CheckPolicy(cfg, p)); len(errs) > 0 {
				t.Fatalf("%s: %s does not validate: %v", shape, p.ID, errs)
			}
			if p.ID == "~corp.d" {
				g, u := config.TenantRuleCost(p)
				t.Logf("%s: %d rules, %d glob conditions, %d evaluation units, deny list of %d", shape, len(p.Rules), g, u, len(p.Deny))
			}
		}
		o := overlay(t, e, cfg, bodies)
		tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: "~corp.d"}}}
		for _, sub := range []string{"ascii", "é", "mixed", "invalid"} {
			for _, many := range []bool{false, true} {
				h := http.Header{}
				if many {
					for i := range 8000 {
						h["H"+strconv.Itoa(i)] = []string{""}
					}
				}
				h.Set("X-A", subjects[sub])
				d := medianResolve(t, o, tn, "k", Request{Model: "auto", Headers: h}, 21)
				t.Logf("%s over %s, 8,000 headers %v: the most expensive tenant chain that validates resolves in %v", shape, sub, many, d)
				bound := 2 * time.Millisecond // without the race detector, on the build machine
				// The bound holds without the race detector; under it, timings vary
				// too much with parallel packages to assert (they are logged above).
				if !raceEnabled && d > bound {
					t.Errorf("%s worst tenant chain over %s: %v per Resolve, over %v", shape, sub, d, bound)
				}
			}
		}
	}
	// One more glob is refused.
	over := worstChain(t, cfg, "literal")
	over["~corp.d"] = strings.Replace(over["~corp.d"], `"rules":[`, `"rules":[{"name":"extra","when":"glob(model, \"x*\")"},`, 1)
	for _, p := range dbPolicies(t, cfg, over) {
		if p.ID != "~corp.d" {
			continue
		}
		if errs := config.Errors(config.CheckPolicy(cfg, p)); len(errs) == 0 || errs[0].Path != "rules" {
			t.Errorf("a chain over the budget validates: %v", errs)
		}
	}
}

func TestTenantPatternLimits(t *testing.T) {
	_, cfg := newEngine(t, mainConfig)
	for _, tt := range []struct{ body, path, msg string }{
		{`{"extends":"strict","rules":[{"name":"r","match":{"model":"` + strings.Repeat("a", 257) + `"}}]}`, "rules[0].match.model", "at most 256 bytes"},
		{`{"extends":"strict","rules":[{"name":"r","match":{"header":{"x-a":"` + strings.Repeat("*a", 17) + `"}}}]}`, "rules[0].match.header.x-a", "at most 16 runs of *"},
		{`{"extends":"strict","rules":[{"name":"r","match":{"tags":{"t":"` + strings.Repeat("[ab]", 17) + `"}}}]}`, "rules[0].match.tags.t", "at most 16 character classes"},
		{`{"extends":"strict","rules":[{"name":"r","when":"glob(model, \"` + strings.Repeat("*a", 17) + `\")"}]}`, "rules[0].when", "at most 16 runs of *"},
		{`{"extends":"strict","deny":["` + strings.Repeat("a", 257) + `"]}`, "deny[0]", "at most 256 bytes"},
	} {
		ps := dbPolicies(t, cfg, map[string]string{"~corp.p": tt.body})
		errs := config.Errors(config.CheckPolicy(cfg, ps[0]))
		if len(errs) == 0 || errs[0].Path != tt.path || !strings.Contains(errs[0].Message, tt.msg) {
			t.Errorf("%s: %v, want %s: %s", tt.path, errs, tt.path, tt.msg)
		}
	}
	// An operator policy keeps unbounded patterns (operator-written).
	ps := dbPolicies(t, cfg, map[string]string{"ops": `{"extends":"strict","rules":[{"name":"r","match":{"model":"` + strings.Repeat("a", 300) + `"}}]}`})
	if errs := config.Errors(config.CheckPolicy(cfg, ps[0])); len(errs) > 0 {
		t.Errorf("an operator policy's long pattern is refused: %v", errs)
	}
}

// TestTenantGlobSubjectLimit: a tenant's glob never matches a value over
// 4 KiB (header, model, tags, glob() in when), nor a header whose values
// add up to more; the operator's rules still do.
func TestTenantGlobSubjectLimit(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	o := overlay(t, e, cfg, map[string]string{
		"~corp.h": `{"extends":"strict","rules":[{"name":"h","match":{"header":{"x-a":"a*"}},"set":{"max_cost_per_request_usd":"0.01"}}]}`,
		"~corp.w": `{"extends":"strict","rules":[{"name":"w","when":"glob(header(\"x-a\"), \"a*\")","set":{"max_cost_per_request_usd":"0.01"}}]}`,
		"ops":     `{"extends":"strict","rules":[{"name":"h","match":{"header":{"x-a":"a*"}},"set":{"max_cost_per_request_usd":"0.01"}}]}`,
	})
	capped := func(policy, value string, values int) bool {
		h := http.Header{}
		for range values {
			h.Add("X-A", value)
		}
		tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: policy}}}
		if policy == "ops" {
			tn = config.Tenant{ID: "corp", Policy: "ops"}
		}
		eff, err := o.Resolve(tn, "k", Request{Model: "auto", Headers: h})
		if err != nil {
			t.Fatal(err)
		}
		return eff.MaxCostPerRequestNano == 10_000_000
	}
	small, big := strings.Repeat("a", 4096), strings.Repeat("a", 4097)
	for _, id := range []string{"~corp.h", "~corp.w"} {
		if !capped(id, small, 1) || capped(id, big, 1) {
			t.Errorf("%s: a 4 KiB value must match and a longer one must not", id)
		}
	}
	if capped("~corp.h", strings.Repeat("a", 1024), 5) {
		t.Error("~corp.h: values adding up to over 4 KiB matched")
	}
	if !capped("ops", big, 1) {
		t.Error("the operator's rule is bounded too")
	}
}
