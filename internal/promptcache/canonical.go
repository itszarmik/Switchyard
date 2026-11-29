package promptcache

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The canonical form of a JSON value, as hashed: a type tag, then for a
// string its decoded bytes with their length first, for a number its
// literal text with its length first, for an array its element count and
// elements, and for an object its member count and members sorted by
// their decoded names, each as name then value. It is never decoded, only
// hashed, so it needs only to be unambiguous: two values have the same
// form exactly when they are equal JSON values, ignoring whitespace,
// member order and how strings are escaped. A number is compared as it is
// written, so 1 and 1.0 differ, as they may for the upstream.
//
// It is the response cache's canonical idea (internal/cache.Canonical)
// without its cost: a hand-written scanner over the raw bytes that writes
// straight into the hash, instead of decoding into maps and encoding
// again, since it runs on every chat request with affinity on and a
// conversation can be hundreds of kilobytes.
const (
	tagObject = 'o'
	tagArray  = 'a'
	tagString = 's'
	tagNumber = 'n'
	tagTrue   = 't'
	tagFalse  = 'f'
	tagNull   = 'z'
	// tagAbsent stands for a request member that is absent, in the chain's
	// h_0 (see NewChain).
	tagAbsent = '-'
)

// cacheControlMember is the member left out of messages, content parts and
// tools: a client that moves its cache_control marker to the newest
// message on every turn must still match the earlier turns' prefixes, and
// providers key their caches on content, not on where the markers sit. A
// member name matches as encoding/json, which the anthropic adapter
// decodes with, matches it: escapes decoded, case folded.
const cacheControlMember = "cache_control"

// isCacheControl reports whether the member name that starts at b[i]
// and ends before b[end] is cacheControlMember, as encoding/json would
// match it.
func (w *canonicalWriter) isCacheControl(b []byte, i, end int) bool {
	raw := b[i+1 : end-1]
	if !slices.Contains(raw, '\\') {
		return len(raw) == len(cacheControlMember) && bytes.EqualFold(raw, cacheControlName)
	}
	_, name, err := w.decodeString(b, i)
	return err == nil && bytes.EqualFold(name, cacheControlName)
}

// cacheControlName is cacheControlMember as bytes.
var cacheControlName = []byte(cacheControlMember)

// stripDepth is how many object levels from a message or tool down lose
// their cache_control member: the message or tool itself (1), a member
// such as function (2), and an element of an array member such as a
// content part (3).
const stripDepth = 3

// errSyntax reports a value that is not valid JSON. The gateway decodes
// every request before routing, so it means a bug, and the request simply
// gets no affinity.
var errSyntax = errors.New("promptcache: invalid JSON")

// canonicalWriter writes canonical forms into a hash. Its scratch space
// is reused across values.
type canonicalWriter struct {
	h   hash.Hash
	one [1]byte
	num [binary.MaxVarintLen64]byte
	str []byte // a decoded string with escapes
	// pool holds, by nesting depth, the scratch of an object's members:
	// name start, name end, value start.
	pool [][][3]int
}

// writeUvarint writes n as a uvarint.
func (w *canonicalWriter) writeUvarint(n int) {
	_, _ = w.h.Write(w.num[:binary.PutUvarint(w.num[:], uint64(max(n, 0)))])
}

// writeTag writes one tag byte.
func (w *canonicalWriter) writeTag(tag byte) {
	w.one[0] = tag
	_, _ = w.h.Write(w.one[:])
}

// writeTagged writes a tag, then b with its length first.
func (w *canonicalWriter) writeTagged(tag byte, b []byte) {
	w.writeTag(tag)
	w.writeUvarint(len(b))
	_, _ = w.h.Write(b)
}

