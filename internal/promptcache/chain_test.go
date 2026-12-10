package promptcache

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"switchyard/internal/schema"
)

// chat decodes a chat request body.
func chat(t testing.TB, body string) *schema.ChatRequest {
	t.Helper()
	req, err := schema.DecodeChatRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return req
}

// chain returns the prefix chain of a request body.
func chain(t testing.TB, body string) *Chain {
	t.Helper()
	c, ok := NewChain(chat(t, body))
	if !ok {
		t.Fatalf("NewChain(%s) failed", body)
	}
	return c
}

// canonicalHash hashes the canonical form of one JSON value.
func canonicalHash(t *testing.T, raw string, strip int) (Hash, error) {
	t.Helper()
	h := sha256.New()
	w := &canonicalWriter{h: h}
	end, err := w.value([]byte(raw), 0, strip, 0)
	if err == nil && skipSpace([]byte(raw), end) != len(raw) {
		err = errSyntax
	}
	var out Hash
	h.Sum(out[:0])
	return out, err
}

// TestCanonicalEquivalence checks that equal JSON values hash the same
// however they are written, and that different values hash differently.
func TestCanonicalEquivalence(t *testing.T) {
	same := [][]string{
		{`{"a":1,"b":"x"}`, `{"b":"x","a":1}`, " { \"b\" : \"x\" ,\n\t\"a\" : 1 } "},
		{`"é"`, `"é"`, `"é"`},
		{`"a/b"`, `"a\/b"`},
		{`"😀"`, `"😀"`},
		{`["x",{"k":[true,false,null]}]`, `[ "x" , { "k" : [ true , false , null ] } ]`},
		{`{"a":1}`, `{"a":1}`},
		{`{}`, `{ }`},
		{`[]`, `[ ]`},
		{`"line\nbreak"`, "\"line\\u000abreak\""},
	}
	for _, group := range same {
		first, err := canonicalHash(t, group[0], 0)
		if err != nil {
			t.Fatalf("%s: %v", group[0], err)
		}
		for _, v := range group[1:] {
			if got, err := canonicalHash(t, v, 0); err != nil || got != first {
				t.Errorf("%s and %s hash differently (err %v)", group[0], v, err)
			}
		}
	}

	different := []string{
		`1`, `1.0`, `"1"`, `true`, `false`, `null`, `[]`, `{}`, `[1]`, `[[1]]`, `{"a":1}`, `{"a":"1"}`,
		`{"a":1,"b":2}`, `["a","b"]`, `["ab"]`, `{"ab":""}`, `{"a":"b"}`, `""`, `"a"`, `["",""]`, `[""]`,
	}
	seen := map[Hash]string{}
	for _, v := range different {
		h, err := canonicalHash(t, v, 0)
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if prev, dup := seen[h]; dup {
			t.Errorf("%s and %s hash the same", prev, v)
		}
		seen[h] = v
	}

	for _, bad := range []string{``, `{`, `{"a"}`, `{"a":}`, `[1,]`, `"open`, `tru`, `{"a":1,}`, `[1 2]`, `"\x"`, `"\u12"`} {
		if _, err := canonicalHash(t, bad, 0); err == nil {
			t.Errorf("%q: want a syntax error", bad)
		}
	}
}

// TestCanonicalStripsCacheControl checks that cache_control is left out
// of messages, content parts and tools, so that a client moving its
// marker does not change the prefix, and kept deeper down, where it is
// ordinary data.
func TestCanonicalStripsCacheControl(t *testing.T) {
	pairs := [][2]string{
		{`{"role":"user","content":"hi"}`, `{"role":"user","content":"hi","cache_control":{"type":"ephemeral"}}`},
		{`{"role":"user","content":[{"type":"text","text":"hi"}]}`,
			`{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`},
		{`{"type":"function","function":{"name":"f","parameters":{}}}`,
			`{"type":"function","cache_control":{"type":"ephemeral"},"function":{"name":"f","parameters":{},"cache_control":{"type":"ephemeral"}}}`},
	}
	for _, p := range pairs {
		a, err1 := canonicalHash(t, p[0], stripDepth)
		b, err2 := canonicalHash(t, p[1], stripDepth)
		if err1 != nil || err2 != nil || a != b {
			t.Errorf("%s and %s differ (errors %v, %v)", p[0], p[1], err1, err2)
		}
	}
	deep := [2]string{
		`{"type":"function","function":{"name":"f","parameters":{"properties":{"x":{}}}}}`,
		`{"type":"function","function":{"name":"f","parameters":{"properties":{"x":{},"cache_control":{}}}}}`,
	}
	a, _ := canonicalHash(t, deep[0], stripDepth)
	b, _ := canonicalHash(t, deep[1], stripDepth)
	if a == b {
		t.Error("a property named cache_control was stripped")
	}
}

