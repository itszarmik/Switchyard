// Package glob matches path.Match patterns, with path.Match's exact
// results, in time linear in the subject.
//
// path.Match splits a pattern into star-separated chunks and places each
// chunk at the earliest position where it matches (the last chunk at the
// earliest position where it matches through the end of the subject),
// never revisiting an earlier chunk. Its cost is O(len(subject) ×
// len(pattern)): trying a chunk at each position can re-read up to the
// chunk's length. A 256-byte pattern over a 4 KiB header value is about a
// million byte comparisons, too many for rules that tenants write and
// every request evaluates (DESIGN §13.2).
//
// Compile keeps path.Match's semantics, chunk placement included, but
// finds each chunk's earliest matching position with a bit-parallel pass
// that runs right to left over a bounded block of the subject: bit k of
// the state at position p says "atoms k.. of the chunk match from p". A
// chunk of m atoms needs ⌈(m+1)/64⌉ words per position, so matching costs
// O((len(subject) + len(pattern)) × ⌈m/64⌉) word operations and allocates
// nothing. FuzzMatchAgreesWithPathMatch checks agreement with path.Match.
package glob

import (
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// maxWords is the widest chunk Match runs on the stack (511 atoms); a
// pattern with a wider chunk is matched with path.Match.
const maxWords = 8

// atom kinds.
const (
	kindByte  = iota // one literal byte
	kindAny          // '?': one rune other than '/'
	kindClass        // '[...]': one rune in, or not in, the class
)

// class is a character class: its ranges and whether it is negated.
type class struct {
	negated bool
	lo, hi  []rune
}

func (c *class) matches(r rune) bool {
	in := false
	for i := range c.lo {
		if c.lo[i] <= r && r <= c.hi[i] {
			in = true
			break
		}
	}
	return in != c.negated
}

type atom struct {
	kind int
	b    byte
	cls  int // index in chunk.classes
}

// chunk is a star-free run of atoms, as path.Match's scanChunk splits a
// pattern, with the bit masks of its atoms.
type chunk struct {
	// star says a star (one or more '*') precedes the chunk.
	star  bool
	atoms []atom
	words int
	// The mask lit[(litIdx[b]-1)*words:][:words] has bit k set when atom
	// k is the byte b (litIdx 0: no atom is b); any the '?' atoms;
	// classBit the bit of each class, in classes order.
	litIdx [256]uint16
	// lit and runeMask hold masks of words words each, so that a narrow
	// chunk holds 8 bytes per mask rather than a whole state.
	lit      []uint64
	any      state
	classes  []class
	classBit []int
	// The mask runeMask[(runeIdx[b]-1)*words:][:words] has the rune atoms
	// ('?' and classes) that match the ASCII byte b (runeIdx 0: none),
	// precomputed so that a class costs O(1) per ASCII byte; a non-ASCII rune falls
	// back to the classes' ranges (review round 2, A10). Bytes share their
	// mask: a pattern's ranges split the ASCII bytes into few sets, so a
	// chunk holds a few masks rather than 128. runes says the chunk has
	// rune atoms.
	runes    bool
	runeIdx  [128]uint8
	runeMask []uint64
	// points are the sorted runes at which some rune atom's membership
	// changes (each class range's ends, and '/' for '?'), and the mask
	// pointMask[j*words:][:words] has the rune atoms that match every rune
	// r with j points at or below it: a non-ASCII rune takes a binary
	// search over the chunk's merged ranges rather than a walk of every
	// range of every class (review round 3, A21).
	points    []rune
	pointMask []uint64
}

// Pattern is a compiled pattern. It is immutable and safe for concurrent
// use.
type Pattern struct {
	src    string
	chunks []*chunk
	// trailing says the pattern ends with a star after its last chunk.
	trailing bool
	// slow says a chunk is too wide for the stack: path.Match is used.
	slow                     bool
	stars, nclasses, nranges int
}

// Compile compiles pattern, which must be valid path.Match syntax (the
// error is path.ErrBadPattern otherwise).
func Compile(pattern string) (*Pattern, error) {
	if _, err := path.Match(pattern, ""); err != nil {
		return nil, err
	}
	p := &Pattern{src: pattern}
	rest := pattern
	for len(rest) > 0 {
		star, text, next := scanChunk(rest)
		rest = next
		if star {
			p.stars++
		}
		if text == "" {
			p.trailing = true // only at the end
			break
		}
		c := &chunk{star: star}
		for i := 0; i < len(text); i++ {
			switch ch := text[i]; ch {
			case '?':
				c.atoms = append(c.atoms, atom{kind: kindAny})
			case '\\':
				i++ // path.Match accepted the pattern, so a byte follows
				c.atoms = append(c.atoms, atom{kind: kindByte, b: text[i]})
			case '[':
				cls, end := parseClass(text, i+1)
				c.classes = append(c.classes, cls)
				c.atoms = append(c.atoms, atom{kind: kindClass, cls: len(c.classes) - 1})
				p.nclasses++
				p.nranges += len(cls.lo)
				i = end - 1
			default:
				c.atoms = append(c.atoms, atom{kind: kindByte, b: ch})
			}
		}
		c.words = (len(c.atoms) + 1 + 63) / 64
		if c.words > maxWords {
			p.slow = true
		} else {
			for k, a := range c.atoms {
				w, bit := k/64, uint64(1)<<(k%64)
				switch a.kind {
				case kindByte:
					if c.litIdx[a.b] == 0 {
						c.lit = append(c.lit, make([]uint64, c.words)...)
						c.litIdx[a.b] = uint16(len(c.lit) / c.words) //nolint:gosec // at most 256 distinct bytes
					}
					c.lit[(int(c.litIdx[a.b])-1)*c.words+w] |= bit
				case kindAny:
					c.any[w] |= bit
				case kindClass:
					c.classBit = append(c.classBit, k)
				}
			}
			if c.runes = c.hasRuneAtoms(); c.runes {
				for b := range 128 {
					var m state
					if b != '/' {
						m = c.any
					}
					for i, k := range c.classBit {
						if c.classes[i].matches(rune(b)) {
							m[k/64] |= 1 << (k % 64)
						}
					}
					if m == (state{}) {
						continue
					}
					j := 0
					for j < len(c.runeMask) && !slices.Equal(c.runeMask[j:j+c.words], m[:c.words]) {
						j += c.words
					}
					if j == len(c.runeMask) {
						c.runeMask = append(c.runeMask, m[:c.words]...)
					}
					c.runeIdx[b] = uint8(j/c.words + 1) //nolint:gosec // at most 128 masks
				}
				c.buildPoints()
			}
		}
		c.atoms, c.lit, c.runeMask = slices.Clip(c.atoms), slices.Clip(c.lit), slices.Clip(c.runeMask)
		c.points, c.pointMask = slices.Clip(c.points), slices.Clip(c.pointMask)
		p.chunks = append(p.chunks, c)
	}
	return p, nil
}

// scanChunk is path.Match's: the leading stars, the chunk up to the next
// star outside a class, and the rest.
func scanChunk(pattern string) (star bool, chunk, rest string) {
	for len(pattern) > 0 && pattern[0] == '*' {
		pattern = pattern[1:]
		star = true
	}
	inrange := false
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) {
				i++
			}
		case '[':
			inrange = true
		case ']':
			inrange = false
		case '*':
			if !inrange {
				return star, pattern[:i], pattern[i:]
			}
		}
	}
	return star, pattern, ""
}

