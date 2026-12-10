package expr

// mapListLen is the list length from which string membership uses a map
// rather than a scan.
const mapListLen = 9

// compiler turns a type-checked tree into closures. Every closure is
// resolved for its operand types here, so evaluation does no type
// switching and allocates nothing.
type compiler struct {
	// subjectLimit, when above 0, is the longest string a glob matches.
	subjectLimit int
	src          string
	readsContent bool
	readsTime    bool
}

// explainTree builds the Explain tree of the bool node n.
func (c *compiler) explainTree(n *node) *explainNode {
	e := &explainNode{eval: c.boolFn(n), text: trimmed(c.src, n)}
	if n.kind == kAnd {
		for _, k := range n.kids {
			e.and = append(e.and, c.explainTree(k))
		}
	}
	return e
}

// boolFn compiles the bool node n. The closure is cached on the node.
func (c *compiler) boolFn(n *node) func(*Env) bool {
	if n.fn == nil {
		n.fn = c.compileBool(n)
	}
	return n.fn
}

func (c *compiler) compileBool(n *node) func(*Env) bool {
	switch n.kind {
	case kLit:
		if n.b {
			return func(*Env) bool { return true }
		}
		return func(*Env) bool { return false }
	case kAttr:
		switch n.attr {
		case aStream:
			return func(e *Env) bool { return e.Stream }
		case aHasTools:
			return func(e *Env) bool { return e.HasTools }
		case aHasImages:
			return func(e *Env) bool { return e.HasImages }
		}
	case kNot:
		f := c.boolFn(n.kids[0])
		return func(e *Env) bool { return !f(e) }
	case kAnd, kOr:
		return c.chain(n)
	case kCmp:
		return c.cmp(n)
	case kIn:
		return c.in(n)
	case kGlob:
		s, g, limit := c.strFn(n.kids[0]), n.glob, c.subjectLimit
		return func(e *Env) bool {
			v := s(e)
			return (limit == 0 || len(v) <= limit) && g.Match(v)
		}
	case kHas:
		x := n.kids[0]
		name := x.name
		if x.kind == kTag {
			return func(e *Env) bool {
				_, ok := e.Tags[name]
				return ok
			}
		}
		return func(e *Env) bool { return len(e.Header[name]) > 0 }
	}
	panic("expr: internal error: no bool closure for a " + n.typ.String() + " node")
}

// chain compiles an && or || chain.
func (c *compiler) chain(n *node) func(*Env) bool {
	fs := make([]func(*Env) bool, len(n.kids))
	for i, k := range n.kids {
		fs[i] = c.boolFn(k)
	}
	if n.kind == kAnd {
		if len(fs) == 2 {
			a, b := fs[0], fs[1]
			return func(e *Env) bool { return a(e) && b(e) }
		}
		return func(e *Env) bool {
			for _, f := range fs {
				if !f(e) {
					return false
				}
			}
			return true
		}
	}
	if len(fs) == 2 {
		a, b := fs[0], fs[1]
		return func(e *Env) bool { return a(e) || b(e) }
	}
	return func(e *Env) bool {
		for _, f := range fs {
			if f(e) {
				return true
			}
		}
		return false
	}
}

// cmp compiles a comparison; the parser checked the operand types.
func (c *compiler) cmp(n *node) func(*Env) bool {
	l, r := n.kids[0], n.kids[1]
	switch l.typ {
	case tyString:
		return c.cmpString(n.op, l, r)
	case tyNumber:
		return c.cmpNumber(n.op, l, r)
	}
	a, b := c.boolFn(l), c.boolFn(r)
	if n.op == tEq {
		return func(e *Env) bool { return a(e) == b(e) }
	}
	return func(e *Env) bool { return a(e) != b(e) }
}

func (c *compiler) cmpString(op tokKind, l, r *node) func(*Env) bool {
	a := c.strFn(l)
	if r.kind == kLit {
		lit := r.str
		if op == tEq {
			return func(e *Env) bool { return a(e) == lit }
		}
		return func(e *Env) bool { return a(e) != lit }
	}
	b := c.strFn(r)
	if op == tEq {
		return func(e *Env) bool { return a(e) == b(e) }
	}
	return func(e *Env) bool { return a(e) != b(e) }
}

