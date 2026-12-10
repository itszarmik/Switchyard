package router

import (
	"encoding/binary"
	"runtime"
	"slices"
	"sync"

	"switchyard/internal/policy"
	"switchyard/internal/policy/glob"
)

// GlobIndex holds, for every glob of a set of policies' allow, deny and
// prefer lists, the deployments of a Router it matches, one bit per
// deployment (review round 3, A20/B21). It is built when the policies are
// (the gateway builds one per snapshot and policy set), never on the
// request path, so a decision reads a bit per glob and candidate, takes
// no lock and allocates nothing, however many policies and tenants there
// are; a glob it lacks is matched directly. It is immutable and safe for
// concurrent use.
type GlobIndex struct {
	// router is the Router whose deployments the bits index (a base
	// Router, never an overlay's view), and ids their ids, in order.
	router *Router
	ids    []string
	// idx maps each glob to its set in sets; equal sets are stored once
	// (most globs of a deny list match nothing: they share the empty
	// set, sets[0]).
	idx  map[string]uint32
	sets [][]uint64
}

// NewGlobIndex returns the index of every glob of e's policies over r's
// deployments (its base's, for an overlay's view). It reuses prev's
// matches of the globs it shares when prev indexes the same deployments,
// so that a policy change matches only the globs it adds.
func (r *Router) NewGlobIndex(e *policy.Engine, prev *GlobIndex) *GlobIndex {
	if e == nil {
		return r.indexGlobs(func(func(string)) {}, prev)
	}
	return r.indexGlobs(e.Globs, prev)
}

// indexGlobs is NewGlobIndex for the globs globs passes.
func (r *Router) indexGlobs(globs func(func(string)), prev *GlobIndex) *GlobIndex {
	if r.base != nil {
		r = r.base
	}
	words := (len(r.deps) + 63) / 64
	ix := &GlobIndex{router: r, ids: make([]string, len(r.deps)), idx: map[string]uint32{}, sets: [][]uint64{make([]uint64, words)}}
	for i := range r.deps {
		ix.ids[i] = r.deps[i].d.ID
	}
	if prev != nil && prev.router != r && !slices.Equal(prev.ids, ix.ids) {
		prev = nil
	}
	if prev != nil {
		ix.sets = slices.Clone(prev.sets) // prev's sets keep their numbers
	}
	// The globs to match: those prev lacks (pending in idx).
	const pending = ^uint32(0)
	var todo []string
	globs(func(g string) {
		if _, ok := ix.idx[g]; ok {
			return
		}
		if prev != nil {
			if v, ok := prev.idx[g]; ok {
				ix.idx[g] = v
				return
			}
		}
		ix.idx[g] = pending
		todo = append(todo, g)
	})
	sets := matchGlobs(ix.ids, todo)
	// Equal sets are kept once.
	byContent := make(map[string]uint32, len(ix.sets))
	for v, set := range ix.sets {
		byContent[string(u64Bytes(set))] = uint32(v) //nolint:gosec // fewer sets than globs
	}
	add := func(g string, set []uint64) {
		key := string(u64Bytes(set))
		v, ok := byContent[key]
		if !ok {
			v = uint32(len(ix.sets)) //nolint:gosec // fewer sets than globs
			// A copy, so that the index does not keep all of sets.
			ix.sets = append(ix.sets, slices.Clone(set))
			byContent[key] = v
		}
		ix.idx[g] = v
	}
	for k, g := range todo {
		add(g, sets[k*words:(k+1)*words:(k+1)*words])
	}
	return ix
}