// value writes the canonical form of the JSON value that starts at b[i]
// (after any whitespace) and returns the index just past it. strip is
// how many object levels from here lose their cache_control member.
func (w *canonicalWriter) value(b []byte, i, strip, depth int) (int, error) {
	i = skipSpace(b, i)
	if i >= len(b) {
		return 0, errSyntax
	}
	switch c := b[i]; {
	case c == '{':
		return w.object(b, i, strip, depth)
	case c == '[':
		return w.array(b, i, strip, depth)
	case c == '"':
		end, s, err := w.decodeString(b, i)
		if err != nil {
			return 0, err
		}
		w.writeTagged(tagString, s)
		return end, nil
	case c == 't':
		return w.literal(b, i, "true", tagTrue)
	case c == 'f':
		return w.literal(b, i, "false", tagFalse)
	case c == 'n':
		return w.literal(b, i, "null", tagNull)
	case c == '-' || c >= '0' && c <= '9':
		end := i + 1
		for end < len(b) && isNumberByte(b[end]) {
			end++
		}
		w.writeTagged(tagNumber, b[i:end])
		return end, nil
	}
	return 0, errSyntax
}

// literal writes the tag of true, false or null, which must be what b[i:]
// starts with.
func (w *canonicalWriter) literal(b []byte, i int, word string, tag byte) (int, error) {
	if len(b)-i < len(word) || string(b[i:i+len(word)]) != word {
		return 0, errSyntax
	}
	w.writeTag(tag)
	return i + len(word), nil
}

// array writes the array that starts at b[i].
func (w *canonicalWriter) array(b []byte, i, strip, depth int) (int, error) {
	// The count comes first but is known only at the end, so the
	// elements are counted with a skip pass: arrays in messages are short
	// (content parts, tool calls), and skipping is cheap next to hashing.
	n, err := countElements(b, i)
	if err != nil {
		return 0, err
	}
	w.writeTag(tagArray)
	w.writeUvarint(n)
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == ']' {
		return i + 1, nil
	}
	for {
		if i, err = w.value(b, i, strip-1, depth+1); err != nil {
			return 0, err
		}
		i = skipSpace(b, i)
		switch {
		case i >= len(b):
			return 0, errSyntax
		case b[i] == ',':
			i++
		case b[i] == ']':
			return i + 1, nil
		default:
			return 0, errSyntax
		}
	}
}

// object writes the object that starts at b[i], its members sorted by
// name.
func (w *canonicalWriter) object(b []byte, i, strip, depth int) (int, error) {
	for len(w.pool) <= depth {
		w.pool = append(w.pool, nil)
	}
	members := w.pool[depth][:0]
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		w.writeTag(tagObject)
		w.writeUvarint(0)
		return i + 1, nil
	}
	for {
		i = skipSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return 0, errSyntax
		}
		nameEnd, err := skipString(b, i)
		if err != nil {
			return 0, err
		}
		j := skipSpace(b, nameEnd)
		if j >= len(b) || b[j] != ':' {
			return 0, errSyntax
		}
		valueStart := skipSpace(b, j+1)
		valueEnd, err := skipValue(b, valueStart)
		if err != nil {
			return 0, err
		}
		if strip <= 0 || !w.isCacheControl(b, i, nameEnd) {
			members = append(members, [3]int{i, nameEnd, valueStart})
		}
		i = skipSpace(b, valueEnd)
		if i >= len(b) {
			return 0, errSyntax
		}
		if b[i] == '}' {
			i++
			break
		}
		if b[i] != ',' {
			return 0, errSyntax
		}
		i++
	}
	// Names without escapes, nearly all of them, compare as their raw
	// bytes; one with an escape is compared decoded.
	escaped := false
	for _, m := range members {
		if slices.Contains(b[m[0]+1:m[1]-1], '\\') {
			escaped = true
			break
		}
	}
	if !escaped {
		slices.SortStableFunc(members, func(x, y [3]int) int {
			return bytes.Compare(b[x[0]+1:x[1]-1], b[y[0]+1:y[1]-1])
		})
	} else {
		name := func(m [3]int) string {
			_, s, err := w.decodeString(b, m[0])
			if err != nil {
				return string(b[m[0]+1 : m[1]-1])
			}
			return string(s)
		}
		slices.SortStableFunc(members, func(x, y [3]int) int { return strings.Compare(name(x), name(y)) })
	}
	w.pool[depth] = members
	w.writeTag(tagObject)
	w.writeUvarint(len(members))
	for _, m := range members {
		_, s, err := w.decodeString(b, m[0])
		if err != nil {
			return 0, err
		}
		w.writeTagged(tagString, s)
		if _, err := w.value(b, m[2], strip-1, depth+1); err != nil {
			return 0, err
		}
	}
	return i, nil
}

