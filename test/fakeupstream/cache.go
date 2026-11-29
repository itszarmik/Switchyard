package fakeupstream

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"
)

// CacheOptions turn on the fake's automatic prefix-caching simulation
// (Options.Cache), modeled on OpenAI's
// (https://developers.openai.com/api/docs/guides/prompt-caching): every
// request's prefixes at message boundaries (its tools, then each message
// in turn) are cached for TTL, and cached_tokens is the longest prefix an
// earlier request left, so a multi-turn conversation reads the previous
// turn's prompt. A message's tokens are its JSON size divided by 4,
// rounded down (at least 1); prompt_tokens is their sum. A
// Behavior.Usage still replaces the counts.
type CacheOptions struct {
	// MinTokens is the shortest prefix that is cached or read (1,024 on
	// OpenAI); 0 caches any.
	MinTokens int
	// Round128 rounds cached_tokens down to a multiple of 128, as models
	// before GPT-5.6 report it.
	Round128 bool
	// ReportWrites reports, as GPT-5.6 and later do, cache_write_tokens:
	// the prompt tokens after the cached prefix, when the prompt is at
	// least MinTokens long.
	ReportWrites bool
	// TTL is an entry's lifetime from its last use; 0 means 10 minutes.
	TTL time.Duration
	// Now, when set, is the clock of the lifetimes; nil means time.Now.
	Now func() time.Time
}

// prefixCache is the simulated cache of one fake.
type prefixCache struct {
	opts    CacheOptions
	mu      sync.Mutex
	entries map[[sha256.Size]byte]time.Time // prefix hash → expiry
}

func newPrefixCache(opts CacheOptions) *prefixCache {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TTL <= 0 {
		opts.TTL = 10 * time.Minute
	}
	return &prefixCache{opts: opts, entries: map[[sha256.Size]byte]time.Time{}}
}

func (c *prefixCache) reset() {
	c.mu.Lock()
	c.entries = map[[sha256.Size]byte]time.Time{}
	c.mu.Unlock()
}

// simulate returns the prompt, cached and written tokens of a chat
// request body, and caches its prefixes.
func (c *prefixCache) simulate(body []byte) (prompt, cached, written int) {
	var req struct {
		Tools    json.RawMessage   `json:"tools"`
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return 0, 0, 0
	}
	h := sha256.New()
	_, _ = h.Write(req.Tools)
	type boundary struct {
		hash   [sha256.Size]byte
		tokens int
	}
	bounds := make([]boundary, 0, len(req.Messages))
	for _, m := range req.Messages {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(m)
		prompt += max(1, len(m)/4)
		var b boundary
		h.Sum(b.hash[:0])
		b.tokens = prompt
		bounds = append(bounds, b)
	}
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(bounds) - 1; i >= 0; i-- {
		b := bounds[i]
		if b.tokens < c.opts.MinTokens {
			break
		}
		if exp, ok := c.entries[b.hash]; ok && now.Before(exp) {
			cached = b.tokens
			break
		}
	}
	for _, b := range bounds {
		if b.tokens >= c.opts.MinTokens {
			c.entries[b.hash] = now.Add(c.opts.TTL)
		}
	}
	if c.opts.Round128 {
		cached -= cached % 128
	}
	if c.opts.ReportWrites && prompt >= c.opts.MinTokens {
		written = prompt - cached
	}
	return prompt, cached, written
}
