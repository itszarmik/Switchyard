package gemini

import (
	"strings"
	"testing"

	"switchyard/internal/schema"
)

// TestCacheControlIgnored checks that client cache_control markers, which
// clients put on messages, content parts, tool results and tools for
// Anthropic, never reach Gemini: the adapter decodes only the members it
// maps, so the request translates exactly as it does without them.
func TestCacheControlIgnored(t *testing.T) {
	const cc = `"cache_control":{"type":"ephemeral","ttl":"1h"}`
	marked := `{"model":"m","messages":[
		{"role":"system","content":[{"type":"text","text":"s",` + cc + `}],` + cc + `},
		{"role":"user","content":[{"type":"text","text":"q",` + cc + `},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"},` + cc + `}]},
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}],` + cc + `},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"r",` + cc + `}],` + cc + `}],
		"tools":[{"type":"function",` + cc + `,"function":{"name":"f",` + cc + `,"parameters":{"type":"object"}}}]}`
	plain := strings.ReplaceAll(strings.ReplaceAll(marked, ","+cc, ""), cc+",", "")
	if strings.Contains(plain, "cache_control") {
		t.Fatalf("plain body still has markers: %s", plain)
	}
	a := newAdapter(t, testProvider("http://upstream.test"))
	got, _, err := a.translate(request(t, marked, schema.CapVision, schema.CapTools))
	if err != nil {
		t.Fatalf("translate with markers: %v", err)
	}
	want, _, err := a.translate(request(t, plain, schema.CapVision, schema.CapTools))
	if err != nil {
		t.Fatalf("translate without markers: %v", err)
	}
	if strings.Contains(string(got), "cache_control") || strings.Contains(string(got), "ephemeral") {
		t.Errorf("markers reached the generateContent body: %s", got)
	}
	if diff := jsonDiff(t, want, got); diff != "" {
		t.Errorf("markers changed the translation (-without +with):\n%s", diff)
	}
}