func (c *compiler) cmpNumber(op tokKind, l, r *node) func(*Env) bool {
	a := c.numFn(l)
	if r.kind == kLit {
		lit := r.num
		switch op {
		case tEq:
			return func(e *Env) bool { return a(e) == lit }
		case tNe:
			return func(e *Env) bool { return a(e) != lit }
		case tLt:
			return func(e *Env) bool { return a(e) < lit }
		case tLe:
			return func(e *Env) bool { return a(e) <= lit }
		case tGt:
			return func(e *Env) bool { return a(e) > lit }
		default:
			return func(e *Env) bool { return a(e) >= lit }
		}
	}
	b := c.numFn(r)
	switch op {
	case tEq:
		return func(e *Env) bool { return a(e) == b(e) }
	case tNe:
		return func(e *Env) bool { return a(e) != b(e) }
	case tLt:
		return func(e *Env) bool { return a(e) < b(e) }
	case tLe:
		return func(e *Env) bool { return a(e) <= b(e) }
	case tGt:
		return func(e *Env) bool { return a(e) > b(e) }
	default:
		return func(e *Env) bool { return a(e) >= b(e) }
	}
}

// in compiles x in [list] and s in key.tags.
func (c *compiler) in(n *node) func(*Env) bool {
	l, r := n.kids[0], n.kids[1]
	switch r.typ {
	case tyStringSet:
		s := c.strFn(l)
		return func(e *Env) bool {
			v := s(e)
			for _, t := range e.KeyTags {
				if t == v {
					return true
				}
			}
			return false
		}
	case tyNumberList:
		x, list := c.numFn(l), r.nums
		return func(e *Env) bool {
			v := x(e)
			for _, w := range list {
				if v == w {
					return true
				}
			}
			return false
		}
	}
	s := c.strFn(l)
	if len(r.strs) >= mapListLen {
		set := make(map[string]struct{}, len(r.strs))
		for _, w := range r.strs {
			set[w] = struct{}{}
		}
		return func(e *Env) bool {
			_, ok := set[s(e)]
			return ok
		}
	}
	list := r.strs
	return func(e *Env) bool {
		v := s(e)
		for _, w := range list {
			if v == w {
				return true
			}
		}
		return false
	}
}

// strFn compiles the string node n.
func (c *compiler) strFn(n *node) func(*Env) string {
	switch n.kind {
	case kLit:
		s := n.str
		return func(*Env) string { return s }
	case kTag:
		key := n.name
		return func(e *Env) string { return e.Tags[key] }
	case kHeader:
		name := n.name
		return func(e *Env) string {
			if v := e.Header[name]; len(v) > 0 {
				return v[0]
			}
			return ""
		}
	case kAttr:
		switch n.attr {
		case aModel:
			return func(e *Env) string { return e.Model }
		case aProfile:
			return func(e *Env) string { return e.Profile }
		case aTask:
			c.readsContent = true
			return func(e *Env) string { return e.Task }
		case aKeyID:
			return func(e *Env) string { return e.KeyID }
		}
	}
	panic("expr: internal error: no string closure for a " + n.typ.String() + " node")
}

// numFn compiles the number node n.
func (c *compiler) numFn(n *node) func(*Env) float64 {
	switch n.kind {
	case kLit:
		v := n.num
		return func(*Env) float64 { return v }
	case kAttr:
		switch n.attr {
		case aDifficulty:
			c.readsContent = true
			return func(e *Env) float64 { return e.Difficulty }
		case aEstInputTokens:
			c.readsContent = true
			return func(e *Env) float64 { return float64(e.EstInputTokens) }
		case aHour:
			c.readsTime = true
			return func(e *Env) float64 { return float64(e.Hour) }
		case aWeekday:
			c.readsTime = true
			return func(e *Env) float64 { return float64(e.Weekday) }
		}
	}
	panic("expr: internal error: no number closure for a " + n.typ.String() + " node")
}
