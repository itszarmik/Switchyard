package expr

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// tokKind is the kind of a token.
type tokKind uint8

// Token kinds.
const (
	tEOF    tokKind = iota // end of input
	tErr                   // a lexical error; the parser reports the lexer's error
	tIdent                 // an identifier, possibly dotted: model, key.id, header
	tTag                   // tags.<key>; val is the key
	tString                // a string literal; val is the decoded value
	tNumber                // a number literal; num is its value
	tTrue                  // true
	tFalse                 // false
	tIn                    // in
	tLParen                // (
	tRParen                // )
	tLBrack                // [
	tRBrack                // ]
	tComma                 // ,
	tNot                   // !
	tAnd                   // &&
	tOr                    // ||
	tEq                    // ==
	tNe                    // !=
	tLt                    // <
	tLe                    // <=
	tGt                    // >
	tGe                    // >=
)

// opText is the source text of each operator kind, for error messages.
var opText = [...]string{
	tIn: "in", tNot: "!", tAnd: "&&", tOr: "||",
	tEq: "==", tNe: "!=", tLt: "<", tLe: "<=", tGt: ">", tGe: ">=",
}

// token is one lexical token. pos and end are byte offsets into the source.
type token struct {
	kind     tokKind
	pos, end int
	val      string
	num      float64
}

// excerptLen is the most bytes of source an error message quotes.
const excerptLen = 32

// excerpt returns s quoted, cut to at most excerptLen bytes on a rune
// boundary, with "..." appended if it was cut.
func excerpt(s string) string {
	if len(s) <= excerptLen {
		return strconv.Quote(s)
	}
	cut := excerptLen - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strconv.Quote(s[:cut] + "...")
}

// lex splits src into tokens. On a lexical error it stops, appends a tErr
// token at the error's offset and returns the error; the parser reports it
// when it reaches that token, so errors come out in source order.
func lex(src string) ([]token, *Error) {
	var toks []token
	i := 0
	for {
		for i < len(src) && isSpace(src[i]) {
			i++
		}
		if i >= len(src) {
			return append(toks, token{kind: tEOF, pos: i, end: i}), nil
		}
		tok, err := lexOne(src, i)
		if err != nil {
			return append(toks, token{kind: tErr, pos: i, end: i}), err
		}
		toks = append(toks, tok)
		i = tok.end
	}
}

// lexOne lexes the token that starts at src[i], which is not whitespace.
func lexOne(src string, i int) (token, *Error) {
	c := src[i]
	switch {
	case c == '"':
		return lexString(src, i)
	case isDigit(c) || (c == '-' && i+1 < len(src) && isDigit(src[i+1])):
		return lexNumber(src, i)
	case isIdentStart(c):
		return lexIdent(src, i)
	}
	two := ""
	if i+1 < len(src) {
		two = src[i : i+2]
	}
	op := func(k tokKind, n int) (token, *Error) {
		return token{kind: k, pos: i, end: i + n}, nil
	}
	switch two {
	case "&&":
		return op(tAnd, 2)
	case "||":
		return op(tOr, 2)
	case "==":
		return op(tEq, 2)
	case "!=":
		return op(tNe, 2)
	case "<=":
		return op(tLe, 2)
	case ">=":
		return op(tGe, 2)
	}
	switch c {
	case '(':
		return op(tLParen, 1)
	case ')':
		return op(tRParen, 1)
	case '[':
		return op(tLBrack, 1)
	case ']':
		return op(tRBrack, 1)
	case ',':
		return op(tComma, 1)
	case '!':
		return op(tNot, 1)
	case '<':
		return op(tLt, 1)
	case '>':
		return op(tGt, 1)
	case '=':
		return token{}, errorAt(src, i, `unexpected "="; did you mean "=="?`)
	case '&':
		return token{}, errorAt(src, i, `unexpected "&"; did you mean "&&"?`)
	case '|':
		return token{}, errorAt(src, i, `unexpected "|"; did you mean "||"?`)
	}
	r, _ := utf8.DecodeRuneInString(src[i:])
	return token{}, errorAt(src, i, "unexpected character %q", r)
}

