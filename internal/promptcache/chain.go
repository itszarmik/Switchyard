// Package promptcache identifies the prompt prefixes of chat requests and
// remembers which deployment's provider cache holds them (DESIGN §11.4),
// so that routing can estimate a warm deployment with the cached tokens
// its provider reported, at the cached-input price.
//
// A request's prefix chain follows the prefix providers actually cache,
// as Anthropic renders it: h_0 covers its tools, tool_choice,
// response_format and every system and developer message, wherever they
// appear (the anthropic adapter moves them all into the system prompt, and
// the JSON-mode instruction of a json_object request joins them); then
// h_i covers h_{i-1} and the request's i-th other message, so h_i
// identifies the rendered prefix up to that message. A change in any of
// what h_0 covers changes every position: a miss everywhere, which is
// exact for Anthropic and only pessimistic for providers that cache
// implicitly.
//
// A served response records the positions its provider can serve from
// cache on the next request (where its breakpoints sat on Anthropic; the
// whole prompt and h_0 elsewhere), with the deployment that served it and
// the tokens its provider reported as cached or written; a later request
// looks up the last positions of its own chain and h_0, and takes the
// longest match.
//
// Only hashes, deployment ids, token counts and times are stored, never
// content, and every key is scoped by tenant, so one tenant's routing
// never reveals that another sent the same prompt.
package promptcache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"

	"switchyard/internal/cache"
	"switchyard/internal/schema"
)

// keyPrefix starts every affinity key; v1 is the key and hash format.
const keyPrefix = "sy:pa:v1:"

// chainDomain separates the chain's hashes from any other hash of the
// same bytes.
const chainDomain = "sy-pa-v1"

// noTools is what h_0 hashes for a request without tools (absent, null or
// empty), so that it differs from any tools array.
const noTools = "no-tools"

// Hash is one position of a prefix chain.
type Hash [sha256.Size]byte

// Position kinds, as a Match reports them.
const (
	// KindPrompt is a match on the request's whole prompt: the same
	// prompt was served before, a retry or a repeat.
	KindPrompt = "prompt"
	// KindTurn is a match on an earlier position of the conversation:
	// usually the previous turn's prompt, or a few tool steps back.
	KindTurn = "turn"
	// KindPrefix is a match on the tools and leading system messages
	// only.
	KindPrefix = "prefix"
)

// Chain is a request's prefix chain.
type Chain struct {
	// hashes[i] is h_i, for i in 0..n, n the number of messages that are
	// not system or developer messages.
	hashes []Hash
	// bytes[i] is the raw size of what h_i covers, for the token estimate
	// of a position.
	bytes []int64
	// prefix reports that the request has tools or a system message.
	prefix bool
}

// isSystem reports whether a message role goes into the system prompt.
func isSystem(role string) bool { return role == "system" || role == "developer" }

// NewChain returns the prefix chain of req, and false when a part of it
// is not valid JSON, which the gateway's decoding rules out (the request
// then gets no affinity).
func NewChain(req *schema.ChatRequest) (*Chain, bool) {
	msgs := req.Messages()
	tools := req.Tools()
	n := 0
	for _, m := range msgs {
		if !isSystem(m.Role) {
			n++
		}
	}
	c := &Chain{hashes: make([]Hash, n+1), bytes: make([]int64, n+1), prefix: len(tools) > 0}
	h := sha256.New()
	w := &canonicalWriter{h: h}
	var lp [binary.MaxVarintLen64]byte
	_, _ = h.Write(lp[:binary.PutUvarint(lp[:], uint64(len(chainDomain)))])
	_, _ = h.Write([]byte(chainDomain))
	if len(tools) > 0 {
		w.writeTag(tagArray)
		w.writeUvarint(len(tools))
		for _, t := range tools {
			if _, err := w.value(t, 0, stripDepth, 0); err != nil {
				return nil, false
			}
			c.bytes[0] += int64(len(t))
		}
	} else {
		w.writeTagged(tagString, []byte(noTools))
	}
	for _, field := range []string{"tool_choice", "response_format"} {
		raw, ok := req.Field(field)
		if !ok {
			w.writeTag(tagAbsent)
			continue
		}
		if _, err := w.value(raw, 0, 0, 0); err != nil {
			return nil, false
		}
		c.bytes[0] += int64(len(raw))
	}
	systems := 0
	for _, m := range msgs {
		if isSystem(m.Role) {
			systems++
		}
	}
	w.writeTag(tagArray)
	w.writeUvarint(systems)
	for _, m := range msgs {
		if !isSystem(m.Role) {
			continue
		}
		if _, err := w.value(m.Raw, 0, stripDepth, 0); err != nil {
			return nil, false
		}
		c.bytes[0] += int64(len(m.Raw))
		c.prefix = true
	}
	h.Sum(c.hashes[0][:0])
	i := 0
	for _, m := range msgs {
		if isSystem(m.Role) {
			continue
		}
		h.Reset()
		_, _ = h.Write(c.hashes[i][:])
		if _, err := w.value(m.Raw, 0, stripDepth, 0); err != nil {
			return nil, false
		}
		h.Sum(c.hashes[i+1][:0])
		c.bytes[i+1] = c.bytes[i] + int64(len(m.Raw))
		i++
	}
	return c, true
}