// decodeString returns the index just past the string that starts at
// b[i], and its decoded bytes, which are valid only until the next call.
// A string without escapes is returned as it is in b; invalid UTF-8 and
// lone surrogates become U+FFFD, as encoding/json decodes them.
func (w *canonicalWriter) decodeString(b []byte, i int) (int, []byte, error) {
	end, err := skipString(b, i)
	if err != nil {
		return 0, nil, err
	}
	raw := b[i+1 : end-1]
	if !slices.Contains(raw, '\\') && utf8.Valid(raw) {
		return end, raw, nil
	}
	out := w.str[:0]
	for k := 0; k < len(raw); {
		c := raw[k]
		if c != '\\' {
			r, size := utf8.DecodeRune(raw[k:])
			if r == utf8.RuneError && size == 1 {
				out = utf8.AppendRune(out, utf8.RuneError)
			} else {
				out = append(out, raw[k:k+size]...)
			}
			k += size
			continue
		}
		if k+1 >= len(raw) {
			return 0, nil, errSyntax
		}
		switch e := raw[k+1]; e {
		case '"', '\\', '/':
			out = append(out, e)
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r, ok := hex4(raw, k+2)
			if !ok {
				return 0, nil, errSyntax
			}
			k += 6
			if utf16.IsSurrogate(r) {
				if r2, ok := hex4(raw, k+2); ok && k+1 < len(raw) && raw[k] == '\\' && raw[k+1] == 'u' {
					if dec := utf16.DecodeRune(r, r2); dec != utf8.RuneError {
						out = utf8.AppendRune(out, dec)
						k += 6
						continue
					}
				}
				r = utf8.RuneError
			}
			out = utf8.AppendRune(out, r)
			continue
		default:
			return 0, nil, errSyntax
		}
		k += 2
	}
	w.str = out
	return end, out, nil
}

// hex4 decodes the four hex digits at raw[k:].
func hex4(raw []byte, k int) (rune, bool) {
	if k+4 > len(raw) {
		return 0, false
	}
	v, err := strconv.ParseUint(string(raw[k:k+4]), 16, 16)
	return rune(v), err == nil
}

// skipSpace returns the index of the first byte at or after i that is not
// JSON whitespace.
func skipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// isNumberByte reports whether c may continue a JSON number.
func isNumberByte(c byte) bool {
	return c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-'
}

// skipString returns the index just past the string that starts at b[i].
func skipString(b []byte, i int) (int, error) {
	for k := i + 1; k < len(b); k++ {
		switch b[k] {
		case '\\':
			k++
		case '"':
			return k + 1, nil
		}
	}
	return 0, errSyntax
}

// skipValue returns the index just past the value that starts at b[i].
func skipValue(b []byte, i int) (int, error) {
	if i >= len(b) {
		return 0, errSyntax
	}
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for k := i; k < len(b); k++ {
			switch b[k] {
			case '"':
				end, err := skipString(b, k)
				if err != nil {
					return 0, err
				}
				k = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return k + 1, nil
				}
			}
		}
		return 0, errSyntax
	default:
		k := i
		for k < len(b) && (isNumberByte(b[k]) || b[k] >= 'a' && b[k] <= 'z') {
			k++
		}
		if k == i {
			return 0, errSyntax
		}
		return k, nil
	}
}

// countElements returns the number of elements of the array that starts
// at b[i].
func countElements(b []byte, i int) (int, error) {
	k := skipSpace(b, i+1)
	if k < len(b) && b[k] == ']' {
		return 0, nil
	}
	n := 0
	for {
		end, err := skipValue(b, skipSpace(b, k))
		if err != nil {
			return 0, err
		}
		n++
		k = skipSpace(b, end)
		switch {
		case k >= len(b):
			return 0, errSyntax
		case b[k] == ',':
			k++
		case b[k] == ']':
			return n, nil
		default:
			return 0, errSyntax
		}
	}
}
