package fakeanthropic

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"
)

// CacheOptions turn on the fake's prompt-cache simulation (Options.Cache),
// modeled on Anthropic's documented behavior
// (https://platform.claude.com/docs/en/build-with-claude/prompt-caching):
//
//   - The prompt is a sequence of blocks in Anthropic's prefix order: each
//     tool definition, each system block, then each message's content
//     blocks. A block's prefix hash covers every block before it and the
//     block itself, with its cache_control left out, so a marker that
//     moves does not change what it caches.
//   - Each block with cache_control, and the last block when the request
//     has a top-level cache_control, is a breakpoint; more than four, or a
//     1-hour breakpoint after a 5-minute one, is Anthropic's 400
//     invalid_request_error.
//   - For each breakpoint the fake looks back at most 20 positions, the
//     breakpoint itself first, for an unexpired entry; a run of
//     consecutive tool_use blocks, or of tool_result blocks, counts as one
//     position, as on the Claude API. The longest hit is read:
//     cache_read_input_tokens is the tokens up to it, and reading it
//     restarts its lifetime.
//   - Every breakpoint at or above MinTokens writes an entry, for 5
//     minutes or, with "ttl": "1h", an hour. cache_creation_input_tokens
//     is the tokens from the read (or the start) to the last breakpoint,
//     split in cache_creation by lifetime as Anthropic bills it: 1-hour
//     writes up to the last 1-hour breakpoint, 5-minute writes after it.
//   - input_tokens is the rest, after the last breakpoint.
//
// A block's tokens are its canonical JSON size divided by 4, rounded
// down (at least 1). A Behavior.Usage still replaces the counts.
type CacheOptions struct {
	// MinTokens is the shortest prefix, in tokens, that is written or
	// read; below it a breakpoint caches nothing, with no error, as below
	// a model's minimum. 0 caches any.
	MinTokens int
	// Now, when set, is the clock of the entries' lifetimes; nil means
	// time.Now.
	Now func() time.Time
}

// lookback is how many positions a breakpoint checks, itself included.
const lookback = 20

// maxBreakpoints is how many cache_control markers a request may carry.
const maxBreakpoints = 4

// cacheEntry is one simulated cache entry.
type cacheEntry struct {
	expires time.Time
	ttl     time.Duration
}

// promptCache is the simulated cache of one fake.
type promptCache struct {
	opts    CacheOptions
	mu      sync.Mutex
	entries map[[sha256.Size]byte]*cacheEntry
}

func newPromptCache(opts CacheOptions) *promptCache {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &promptCache{opts: opts, entries: map[[sha256.Size]byte]*cacheEntry{}}
}

// reset forgets every entry.
func (c *promptCache) reset() {
	c.mu.Lock()
	c.entries = map[[sha256.Size]byte]*cacheEntry{}
	c.mu.Unlock()
}

// simBlock is one block of the prompt, as the simulation sees it.
type simBlock struct {
	typ      string
	hash     [sha256.Size]byte
	tokens   int // cumulative, up to and including this block
	marker   bool
	ttl      time.Duration
	position int // index of the lookback position the block belongs to
}

// cacheUsage is what the simulation reports.
type cacheUsage struct {
	input, read, write5m, write1h int
}

