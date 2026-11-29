package openai

import (
	"bytes"
	"encoding/json"

	"switchyard/internal/schema"
)

// cacheControl is the member Anthropic-style clients put on messages,
// content parts and tools to mark prompt-cache breakpoints (DESIGN
// §11.4). OpenAI caches prefixes on its own and rejects unknown members,
// so the adapter removes it.
const cacheControl = "cache_control"

// withoutCacheControl returns c with every cache_control member removed
// from its messages, their content parts, its tools and their functions.
// A request without one is returned as is, so it is still forwarded byte
// for byte; in one with markers, only the messages and tools that hold
// them are re-encoded (their members in key order).
func withoutCacheControl(c *schema.ChatRequest) *schema.ChatRequest {
	if raw, ok := c.Field("messages"); ok && mentionsCacheControl(raw) {
		if out, changed := stripArray(raw, stripMessage); changed {
			c = c.WithMessages(out)
		}
	}
	if raw, ok := c.Field("tools"); ok && mentionsCacheControl(raw) {
		if out, changed := stripArray(raw, stripTool); changed {
			c = c.WithTools(out)
		}
	}
	return c
}

// mentionsCacheControl reports whether raw holds the member name at all.
func mentionsCacheControl(raw []byte) bool { return bytes.Contains(raw, []byte(`"`+cacheControl+`"`)) }

// stripArray applies strip to each element of the JSON array raw that
// mentions cache_control, and returns the array re-encoded with the
// changed elements, and whether any changed.
func stripArray(raw json.RawMessage, strip func(json.RawMessage) (json.RawMessage, bool)) (json.RawMessage, bool) {
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil {
		return nil, false
	}
	changed := false
	for i, e := range elems {
		if !mentionsCacheControl(e) {
			continue
		}
		if out, ok := strip(e); ok {
			elems[i], changed = out, true
		}
	}
	if !changed {
		return nil, false
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, e := range elems {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(e)
	}
	buf.WriteByte(']')
	return buf.Bytes(), true
}

// stripMessage removes cache_control from a message and its content
// parts.
func stripMessage(raw json.RawMessage) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	_, changed := m[cacheControl]
	delete(m, cacheControl)
	if content, ok := m["content"]; ok && mentionsCacheControl(content) {
		if out, ok := stripArray(content, stripObject); ok {
			m["content"], changed = out, true
		}
	}
	if !changed {
		return nil, false
	}
	return encodeJSON(m), true
}

// stripTool removes cache_control from a tool and its function.
func stripTool(raw json.RawMessage) (json.RawMessage, bool) {
	var t map[string]json.RawMessage
	if json.Unmarshal(raw, &t) != nil {
		return nil, false
	}
	_, changed := t[cacheControl]
	delete(t, cacheControl)
	if fn, ok := t["function"]; ok && mentionsCacheControl(fn) {
		if out, ok := stripObject(fn); ok {
			t["function"], changed = out, true
		}
	}
	if !changed {
		return nil, false
	}
	return encodeJSON(t), true
}

// stripObject removes cache_control from one object, such as a content
// part.
func stripObject(raw json.RawMessage) (json.RawMessage, bool) {
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) != nil {
		return nil, false
	}
	if _, ok := o[cacheControl]; !ok {
		return nil, false
	}
	delete(o, cacheControl)
	return encodeJSON(o), true
}

// outgoingResponses is a Responses request as the adapter sends it: with
// long call ids shortened (see withShortCallIDs) and, unless the provider
// sets forward_cache_control, cache_control markers removed (see
// withoutResponsesCacheControl), as the chat path decides. A request that
// needs neither is the client's own, forwarded byte for byte.
func (a *Adapter) outgoingResponses(r *schema.ResponsesRequest) *schema.ResponsesRequest {
	r = withShortCallIDs(r)
	if a.forwardCacheControl {
		return r
	}
	return withoutResponsesCacheControl(r)
}

// withoutResponsesCacheControl removes every cache_control member a
// Responses body can carry: on input items and instructions given as
// items, on their content parts, on function_call_output output parts, and
// on tools and their functions. Only the fields that hold one are
// re-encoded.
func withoutResponsesCacheControl(r *schema.ResponsesRequest) *schema.ResponsesRequest {
	for _, f := range []string{"input", "instructions"} {
		if raw, ok := r.Field(f); ok && mentionsCacheControl(raw) {
			if out, changed := stripArray(raw, stripItem); changed {
				r = r.WithField(f, out)
			}
		}
	}
	if raw, ok := r.Field("tools"); ok && mentionsCacheControl(raw) {
		if out, changed := stripArray(raw, stripTool); changed {
			r = r.WithField("tools", out)
		}
	}
	return r
}

// stripItem removes cache_control from a Responses input item, its
// content parts and its output parts (a function_call_output's).
func stripItem(raw json.RawMessage) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	_, changed := m[cacheControl]
	delete(m, cacheControl)
	for _, k := range []string{"content", "output"} {
		if v, ok := m[k]; ok && mentionsCacheControl(v) {
			if out, ok := stripArray(v, stripObject); ok {
				m[k], changed = out, true
			}
		}
	}
	if !changed {
		return nil, false
	}
	return encodeJSON(m), true
}

// outgoing is the client's request as the adapter sends it: with long
// tool-call ids shortened and, unless the provider sets
// forward_cache_control, cache_control markers removed. A request that
// needs neither is the client's own, forwarded byte for byte.
func (a *Adapter) outgoing(c *schema.ChatRequest) *schema.ChatRequest {
	c = withShortToolCallIDs(c)
	if a.forwardCacheControl {
		return c
	}
	return withoutCacheControl(c)
}
