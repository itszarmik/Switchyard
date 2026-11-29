package anthropic

import (
	"bytes"
	"encoding/json"

	"switchyard/internal/promptcache"
	"switchyard/internal/providers"
)

// Prompt-cache breakpoints (DESIGN §11.4). A client's cache_control
// markers, on content parts, messages and tools, are forwarded on the
// blocks and tools they translate to, as the client wrote them: Anthropic
// validates them, so a request with more than four, or with a 5-minute
// marker before a 1-hour one, gets Anthropic's 400, answered as a client
// error. A request with no markers of its own gets the adapter's when its
// policy asks for them (providers.PromptCache.Auto): one at the end of
// the tools-and-system prefix and one on the last block of the
// conversation. They are block-level markers rather than Anthropic's
// top-level automatic caching, which some Anthropic-compatible hosts
// (Bedrock's bedrock-runtime) refuse.

// Automatic markers: the default 5-minute lifetime, and the 1-hour one.
var (
	ephemeral5m = json.RawMessage(`{"type":"ephemeral"}`)
	ephemeral1h = json.RawMessage(`{"type":"ephemeral","ttl":"1h"}`)
)

// marker returns a client's cache_control value to forward, or nil for an
// absent or null one, which is no marker. Anything else is forwarded as
// is, for Anthropic to validate.
func marker(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return raw
}

// markLast puts a message-level marker on the last of the message's
// blocks, unless it is absent.
func markLast(blocks []block, raw json.RawMessage) {
	if cc := marker(raw); cc != nil && len(blocks) > 0 {
		blocks[len(blocks)-1].CacheControl = cc
	}
}

// countMarkers returns the markers in out: on tools, system blocks and
// message blocks.
func countMarkers(out *messagesRequest) int {
	n := 0
	for i := range out.Tools {
		if out.Tools[i].CacheControl != nil {
			n++
		}
	}
	for i := range out.System {
		if out.System[i].CacheControl != nil {
			n++
		}
	}
	for i := range out.Messages {
		for j := range out.Messages[i].Content {
			if out.Messages[i].Content[j].CacheControl != nil {
				n++
			}
		}
	}
	return n
}

// placeBreakpoints reports the client's markers in out, and when the
// client sent none and req's policy asks for automatic ones, places two:
//
//  1. the prefix marker, on the last of the clientSystem system blocks
//     that came from the client's system and developer messages, or,
//     without any, on the last tool. Anthropic builds its prefix in the
//     order tools, system, messages, so this one caches both. It is never
//     put on the JSON-mode instruction the adapter appends for
//     json_object, so that requests with and without it share the entry;
//  2. the conversation marker, on the last cacheable block of the last
//     message (a text block with text, an image, a tool_use or a
//     tool_result), so that the next turn reads everything before it.
//
// Two markers stay within Anthropic's four, and they share one lifetime,
// so the rule that longer lifetimes come first always holds. A prompt
// below the model's minimum cacheable length is simply not cached, with
// no error.
func placeBreakpoints(req *providers.Request, out *messagesRequest, clientSystem int) {
	// Whether the client sent markers is decided as the gateway decides it
	// (promptcache.ClientMarkers), so that its estimate, its budget
	// admission and what it records agree with what is sent.
	if promptcache.ClientMarkers(req.Chat).Count > 0 {
		report(req, providers.BreakpointsClient, countMarkers(out))
		return
	}
	if !req.PromptCache.Auto {
		return
	}
	cc := ephemeral5m
	if req.PromptCache.TTL1h {
		cc = ephemeral1h
	}
	n := 0
	switch {
	case clientSystem > 0:
		out.System[clientSystem-1].CacheControl = cc
		n++
	case len(out.Tools) > 0:
		out.Tools[len(out.Tools)-1].CacheControl = cc
		n++
	}
	if k := len(out.Messages); k > 0 {
		blocks := out.Messages[k-1].Content
		for j := len(blocks) - 1; j >= 0; j-- {
			if cacheable(&blocks[j]) {
				blocks[j].CacheControl = cc
				n++
				break
			}
		}
	}
	report(req, providers.BreakpointsAuto, n)
}

// cacheable reports whether b may carry a marker: Anthropic refuses one
// on an empty text block, and on thinking blocks, which the adapter never
// sends.
func cacheable(b *block) bool {
	switch b.Type {
	case "text":
		return b.Text != ""
	case "image", "tool_use", "tool_result":
		return true
	}
	return false
}

// report tells req's Breakpoints callback, if any, the markers sent.
func report(req *providers.Request, source string, n int) {
	if req.Breakpoints != nil && n > 0 {
		req.Breakpoints(source, n)
	}
}