// lexString lexes the string literal that starts at the quote src[i].
func lexString(src string, i int) (token, *Error) {
	var b strings.Builder
	j := i + 1
	for {
		if j >= len(src) {
			return token{}, errorAt(src, i, "unterminated string")
		}
		c := src[j]
		switch {
		case c == '"':
			return token{kind: tString, pos: i, end: j + 1, val: b.String()}, nil
		case c == '\\':
			if j+1 >= len(src) {
				return token{}, errorAt(src, i, "unterminated string")
			}
			switch src[j+1] {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				return token{}, errorAt(src, j, `invalid escape in string; only \", \\, \n and \t are allowed`)
			}
			j += 2
		case c < 0x20 || c == 0x7f:
			return token{}, errorAt(src, j, `control character in string; write \n or \t`)
		default:
			b.WriteByte(c)
			j++
		}
	}
}

// lexNumber lexes the number that starts at src[i], a digit or a '-'
// followed by a digit.
func lexNumber(src string, i int) (token, *Error) {
	j := i
	if src[j] == '-' {
		j++
	}
	for j < len(src) && isDigit(src[j]) {
		j++
	}
	malformed := false
	if j < len(src) && src[j] == '.' {
		j++
		if j >= len(src) || !isDigit(src[j]) {
			malformed = true
		}
		for j < len(src) && isDigit(src[j]) {
			j++
		}
	}
	if j < len(src) && (isIdentChar(src[j]) || src[j] == '.') {
		malformed = true
	}
	if malformed {
		for j < len(src) && (isIdentChar(src[j]) || src[j] == '.' || src[j] == '-' || src[j] == '+') {
			j++
		}
		return token{}, errorAt(src, i, "malformed number %s; numbers are decimal, like 3, -2 or 0.75", excerpt(src[i:j]))
	}
	v, err := strconv.ParseFloat(src[i:j], 64)
	if err != nil {
		return token{}, errorAt(src, i, "number %s is out of range", excerpt(src[i:j]))
	}
	return token{kind: tNumber, pos: i, end: j, num: v}, nil
}

// lexIdent lexes the identifier that starts at src[i]: a word, optionally
// followed by dotted words (key.id), or tags.<key>, whose key is lexed
// greedily.
func lexIdent(src string, i int) (token, *Error) {
	j := i
	for j < len(src) && isIdentChar(src[j]) {
		j++
	}
	if src[i:j] == "tags" && j < len(src) && src[j] == '.' {
		k := j + 1
		// Upper case letters are taken too, so that tags.Team is reported
		// as an invalid key rather than as garbage after tags.
		for k < len(src) && (isTagChar(src[k]) || (src[k] >= 'A' && src[k] <= 'Z')) {
			k++
		}
		key := src[j+1 : k]
		if key == "" {
			return token{}, errorAt(src, i, "tags needs a key, like tags.team")
		}
		if !validTagKey(key) {
			return token{}, errorAt(src, j+1, "invalid tag key %s; a key is 1 to 32 of a-z 0-9 _ . - and starts with a letter or digit", excerpt(key))
		}
		return token{kind: tTag, pos: i, end: k, val: key}, nil
	}
	for j+1 < len(src) && src[j] == '.' && isIdentStart(src[j+1]) {
		j++
		for j < len(src) && isIdentChar(src[j]) {
			j++
		}
	}
	word := src[i:j]
	switch word {
	case "true":
		return token{kind: tTrue, pos: i, end: j}, nil
	case "false":
		return token{kind: tFalse, pos: i, end: j}, nil
	case "in":
		return token{kind: tIn, pos: i, end: j}, nil
	}
	return token{kind: tIdent, pos: i, end: j, val: word}, nil
}

// validTagKey reports whether key matches ^[a-z0-9][a-z0-9_.-]{0,31}$.
func validTagKey(key string) bool {
	if key == "" || len(key) > 32 || !isLowerAlnum(key[0]) {
		return false
	}
	for i := 1; i < len(key); i++ {
		if !isTagChar(key[i]) {
			return false
		}
	}
	return true
}

// validHeaderName reports whether name is an HTTP token (RFC 9110 §5.6.2).
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isAlnum(c) && !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return true
}

func isSpace(c byte) bool      { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
func isDigit(c byte) bool      { return c >= '0' && c <= '9' }
func isLowerAlnum(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'z') }
func isAlnum(c byte) bool      { return isLowerAlnum(c) || (c >= 'A' && c <= 'Z') }
func isIdentStart(c byte) bool { return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isIdentChar(c byte) bool  { return isIdentStart(c) || isDigit(c) }
func isTagChar(c byte) bool    { return isLowerAlnum(c) || c == '_' || c == '.' || c == '-' }