// Len returns n, the number of messages that are not system or developer
// messages: the chain's last position.
func (c *Chain) Len() int { return len(c.hashes) - 1 }

// HasPrefix reports whether the request has a tools-and-system prefix
// worth recording at position 0: tools, or at least one system or
// developer message.
func (c *Chain) HasPrefix() bool { return c.prefix }

// Bytes returns the raw size of what h_i covers: the tools, tool_choice,
// response_format and system messages, and the first i other messages.
func (c *Chain) Bytes(i int) int64 { return c.bytes[i] }

// Key returns the store key of position i for tenant:
// sy:pa:v1:<tenant>:<hex h_i>, with the tenant escaped as every gateway
// key escapes it (cache.EscapeID).
func (c *Chain) Key(tenant string, i int) string {
	var b strings.Builder
	t := cache.EscapeID(tenant)
	b.Grow(len(keyPrefix) + len(t) + 1 + 2*sha256.Size)
	b.WriteString(keyPrefix)
	b.WriteString(t)
	b.WriteByte(':')
	var x [2 * sha256.Size]byte
	hex.Encode(x[:], c.hashes[i][:])
	b.Write(x[:])
	return b.String()
}

// Positions returns the positions a lookup reads, longest first: n,
// n-1, …, n-lookback (not below 1), and then 0 when the request has a
// prefix. Positions count messages other than system and developer ones:
// the previous turn's prompt is usually 2 back (an answer and a
// question), and a tool step adds one assistant message and one message
// per tool result.
func (c *Chain) Positions(lookback int) []int {
	n := c.Len()
	low := max(n-max(lookback, 0), 1)
	out := make([]int, 0, max(n-low+2, 1))
	for i := n; i >= low; i-- {
		out = append(out, i)
	}
	if c.HasPrefix() {
		out = append(out, 0)
	}
	return out
}

// Kind returns the kind of a match at position i: KindPrompt for n,
// KindPrefix for 0, and KindTurn otherwise.
func (c *Chain) Kind(i int) string {
	switch i {
	case c.Len():
		return KindPrompt
	case 0:
		return KindPrefix
	}
	return KindTurn
}

// Match is the longest position of a chain a lookup found.
type Match struct {
	// Position is i, the index of h_i; Kind is its kind (Chain.Kind).
	Position int
	Kind     string
	// Key is its store key.
	Key string
	// Entry is what was recorded there.
	Entry Entry
}

// Best returns the longest of positions whose entry (at the same index of
// entries) is set, or false when none is.
func (c *Chain) Best(tenant string, positions []int, entries []Entry) (Match, bool) {
	best := -1
	for k, p := range positions {
		if k < len(entries) && entries[k].set() && (best < 0 || p > positions[best]) {
			best = k
		}
	}
	if best < 0 {
		return Match{}, false
	}
	p := positions[best]
	return Match{Position: p, Kind: c.Kind(p), Key: c.Key(tenant, p), Entry: entries[best]}, true
}