// simulate runs body through the cache, writing its entries, and returns
// the usage, or the 400 for too many breakpoints.
func (c *promptCache) simulate(body []byte) (cacheUsage, *apiError) {
	blocks, total, err := promptBlocks(body)
	if err != nil {
		return cacheUsage{}, invalid("The request body is not valid JSON.")
	}
	n := 0
	for _, b := range blocks {
		if b.marker {
			n++
		}
	}
	if n > maxBreakpoints {
		return cacheUsage{}, invalid("A maximum of %d blocks with cache_control may be provided. Found %d.", maxBreakpoints, n)
	}
	shorter := false
	for _, b := range blocks {
		switch {
		case !b.marker:
		case b.ttl < time.Hour:
			shorter = true
		case shorter:
			return cacheUsage{}, invalid(`cache_control: a ttl="1h" cache_control block must not come after a ttl="5m" one`)
		}
	}

	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	live := func(h [sha256.Size]byte) *cacheEntry {
		if e := c.entries[h]; e != nil && now.Before(e.expires) {
			return e
		}
		return nil
	}
	// The longest hit within each breakpoint's lookback.
	read := -1 // index of the block read up to
	for i, b := range blocks {
		if !b.marker {
			continue
		}
		for j := i; j >= 0 && b.position-blocks[j].position < lookback; j-- {
			if j != i && j+1 < len(blocks) && blocks[j+1].position == blocks[j].position {
				continue // not the end of its position
			}
			if blocks[j].tokens < c.opts.MinTokens {
				break
			}
			if live(blocks[j].hash) != nil {
				if j > read {
					read = j
				}
				break
			}
		}
	}
	var u cacheUsage
	if read >= 0 {
		e := live(blocks[read].hash)
		e.expires = now.Add(e.ttl)
		u.read = blocks[read].tokens
	}
	last, last1h := -1, -1
	for i, b := range blocks {
		if !b.marker || b.tokens < c.opts.MinTokens {
			continue
		}
		last = i
		if b.ttl == time.Hour {
			last1h = i
		}
		if e := c.entries[b.hash]; e != nil && now.Before(e.expires) && e.ttl > b.ttl {
			e.expires = now.Add(e.ttl) // a longer entry is refreshed, not shortened
			continue
		}
		c.entries[b.hash] = &cacheEntry{expires: now.Add(b.ttl), ttl: b.ttl}
	}
	upTo := func(i int) int {
		if i < 0 {
			return 0
		}
		return blocks[i].tokens
	}
	if last > read {
		hourEnd := max(upTo(last1h), u.read)
		u.write1h = hourEnd - u.read
		u.write5m = upTo(last) - hourEnd
	}
	u.input = total - u.read - u.write1h - u.write5m
	return u, nil
}

// promptBlocks returns the blocks of a Messages request body in prefix
// order, and the prompt's total tokens.
func promptBlocks(body []byte) ([]simBlock, int, error) {
	var req struct {
		Tools    []json.RawMessage `json:"tools"`
		System   json.RawMessage   `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, 0, err
	}
	var out []simBlock
	h := sha256.New()
	tokens := 0
	add := func(kind, role string, raw json.RawMessage) error {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			// A string system prompt or message content: one text block.
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			obj = map[string]json.RawMessage{"type": json.RawMessage(`"text"`), "text": raw}
		}
		b := simBlock{}
		_ = json.Unmarshal(obj["type"], &b.typ)
		if cc, ok := obj["cache_control"]; ok && !bytes.Equal(bytes.TrimSpace(cc), []byte("null")) {
			var m struct {
				TTL string `json:"ttl"`
			}
			_ = json.Unmarshal(cc, &m)
			b.marker, b.ttl = true, 5*time.Minute
			if m.TTL == "1h" {
				b.ttl = time.Hour
			}
		}
		delete(obj, "cache_control")
		canon, _ := json.Marshal(obj) // map keys sorted
		_, _ = h.Write([]byte(kind + "\x00" + role + "\x00"))
		_, _ = h.Write(canon)
		_, _ = h.Write([]byte{0})
		h.Sum(b.hash[:0])
		tokens += max(1, len(canon)/4)
		b.tokens = tokens
		b.position = len(out)
		if k := len(out); k > 0 {
			prev := &out[k-1]
			b.position = prev.position + 1
			if (b.typ == "tool_use" || b.typ == "tool_result") && b.typ == prev.typ {
				b.position = prev.position
			}
		}
		out = append(out, b)
		return nil
	}
	for _, t := range req.Tools {
		if err := add("tool", "", t); err != nil {
			return nil, 0, err
		}
	}
	if len(req.System) > 0 {
		var blocks []json.RawMessage
		if json.Unmarshal(req.System, &blocks) != nil {
			blocks = []json.RawMessage{req.System}
		}
		for _, b := range blocks {
			if err := add("system", "", b); err != nil {
				return nil, 0, err
			}
		}
	}
	for _, m := range req.Messages {
		var blocks []json.RawMessage
		if json.Unmarshal(m.Content, &blocks) != nil {
			blocks = []json.RawMessage{m.Content}
		}
		for _, b := range blocks {
			if err := add("message", m.Role, b); err != nil {
				return nil, 0, err
			}
		}
	}
	// A top-level cache_control is a breakpoint on the last block.
	if cc := bytes.TrimSpace(req.CacheControl); len(cc) > 0 && !bytes.Equal(cc, []byte("null")) && len(out) > 0 {
		var m struct {
			TTL string `json:"ttl"`
		}
		_ = json.Unmarshal(cc, &m)
		last := &out[len(out)-1]
		if !last.marker {
			last.marker, last.ttl = true, 5*time.Minute
			if m.TTL == "1h" {
				last.ttl = time.Hour
			}
		}
	}
	return out, tokens, nil
}
