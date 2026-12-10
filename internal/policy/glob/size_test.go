package glob

import (
	"runtime"
	"strings"
	"testing"
)

// A compiled pattern within the tenant caps stays small: a tenant chain
// holds up to 32 of them, and every tenant's chain is compiled. The rune
// masks of a chunk are shared by the ASCII bytes they agree on (a table
// per chunk of 128 masks took 8 KiB per chunk, 136 KiB for this pattern).
func TestCompiledPatternSize(t *testing.T) {
	pats := map[string]string{
		// 16 stars, 17 chunks of 2-range classes, '?' and distinct bytes.
		"class": strings.Repeat("[a-ce-g]?xyz*", 16) + "[h-jl-n]" + strings.Repeat("q", 40),
		"bytes": "*" + strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789", 8)[:255],
	}
	for name, p := range pats {
		if len(p) > 256 {
			t.Fatalf("%s: %d bytes", name, len(p))
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		const n = 100
		keep := make([]*Pattern, n)
		for i := range keep {
			var err error
			if keep[i], err = Compile(p); err != nil {
				t.Fatal(err)
			}
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		per := (after.HeapAlloc - before.HeapAlloc) / n
		t.Logf("%s: %d bytes held per compiled pattern", name, per)
		if per > 32<<10 {
			t.Errorf("%s: %d bytes per compiled pattern", name, per)
		}
		runtime.KeepAlive(keep)
	}
}