// matchGlobs returns, for each glob, the set of ids it matches, words
// per glob, in order. A glob needing more bytes than an id, or a literal
// byte it lacks, does not match it without running path.Match (ids are
// short, where path.Match beats compiling the glob); a malformed glob,
// which validation refuses, matches none, as in match. Many globs are
// matched on every CPU.
func matchGlobs(ids []string, globs []string) []uint64 {
	words := (len(ids) + 63) / 64
	out := make([]uint64, len(globs)*words)
	idLits := make([][4]uint64, len(ids))
	for i, id := range ids {
		for j := 0; j < len(id); j++ {
			idLits[i][id[j]>>6] |= 1 << (id[j] & 63)
		}
	}
	work := func(lo, hi int) {
		for k := lo; k < hi; k++ {
			n, lits := glob.Needs(globs[k])
			if n < 0 {
				continue
			}
			set := out[k*words : (k+1)*words]
			for i, id := range ids {
				if len(id) < n || lits[0]&^idLits[i][0]|lits[1]&^idLits[i][1]|lits[2]&^idLits[i][2]|lits[3]&^idLits[i][3] != 0 {
					continue
				}
				if match(globs[k], id) {
					set[i>>6] |= 1 << (i & 63)
				}
			}
		}
	}
	const batch = 256
	if len(globs) <= batch {
		work(0, len(globs))
		return out
	}
	var wg sync.WaitGroup
	next := make(chan int)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for lo := range next {
				work(lo, min(lo+batch, len(globs)))
			}
		})
	}
	for lo := 0; lo < len(globs); lo += batch {
		next <- lo
	}
	close(next)
	wg.Wait()
	return out
}

// u64Bytes returns the bytes of words, little endian.
func u64Bytes(words []uint64) []byte {
	out := make([]byte, 0, 8*len(words))
	for _, w := range words {
		out = binary.LittleEndian.AppendUint64(out, w)
	}
	return out
}

// bits returns the set of deployments g matches, or nil when the index
// lacks g.
func (ix *GlobIndex) bits(g string) []uint64 {
	if v, ok := ix.idx[g]; ok {
		return ix.sets[v]
	}
	return nil
}

// Len returns the number of globs in the index.
func (ix *GlobIndex) Len() int {
	if ix == nil {
		return 0
	}
	return len(ix.idx)
}

// Bytes returns about how much memory the index takes beyond the glob
// strings, which the policies hold: a map entry per glob and the distinct
// sets.
func (ix *GlobIndex) Bytes() int {
	if ix == nil {
		return 0
	}
	const entry = 16 + 4 + 12 // key header, value, map overhead
	return len(ix.idx)*entry + len(ix.sets)*(24+8*((len(ix.ids)+63)/64))
}

// listBits are a decision's policy lists resolved against a GlobIndex:
// each glob's bitset, nil for one the index lacks.
type listBits struct {
	deny, allow, tenantAllow, prefer [][]uint64
	// base is how many deployments the bits cover: the base Router's.
	base int
}

// noBits resolves nothing: every glob is matched directly.
var noBits listBits

var listBitsPool = sync.Pool{New: func() any { return new(listBits) }}

// listsFor resolves pol's lists against ix for a decision on r, or
// returns nil when ix does not index r's deployments; release it with
// put.
func (r *Router) listsFor(ix *GlobIndex, pol *policy.Effective) *listBits {
	root := r
	if r.base != nil {
		root = r.base
	}
	if ix == nil || ix.router != root {
		return nil
	}
	lb := listBitsPool.Get().(*listBits)
	lb.base = len(root.deps)
	resolve := func(dst [][]uint64, l []string) [][]uint64 {
		dst = dst[:0]
		for _, g := range l {
			dst = append(dst, ix.bits(g))
		}
		return dst
	}
	lb.deny, lb.allow = resolve(lb.deny, pol.Deny), resolve(lb.allow, pol.Allow)
	lb.tenantAllow, lb.prefer = resolve(lb.tenantAllow, pol.TenantAllow), resolve(lb.prefer, pol.Prefer)
	return lb
}

func (lb *listBits) put() {
	if lb != nil {
		listBitsPool.Put(lb)
	}
}

// depMatch matches policy globs against one deployment: deployment i of
// a Router's view, with id, through lb when it covers it.
type depMatch struct {
	lb *listBits
	i  int
	id string
}

// match reports whether glob k of list, whose resolved bits are bits,
// matches the deployment.
func (m *depMatch) match(list []string, bits [][]uint64, k int) bool {
	if m.lb != nil && m.i < m.lb.base && k < len(bits) && bits[k] != nil {
		return bits[k][m.i>>6]&(1<<(m.i&63)) != 0
	}
	return match(list[k], m.id)
}
