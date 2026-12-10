package glob

import (
	"path"
	"strings"
	"testing"
	"time"
)

func TestMatchTable(t *testing.T) {
	for _, tt := range []struct {
		pattern, s string
		want       bool
	}{
		{"", "", true}, {"", "a", false}, {"*", "", true}, {"*", "abc", true}, {"*", "a/b", false},
		{"a*", "abc", true}, {"*c", "abc", true}, {"a*c", "abbbc", true}, {"a*c", "ab/c", false},
		{"?", "é", true}, {"?", "/", false}, {"??", "é", false}, {"a?c", "abc", true},
		{"[a-c]", "b", true}, {"[^a-c]", "b", false}, {"[^a-c]", "/", true}, {"[é]", "é", true},
		{`\*`, "*", true}, {`\*`, "a", false}, {"*.example.com", "api.example.com", true},
		{"gpt-*", "gpt-4o", true}, {"m@*", "m@a", true}, {"*@b", "m@b", true}, {"*a*b*c*", "xaxbxcx", true},
		{"*a*b*c*", "xaxcxbx", false}, {"é*", "é\xff", true}, {"?", "\xff", true}, {"[a-z]*[0-9]", "abc9", true},
	} {
		p, err := Compile(tt.pattern)
		if err != nil {
			t.Fatalf("%q: %v", tt.pattern, err)
		}
		if got := p.Match(tt.s); got != tt.want {
			t.Errorf("%q ~ %q = %v, want %v", tt.pattern, tt.s, got, tt.want)
		}
		if ok, _ := path.Match(tt.pattern, tt.s); ok != tt.want {
			t.Errorf("table entry disagrees with path.Match: %q ~ %q", tt.pattern, tt.s)
		}
	}
	for _, bad := range []string{"[", "[]", "a\\", "[a-", "[z-]"} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("Compile(%q) accepted a malformed pattern", bad)
		}
	}
}

func TestCountsAndLongPatterns(t *testing.T) {
	p, _ := Compile("a**b*[xy]?[^z]")
	if p.Stars() != 2 || p.Classes() != 2 {
		t.Errorf("stars %d classes %d", p.Stars(), p.Classes())
	}
	// A pattern wider than the stack automaton falls back to path.Match.
	long := strings.Repeat("a?", 400) + "*"
	lp, err := Compile(long)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Repeat("ab", 400) + "tail"
	if !lp.Match(s) {
		t.Error("long pattern")
	}
}

func TestMatchAllocatesNothing(t *testing.T) {
	p, _ := Compile("*a[b-d]?*é*z")
	s := strings.Repeat("xaéb", 1000)
	if n := testing.AllocsPerRun(100, func() { p.Match(s) }); n != 0 {
		t.Errorf("Match allocates %v", n)
	}
}

// TestMatchIsLinear: the reviewer's worst case for path.Match (a 255-byte
// chunk after a star over a 4 KiB value of its first byte) is a few tens
// of microseconds.
func TestMatchIsLinear(t *testing.T) {
	pat := "*" + strings.Repeat("a", 254) + "b"
	p, err := Compile(pat)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Repeat("a", 4096)
	start := time.Now()
	const n = 100
	for range n {
		if p.Match(s) {
			t.Fatal("matched")
		}
	}
	per := time.Since(start) / n
	t.Logf("worst-case 256-byte pattern over 4 KiB: %v per match", per)
	if per > 500*time.Microsecond {
		t.Errorf("%v per match", per)
	}
}

func FuzzMatchAgreesWithPathMatch(f *testing.F) {
	for _, s := range [][2]string{
		{"*", "abc"}, {"a*b?c", "axxb/c"}, {"[^a-c]*", "/x"}, {"?é*", "éé"}, {`\[*`, "[x"}, {"*?", "\xc3"},
		{"[\\]-a]", "^"}, {"*a*", "a/a"}, {"?*?", "\xe2\x82"}, {"[^é]?", "\xff\xfe"},
		// Non-ASCII subjects and classes (review round 3, A21).
		{"*[ā-ăĄ-ą]*b", "éééāb"}, {"*[^ā-ă]?[é-ê]*", "日本語éaé"}, {"*[à-ÿ][^\x00-\x7f]*", "a\xc3é\xff"},
		{"[α-ω]*[а-я]?", "λ/жж"}, {"*[\U0001F600-\U0001F64F]*", "x😀y"}, {"?[^/]*[ä]", "\xe2\x82\xacä"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, pattern, s string) {
		if len(pattern) > 300 || len(s) > 2000 {
			return
		}
		want, err := path.Match(pattern, s)
		p, cerr := Compile(pattern)
		if (err != nil) != (cerr != nil) {
			// path.Match reports a malformed pattern only when it reaches
			// the bad part; Compile always checks it against "".
			if _, e2 := path.Match(pattern, ""); (e2 != nil) != (cerr != nil) {
				t.Fatalf("%q: Compile error %v, path.Match error %v", pattern, cerr, e2)
			}
			return
		}
		if cerr != nil {
			return
		}
		if got := p.Match(s); got != want {
			t.Fatalf("%q ~ %q: glob %v, path.Match %v", pattern, s, got, want)
		}
		if n, lits := Needs(pattern); want {
			if len(s) < n {
				t.Fatalf("%q ~ %q matches, but needs %d bytes", pattern, s, n)
			}
			for b := range 256 {
				if lits[b>>6]&(1<<(b&63)) != 0 && !strings.Contains(s, string([]byte{byte(b)})) {
					t.Fatalf("%q ~ %q matches without byte %#x it needs", pattern, s, b)
				}
			}
		}
	})
}

func BenchmarkMatchWorstCase(b *testing.B) {
	p, _ := Compile("*" + strings.Repeat("a", 254) + "b")
	s := strings.Repeat("a", 4096)
	b.ReportAllocs()
	for b.Loop() {
		p.Match(s)
	}
}
