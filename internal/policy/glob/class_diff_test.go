package glob

import (
	"math/rand/v2"
	"path"
	"strings"
	"testing"
)

// Review round 3 (reviewer A): class-heavy differential over the new ASCII masks: classes that
// span ASCII and non-ASCII, contain '/', are negated or escaped, next to
// '?' (which shares masks with classes), over subjects with every ASCII
// byte, DEL, invalid bytes and multi-byte runes, in narrow and wide chunks.
func TestClassMasksAgreeWithPathMatch(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 9))
	atoms := []string{"?", "[^/]", "[/]", "[!-~]", "[a-é]", `[\]-a]`, "[^a-z]", "[\x00-\x1f]", "[^\x7f]", "[\u0080-\U0010ffff]",
		"[^é]", "[ -/]", "a", "/", "é", `\[`, "[a]", "[^a]", "[\\\\]"}
	bad := 0
	for i := 0; i < 30000 && bad < 5; i++ {
		var p strings.Builder
		for c := range 1 + rng.IntN(3) {
			if c > 0 || rng.IntN(2) == 0 {
				p.WriteString("*")
			}
			n := 1 + rng.IntN(6)
			if rng.IntN(4) == 0 {
				n = 60 + rng.IntN(200)
			}
			for range n {
				p.WriteString(atoms[rng.IntN(len(atoms))])
			}
		}
		if rng.IntN(3) == 0 {
			p.WriteString("*")
		}
		pat := p.String()
		g, err := Compile(pat)
		if err != nil {
			continue
		}
		var s strings.Builder
		for range rng.IntN(600) {
			switch rng.IntN(4) {
			case 0:
				s.WriteByte(byte(rng.IntN(256)))
			case 1:
				s.WriteString([]string{"é", "ü", "€", "\U0001F600", "/", "a"}[rng.IntN(6)])
			default:
				s.WriteByte(byte(rng.IntN(128)))
			}
		}
		sub := s.String()
		want, _ := path.Match(pat, sub)
		if got := g.Match(sub); got != want {
			bad++
			t.Errorf("%q ~ %q: glob %v, path.Match %v", pat, sub, got, want)
		}
	}
}

// Matching subjects built from class-heavy patterns.
func TestClassMasksMatching(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 13))
	type at struct{ pat, ok, no string }
	atoms := []at{{"[^/]", "x", "/"}, {"[/]", "/", "x"}, {"[a-é]", "c", "ü"}, {"[^a-z]", "/", "q"}, {"?", "é", "/"},
		{"[\u0080-\U0010ffff]", "€", "a"}, {"[ -/]", "/", "0"}, {"[^é]", "\xff", "é"}}
	bad := 0
	for i := 0; i < 30000 && bad < 5; i++ {
		var p, s strings.Builder
		for c := range 1 + rng.IntN(3) {
			if c > 0 {
				p.WriteString("*")
				for range rng.IntN(4) {
					s.WriteString([]string{"a", "é", "z"}[rng.IntN(3)])
				}
			}
			n := 1 + rng.IntN(5)
			if rng.IntN(3) == 0 {
				n = 60 + rng.IntN(150)
			}
			for range n {
				a := atoms[rng.IntN(len(atoms))]
				p.WriteString(a.pat)
				if rng.IntN(40) == 0 {
					s.WriteString(a.no)
				} else {
					s.WriteString(a.ok)
				}
			}
		}
		pat, sub := p.String(), s.String()
		g, err := Compile(pat)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := path.Match(pat, sub)
		if got := g.Match(sub); got != want {
			bad++
			t.Errorf("glob %v, path.Match %v\n%q\n%q", got, want, pat, sub)
		}
	}
}
