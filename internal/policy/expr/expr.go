package expr

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"switchyard/internal/policy/glob"
)

// Limits on the source of an expression, enforced by Compile.
const (
	// MaxLen is the most bytes of source an expression may have.
	MaxLen = 1024
	// MaxDepth is the most levels of nesting an expression may have; a
	// level is opened by each parenthesized group, each operand of ! and
	// each function call's argument list.
	MaxDepth = 32
	// MaxNodes is the most nodes the syntax tree may have: one for each
	// literal, list element, list, attribute, function call and operator.
	MaxNodes = 128
)

// Env is the per-request environment an expression reads. The caller fills
// it; a nil *Env reads as the zero Env.
type Env struct {
	// Model is the requested model, Profile the routing profile and Task
	// the classified task.
	Model, Profile, Task string
	// Difficulty is the estimated difficulty of the request.
	Difficulty float64
	// KeyID is the API key's ID and KeyTags its tags.
	KeyID   string
	KeyTags []string
	// Tags are the validated X-Switchyard-Tags of the request.
	Tags map[string]string
	// Header is the request's http.Header, with canonical keys.
	Header map[string][]string
	// Stream, HasTools and HasImages describe the request body.
	Stream, HasTools, HasImages bool
	// EstInputTokens is the estimated number of input tokens.
	EstInputTokens int64
	// Hour (0-23) and Weekday (0-6, Sunday is 0) are the request's time in
	// UTC.
	Hour, Weekday int
}

// zeroEnv is what a nil *Env reads as.
var zeroEnv Env

// Error is a compile error at a position in the source. Line and Col are
// 1-based; Col counts bytes.
type Error struct {
	Line, Col int
	// Msg describes the error. It quotes at most 32 bytes of the source.
	Msg string
}

// Error returns "line:col: msg".
func (e *Error) Error() string {
	return strconv.Itoa(e.Line) + ":" + strconv.Itoa(e.Col) + ": " + e.Msg
}

// errorAt returns an *Error at byte offset off of src.
func errorAt(src string, off int, format string, args ...any) *Error {
	line, col := 1, 1
	for i := 0; i < off && i < len(src); i++ {
		if src[i] == '\n' {
			line, col = line+1, 1
		} else {
			col++
		}
	}
	return &Error{Line: line, Col: col, Msg: fmt.Sprintf(format, args...)}
}

// Program is a compiled expression. It is immutable and safe for concurrent
// use. Make one with Compile.
type Program struct {
	// nodes and globs count the expression's nodes and glob calls, and
	// ranges its glob patterns' class ranges.
	nodes, globs, ranges int
	src                  string
	eval                 func(*Env) bool
	explain              *explainNode
	readsContent         bool
	readsTime            bool
}

// explainNode is a bool node for Explain: its closure, its source text,
// and, for &&, its conjuncts.
type explainNode struct {
	eval func(*Env) bool
	text string
	and  []*explainNode
}

// Limits of what a tenant writes (DESIGN §13.4): a glob pattern in a
// tenant policy is at most MaxTenantPatternLen bytes with at most
// MaxTenantPatternStars runs of '*' and MaxTenantPatternClasses classes,
// and a glob there never matches a string longer than
// MaxTenantGlobSubject bytes.
const (
	MaxTenantPatternLen     = 256
	MaxTenantPatternStars   = 16
	MaxTenantPatternClasses = 16
	// MaxTenantPatternRanges bounds the ranges of a tenant pattern's
	// classes in all: what one non-ASCII byte can cost.
	MaxTenantPatternRanges = 32
	MaxTenantGlobSubject   = 4 << 10
)

// Options are the compile options.
type Options struct {
	// Tenant compiles an expression a tenant wrote: its glob patterns are
	// bounded (TenantPatternProblem), and its globs never match a string
	// longer than MaxTenantGlobSubject.
	Tenant bool
}

