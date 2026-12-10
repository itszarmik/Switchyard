package expr

import (
	"fmt"
	"net/textproto"

	"switchyard/internal/policy/glob"
)

// MaxListLen is the most elements a list literal may have.
const MaxListLen = 64

// typ is the static type of a node.
type typ uint8

// Types.
const (
	tyBool typ = iota
	tyString
	tyNumber
	tyStringList
	tyNumberList
	tyStringSet
)

// String returns the type's name for error messages.
func (t typ) String() string {
	switch t {
	case tyBool:
		return "bool"
	case tyString:
		return "string"
	case tyNumber:
		return "number"
	case tyStringList:
		return "string list"
	case tyNumberList:
		return "number list"
	default:
		return "string set"
	}
}

// kind is the kind of a syntax tree node.
type kind uint8

// Node kinds.
const (
	kLit    kind = iota // a string, number or bool literal
	kList               // a list literal
	kAttr               // an attribute other than tags.<key>
	kTag                // tags.<key>; name is the key
	kHeader             // header("Name"); name is the canonical name
	kGlob               // glob(kids[0], name)
	kHas                // has(kids[0])
	kNot                // !kids[0]
	kAnd                // kids[0] && kids[1] && ...
	kOr                 // kids[0] || kids[1] || ...
	kCmp                // kids[0] op kids[1]
	kIn                 // kids[0] in kids[1]
)

// attr identifies an attribute.
type attr uint8

// Attributes.
const (
	aModel attr = iota
	aProfile
	aTask
	aDifficulty
	aKeyID
	aKeyTags
	aStream
	aHasTools
	aHasImages
	aEstInputTokens
	aHour
	aWeekday
)

// attrInfo is an attribute's identifier and type.
type attrInfo struct {
	a attr
	t typ
}

// attrs maps attribute names (other than tags.<key>) to their info.
var attrs = map[string]attrInfo{
	"model":            {aModel, tyString},
	"profile":          {aProfile, tyString},
	"task":             {aTask, tyString},
	"difficulty":       {aDifficulty, tyNumber},
	"key.id":           {aKeyID, tyString},
	"key.tags":         {aKeyTags, tyStringSet},
	"stream":           {aStream, tyBool},
	"has_tools":        {aHasTools, tyBool},
	"has_images":       {aHasImages, tyBool},
	"est_input_tokens": {aEstInputTokens, tyNumber},
	"time.hour":        {aHour, tyNumber},
	"time.weekday":     {aWeekday, tyNumber},
}

// functions lists the built-in functions, for suggestions.
var functions = []string{"glob", "has", "header"}

// node is a type-checked syntax tree node. pos and end are the byte offsets
// of its source text.
type node struct {
	kind     kind
	typ      typ
	pos, end int
	op       tokKind
	attr     attr
	name     string
	str      string
	num      float64
	b        bool
	strs     []string
	nums     []float64
	kids     []*node
	// glob is a glob call's compiled pattern.
	glob *glob.Pattern
	// fn caches the node's compiled bool closure.
	fn func(*Env) bool
}

// parser is a recursive-descent parser that type-checks as it builds the
// tree. Its recursion is bounded by MaxDepth.
type parser struct {
	src    string
	toks   []token
	i      int
	lexErr *Error
	depth  int
	nodes  int
	// opts are the compile options; globs counts the glob calls.
	opts          Options
	globs, ranges int
}

// errAt returns an *Error at byte offset off.
func (p *parser) errAt(off int, format string, args ...any) *Error {
	return errorAt(p.src, off, format, args...)
}

// errTok returns an *Error at token t, or the lexical error if t is where
// lexing failed.
func (p *parser) errTok(t token, format string, args ...any) *Error {
	if t.kind == tErr {
		return p.lexErr
	}
	return p.errAt(t.pos, format, args...)
}

// describe names token t for an error message.
func (p *parser) describe(t token) string {
	switch t.kind {
	case tEOF:
		return "end of input"
	case tString:
		return "string " + excerpt(t.val)
	}
	return excerpt(p.src[t.pos:t.end])
}

func (p *parser) peek() token { return p.toks[p.i] }

// prevEnd returns the end offset of the last token consumed.
func (p *parser) prevEnd() int {
	if p.i == 0 {
		return 0
	}
	return p.toks[p.i-1].end
}

// next returns the next token and advances past it, except past the end
// or an error token.
func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF && t.kind != tErr {
		p.i++
	}
	return t
}