// TestChainAcrossTurns checks the chain's identity rules: a later turn
// shares every position of the earlier one; tools, tool_choice,
// response_format and any system message, wherever it is, change every
// position, since they are all in the prefix Anthropic renders first; any
// other message changes everything after it; model, stream and other
// parameters change nothing.
func TestChainAcrossTurns(t *testing.T) {
	const sys = `{"role":"system","content":"You are terse."}`
	const tools = `"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]`
	turn1 := chain(t, `{"model":"m",`+tools+`,"messages":[`+sys+`,{"role":"user","content":"q1"}]}`)
	turn2 := chain(t, `{"model":"other","stream":true,"temperature":0.2,`+tools+`,"user":"u","messages":[`+sys+
		`,{"content":"q1","role":"user"},{"role":"assistant","content":"a1"},{"role":"user","content":"q2"}]}`)
	if turn1.Len() != 1 || turn2.Len() != 3 || !turn1.HasPrefix() {
		t.Fatalf("lengths %d, %d (system messages are not positions)", turn1.Len(), turn2.Len())
	}
	for i := 0; i <= 1; i++ {
		if turn1.hashes[i] != turn2.hashes[i] {
			t.Errorf("h_%d differs between the turns", i)
		}
	}
	if turn2.hashes[2] == turn1.hashes[1] || turn2.hashes[3] == turn2.hashes[2] {
		t.Error("later positions collide")
	}

	body := func(extra, msgs string) *Chain {
		return chain(t, `{"model":"m",`+tools+extra+`,"messages":[`+msgs+`]}`)
	}
	base := sys + `,{"role":"user","content":"q1"}`
	for name, other := range map[string]*Chain{
		"a different system message":   body("", `{"role":"system","content":"You are verbose."},{"role":"user","content":"q1"}`),
		"a system message added later": body("", base+`,{"role":"system","content":"Note: it is Sunday."}`),
		"a developer message":          body("", `{"role":"developer","content":"x"},`+base),
		"tool_choice":                  body(`,"tool_choice":"required"`, base),
		"response_format json_object":  body(`,"response_format":{"type":"json_object"}`, base),
		"no tools":                     chain(t, `{"model":"m","messages":[`+base+`]}`),
	} {
		if other.hashes[0] == turn1.hashes[0] || other.hashes[other.Len()] == turn1.hashes[1] {
			t.Errorf("%s does not change every position", name)
		}
	}
	noTools := chain(t, `{"model":"m","messages":[`+base+`]}`)
	emptyTools := chain(t, `{"model":"m","tools":[],"messages":[`+base+`]}`)
	if noTools.hashes[0] != emptyTools.hashes[0] {
		t.Error("an empty tools array differs from none")
	}
	if !noTools.HasPrefix() || chain(t, `{"model":"m","messages":[{"role":"user","content":"x"}]}`).HasPrefix() {
		t.Error("HasPrefix")
	}
	// A system message's place does not matter: it is in the prefix
	// either way, as the adapter renders it.
	moved := chain(t, `{"model":"m",`+tools+`,"messages":[{"role":"user","content":"q1"},`+sys+`]}`)
	if moved.hashes[1] != turn1.hashes[1] {
		t.Error("moving the system message changed the chain")
	}

	// Bytes: position 0 covers tools and system messages.
	toolsRaw := `{"type":"function","function":{"name":"f","parameters":{}}}`
	if got, want := turn1.Bytes(0), int64(len(toolsRaw)+len(sys)); got != want {
		t.Errorf("prefix bytes = %d, want %d", got, want)
	}
	if got, want := turn1.Bytes(1)-turn1.Bytes(0), int64(len(`{"role":"user","content":"q1"}`)); got != want {
		t.Errorf("message bytes = %d, want %d", got, want)
	}

	// Keys are tenant-scoped and escaped.
	if turn1.Key("acme", 1) == turn1.Key("other", 1) {
		t.Error("keys are not tenant-scoped")
	}
	if k := turn1.Key("a:b", 1); !strings.HasPrefix(k, "sy:pa:v1:a%3Ab:") || len(k) != len("sy:pa:v1:a%3Ab:")+64 {
		t.Errorf("key = %s", k)
	}
}

