package openai

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestCacheControlRemoved checks that client cache_control markers, on
// messages, content parts (text and image), tool results, tools and their
// functions, never reach an OpenAI-wire upstream, while everything else
// keeps its spelling, streaming and not; and that a request without
// markers is forwarded byte for byte.
func TestCacheControlRemoved(t *testing.T) {
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept"), "event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[]}`))
	})
	a := newAdapter(t, testProvider(u.URL))

	const cc = `{"type":"ephemeral","ttl":"1h"}`
	body := `{"model":"m","messages":[
		{"role":"system","content":[{"type":"text","text":"s <1>","cache_control":` + cc + `}]},
		{"role":"developer","content":"d","cache_control":{"type":"ephemeral"}},
		{"role":"user","content":[{"type":"text","text":"a & b"},{"type":"image_url","image_url":{"url":"https://x.test/a.png"},"cache_control":` + cc + `}]},
		{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"x\":1.50}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"r","cache_control":{"type":"ephemeral"}}],
		"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"cache_control":{"type":"string"}}},"cache_control":` + cc + `},"cache_control":{"type":"ephemeral"}}],
		"temperature":1.0e0}`
	for _, stream := range []bool{false, true} {
		b := body
		if stream {
			b = strings.Replace(body, `"model":"m"`, `"model":"m","stream":true`, 1)
		}
		req := chatRequest(t, b, nil)
		if stream {
			s, err := a.ChatStream(ctxWithTimeout(t), req)
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := s.Next(); err != nil {
					break
				}
			}
			_ = s.Close()
		} else if _, err := a.Chat(ctxWithTimeout(t), req); err != nil {
			t.Fatal(err)
		}
		got := u.lastBody()
		var v any
		if err := json.Unmarshal([]byte(got), &v); err != nil {
			t.Fatalf("upstream body is not JSON: %s", got)
		}
		// The only cache_control left is the tool parameter of that name,
		// which is the client's data.
		if n := strings.Count(got, `"cache_control"`); n != 1 || !strings.Contains(got, `"properties":{"cache_control":{"type":"string"}}`) {
			t.Errorf("stream %v: upstream body %s: want every marker removed", stream, got)
		}
		for _, kept := range []string{`"text":"s <1>"`, `"text":"a & b"`, `"url":"https://x.test/a.png"`, `"arguments":"{\"x\":1.50}"`,
			`"tool_call_id":"call_1"`, `"temperature":1.0e0`, `"content":"d"`} {
			if !strings.Contains(got, kept) {
				t.Errorf("stream %v: upstream body lost %s: %s", stream, kept, got)
			}
		}
	}

	plain := `{"model":"m",  "messages":[{"role":"user","content":"x <y> about cache_control"}],"tools":[{"type":"function","function":{"name":"f"}}] }`
	req := chatRequest(t, plain, nil)
	if _, err := a.Chat(ctxWithTimeout(t), req); err != nil {
		t.Fatal(err)
	}
	if want := string(req.Chat.EncodeFor("upstream-model", false)); u.lastBody() != want {
		t.Errorf("a request without markers was re-encoded:\n got %s\nwant %s", u.lastBody(), want)
	}
}

// TestForwardCacheControl: a provider with forward_cache_control sends the
// client's markers on, for an OpenAI-compatible host that takes them,
// while still shortening long tool-call ids.
func TestForwardCacheControl(t *testing.T) {
	u := newUpstream(t, func(_ *upstream, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[]}`))
	})
	p := testProvider(u.URL)
	p.ForwardCacheControl = true
	a := newAdapter(t, p)
	body := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},` +
		`{"role":"assistant","tool_calls":[{"id":"` + geminiID + `","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + geminiID + `","content":"r"}]}`
	if _, err := a.Chat(ctxWithTimeout(t), chatRequest(t, body, nil)); err != nil {
		t.Fatal(err)
	}
	got := u.lastBody()
	if !strings.Contains(got, `"cache_control":{"type":"ephemeral"}`) || strings.Contains(got, geminiID) {
		t.Errorf("upstream body %s: want the marker kept and the long id shortened", got)
	}
}