// expect consumes a token of kind k, described as what, or fails.
func (p *parser) expect(k tokKind, what string) (token, error) {
	t := p.next()
	if t.kind != k {
		return t, p.errTok(t, "expected %s, found %s", what, p.describe(t))
	}
	return t, nil
}

// addNode counts one node created at token t.
func (p *parser) addNode(t token) error {
	p.nodes++
	if p.nodes > MaxNodes {
		return p.errTok(t, "expression has more than %d nodes", MaxNodes)
	}
	return nil
}

// enter opens a level of nesting at token t; leave closes it.
func (p *parser) enter(t token) error {
	p.depth++
	if p.depth > MaxDepth {
		return p.errTok(t, "expression is nested more than %d levels deep", MaxDepth)
	}
	return nil
}

func (p *parser) leave() { p.depth-- }

// operand fails if n is a list or key.tags, which are only valid on the
// right of in.
func (p *parser) operand(n *node) error {
	switch n.typ {
	case tyStringList, tyNumberList:
		return p.errAt(n.pos, "a list is only valid on the right of in")
	case tyStringSet:
		return p.errAt(n.pos, `key.tags is only valid on the right of in, as in "x" in key.tags`)
	}
	return nil
}

// wantBool fails unless n is a bool operand of op.
func (p *parser) wantBool(n *node, op string) error {
	if err := p.operand(n); err != nil {
		return err
	}
	if n.typ != tyBool {
		return p.errAt(n.pos, "%s needs bool operands, got %s", op, n.typ)
	}
	return nil
}

// parse parses the whole expression.
func (p *parser) parse() (*node, error) {
	if t := p.peek(); t.kind == tEOF {
		return nil, p.errAt(t.pos, "empty expression")
	}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tEOF {
		return nil, p.errTok(t, "unexpected %s after the expression", p.describe(t))
	}
	if err := p.operand(n); err != nil {
		return nil, err
	}
	if n.typ != tyBool {
		return nil, p.errAt(n.pos, "the expression must be bool, got %s", n.typ)
	}
	return n, nil
}

// parseOr parses and { "||" and }.
func (p *parser) parseOr() (*node, error) {
	return p.parseChain(tOr, kOr, p.parseAnd)
}

// parseAnd parses unary { "&&" unary }.
func (p *parser) parseAnd() (*node, error) {
	return p.parseChain(tAnd, kAnd, p.parseUnary)
}

// parseChain parses a flat chain of operands joined by the operator op.
func (p *parser) parseChain(op tokKind, k kind, operand func() (*node, error)) (*node, error) {
	start := p.peek().pos
	first, err := operand()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != op {
		return first, nil
	}
	name := opText[op]
	if err := p.wantBool(first, name); err != nil {
		return nil, err
	}
	n := &node{kind: k, typ: tyBool, pos: start, kids: []*node{first}}
	for p.peek().kind == op {
		if err := p.addNode(p.next()); err != nil {
			return nil, err
		}
		x, err := operand()
		if err != nil {
			return nil, err
		}
		if err := p.wantBool(x, name); err != nil {
			return nil, err
		}
		n.kids = append(n.kids, x)
		n.end = p.prevEnd()
	}
	return n, nil
}

// parseUnary parses "!" unary | comparison.
func (p *parser) parseUnary() (*node, error) {
	t := p.peek()
	if t.kind != tNot {
		return p.parseCmp()
	}
	p.next()
	if err := p.addNode(t); err != nil {
		return nil, err
	}
	if err := p.enter(t); err != nil {
		return nil, err
	}
	x, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	p.leave()
	if err := p.wantBool(x, "!"); err != nil {
		return nil, err
	}
	return &node{kind: kNot, typ: tyBool, pos: t.pos, end: p.prevEnd(), kids: []*node{x}}, nil
}

// isCmp reports whether k is a comparison operator or in.
func isCmp(k tokKind) bool {
	switch k {
	case tEq, tNe, tLt, tLe, tGt, tGe, tIn:
		return true
	}
	return false
}

