package fakeanthropic

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// simClock is a settable clock for the cache simulation.
type simClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *simClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *simClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// cacheCounts is the usage of a Message, cache fields included.
type cacheCounts struct {
	Input, Read, Created, Created5m, Created1h int
}

func cachePost(t *testing.T, s *Server, body string) (int, cacheCounts, string) {
	t.Helper()
	status, _, b := post(t, s, body, nil)
	var m struct {
		Usage struct {
			InputTokens   int `json:"input_tokens"`
			Read          int `json:"cache_read_input_tokens"`
			Created       int `json:"cache_creation_input_tokens"`
			CacheCreation *struct {
				Ephemeral5m int `json:"ephemeral_5m_input_tokens"`
				Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(b, &m)
	c := cacheCounts{Input: m.Usage.InputTokens, Read: m.Usage.Read, Created: m.Usage.Created}
	if cc := m.Usage.CacheCreation; cc != nil {
		c.Created5m, c.Created1h = cc.Ephemeral5m, cc.Ephemeral1h
	}
	return status, c, string(b)
}

// text is a text block of n×4 bytes of canonical JSON, so n tokens (n at
// least 7): the canonical form {"text":"…","type":"text"} has 25 bytes
// besides the text.
func text(n int, cc string) string {
	s := `{"type":"text","text":"` + strings.Repeat("x", 4*n-25) + `"`
	if cc != "" {
		s += `,"cache_control":` + cc
	}
	return s + "}"
}

const (
	ephemeral = `{"type":"ephemeral"}`
	hourly    = `{"type":"ephemeral","ttl":"1h"}`
)

// conv is a request with the system blocks and messages given (raw JSON).
func conv(system string, messages ...string) string {
	b := `{"model":"claude-test","max_tokens":100`
	if system != "" {
		b += `,"system":[` + system + `]`
	}
	return b + `,"messages":[` + strings.Join(messages, ",") + `]}`
}

func user(blocks ...string) string {
	return `{"role":"user","content":[` + strings.Join(blocks, ",") + `]}`
}

func assistant(blocks ...string) string {
	return `{"role":"assistant","content":[` + strings.Join(blocks, ",") + `]}`
}

// TestCacheSimulation checks the simulation against the documented
// behavior, with hand-computed token counts.
func TestCacheSimulation(t *testing.T) {
	clk := &simClock{now: time.Unix(1_800_000_000, 0)}
	s := New(Options{APIKey: testKey, Cache: &CacheOptions{Now: clk.Now}})
	t.Cleanup(s.Close)

	// Turn 1: system 100 (marked), user 50 (marked). Nothing is cached
	// yet: 150 tokens are written, 5-minute, and none is input.
	turn1 := conv(text(100, ephemeral), user(text(50, ephemeral)))
	_, got, raw := cachePost(t, s, turn1)
	if want := (cacheCounts{Input: 0, Read: 0, Created: 150, Created5m: 150}); got != want {
		t.Fatalf("turn 1 = %+v, want %+v\n%s", got, want, raw)
	}
	// The same prompt again reads all 150, with the markers moved off:
	// a breakpoint only on the last block, which finds its own entry.
	_, got, _ = cachePost(t, s, conv(text(100, ""), user(text(50, ephemeral))))
	if want := (cacheCounts{Read: 150, Created5m: 0}); got != want {
		t.Errorf("repeat = %+v, want %+v", got, want)
	}
	// Turn 2: the next turn, marked on its last block, reads turn 1's 150
	// within the lookback and writes the 30 + 20 after it.
	turn2 := conv(text(100, ephemeral), user(text(50, "")), assistant(text(30, "")), user(text(20, ephemeral)))
	_, got, _ = cachePost(t, s, turn2)
	if want := (cacheCounts{Read: 150, Created: 50, Created5m: 50}); got != want {
		t.Errorf("turn 2 = %+v, want %+v", got, want)
	}
	// Content after the last breakpoint is input.
	_, got, _ = cachePost(t, s, conv(text(100, ephemeral), user(text(50, "")), assistant(text(30, "")), user(text(20, ephemeral), text(7, ""))))
	if want := (cacheCounts{Input: 7, Read: 200}); got != want {
		t.Errorf("trailing input = %+v, want %+v", got, want)
	}

	// Five minutes later the 5-minute entries are gone... except those
	// just read, whose lifetime restarted: advance past every lifetime.
	clk.Advance(6 * time.Minute)
	_, got, _ = cachePost(t, s, turn2)
	if want := (cacheCounts{Created: 200, Created5m: 200}); got != want {
		t.Errorf("after expiry = %+v, want %+v", got, want)
	}

	// 1-hour and 5-minute breakpoints: 1-hour writes up to the last
	// 1-hour breakpoint, 5-minute after it.
	s.Reset()
	_, got, _ = cachePost(t, s, conv(text(100, hourly), user(text(50, ephemeral))))
	if want := (cacheCounts{Created: 150, Created5m: 50, Created1h: 100}); got != want {
		t.Errorf("mixed lifetimes = %+v, want %+v", got, want)
	}
	clk.Advance(10 * time.Minute) // the 5-minute entry expires, the 1-hour one stays
	_, got, _ = cachePost(t, s, conv(text(100, hourly), user(text(50, ephemeral))))
	if want := (cacheCounts{Read: 100, Created: 50, Created5m: 50}); got != want {
		t.Errorf("after 10 minutes = %+v, want %+v", got, want)
	}

	// A top-level cache_control is a breakpoint on the last block.
	s.Reset()
	top := strings.TrimSuffix(conv("", user(text(40, ""))), "}") + `,"cache_control":` + ephemeral + `}`
	if _, got, raw := cachePost(t, s, top); got != (cacheCounts{Created: 40, Created5m: 40}) {
		t.Errorf("top-level = %+v\n%s", got, raw)
	}

	// The lookback is 20 positions: a breakpoint 21 blocks after the
	// last entry misses it.
	s.Reset()
	_, _, _ = cachePost(t, s, conv("", user(text(10, ephemeral))))
	near := []string{text(10, "")}
	for range 19 {
		near = append(near, text(7, ""))
	}
	near[len(near)-1] = text(7, ephemeral)
	if _, got, _ := cachePost(t, s, conv("", user(near...))); got.Read != 10 {
		t.Errorf("19 blocks back: read %d, want 10", got.Read)
	}
	s.Reset()
	_, _, _ = cachePost(t, s, conv("", user(text(10, ephemeral))))
	far := append([]string{text(10, "")}, strings.Split(strings.Repeat(text(7, "")+"|", 20), "|")[:20]...)
	far[len(far)-1] = text(7, ephemeral)
	if _, got, _ := cachePost(t, s, conv("", user(far...))); got.Read != 0 {
		t.Errorf("20 blocks back: read %d, want 0 (outside the lookback)", got.Read)
	}
}

func TestCacheSimulationLimits(t *testing.T) {
	s := New(Options{APIKey: testKey, Cache: &CacheOptions{MinTokens: 100}})
	t.Cleanup(s.Close)

	// Below the minimum: no write, no error, everything is input.
	if _, got, _ := cachePost(t, s, conv(text(50, ephemeral), user(text(20, ephemeral)))); got != (cacheCounts{Input: 70}) {
		t.Errorf("below the minimum = %+v", got)
	}
	// Five breakpoints: Anthropic's 400.
	five := strings.Repeat(text(7, ephemeral)+",", 4) + text(7, ephemeral)
	status, _, raw := cachePost(t, s, conv("", user(five)))
	if status != 400 || !strings.Contains(raw, "invalid_request_error") || !strings.Contains(raw, "A maximum of 4 blocks with cache_control may be provided. Found 5.") {
		t.Errorf("five breakpoints: %d %s", status, raw)
	}
	// A 1-hour breakpoint after a 5-minute one: 400 too.
	status, _, raw = cachePost(t, s, conv(text(7, ephemeral), user(text(7, hourly))))
	if status != 400 || !strings.Contains(raw, "invalid_request_error") {
		t.Errorf("1h after 5m: %d %s", status, raw)
	}
	// Off by default: markers are ignored.
	plain := newServer(t)
	_, _, b := post(t, plain, conv(text(100, ephemeral), user(text(50, ephemeral))), nil)
	if strings.Contains(string(b), "cache_creation\"") {
		t.Errorf("simulation off sent cache_creation: %s", b)
	}
}