// TenantPatternProblem returns why the compiled glob pattern g (written
// as text) is too large for a tenant policy, or "".
func TenantPatternProblem(text string, g *glob.Pattern) string {
	switch {
	case len(text) > MaxTenantPatternLen:
		return fmt.Sprintf("a glob pattern in a tenant policy is at most %d bytes", MaxTenantPatternLen)
	case g.Stars() > MaxTenantPatternStars:
		return fmt.Sprintf("a glob pattern in a tenant policy has at most %d runs of *", MaxTenantPatternStars)
	case g.Classes() > MaxTenantPatternClasses:
		return fmt.Sprintf("a glob pattern in a tenant policy has at most %d character classes", MaxTenantPatternClasses)
	case g.ClassRanges() > MaxTenantPatternRanges:
		return fmt.Sprintf("the character classes of a glob pattern in a tenant policy have at most %d ranges in all", MaxTenantPatternRanges)
	}
	return ""
}

// Compile parses, type-checks and compiles src. Its errors are *Error.
func Compile(src string) (*Program, error) { return CompileWith(src, Options{}) }

// CompileWith is Compile with options.
func CompileWith(src string, opts Options) (*Program, error) {
	if len(src) > MaxLen {
		return nil, errorAt(src, MaxLen, "expression is %d bytes, more than the limit of %d", len(src), MaxLen)
	}
	if !utf8.ValidString(src) {
		off := 0
		for off < len(src) {
			r, size := utf8.DecodeRuneInString(src[off:])
			if r == utf8.RuneError && size <= 1 {
				break
			}
			off += size
		}
		return nil, errorAt(src, off, "expression is not valid UTF-8")
	}
	toks, lexErr := lex(src)
	p := &parser{src: src, toks: toks, lexErr: lexErr, opts: opts}
	root, err := p.parse()
	if err != nil {
		return nil, err
	}
	c := &compiler{src: src}
	if opts.Tenant {
		c.subjectLimit = MaxTenantGlobSubject
	}
	prog := &Program{src: src, eval: c.boolFn(root), explain: c.explainTree(root), nodes: p.nodes, globs: p.globs, ranges: p.ranges}
	prog.readsContent, prog.readsTime = c.readsContent, c.readsTime
	return prog, nil
}

// Eval reports whether the expression holds for env. It does not allocate.
func (p *Program) Eval(env *Env) bool {
	if p == nil || p.eval == nil {
		return false
	}
	if env == nil {
		env = &zeroEnv
	}
	return p.eval(env)
}

// Explain reports whether the expression holds for env and, if it does
// not, the source text of the first sub-expression that fails: for a chain
// of &&, the explanation of its first false operand; for any other node,
// its own source text. Explain is for route explain and may allocate.
func (p *Program) Explain(env *Env) (ok bool, failing string) {
	if p == nil || p.eval == nil {
		return false, ""
	}
	if env == nil {
		env = &zeroEnv
	}
	if p.eval(env) {
		return true, ""
	}
	n := p.explain
	for descended := true; descended; {
		descended = false
		for _, k := range n.and {
			if !k.eval(env) {
				n, descended = k, true
				break
			}
		}
	}
	return false, n.text
}

// Nodes returns how many nodes the expression has, and Globs how many
// glob calls: what one evaluation can cost.
func (p *Program) Nodes() int { return p.nodes }

// Globs returns how many glob calls the expression has.
func (p *Program) Globs() int { return p.globs }

// ClassRanges returns how many class ranges its glob patterns have.
func (p *Program) ClassRanges() int { return p.ranges }

// ReadsContent reports whether the expression reads an attribute derived
// from the request's content: task, difficulty or est_input_tokens.
func (p *Program) ReadsContent() bool { return p.readsContent }

// ReadsTime reports whether the expression reads time.hour or time.weekday.
func (p *Program) ReadsTime() bool { return p.readsTime }

// String returns the source of the expression as given to Compile.
func (p *Program) String() string { return p.src }

// trimmed returns the source text of n without surrounding whitespace.
func trimmed(src string, n *node) string {
	return strings.TrimSpace(src[n.pos:n.end])
}
