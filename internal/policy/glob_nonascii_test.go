package policy

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
)

// nonASCIIClassChain is reviewer A's chain (review round 3, A21), within
// every cap: 32 globs of 16 classes of 2 non-ASCII ranges each (32
// ranges, the cap) that a subject of 'é' never matches.
func nonASCIIClassChain() map[string]string {
	pat := "*" + strings.Repeat("[ā-ăĄ-ą]", 16) + "*b"
	var rules [4][]string
	for i := range config.MaxTenantChainGlobs {
		cond := `"when":"glob(header(\"x-a\"), \"` + pat + `\")"`
		if i%2 == 1 {
			cond = `"match":{"header":{"x-a":"` + pat + `"}}`
		}
		rules[i%4] = append(rules[i%4], `{"name":"n`+strconv.Itoa(i)+`",`+cond+`,"set":{"deny":["x@*"]}}`)
	}
	body := func(level int, extends string) string {
		return `{"extends":"` + extends + `","rules":[` + strings.Join(rules[level], ",") + `]}`
	}
	return map[string]string{
		"~corp.a": body(0, "strict"), "~corp.b": body(1, "~corp.a"),
		"~corp.c": body(2, "~corp.b"), "~corp.d": body(3, "~corp.c"),
	}
}

// Review round 3, A21: over a non-ASCII subject every byte walked every
// range of every class, 5.7 ms per Resolve for this chain; a non-ASCII
// rune now takes a binary search over each chunk's merged ranges.
func TestNonASCIIClassChainIsFast(t *testing.T) {
	e, cfg := newEngine(t, mainConfig)
	bodies := nonASCIIClassChain()
	for _, p := range dbPolicies(t, cfg, bodies) {
		if errs := config.Errors(config.CheckPolicy(cfg, p)); len(errs) > 0 {
			t.Fatalf("%s does not validate: %v", p.ID, errs[:1])
		}
	}
	o := overlay(t, e, cfg, bodies)
	h := http.Header{}
	h.Set("X-A", strings.Repeat("é", 2<<10)) // 4 KiB
	tn := config.Tenant{ID: "corp", Policy: "strict", Keys: []config.APIKey{{ID: "k", Policy: "~corp.d"}}}
	d := medianResolve(t, o, tn, "k", Request{Model: "auto", Headers: h}, 11)
	t.Logf("non-ASCII class chain: %v per Resolve", d)
	bound := 2 * time.Millisecond
	// The bound holds without the race detector; under it, timings vary
	// too much with parallel packages to assert (they are logged above).
	if !raceEnabled && d > bound {
		t.Errorf("%v per Resolve, over %v", d, bound)
	}
}
