package glob

import (
	"math/rand/v2"
	"path"
	"strings"
	"testing"
)

// Differential test aimed at what a short random fuzz rarely reaches:
// chunks of 60-600 atoms (several state words, and the path.Match
// fallback past 511), with '/', multi-byte and invalid UTF-8 bytes,
// escapes and classes, over subjects built from the same alphabet.
func TestWideChunksAgreeWithPathMatch(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	atoms := []string{"a", "b", "/", "?", "[ab]", "[^a]", "é", `\*`, `\\`, "[é-ü]", "\xc3", "[/]"}
	subj := []string{"a", "b", "/", "é", "\xc3", "\xa9", "*", `\`, "ü", "z"}
	bad := 0
	for i := 0; i < 20000 && bad < 5; i++ {
		var p strings.Builder
		nchunks := 1 + rng.IntN(3)
		for c := range nchunks {
			if c > 0 || rng.IntN(2) == 0 {
				p.WriteString("*")
			}
			n := 1 + rng.IntN(5)
			if rng.IntN(3) == 0 {
				n = 60 + rng.IntN(540)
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
		// Subjects: a random string, and a mutation of a pattern-shaped one.
		var s strings.Builder
		for range rng.IntN(1500) {
			s.WriteString(subj[rng.IntN(len(subj))])
		}
		for _, sub := range []string{s.String(), strings.Repeat("a", rng.IntN(800)) + s.String()} {
			want, _ := path.Match(pat, sub)
			if got := g.Match(sub); got != want {
				bad++
				t.Errorf("%q (len %d) ~ subject len %d: glob %v, path.Match %v", pat[:min(len(pat), 80)], len(pat), len(sub), got, want)
			}
		}
	}
}

// Matching subjects: build the subject from the pattern so that matches
// actually happen on wide chunks.
func TestWideChunksMatchingSubjects(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	bad := 0
	for i := 0; i < 20000 && bad < 5; i++ {
		var p, s strings.Builder
		nchunks := 1 + rng.IntN(3)
		for c := range nchunks {
			if c > 0 {
				p.WriteString("*")
				for range rng.IntN(5) {
					s.WriteString([]string{"a", "x", "é"}[rng.IntN(3)])
				}
			}
			n := 1 + rng.IntN(4)
			if rng.IntN(2) == 0 {
				n = 60 + rng.IntN(500)
			}
			for range n {
				switch rng.IntN(6) {
				case 0:
					p.WriteString("?")
					s.WriteString([]string{"a", "é", "\xff"}[rng.IntN(3)])
				case 1:
					p.WriteString("[a-c]")
					s.WriteString([]string{"a", "b", "c"}[rng.IntN(3)])
				case 2:
					p.WriteString("[^a]")
					s.WriteString([]string{"b", "/", "é"}[rng.IntN(3)])
				default:
					ch := []string{"a", "x", "é"}[rng.IntN(3)]
					p.WriteString(ch)
					s.WriteString(ch)
				}
			}
		}
		sub := s.String()
		if rng.IntN(3) == 0 && len(sub) > 0 {
			k := rng.IntN(len(sub))
			sub = sub[:k] + "a" + sub[k+1:]
		}
		pat := p.String()
		g, err := Compile(pat)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := path.Match(pat, sub)
		if got := g.Match(sub); got != want {
			bad++
			t.Errorf("pattern len %d, subject len %d: glob %v, path.Match %v\n%q\n%q", len(pat), len(sub), got, want, pat, sub)
		}
	}
}

// Review round 2, A11 (reviewer A): a chunk with all 256 byte values has its 256th distinct byte at
// lit index uint8(256) == 0, read as "no atom is this byte".
func TestAllByteValuesChunk(t *testing.T) {
	var p, s strings.Builder
	for b := 0; b < 256; b++ {
		switch b {
		case '*', '?', '[', '\\':
			p.WriteByte('\\')
		}
		p.WriteByte(byte(b))
		s.WriteByte(byte(b))
	}
	g, err := Compile(p.String())
	if err != nil {
		t.Fatal(err)
	}
	want, _ := path.Match(p.String(), s.String())
	star := "*" + p.String()
	gs, _ := Compile(star)
	wantS, _ := path.Match(star, "x"+s.String())
	if g.Match(s.String()) != want || gs.Match("x"+s.String()) != wantS {
		t.Errorf("256 distinct bytes: glob %v/%v, path.Match %v/%v", g.Match(s.String()), gs.Match("x"+s.String()), want, wantS)
	}
}