// parseClass parses the class whose body starts at text[i] (after '['),
// as path.Match does, and returns it and the index after its ']'.
func parseClass(text string, i int) (class, int) {
	var c class
	if i < len(text) && text[i] == '^' {
		c.negated = true
		i++
	}
	esc := func() rune {
		if text[i] == '\\' {
			i++
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		i += n
		return r
	}
	for n := 0; ; n++ {
		if text[i] == ']' && n > 0 {
			return c, i + 1
		}
		lo := esc()
		hi := lo
		if text[i] == '-' {
			i++
			hi = esc()
		}
		c.lo, c.hi = append(c.lo, lo), append(c.hi, hi)
	}
}

// String returns the pattern as written.
func (p *Pattern) String() string { return p.src }

// Stars returns how many runs of '*' the pattern has.
func (p *Pattern) Stars() int { return p.stars }

// Classes returns how many character classes the pattern has.
func (p *Pattern) Classes() int { return p.nclasses }

// ClassRanges returns how many ranges its classes have in all: what a
// non-ASCII byte of the subject can cost.
func (p *Pattern) ClassRanges() int { return p.nranges }

// Match reports whether s matches the pattern, exactly as path.Match
// does. It allocates nothing.
func (p *Pattern) Match(s string) bool {
	if p == nil {
		return false
	}
	if p.slow {
		ok, err := path.Match(p.src, s)
		return err == nil && ok
	}
	cur := 0
	for i, c := range p.chunks {
		last := i == len(p.chunks)-1 && !p.trailing
		if !c.star {
			end, ok := c.walk(s, cur)
			if !ok || last && end != len(s) {
				return false
			}
			cur = end
			continue
		}
		// The star skips bytes other than '/': the chunk may start
		// anywhere from cur to the first '/' (included).
		limit := len(s)
		if j := strings.IndexByte(s[cur:], '/'); j >= 0 {
			limit = cur + j
		}
		start := c.earliest(s, cur, limit, last)
		if start < 0 {
			return false
		}
		cur, _ = c.walk(s, start)
	}
	if p.trailing {
		return strings.IndexByte(s[cur:], '/') < 0
	}
	return cur == len(s)
}

// walk matches the chunk at s[pos:] and returns where it ends.
func (c *chunk) walk(s string, pos int) (int, bool) {
	for _, a := range c.atoms {
		if pos >= len(s) {
			return 0, false
		}
		switch a.kind {
		case kindByte:
			if s[pos] != a.b {
				return 0, false
			}
			pos++
		case kindAny:
			if s[pos] == '/' {
				return 0, false
			}
			_, n := utf8.DecodeRuneInString(s[pos:])
			pos += n
		case kindClass:
			r, n := utf8.DecodeRuneInString(s[pos:])
			if !c.classes[a.cls].matches(r) {
				return 0, false
			}
			pos += n
		}
	}
	return pos, true
}

// state is the bitset of one position.
type state [maxWords]uint64

// earliest returns the earliest start in [from, limit] where the chunk
// matches (through the end of s when last), or -1. It computes, right to
// left over a block, which positions the chunk matches from: a match from
// p reaches at most p + 4×len(atoms) (a rune is at most 4 bytes), so a
// block of starts [lo, hi) needs the states of [lo, hi+reach]; blocks
// move right until a start is found, so the work is linear in how far the
// start is, plus the reach once per block.
func (c *chunk) earliest(s string, from, limit int, last bool) int {
	reach := 4 * len(c.atoms)
	block := reach + 64
	lo := from
	if last {
		// A match through the end starts at most reach before it.
		lo = max(from, len(s)-reach)
		block = len(s) - lo + 1
	}
	for ; lo <= limit; lo += block {
		hi := min(limit+1, lo+block) // starts [lo, hi)
		top := min(len(s), hi+reach)
		if last {
			top = len(s)
		}
		if p := c.scan(s, lo, hi, top, last); p >= 0 {
			return p
		}
	}
	return -1
}

// scan computes the states of positions top down to lo and returns the
// first position in [lo, hi) the whole chunk matches from, or -1.
func (c *chunk) scan(s string, lo, hi, top int, last bool) int {
	m, w := len(c.atoms), c.words
	allWord, allBit := m/64, uint64(1)<<(m%64)
	// ring holds the states of positions p..p+4, by position mod 5; past
	// top, only "nothing left to match" holds (and, for the last chunk,
	// only at the end of s, which top is).
	var ring [5]state
	base := func(pos int) state {
		var st state
		if !last || pos == len(s) {
			st[allWord] = allBit
		}
		return st
	}
	for k := 1; k <= 4; k++ {
		ring[(top+k)%5] = base(top + k)
	}
	found := -1
	for pos := top; pos >= lo; pos-- {
		st := base(pos)
		if pos < len(s) {
			b := s[pos]
			// Byte atoms: bit k from bit k+1 of the next position.
			if li := c.litIdx[b]; li != 0 {
				shr(&st, &ring[(pos+1)%5], c.lit[(int(li)-1)*w:], w)
			}
			switch {
			case !c.runes:
			case b < utf8.RuneSelf:
				if ri := c.runeIdx[b]; ri != 0 {
					shr(&st, &ring[(pos+1)%5], c.runeMask[(int(ri)-1)*w:], w)
				}
			default:
				r, n := utf8.DecodeRuneInString(s[pos:])
				shr(&st, &ring[(pos+n)%5], c.pointMask[c.interval(r)*w:], w)
			}
		}
		ring[pos%5] = st
		if pos < hi && st[0]&1 != 0 {
			found = pos
		}
	}
	return found
}

// buildPoints computes points and pointMask (see chunk).
func (c *chunk) buildPoints() {
	pts := []rune{'/', '/' + 1}
	for i := range c.classes {
		for k := range c.classes[i].lo {
			pts = append(pts, c.classes[i].lo[k], c.classes[i].hi[k]+1)
		}
	}
	slices.Sort(pts)
	c.points = slices.Compact(pts)
	for j := 0; j <= len(c.points); j++ {
		// Every rune of interval j has the membership of its first, or,
		// below the first point, of the rune just under it.
		r := rune(-1)
		if j > 0 {
			r = c.points[j-1]
		} else if len(c.points) > 0 {
			r = c.points[0] - 1
		}
		var m state
		if r != '/' {
			m = c.any
		}
		for i, k := range c.classBit {
			if c.classes[i].matches(r) {
				m[k/64] |= 1 << (k % 64)
			}
		}
		c.pointMask = append(c.pointMask, m[:c.words]...)
	}
}

// interval returns how many of the chunk's points are at or below r.
func (c *chunk) interval(r rune) int {
	lo, hi := 0, len(c.points)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if c.points[mid] <= r {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// Needs returns what a subject pattern matches must have: at least
// minLen bytes, and every byte of the set lits (bit b of lits[b/64]): the
// pattern's literal bytes, escaped ones included. minLen is -1 when the
// pattern is malformed. Every atom outside the stars takes at least a
// byte. It allocates nothing.
func Needs(pattern string) (minLen int, lits [4]uint64) {
	if _, err := path.Match(pattern, ""); err != nil {
		return -1, lits
	}
	for rest := pattern; len(rest) > 0; {
		_, text, next := scanChunk(rest)
		rest = next
		for i := 0; i < len(text); i++ {
			switch text[i] {
			case '?':
			case '[':
				i = skipClass(text, i+1) - 1
			case '\\':
				i++
				lits[text[i]>>6] |= 1 << (text[i] & 63)
			default:
				lits[text[i]>>6] |= 1 << (text[i] & 63)
			}
			minLen++
		}
	}
	return minLen, lits
}

// skipClass returns the index just after the class whose text starts at
// i (after its '['), in a valid pattern.
func skipClass(text string, i int) int {
	if i < len(text) && text[i] == '^' {
		i++
	}
	esc := func() {
		if text[i] == '\\' {
			i++
		}
		_, n := utf8.DecodeRuneInString(text[i:])
		i += n
	}
	for n := 0; ; n++ {
		if text[i] == ']' && n > 0 {
			return i + 1
		}
		esc()
		if text[i] == '-' {
			i++
			esc()
		}
	}
}

// hasRuneAtoms reports whether the chunk has '?' or class atoms.
func (c *chunk) hasRuneAtoms() bool {
	if len(c.classBit) > 0 {
		return true
	}
	for i := range c.words {
		if c.any[i] != 0 {
			return true
		}
	}
	return false
}

// shr sets dst |= (src >> 1) & mask over w words.
func shr(dst, src *state, mask []uint64, w int) {
	mask = mask[:w]
	for i := range w {
		v := src[i] >> 1
		if i+1 < w {
			v |= src[i+1] << 63
		}
		dst[i] |= v & mask[i]
	}
}