// parseCmp parses primary [ cmpop primary ].
func (p *parser) parseCmp() (*node, error) {
	start := p.peek().pos
	l, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	op := p.peek()
	if !isCmp(op.kind) {
		return l, nil
	}
	p.next()
	if err := p.addNode(op); err != nil {
		return nil, err
	}
	r, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	if nx := p.peek(); isCmp(nx.kind) {
		return nil, p.errTok(nx, "comparisons do not chain; use && or parentheses")
	}
	n := &node{kind: kCmp, typ: tyBool, pos: start, end: p.prevEnd(), op: op.kind, kids: []*node{l, r}}
	name := opText[op.kind]
	if err := p.operand(l); err != nil {
		return nil, err
	}
	switch op.kind {
	case tIn:
		n.kind = kIn
		var elem typ
		switch r.typ {
		case tyStringList, tyStringSet:
			elem = tyString
		case tyNumberList:
			elem = tyNumber
		default:
			return nil, p.errAt(r.pos, "the right of in must be a list or key.tags, got %s", r.typ)
		}
		if l.typ != elem {
			return nil, p.errAt(op.pos, "in needs a %s on the left of a %s, got %s", elem, r.typ, l.typ)
		}
	case tEq, tNe:
		if err := p.operand(r); err != nil {
			return nil, err
		}
		if l.typ != r.typ {
			return nil, p.errAt(op.pos, "%s needs operands of the same type, got %s and %s", name, l.typ, r.typ)
		}
	default:
		if err := p.operand(r); err != nil {
			return nil, err
		}
		if l.typ != tyNumber || r.typ != tyNumber {
			return nil, p.errAt(op.pos, "%s needs number operands, got %s and %s", name, l.typ, r.typ)
		}
	}
	return n, nil
}

// parsePrimary parses a literal, list, attribute, call or parenthesized
// expression.
func (p *parser) parsePrimary() (*node, error) {
	t := p.next()
	switch t.kind {
	case tLParen:
		if err := p.enter(t); err != nil {
			return nil, err
		}
		n, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		p.leave()
		if _, err := p.expect(tRParen, `")"`); err != nil {
			return nil, err
		}
		return n, nil
	case tString:
		return p.leaf(t, &node{kind: kLit, typ: tyString, str: t.val})
	case tNumber:
		return p.leaf(t, &node{kind: kLit, typ: tyNumber, num: t.num})
	case tTrue, tFalse:
		return p.leaf(t, &node{kind: kLit, typ: tyBool, b: t.kind == tTrue})
	case tTag:
		return p.leaf(t, &node{kind: kTag, typ: tyString, name: t.val})
	case tLBrack:
		return p.parseList(t)
	case tIdent:
		return p.parseIdent(t)
	}
	return nil, p.errTok(t, "expected an operand, found %s", p.describe(t))
}

// leaf counts n, a node made of the single token t, and positions it.
func (p *parser) leaf(t token, n *node) (*node, error) {
	if err := p.addNode(t); err != nil {
		return nil, err
	}
	n.pos, n.end = t.pos, t.end
	return n, nil
}

// parseList parses a list literal after its "[".
func (p *parser) parseList(open token) (*node, error) {
	n, err := p.leaf(open, &node{kind: kList})
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind == tRBrack {
		return nil, p.errTok(t, "empty list")
	}
	for count := 1; ; count++ {
		e := p.next()
		var et typ
		switch e.kind {
		case tString:
			et = tyStringList
		case tNumber:
			et = tyNumberList
		default:
			return nil, p.errTok(e, "list elements must be string or number literals, found %s", p.describe(e))
		}
		if count == 1 {
			n.typ = et
		} else if et != n.typ {
			return nil, p.errAt(e.pos, "list mixes strings and numbers")
		}
		if count > MaxListLen {
			return nil, p.errAt(e.pos, "list has more than %d elements", MaxListLen)
		}
		if err := p.addNode(e); err != nil {
			return nil, err
		}
		if et == tyStringList {
			n.strs = append(n.strs, e.val)
		} else {
			n.nums = append(n.nums, e.num)
		}
		sep := p.next()
		if sep.kind == tRBrack {
			n.end = sep.end
			return n, nil
		}
		if sep.kind != tComma {
			return nil, p.errTok(sep, `expected "," or "]" in list, found %s`, p.describe(sep))
		}
	}
}

// parseIdent parses an attribute or a function call that starts with the
// identifier t.
func (p *parser) parseIdent(t token) (*node, error) {
	name := t.val
	if p.peek().kind == tLParen {
		switch name {
		case "header":
			return p.parseHeader(t)
		case "glob":
			return p.parseGlob(t)
		case "has":
			return p.parseHas(t)
		}
		return nil, p.errAt(t.pos, "unknown function %s%s", excerpt(name), suggest(name, functions))
	}
	if a, ok := attrs[name]; ok {
		return p.leaf(t, &node{kind: kAttr, typ: a.t, attr: a.a})
	}
	switch name {
	case "header":
		return nil, p.errAt(t.pos, `header is a function; write header("Name")`)
	case "glob", "has":
		return nil, p.errAt(t.pos, "%s is a function; write %s(...)", name, name)
	case "tags":
		return nil, p.errAt(t.pos, "tags needs a key, like tags.team")
	}
	return nil, p.errAt(t.pos, "unknown attribute %s%s", excerpt(name), suggest(name, attrNames()))
}

