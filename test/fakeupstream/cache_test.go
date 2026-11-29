package fakeupstream_test

import (
	"encoding/json"
	"strings"
	"testing"

	"switchyard/test/fakeupstream"
)

// msg is a message whose JSON is exactly 4n bytes, so n tokens (n at
// least 9): {"role":"…","content":"…"} has 24 bytes besides the role and
// the text.
func msg(role string, n int) string {
	pad := 4*n - 24 - len(role)
	return `{"role":"` + role + `","content":"` + strings.Repeat("y", pad) + `"}`
}

func cachedUsage(t *testing.T, s *fakeupstream.Server, msgs ...string) (prompt, cached, written int) {
	t.Helper()
	r := post(t, s, `{"model":"m","messages":[`+strings.Join(msgs, ",")+`]}`)
	var c struct {
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			Details      struct {
				Cached  int `json:"cached_tokens"`
				Written int `json:"cache_write_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(r.body, &c); err != nil {
		t.Fatalf("%s: %v", r.body, err)
	}
	return c.Usage.PromptTokens, c.Usage.Details.Cached, c.Usage.Details.Written
}

// TestPrefixCacheSimulation: the second turn reads the first turn's whole
// prompt, a new conversation reads nothing, and the options round,
// threshold and report writes.
func TestPrefixCacheSimulation(t *testing.T) {
	s := newServer(t, fakeupstream.Options{Cache: &fakeupstream.CacheOptions{ReportWrites: true}})
	sys, q1, a1, q2 := msg("system", 300), msg("user", 50), msg("assistant", 20), msg("user", 10)
	if p, c, w := cachedUsage(t, s, sys, q1); p != 350 || c != 0 || w != 350 {
		t.Errorf("turn 1: prompt %d cached %d written %d, want 350, 0, 350", p, c, w)
	}
	if p, c, w := cachedUsage(t, s, sys, q1, a1, q2); p != 380 || c != 350 || w != 30 {
		t.Errorf("turn 2: prompt %d cached %d written %d, want 380, 350, 30", p, c, w)
	}
	// Another conversation shares only the system prompt.
	if _, c, _ := cachedUsage(t, s, sys, msg("user", 40)); c != 300 {
		t.Errorf("other conversation: cached %d, want 300", c)
	}

	r := newServer(t, fakeupstream.Options{Cache: &fakeupstream.CacheOptions{MinTokens: 320, Round128: true}})
	cachedUsage(t, r, sys, q1)
	// 350 rounds down to 256; the system prefix alone (300) is below 320.
	if _, c, w := cachedUsage(t, r, sys, q1, a1); c != 256 || w != 0 {
		t.Errorf("rounded: cached %d written %d, want 256 and no writes reported", c, w)
	}
	if _, c, _ := cachedUsage(t, r, sys, msg("user", 9)); c != 0 {
		t.Errorf("below the minimum: cached %d", c)
	}
	off := newServer(t, fakeupstream.Options{})
	cachedUsage(t, off, sys, q1)
	if _, c, _ := cachedUsage(t, off, sys, q1, a1); c != 0 {
		t.Errorf("simulation off: cached %d", c)
	}
}
