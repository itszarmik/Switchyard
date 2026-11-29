package promptcache

import (
	"bytes"
	"encoding/json"
	"slices"

	"switchyard/internal/schema"
)

// Markers are the cache_control markers a client put on a chat request,
// where the anthropic adapter forwards them, and where the adapter's
// automatic markers would go. It is the one definition of a marker that
// the gateway (its estimate, its admission and what it records) and the
// anthropic adapter (whether to place automatic markers) share.
//
// A marker is a cache_control member, absent or null being none, on a
// tool or its function (one per tool), on a system, developer, user,
// assistant or tool message, or on one of its content parts, that the
// adapter forwards: not one on an empty text part, which the adapter
// drops with the part, nor one on a message that translates to no block.
// Member names match as encoding/json, which the adapter decodes with,
// matches them: case-insensitively, with escapes decoded.
type Markers struct {
	// Count is the number of client markers.
	Count int
	// Hour reports that at least one asks for the 1-hour lifetime.
	Hour bool
	// Positions are the chain positions (see Chain) whose whole prefix a
	// client marker caches, ascending and without duplicates: 0 for a
	// marker on the block that ends the tools-and-system prefix (the last
	// system block when there is system content, else the last tool), i
	// for one on the last block of the i-th other message. A marker
	// elsewhere (on another tool, an earlier system block or an earlier
	// part of a message) caches a shorter prefix that no chain position
	// covers: it counts, but has no position.
	Positions []int
	// Prefix reports that the automatic prefix marker has a block to go
	// on: a tool, or a system or developer message with text.
	Prefix bool
	// Last is the chain position of the last message that is not a
	// system or developer message and translates to a block, where the
	// automatic conversation marker goes; 0 when there is none.
	Last int
}

// AutoPositions returns the chain positions of the automatic markers: 0
// when the prefix marker has a place, and Last when it is set.
func (m Markers) AutoPositions() []int {
	var out []int
	if m.Prefix {
		out = append(out, 0)
	}
	if m.Last > 0 {
		out = append(out, m.Last)
	}
	return out
}

// LookbackBlocks is how many block positions Anthropic checks from a
// breakpoint, the breakpoint's own included ("The system checks at most
// 20 positions for each breakpoint", platform.claude.com prompt-caching
// docs, as of 2026-11-29).
const LookbackBlocks = 20

// Readable reports whether req, with markers at positions, can read an
// entry recorded at position p on a provider that caches at breakpoints:
// it looks back from each breakpoint, so a marker must sit at p, or after
// it with fewer than LookbackBlocks blocks between. Blocks are estimated
// from the messages after p: a string content counts 1, an array its
// parts, a tool call 1 and a tool message 1. Anthropic counts a run of
// tool results (or tool calls) as one position, so this overcounts them,
// erring toward no discount.
func Readable(req *schema.ChatRequest, positions []int, p int) bool {
	var msgs []schema.Message // the messages after p, in chain order
	pos := 0
	for _, m := range req.Messages() {
		if isSystem(m.Role) {
			continue
		}
		pos++
		if pos > p {
			msgs = append(msgs, m)
		}
	}
	for _, q := range positions {
		if q < p {
			continue
		}
		blocks := 0
		for _, m := range msgs[:q-p] {
			if blocks += blockCount(m); blocks >= LookbackBlocks {
				break
			}
		}
		if blocks < LookbackBlocks {
			return true
		}
	}
	return false
}

// blockCount estimates the blocks a message translates to, for Readable.
func blockCount(m schema.Message) int {
	if m.Role == "tool" {
		return 1
	}
	var om openAIMessage
	_ = json.Unmarshal(m.Raw, &om)
	n := len(om.ToolCalls)
	var str string
	if json.Unmarshal(om.Content, &str) == nil {
		return n + 1
	}
	var parts []json.RawMessage
	_ = json.Unmarshal(om.Content, &parts)
	return n + len(parts)
}

// openAIMessage is what ClientMarkers decodes of a message that may hold
// a marker or decide where one goes.
type openAIMessage struct {
	Role         string            `json:"role"`
	Content      json.RawMessage   `json:"content"`
	ToolCalls    []json.RawMessage `json:"tool_calls"`
	CacheControl json.RawMessage   `json:"cache_control"`
}

// openAIPart is a content part, as the adapter decodes it.
type openAIPart struct {
	Type         string          `json:"type"`
	Text         string          `json:"text"`
	Refusal      string          `json:"refusal"`
	CacheControl json.RawMessage `json:"cache_control"`
}

