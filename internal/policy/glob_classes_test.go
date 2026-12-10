package policy

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
)

// classChain is a tenant chain within every cap (patterns of 243 bytes,
// 2 stars, 16 classes; 32 glob conditions; units far under 2,048) whose
// globs are character-class heavy: the bit-parallel matcher checks every
// range of every class at every position of the subject.
func classChain() map[string]string {
	cls := "[" + "abcdefghijklm" + "]"
	pat := "*" + strings.Repeat(cls, 16) + "*b"
	var rules [4][]string
	for i := range config.MaxTenantChainGlobs {
		cond := `"when":"glob(header(\"x-a\"), \"` + pat + `\")"`
		if i%2 == 1 {
			cond = `"match":{"header":{"x-a":"` + pat + `"}}`
		}
		rules[i%4] = append(rules[i%4], `{"name":"c`+strconv.Itoa(i)+`",`+cond+`,"set":{"deny":["x@*"]}}`)
	}
	body := func(level int, extends string) string {
		return `{"extends":"` + extends + `","rules":[` + strings.Join(rules[level], ",") + `]}`
	}
	return map[string]string{
		"~corp.a": body(0, "strict"), "~corp.b": body(1, "~corp.a"),
		"~corp.c": body(2, "~corp.b"), "~corp.d": body(3, "~corp.c"),
	}
}

// Review round 2, A10 (reviewer A): a class-heavy chain within the round-1
// caps cost 16 ms per request (every range of every class at every
// position). Classes are now O(1) per ASCII byte, and a tenant pattern's
// classes have at most 32 ranges in all, so the reviewer's patterns (208
// ranges each) are refused; TestWorstTenantChainResolvesFast measures the
// class-heavy shape at the limit, with and without 8,000 headers.
func TestClassHeavyTenantChainIsRefused(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	bodies := classChain()
	for _, p := range dbPolicies(t, cfg, bodies) {
		errs := config.Errors(config.CheckPolicy(cfg, p))
		if !slices.ContainsFunc(errs, func(e config.Problem) bool { return strings.Contains(e.Message, "at most 32 ranges") }) {
			t.Errorf("%s validates: %v", p.ID, errs)
		}
	}
	if _, errs := e.WithPolicies(dbPolicies(t, cfg, bodies), nil); len(errs) == 0 {
		t.Error("tenant policies with class-heavy globs compile")
	}
}

// Review round 2, A10 (headers): the reviewer's class pattern, which an
// operator may still write, on a request carrying 8,000 small headers and
// a 4 KiB value no class matches: one table lookup per byte, and one map
// lookup per header condition rather than a scan of every header name.
func TestClassHeavyOperatorGlobManyHeaders(t *testing.T) {
	_, cfg := newEngine(t, mainConfig)
	pat := "*" + strings.Repeat("[abcdefghijklm]", 16) + "*b"
	var rules []string
	for i := range 32 {
		rules = append(rules, `{"name":"c`+strconv.Itoa(i)+`","match":{"header":{"x-a":"`+pat+`"}},"set":{"deny":["x@*"]}}`)
	}
	ps := dbPolicies(t, cfg, map[string]string{"ops": `{"extends":"strict","rules":[` + strings.Join(rules, ",") + `]}`})
	e, _ := newEngine(t, mainConfig)
	o, errs := e.WithPolicies(ps, nil)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	h := http.Header{}
	for i := range 8000 {
		h["H"+strconv.Itoa(i)] = []string{""}
	}
	h.Set("X-A", strings.Repeat("z", 4<<10))
	d := medianResolve(t, o, config.Tenant{ID: "corp", Policy: "ops"}, "", Request{Model: "auto", Headers: h}, 11)
	t.Logf("32 class-heavy operator header globs, 8,000 headers: %v per Resolve", d)
	bound := 2 * time.Millisecond
	// The bound holds without the race detector; under it, timings vary
	// too much with parallel packages to assert (they are logged above).
	if !raceEnabled && d > bound {
		t.Errorf("%v per Resolve, over %v", d, bound)
	}
}