// openCall consumes the "(" of a call to the function at t and opens a
// level of nesting.
func (p *parser) openCall(t token) error {
	if err := p.addNode(t); err != nil {
		return err
	}
	p.next()
	return p.enter(t)
}

// closeCall consumes the ")" of a call and closes its level of nesting.
func (p *parser) closeCall(fn string) (token, error) {
	rp, err := p.expect(tRParen, `")" to close `+fn+"(")
	if err != nil {
		return rp, err
	}
	p.leave()
	return rp, nil
}

// parseHeader parses header("Name") after the identifier t.
func (p *parser) parseHeader(t token) (*node, error) {
	if err := p.openCall(t); err != nil {
		return nil, err
	}
	arg := p.next()
	if arg.kind != tString {
		return nil, p.errTok(arg, `header needs a string literal header name, like header("X-Team"), found %s`, p.describe(arg))
	}
	if !validHeaderName(arg.val) {
		return nil, p.errAt(arg.pos, "invalid header name %s", excerpt(arg.val))
	}
	if err := p.addNode(arg); err != nil {
		return nil, err
	}
	rp, err := p.closeCall("header")
	if err != nil {
		return nil, err
	}
	return &node{
		kind: kHeader, typ: tyString, pos: t.pos, end: rp.end,
		name: textproto.CanonicalMIMEHeaderKey(arg.val),
	}, nil
}

// parseGlob parses glob(s, "pattern") after the identifier t.
func (p *parser) parseGlob(t token) (*node, error) {
	if err := p.openCall(t); err != nil {
		return nil, err
	}
	s, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if err := p.operand(s); err != nil {
		return nil, err
	}
	if s.typ != tyString {
		return nil, p.errAt(s.pos, "glob needs a string as its first argument, got %s", s.typ)
	}
	if _, err := p.expect(tComma, `"," after the first argument of glob`); err != nil {
		return nil, err
	}
	pat := p.next()
	if pat.kind != tString {
		return nil, p.errTok(pat, "glob needs a string literal pattern as its second argument, found %s", p.describe(pat))
	}
	g, gerr := glob.Compile(pat.val)
	if gerr != nil {
		return nil, p.errAt(pat.pos, "malformed glob pattern %s", excerpt(pat.val))
	}
	if p.opts.Tenant {
		if msg := TenantPatternProblem(pat.val, g); msg != "" {
			return nil, p.errAt(pat.pos, "%s", msg)
		}
	}
	p.globs++
	p.ranges += g.ClassRanges()
	if err := p.addNode(pat); err != nil {
		return nil, err
	}
	rp, err := p.closeCall("glob")
	if err != nil {
		return nil, err
	}
	return &node{kind: kGlob, typ: tyBool, pos: t.pos, end: rp.end, name: pat.val, kids: []*node{s}, glob: g}, nil
}

// parseHas parses has(tags.<key>) or has(header("Name")) after the
// identifier t.
func (p *parser) parseHas(t token) (*node, error) {
	if err := p.openCall(t); err != nil {
		return nil, err
	}
	x, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	if x.kind != kTag && x.kind != kHeader {
		return nil, p.errAt(x.pos, `has needs tags.<key> or header("Name")`)
	}
	rp, err := p.closeCall("has")
	if err != nil {
		return nil, err
	}
	return &node{kind: kHas, typ: tyBool, pos: t.pos, end: rp.end, kids: []*node{x}}, nil
}

// attrNames returns the names that suggestions for an unknown attribute
// are drawn from.
func attrNames() []string {
	names := make([]string, 0, len(attrs)+1)
	for name := range attrs {
		names = append(names, name)
	}
	return append(names, "tags.<key>")
}

// suggest returns `; did you mean "x"?` for the candidate closest to name,
// or "" if none is close.
func suggest(name string, candidates []string) string {
	if len(name) > excerptLen {
		return ""
	}
	best, bestDist := "", 3
	for _, c := range candidates {
		if d := editDistance(name, c); d < bestDist || (d == bestDist && best != "" && c < best) {
			best, bestDist = c, d
		}
	}
	if best == "" || bestDist > 2 {
		return ""
	}
	return fmt.Sprintf("; did you mean %q?", best)
}

// editDistance returns the Levenshtein distance between a and b in bytes.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