// ClientMarkers returns the markers of req. Only tools and messages that
// may name cache_control are decoded for markers (see mentions), so a
// request without markers costs a byte scan per message, and the last
// message and the first system message are decoded to place the automatic
// markers.
func ClientMarkers(req *schema.ChatRequest) Markers {
	var m Markers
	msgs := req.Messages()

	// The system messages decide where the prefix ends: the last block of
	// the last one with text, if any.
	lastSys := -1
	for i, msg := range msgs {
		if !isSystem(msg.Role) {
			continue
		}
		var om openAIMessage
		_ = json.Unmarshal(msg.Raw, &om)
		if hasText(contentParts(om.Content)) {
			lastSys = i
		}
	}

	tools := req.Tools()
	m.Prefix = len(tools) > 0 || lastSys >= 0
	prefixMarked := false
	for j, t := range tools {
		if !mentions(t) {
			continue
		}
		var tool struct {
			CacheControl json.RawMessage `json:"cache_control"`
			Function     struct {
				CacheControl json.RawMessage `json:"cache_control"`
			} `json:"function"`
		}
		if json.Unmarshal(t, &tool) == nil && (m.add(tool.CacheControl) || m.add(tool.Function.CacheControl)) &&
			j == len(tools)-1 && lastSys < 0 {
			prefixMarked = true // the last tool ends the prefix
		}
	}

	pos := make([]int, len(msgs)) // chain position of each message
	n := 0
	for i, msg := range msgs {
		if !isSystem(msg.Role) {
			n++
			pos[i] = n
		}
	}
	for i, msg := range msgs {
		if !mentions(msg.Raw) {
			continue
		}
		var om openAIMessage
		_ = json.Unmarshal(msg.Raw, &om)
		parts := contentParts(om.Content)
		blocks := hasBlocks(om, parts)
		if isSystem(msg.Role) {
			blocks = hasText(parts)
		}
		msgMarker := blocks && m.add(om.CacheControl)
		last := false // a marker on the message's last block
		lastPart := lastBlockPart(om, parts, isSystem(msg.Role))
		for k, p := range parts {
			if (p.Type != "text" || p.Text != "") && m.add(p.CacheControl) && k == lastPart {
				last = true
			}
		}
		if msg.Role == "tool" {
			// Every marker of a tool message goes on its one tool_result.
			last = last || msgMarker || slices.ContainsFunc(parts, func(p openAIPart) bool { return marker(p.CacheControl) })
		}
		last = last || msgMarker
		switch {
		case !last:
		case isSystem(msg.Role):
			if i == lastSys {
				prefixMarked = true
			}
		default:
			m.Positions = append(m.Positions, pos[i])
		}
	}
	if prefixMarked {
		m.Positions = append(m.Positions, 0)
	}
	slices.Sort(m.Positions)
	m.Positions = slices.Compact(m.Positions)
	for i := len(msgs) - 1; i >= 0; i-- {
		if isSystem(msgs[i].Role) {
			continue
		}
		var om openAIMessage
		if json.Unmarshal(msgs[i].Raw, &om) == nil && hasBlocks(om, contentParts(om.Content)) {
			m.Last = pos[i]
			break
		}
	}
	return m
}

// marker reports whether raw is a marker: anything but absent or null.
func marker(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// lastBlockPart returns the index of the part that translates to a
// message's last block, or -1 when a tool call (an assistant's tool_use
// blocks come after its text) or nothing does: the last part with text
// (or a refusal), or of another kind; a system message's last text part.
func lastBlockPart(om openAIMessage, parts []openAIPart, system bool) int {
	if len(om.ToolCalls) > 0 && !system {
		return -1
	}
	for k := len(parts) - 1; k >= 0; k-- {
		p := parts[k]
		switch {
		case p.Type == "text":
			if p.Text != "" {
				return k
			}
		case system:
		case p.Type == "refusal":
			if p.Refusal != "" {
				return k
			}
		default:
			return k
		}
	}
	return -1
}

// contentParts decodes message content: a string is one text part.
func contentParts(raw json.RawMessage) []openAIPart {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []openAIPart{{Type: "text", Text: s}}
	}
	var parts []openAIPart
	_ = json.Unmarshal(raw, &parts)
	return parts
}

// hasText reports whether parts hold a text part with text.
func hasText(parts []openAIPart) bool {
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			return true
		}
	}
	return false
}

// hasBlocks reports whether a message translates to at least one block,
// as the anthropic adapter translates it: a tool message always does (a
// tool_result), any other one through a part with text (or a refusal),
// another kind of part, or a tool call.
func hasBlocks(m openAIMessage, parts []openAIPart) bool {
	if m.Role == "tool" || len(m.ToolCalls) > 0 {
		return true
	}
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				return true
			}
		case "refusal":
			if p.Refusal != "" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// mentions reports whether raw may hold a cache_control member as
// encoding/json reads member names: the name in any case, or a \u00XX
// escape of an ASCII letter or underscore, which could spell it.
func mentions(raw []byte) bool {
	if bytes.Contains(raw, cacheControlName) {
		return true
	}
	// The underscore does not fold, so each one is a place where the name
	// in another case could be: "cache" before it, "control" after.
	for i := 0; ; i++ {
		j := bytes.IndexByte(raw[i:], '_')
		if j < 0 {
			break
		}
		i += j
		if i >= 5 && i+8 <= len(raw) && bytes.EqualFold(raw[i-5:i+8], cacheControlName) {
			return true
		}
	}
	for i := 0; ; {
		j := bytes.Index(raw[i:], []byte(`\u00`))
		if j < 0 {
			return false
		}
		i += j + 4
		if i < len(raw) && raw[i] >= '4' && raw[i] <= '7' {
			return true
		}
	}
}

// add counts one marker, if raw is one: anything but an absent or null
// member, as the adapter forwards it for Anthropic to validate. It
// reports whether it counted one.
func (m *Markers) add(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	m.Count++
	var cc struct {
		TTL string `json:"ttl"`
	}
	if json.Unmarshal(raw, &cc) == nil && cc.TTL == "1h" {
		m.Hour = true
	}
	return true
}