func TestPositions(t *testing.T) {
	msgs := func(roles ...string) string {
		var parts []string
		for i, r := range roles {
			parts = append(parts, fmt.Sprintf(`{"role":%q,"content":"m%d"}`, r, i))
		}
		return `{"model":"m","messages":[` + strings.Join(parts, ",") + `]}`
	}
	tests := []struct {
		name     string
		body     string
		lookback int
		want     []int
	}{
		{"one user message", msgs("user"), 8, []int{1}},
		{"system and user", msgs("system", "user"), 8, []int{1, 0}},
		{"long conversation", msgs("system", "developer", "user", "assistant", "user", "assistant", "user", "assistant", "user", "assistant", "user", "assistant", "user"), 4,
			[]int{11, 10, 9, 8, 7, 0}},
		{"lookback reaches the prefix", msgs("system", "user", "assistant", "user"), 8, []int{3, 2, 1, 0}},
		{"no prefix never looks up 0", msgs("user", "assistant", "user"), 8, []int{3, 2, 1}},
		{"tools are a prefix", `{"model":"m","tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":"z"}]}`, 1,
			[]int{3, 2, 0}},
		{"a later system message is in the prefix", msgs("user", "system", "user"), 8, []int{2, 1, 0}},
		{"only system messages", msgs("system"), 8, []int{0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := chain(t, tt.body)
			if got := c.Positions(tt.lookback); !slices.Equal(got, tt.want) {
				t.Errorf("Positions = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBest(t *testing.T) {
	c := chain(t, `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`)
	pos := c.Positions(8) // 3, 2, 1, 0
	entries := make([]Entry, len(pos))
	if _, ok := c.Best("t", pos, entries); ok {
		t.Fatal("a match among misses")
	}
	entries[3] = Entry{Deployment: "m@a", Tokens: 10}
	entries[2] = Entry{Deployment: "m@b", Tokens: 50}
	m, ok := c.Best("t", pos, entries)
	if !ok || m.Position != 1 || m.Kind != KindTurn || m.Entry.Deployment != "m@b" || m.Key != c.Key("t", 1) {
		t.Errorf("Best = %+v, %v; want position 1 on m@b", m, ok)
	}
	entries[0] = Entry{Deployment: "m@a", Tokens: 90}
	if m, _ := c.Best("t", pos, entries); m.Position != 3 || m.Kind != KindPrompt {
		t.Errorf("Best = %+v, want the whole prompt", m)
	}
	if c.Kind(0) != KindPrefix {
		t.Errorf("Kind(0) = %s, want prefix", c.Kind(0))
	}
}

// bigConversation returns a chat request of about size bytes: a system
// prompt, tools, and turns of text, tool calls and tool results.
func bigConversation(size int) string {
	var msgs []string
	msgs = append(msgs, `{"role":"system","content":`+quote(strings.Repeat("You are a careful assistant. ", 200))+`}`)
	total := 0
	for i := 0; total < size; i++ {
		text := strings.Repeat(fmt.Sprintf("turn %d says something about the matter at hand. ", i), 20)
		user := `{"role":"user","content":[{"type":"text","text":` + quote(text) + `}]}`
		call := `{"role":"assistant","content":null,"tool_calls":[{"id":"call_` + fmt.Sprint(i) + `","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]}`
		result := `{"role":"tool","tool_call_id":"call_` + fmt.Sprint(i) + `","content":` + quote(text) + `}`
		answer := `{"role":"assistant","content":` + quote("Answer: "+text) + `}`
		msgs = append(msgs, user, call, result, answer)
		total += len(user) + len(call) + len(result) + len(answer)
	}
	msgs = append(msgs, `{"role":"user","content":"and finally?"}`)
	return `{"model":"m","tools":[{"type":"function","function":{"name":"lookup","description":"Looks things up.","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],"messages":[` +
		strings.Join(msgs, ",") + `]}`
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// chainAndLookup is the routing work the gateway adds for a chat request
// with affinity on: the client's markers, the chain, its keys and one
// memory lookup.
func chainAndLookup(tb testing.TB, req *schema.ChatRequest, store *MemoryStore) {
	ClientMarkers(req)
	c, ok := NewChain(req)
	if !ok {
		tb.Fatal("NewChain failed")
	}
	pos := c.Positions(8)
	keys := make([]string, len(pos))
	for i, p := range pos {
		keys[i] = c.Key("acme", p)
	}
	entries, _ := store.Get(tb.Context(), keys)
	c.Best("acme", pos, entries)
}

func BenchmarkChain200KB(b *testing.B) {
	body := bigConversation(200 << 10)
	req := chat(b, body)
	store := NewMemoryStore(100000, nil)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		chainAndLookup(b, req, store)
	}
}

// TestChainLatencyP99 guards the routing overhead budget (P12): the chain
// of a 200 KB conversation and its memory lookup take at most 2 ms at
// p99, with a more generous bound under the race detector. As in the
// router's TestDecideLatencyP99, the test takes up to five rounds and
// passes on the first within the bound, since wall-clock percentiles also
// measure whatever else the machine is doing.
func TestChainLatencyP99(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	if raceEnabled {
		// The race detector makes timings vary too much on shared CI
		// runners to assert a percentile; the bound holds without it.
		t.Skip("timing test: the bound is checked without the race detector")
	}
	bound := 2 * time.Millisecond
	body := bigConversation(200 << 10)
	if len(body) < 200<<10 {
		t.Fatalf("conversation is %d bytes", len(body))
	}
	req := chat(t, body)
	store := NewMemoryStore(100000, nil)
	// A store with entries, so that the lookup finds something.
	c, _ := NewChain(req)
	_ = store.Set(t.Context(), []string{c.Key("acme", c.Len()-2)}, []Entry{{Deployment: "m@a", Tokens: 1000}}, time.Minute)
	for range 50 { // warm up
		chainAndLookup(t, req, store)
	}
	const runs, rounds = 500, 5
	times := make([]time.Duration, runs)
	var p99s []time.Duration
	for round := range rounds {
		for i := range times {
			start := time.Now()
			chainAndLookup(t, req, store)
			times[i] = time.Since(start)
		}
		slices.Sort(times)
		p50, p99 := times[runs/2], times[runs*99/100]
		t.Logf("round %d: chain + lookup of %d bytes, %d messages: p50 %v, p99 %v (bound %v)", round+1, len(body), len(req.Messages()), p50, p99, bound)
		if p99 <= bound {
			return
		}
		p99s = append(p99s, p99)
		runtime.GC()
	}
	t.Errorf("p99 over %d rounds = %v, want ≤ %v in at least one", rounds, p99s, bound)
}

// TestClientMarkers counts markers as the anthropic adapter forwards
// them, where they sit in the chain, and where the automatic ones go.
func TestClientMarkers(t *testing.T) {
	cc := `"cache_control":{"type":"ephemeral"}`
	hour := `"cache_control":{"type":"ephemeral","ttl":"1h"}`
	tests := []struct {
		name string
		body string
		want Markers
	}{
		{"none", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, Markers{Last: 1}},
		{"an empty text part's marker is dropped", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a",` + cc + `},{"type":"text","text":"",` + hour + `}]}]}`,
			Markers{Count: 1, Positions: []int{1}, Last: 1}},
		{"system and image", `{"model":"m","messages":[{"role":"system","content":"s",` + hour + `},{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"},` + cc + `}]}]}`,
			Markers{Count: 2, Hour: true, Positions: []int{0, 1}, Prefix: true, Last: 1}},
		{"a tool counts once", `{"model":"m","tools":[{"type":"function",` + cc + `,"function":{"name":"f",` + cc + `}},{"type":"function","function":{"name":"g",` + cc + `}}],"messages":[{"role":"user","content":"hi"}]}`,
			Markers{Count: 2, Positions: []int{0}, Prefix: true, Last: 1}},
		{"null is none", `{"model":"m","messages":[{"role":"user","content":"cache_control is a word","cache_control":null}]}`, Markers{Last: 1}},
		{"case and escapes as encoding/json reads them", `{"model":"m","messages":[{"role":"user","content":"a","CACHE_Control":{"type":"ephemeral"}},` +
			`{"role":"assistant","content":"b"},{"role":"user","content":"c","cache\u005fcontrol":{"type":"ephemeral","ttl":"1h"}}]}`,
			Markers{Count: 2, Hour: true, Positions: []int{1, 3}, Last: 3}},
		{"a message with no block", `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"",` + cc + `}]}`, Markers{Last: 1}},
		{"a mid-conversation system message", `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"system","content":"note",` + cc + `},{"role":"user","content":"b"}]}`,
			Markers{Count: 1, Positions: []int{0}, Prefix: true, Last: 2}},
		{"an empty system message is no prefix", `{"model":"m","messages":[{"role":"system","content":""},{"role":"user","content":"a"}]}`, Markers{Last: 1}},
		// Review N1: a marker caches the prefix up to its block only.
		{"a tool marker while system content exists has no position", `{"model":"m","tools":[{"type":"function","function":{"name":"f"},` + cc + `}],` +
			`"messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"q",` + cc + `}]}]}`,
			Markers{Count: 2, Positions: []int{1}, Prefix: true, Last: 1}},
		{"a marker on an earlier tool has no position", `{"model":"m","tools":[{"type":"function","function":{"name":"f"},` + cc + `},{"type":"function","function":{"name":"g"}}],` +
			`"messages":[{"role":"user","content":"q"}]}`,
			Markers{Count: 1, Prefix: true, Last: 1}},
		{"a marker on an earlier system message has no position", `{"model":"m","messages":[{"role":"system","content":"a",` + cc + `},{"role":"system","content":"b"},{"role":"user","content":"q"}]}`,
			Markers{Count: 1, Prefix: true, Last: 1}},
		{"a marker on an earlier system part has no position", `{"model":"m","messages":[{"role":"system","content":[{"type":"text","text":"a",` + cc + `},{"type":"text","text":"b"}]},{"role":"user","content":"q"}]}`,
			Markers{Count: 1, Prefix: true, Last: 1}},
		{"the last system part ends the prefix", `{"model":"m","messages":[{"role":"system","content":[{"type":"text","text":"a"},{"type":"text","text":"b",` + cc + `},{"type":"text","text":""}]},{"role":"user","content":"q"}]}`,
			Markers{Count: 1, Positions: []int{0}, Prefix: true, Last: 1}},
		{"a marker on an earlier part of a message has no position", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a",` + cc + `},{"type":"text","text":"b"}]}]}`,
			Markers{Count: 1, Last: 1}},
		{"an assistant's last block is its tool call", `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"text","text":"x",` + cc + `}],` +
			`"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
			Markers{Count: 1, Last: 2}},
		{"a tool result takes any of its markers", `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"r",` + cc + `},{"type":"text","text":"s"}]}]}`,
			Markers{Count: 1, Positions: []int{3}, Last: 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClientMarkers(chat(t, tt.body))
			if got.Count != tt.want.Count || got.Hour != tt.want.Hour || !slices.Equal(got.Positions, tt.want.Positions) ||
				got.Prefix != tt.want.Prefix || got.Last != tt.want.Last {
				t.Errorf("ClientMarkers = %+v, want %+v", got, tt.want)
			}
		})
	}
	if got := (Markers{Prefix: true, Last: 4}).AutoPositions(); !slices.Equal(got, []int{0, 4}) {
		t.Errorf("AutoPositions = %v", got)
	}
	// Readable: a marker at the matched position, or after it with fewer
	// than LookbackBlocks blocks between.
	conv := func(n, parts int) *schema.ChatRequest {
		msgs := []string{`{"role":"system","content":"s"}`}
		for i := range n {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			content := `"m"`
			if parts > 1 {
				content = `[` + strings.TrimSuffix(strings.Repeat(`{"type":"text","text":"p"},`, parts), ",") + `]`
			}
			msgs = append(msgs, `{"role":"`+role+`","content":`+content+`}`)
		}
		return chat(t, `{"model":"m","messages":[`+strings.Join(msgs, ",")+`]}`)
	}
	for _, tt := range []struct {
		name      string
		req       *schema.ChatRequest
		positions []int
		p         int
		want      bool
	}{
		{"marker after the match", conv(6, 1), []int{6}, 4, true},
		{"marker at the match", conv(6, 1), []int{4}, 4, true},
		{"marker before the match", conv(6, 1), []int{1}, 4, false},
		{"none", conv(6, 1), nil, 0, false},
		{"19 blocks between", conv(30, 1), []int{20}, 1, true},
		{"20 blocks between", conv(30, 1), []int{21}, 1, false},
		{"parts count as blocks", conv(6, 5), []int{5}, 1, false}, // 4 messages × 5 parts
		{"a prefix match through the prefix marker", conv(30, 1), []int{0, 30}, 0, true},
	} {
		if got := Readable(tt.req, tt.positions, tt.p); got != tt.want {
			t.Errorf("Readable %s = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestCanonicalStripsCaseVariants: a cache_control member in another case
// or spelled with escapes, which encoding/json (and so the adapter) reads
// as the marker, is left out of the hash too.
func TestCanonicalStripsCaseVariants(t *testing.T) {
	plain, _ := canonicalHash(t, `{"role":"user","content":"x"}`, stripDepth)
	for _, v := range []string{`{"role":"user","content":"x","CACHE_CONTROL":{}}`, `{"role":"user","content":"x","cache\u005fcontrol":{}}`} {
		if h, err := canonicalHash(t, v, stripDepth); err != nil || h != plain {
			t.Errorf("%s not stripped (err %v)", v, err)
		}
	}
}
