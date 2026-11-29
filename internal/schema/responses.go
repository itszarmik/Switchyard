package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Responses API request fields the gateway reads, refuses or translates.
const (
	fieldInstructions       = "instructions"
	fieldStore              = "store"
	fieldInclude            = "include"
	fieldTruncation         = "truncation"
	fieldText               = "text"
	fieldReasoning          = "reasoning"
	fieldMaxOutputTokens    = "max_output_tokens"
	fieldTopLogprobs        = "top_logprobs"
	fieldPreviousResponseID = "previous_response_id"
	fieldConversation       = "conversation"
	fieldBackground         = "background"
	fieldCacheControl       = "cache_control"
)

// The include values the chat shim accepts. Encrypted reasoning is
// OpenAI's own and the shim returns no reasoning items, so asking for it
// is harmless; output-text logprobs become chat logprobs.
const (
	includeEncryptedReasoning = "reasoning.encrypted_content"
	includeLogprobs           = "message.output_text.logprobs"
)

// responsesShimFields are the top-level fields the chat shim copies into
// the chat request unchanged.
var responsesShimFields = []string{
	fieldTemperature, fieldTopP, fieldParallelToolCalls, "metadata", fieldUser,
	"safety_identifier", "prompt_cache_key", "prompt_cache_retention", "service_tier", fieldStream,
}

// ResponsesRequest is a Responses API (POST /v1/responses) request body.
// Create it with DecodeResponsesRequest. Like ChatRequest, it keeps every
// member raw, so the native path can forward it losslessly.
type ResponsesRequest struct {
	obj    *object
	model  string
	stream bool
}

// DecodeResponsesRequest parses and validates a Responses request: model as
// for chat, stream a boolean if present, none of the features that need
// stored state (see StatelessError), and input present and a string or an
// array. Everything else is left for the upstream, or the chat shim (see
// ChatRequest), to check. A failure is always a *RequestError.
//
// input is required here although the API also takes a stored prompt or
// conversation instead: the gateway refuses both, which is checked first so
// that such a request is told why, and without them there is nothing to
// send.
func DecodeResponsesRequest(data []byte) (*ResponsesRequest, error) {
	obj, err := parseObject(data)
	if err != nil {
		return nil, invalidBody(err)
	}
	model, rerr := decodeModel(obj)
	if rerr != nil {
		return nil, rerr
	}
	r := &ResponsesRequest{obj: obj, model: model}
	if raw, ok := obj.get(fieldStream); ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &r.stream); err != nil {
			return nil, invalidType(fieldStream, "a boolean", raw)
		}
	}
	if serr := r.StatelessError(); serr != nil {
		return nil, serr
	}
	raw, ok := obj.get(fieldInput)
	if !ok || isNull(raw) {
		return nil, missing(fieldInput)
	}
	if k := jsonKind(raw); k != "a string" && k != "an array" {
		return nil, invalidType(fieldInput, "a string or an array of input items", raw)
	}
	return r, nil
}

// Model returns the requested model, as the client sent it.
func (r *ResponsesRequest) Model() string { return r.model }

// Stream reports whether the client asked for a streamed response.
func (r *ResponsesRequest) Stream() bool { return r.stream }

// Field returns the raw value of any top-level field, and whether it is
// present.
func (r *ResponsesRequest) Field(name string) (json.RawMessage, bool) {
	return r.obj.get(name)
}

// Encode returns the body for a native Responses upstream: the client's
// object with every member intact and in its original order, except that
// model is replaced by upstreamModel and store is set to false (appended
// when absent). The gateway keeps no state, and a fallback to another
// deployment could never continue a stored response, so nothing is stored
// upstream either.
func (r *ResponsesRequest) Encode(upstreamModel string) []byte {
	o := r.obj.clone()
	o.set(fieldModel, encodeString(upstreamModel))
	o.set(fieldStore, json.RawMessage("false"))
	return o.encode()
}

// Without returns a copy of r with the named top-level fields removed, and
// the names of those that were present. It never removes model, input or
// stream. Chat parameter names that Responses shares (temperature, top_p,
// top_logprobs, parallel_tool_calls) are removed as is; the others are
// never present.
//
// Removing logprobs, the chat parameter, removes what asks for them in a
// Responses request: the message.output_text.logprobs include value (and
// include itself, when that was its only value), reported as include.
func (r *ResponsesRequest) Without(fields ...string) (*ResponsesRequest, []string) {
	o, removed := without(r.obj, fields, fieldModel, fieldInput, fieldStream)
	if slices.Contains(fields, fieldLogprobs) {
		if raw, ok := o.get(fieldInclude); ok {
			var include []string
			if json.Unmarshal(raw, &include) == nil && slices.Contains(include, includeLogprobs) {
				if o == r.obj {
					o = o.clone()
				}
				include = slices.DeleteFunc(include, func(v string) bool { return v == includeLogprobs })
				if len(include) == 0 {
					o.delete(fieldInclude)
				} else if enc, err := marshalShim(include); err == nil {
					o.set(fieldInclude, enc)
				}
				removed = append(removed, fieldInclude)
			}
		}
	}
	if len(removed) == 0 {
		return r, nil
	}
	c := *r
	c.obj = o
	return &c, removed
}

// WithField returns a copy of r whose top-level field name is raw,
// encoded as is. It is for edits that keep the request's meaning, such as
// removing cache_control markers; it must not change model or stream. r
// itself is unchanged.
func (r *ResponsesRequest) WithField(name string, raw json.RawMessage) *ResponsesRequest {
	c := *r
	c.obj = r.obj.clone()
	c.obj.set(name, raw)
	return &c
}

// StatelessError returns why no deployment can serve r, or nil: the
// features that need responses stored by the API, which the gateway never
// keeps (previous_response_id, conversation, item_reference input items,
// background mode), and reusable prompts, which OpenAI shuts down on
// 2026-11-30.
func (r *ResponsesRequest) StatelessError() *RequestError {
	for _, f := range []string{fieldPreviousResponseID, fieldConversation} {
		if raw, ok := r.obj.get(f); ok && !isNull(raw) {
			return stateless(f, f+" refers to a stored response or conversation")
		}
	}
	if isTrue(r.obj, fieldBackground) {
		return stateless(fieldBackground, "background mode stores the response until it is retrieved")
	}
	if raw, ok := r.obj.get(fieldPrompt); ok && !isNull(raw) {
		return &RequestError{
			Param: fieldPrompt, Code: CodeUnsupportedParameter,
			Message: "Unsupported parameter: 'prompt': reusable prompt templates are not supported (OpenAI shuts them down on 2026-11-30). Send the prompt's text in instructions and input instead.",
		}
	}
	for _, f := range []string{fieldInput, fieldInstructions} {
		items, _ := decodeField[[]json.RawMessage](r.obj.get(f))
		for i, raw := range items {
			if m, ok := members(raw); ok && isItemReference(m) {
				return stateless(f, fmt.Sprintf("%s[%d] is an item_reference, which refers to a stored item", f, i))
			}
		}
	}
	return nil
}

// isItemReference reports whether the input item m is an item_reference:
// of that type, or, as the SDKs send it (the type is optional), an object
// with a string id and neither a type nor a role.
func isItemReference(m map[string]json.RawMessage) bool {
	if typ, ok := member[string](m, "type"); ok {
		return typ == "item_reference"
	}
	_, typed := m["type"]
	_, hasRole := m["role"]
	_, hasID := member[string](m, "id")
	return !typed && !hasRole && hasID
}

// stateless is the error for a feature that needs stored state.
func stateless(param, why string) *RequestError {
	return &RequestError{
		Param: param, Code: CodeUnsupportedParameter,
		Message: fmt.Sprintf("Unsupported parameter: '%s': %s, but Switchyard does not store responses. Send the whole conversation as input instead, replaying earlier output items.", param, why),
	}
}

// shimUnsupported is the error for a feature the chat shim cannot honor.
func shimUnsupported(param, what string) *RequestError {
	return &RequestError{
		Param: param, Code: CodeUnsupportedParameter,
		Message: fmt.Sprintf("Unsupported parameter: '%s': %s not supported for this model, which is served through the chat completions shim.", param, what),
	}
}

// invalidValue is the error for a member whose value the gateway cannot
// read. what is a fixed description, never the client's value.
func invalidValue(param, what string) *RequestError {
	return &RequestError{Param: param, Code: CodeInvalidValue, Message: fmt.Sprintf("Invalid '%s': %s.", param, what)}
}

// safeName returns s for use in an error message when it looks like an
// identifier (1–64 bytes of letters, digits, '_', '-' and '.'), and
// "unknown" otherwise: messages never echo arbitrary client text.
func safeName(s string) string {
	if s == "" || len(s) > 64 {
		return "unknown"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.':
		default:
			return "unknown"
		}
	}
	return s
}

// ChatRequest translates r into the Chat Completions request the chat
// shim sends (DESIGN §5.1 has the mapping tables), and reports why the
// shim cannot serve r, if it cannot: shim is nil when it can. The
// translation skips what the shim cannot express (built-in tools, file
// inputs, built-in tool call items, other tool_choice forms), so that chat
// still describes the request for routing when only a native deployment
// can serve it; it must then not be sent. err is set, and chat is nil, when
// r is malformed in a way no deployment would accept, such as a
// function_call item without a name; it is a *RequestError.
func (r *ResponsesRequest) ChatRequest() (chat *ChatRequest, shim *RequestError, err error) {
	t := &shimTranslation{}
	if raw, ok := r.obj.get(fieldInstructions); ok && !isNull(raw) {
		switch jsonKind(raw) {
		case "a string":
			t.add(shimMessage{Role: "system", Content: raw})
		case "an array":
			if e := t.items(fieldInstructions, raw); e != nil {
				return nil, nil, e
			}
		default:
			return nil, nil, invalidType(fieldInstructions, "a string or an array of input items", raw)
		}
	}
	input, _ := r.obj.get(fieldInput)
	if jsonKind(input) == "a string" {
		t.add(shimMessage{Role: "user", Content: input})
	} else if e := t.items(fieldInput, input); e != nil {
		return nil, nil, e
	}
	if len(t.msgs) == 0 {
		return nil, nil, &RequestError{
			Param: fieldInput, Code: CodeEmptyArray,
			Message: "Invalid 'input': the request has no messages to send. Send at least one input item, or instructions.",
		}
	}

	o := &object{vals: map[string]json.RawMessage{}}
	o.set(fieldModel, encodeString(r.model))
	msgs, merr := marshalShim(t.msgs)
	if merr != nil {
		return nil, nil, fmt.Errorf("schema: encode shim messages: %w", merr)
	}
	o.set(fieldMessages, msgs)
	if e := t.tools(r.obj, o); e != nil {
		return nil, nil, e
	}
	if e := t.text(r.obj, o); e != nil {
		return nil, nil, e
	}
	if m, ok := members(r.obj.vals[fieldReasoning]); ok {
		if effort, ok := m["effort"]; ok && !isNull(effort) {
			o.set("reasoning_effort", effort)
		}
	}
	if raw, ok := r.obj.get(fieldMaxOutputTokens); ok {
		o.set(fieldMaxCompletionTokens, raw)
	}
	logprobs := false
	if raw, ok := r.obj.get(fieldTopLogprobs); ok && !isNull(raw) {
		logprobs = true
		o.set(fieldTopLogprobs, raw)
	}
	if raw, ok := r.obj.get(fieldInclude); ok && !isNull(raw) {
		var include []string
		if json.Unmarshal(raw, &include) != nil {
			return nil, nil, invalidType(fieldInclude, "an array of strings", raw)
		}
		for _, v := range include {
			switch v {
			case includeEncryptedReasoning:
			case includeLogprobs:
				logprobs = true
			default:
				t.refuse(shimUnsupported(fieldInclude, fmt.Sprintf("include value %q is", safeName(v))))
			}
		}
	}
	if logprobs {
		o.set(fieldLogprobs, json.RawMessage("true"))
	}
	if v, ok := decodeField[string](r.obj.get(fieldTruncation)); ok && v != "disabled" {
		t.refuse(shimUnsupported(fieldTruncation, fmt.Sprintf("truncation %q is", safeName(v))))
	}
	for _, f := range responsesShimFields {
		if raw, ok := r.obj.get(f); ok {
			o.set(f, raw)
		}
	}
	if r.stream {
		// Usage arrives on the stream's last chunk only when asked for; the
		// Responses stream always reports it, in response.completed.
		o.set(fieldStreamOptions, json.RawMessage(`{"include_usage":true}`))
	}
	chat, cerr := DecodeChatRequest(o.encode())
	if cerr != nil {
		return nil, nil, cerr
	}
	return chat, t.shim, nil
}

// shimTranslation accumulates the chat messages of a Responses request,
// and the first reason the shim cannot serve it.
type shimTranslation struct {
	msgs []shimMessage
	// open is set while the last message is an assistant message that
	// later function_call items join.
	open bool
	shim *RequestError
}

// shimMessage is one chat message the shim sends.
type shimMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []shimToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	// CacheControl is the item's own cache_control marker, which the
	// Anthropic adapter honors on a chat message as on a content part.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

type shimToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      json.RawMessage `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// refuse records why the shim cannot serve the request, keeping the
// first reason.
func (t *shimTranslation) refuse(e *RequestError) {
	if t.shim == nil {
		t.shim = e
	}
}

func (t *shimTranslation) add(m shimMessage) {
	t.msgs = append(t.msgs, m)
	t.open = m.Role == "assistant"
}

// items translates an array of input items (input, or instructions given
// as items); param names the field in errors.
func (t *shimTranslation) items(param string, raw json.RawMessage) *RequestError {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return invalidType(param, "a string or an array of input items", raw)
	}
	for i, item := range items {
		where := fmt.Sprintf("%s[%d]", param, i)
		m, ok := members(item)
		if !ok {
			return invalidValue(param, where+" must be an object")
		}
		typ, hasType := member[string](m, "type")
		if _, typed := m["type"]; typed && !hasType {
			return invalidValue(param, where+".type must be a string")
		}
		if !hasType {
			if _, ok := m["role"]; !ok {
				return invalidValue(param, where+" must have a type or a role")
			}
			typ = "message"
		}
		var e *RequestError
		switch typ {
		case "message":
			e = t.message(param, where, m)
		case "function_call":
			e = t.functionCall(param, where, m)
		case "function_call_output":
			e = t.functionCallOutput(param, where, m)
		case "reasoning":
			// OpenAI's encrypted reasoning means nothing to another provider.
		case "item_reference":
			// StatelessError refuses it everywhere.
		default:
			t.refuse(shimUnsupported(param, fmt.Sprintf("input items of type %q are", safeName(typ))))
		}
		if e != nil {
			return e
		}
	}
	return nil
}

// message translates a message item: its role, and its content, a string
// kept as is or an array of parts.
func (t *shimTranslation) message(param, where string, m map[string]json.RawMessage) *RequestError {
	role, _ := member[string](m, "role")
	switch role {
	case "user", "assistant", "system", "developer":
	default:
		return invalidValue(param, where+".role must be user, assistant, system or developer")
	}
	content, ok := m["content"]
	if !ok || isNull(content) {
		return invalidValue(param, where+".content is required")
	}
	if jsonKind(content) != "a string" {
		parts, e := t.parts(param, where+".content", content)
		if e != nil {
			return e
		}
		content = parts
	}
	t.add(shimMessage{Role: role, Content: content, CacheControl: m[fieldCacheControl]})
	return nil
}

// parts translates a message's content parts into chat content parts.
// Each part keeps its cache_control marker, for the Anthropic adapter.
func (t *shimTranslation) parts(param, where string, raw json.RawMessage) (json.RawMessage, *RequestError) {
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return nil, invalidValue(param, where+" must be a string or an array of content parts")
	}
	out := make([]json.RawMessage, 0, len(parts))
	for j, p := range parts {
		at := fmt.Sprintf("%s[%d]", where, j)
		m, ok := members(p)
		if !ok {
			return nil, invalidValue(param, at+" must be an object")
		}
		typ, _ := member[string](m, "type")
		o := &object{vals: map[string]json.RawMessage{}}
		switch typ {
		case "input_text", "output_text":
			text, ok := m["text"]
			if !ok || jsonKind(text) != "a string" {
				return nil, invalidValue(param, at+".text must be a string")
			}
			o.set("type", encodeString("text"))
			o.set("text", text)
		case "refusal":
			refusal, ok := m["refusal"]
			if !ok || jsonKind(refusal) != "a string" {
				return nil, invalidValue(param, at+".refusal must be a string")
			}
			o.set("type", encodeString("refusal"))
			o.set("refusal", refusal)
		case "input_image":
			url, ok := m["image_url"]
			if !ok || isNull(url) {
				t.refuse(shimUnsupported(param, "images given by file_id are"))
				continue
			}
			if jsonKind(url) != "a string" {
				return nil, invalidValue(param, at+".image_url must be a string")
			}
			img := &object{vals: map[string]json.RawMessage{}}
			img.set("url", url)
			if d, ok := m["detail"]; ok && !isNull(d) {
				img.set("detail", d)
			}
			o.set("type", encodeString("image_url"))
			o.set("image_url", img.encode())
		case "input_file":
			t.refuse(shimUnsupported(param, "input_file content parts are"))
			continue
		default:
			t.refuse(shimUnsupported(param, fmt.Sprintf("content parts of type %q are", safeName(typ))))
			continue
		}
		if cc, ok := m[fieldCacheControl]; ok {
			o.set(fieldCacheControl, cc)
		}
		out = append(out, o.encode())
	}
	enc, err := marshalShim(out)
	if err != nil {
		return nil, invalidValue(param, where+" could not be encoded")
	}
	return enc, nil
}

// functionCall translates a function_call item into a tool call of an
// assistant message: the previous message when it is an assistant
// message (consecutive calls, or text then calls, are one chat turn),
// else a new one. The chat tool call id is the item's call_id, which the
// matching function_call_output names.
func (t *shimTranslation) functionCall(param, where string, m map[string]json.RawMessage) *RequestError {
	callID, ok := member[string](m, "call_id")
	if !ok || callID == "" {
		return invalidValue(param, where+".call_id must be a non-empty string")
	}
	name, ok := m["name"]
	if !ok || jsonKind(name) != "a string" {
		return invalidValue(param, where+".name must be a string")
	}
	args, ok := m["arguments"]
	if !ok || jsonKind(args) != "a string" {
		return invalidValue(param, where+".arguments must be a string")
	}
	tc := shimToolCall{ID: callID, Type: "function"}
	tc.Function.Name, tc.Function.Arguments = name, args
	if t.open {
		last := &t.msgs[len(t.msgs)-1]
		last.ToolCalls = append(last.ToolCalls, tc)
		return nil
	}
	t.add(shimMessage{Role: "assistant", Content: json.RawMessage("null"), ToolCalls: []shimToolCall{tc}})
	return nil
}

// functionCallOutput translates a function_call_output item into a tool
// message. An output given as content parts is flattened to its text,
// unless a part carries a cache_control marker: the text parts are then
// kept, with their markers, as the Anthropic adapter takes them. The shim
// cannot send images or files in a tool result. An item-level marker
// becomes the message's.
func (t *shimTranslation) functionCallOutput(param, where string, m map[string]json.RawMessage) *RequestError {
	callID, ok := member[string](m, "call_id")
	if !ok || callID == "" {
		return invalidValue(param, where+".call_id must be a non-empty string")
	}
	output, ok := m["output"]
	if !ok {
		return invalidValue(param, where+".output is required")
	}
	switch jsonKind(output) {
	case "a string":
	case "an array":
		var parts []json.RawMessage
		_ = json.Unmarshal(output, &parts)
		var text strings.Builder
		var kept []json.RawMessage
		marked := false
		for j, p := range parts {
			pm, ok := members(p)
			if !ok {
				return invalidValue(param, fmt.Sprintf("%s.output[%d] must be an object", where, j))
			}
			switch typ, _ := member[string](pm, "type"); typ {
			case "input_text", "output_text":
				s, ok := member[string](pm, "text")
				if !ok {
					return invalidValue(param, fmt.Sprintf("%s.output[%d].text must be a string", where, j))
				}
				text.WriteString(s)
				o := &object{vals: map[string]json.RawMessage{}}
				o.set("type", encodeString("text"))
				o.set("text", pm["text"])
				if cc, ok := pm[fieldCacheControl]; ok {
					o.set(fieldCacheControl, cc)
					marked = true
				}
				kept = append(kept, o.encode())
			case "input_image":
				t.refuse(shimUnsupported(param, "images in a function_call_output are"))
			case "input_file":
				t.refuse(shimUnsupported(param, "files in a function_call_output are"))
			default:
				t.refuse(shimUnsupported(param, fmt.Sprintf("function_call_output parts of type %q are", safeName(typ))))
			}
		}
		output = encodeString(text.String())
		if marked {
			enc, err := marshalShim(kept)
			if err != nil {
				return invalidValue(param, where+".output could not be encoded")
			}
			output = enc
		}
	default:
		return invalidValue(param, where+".output must be a string or an array of content parts")
	}
	t.add(shimMessage{Role: "tool", Content: output, ToolCallID: callID, CacheControl: m[fieldCacheControl]})
	return nil
}

// tools translates tools, from Responses' flat function tools to chat's
// nested ones, and tool_choice.
func (t *shimTranslation) tools(src, dst *object) *RequestError {
	if raw, ok := src.get(fieldTools); ok && !isNull(raw) {
		var tools []json.RawMessage
		if json.Unmarshal(raw, &tools) != nil {
			return invalidType(fieldTools, "an array", raw)
		}
		out := make([]json.RawMessage, 0, len(tools))
		for i, tool := range tools {
			m, ok := members(tool)
			if !ok {
				return invalidValue(fieldTools, fmt.Sprintf("tools[%d] must be an object", i))
			}
			if typ, _ := member[string](m, "type"); typ != "function" {
				t.refuse(shimUnsupported(fieldTools, fmt.Sprintf("tools of type %q are", safeName(typ))))
				continue
			}
			name, ok := m["name"]
			if !ok || jsonKind(name) != "a string" {
				return invalidValue(fieldTools, fmt.Sprintf("tools[%d].name must be a string", i))
			}
			fn := &object{vals: map[string]json.RawMessage{}}
			fn.set("name", name)
			for _, k := range []string{"description", "parameters", "strict"} {
				if v, ok := m[k]; ok && !isNull(v) {
					fn.set(k, v)
				}
			}
			o := &object{vals: map[string]json.RawMessage{}}
			o.set("type", encodeString("function"))
			o.set("function", fn.encode())
			if cc, ok := m[fieldCacheControl]; ok {
				o.set(fieldCacheControl, cc)
			}
			out = append(out, o.encode())
		}
		if len(out) > 0 {
			enc, err := marshalShim(out)
			if err != nil {
				return invalidValue(fieldTools, "could not be encoded")
			}
			dst.set(fieldTools, enc)
		}
	}
	raw, ok := src.get(fieldToolChoice)
	if !ok || isNull(raw) {
		return nil
	}
	if jsonKind(raw) == "a string" {
		dst.set(fieldToolChoice, raw)
		return nil
	}
	m, ok := members(raw)
	if !ok {
		return invalidType(fieldToolChoice, "a string or an object", raw)
	}
	typ, _ := member[string](m, "type")
	if typ != "function" {
		t.refuse(shimUnsupported(fieldToolChoice, fmt.Sprintf("tool_choice of type %q is", safeName(typ))))
		return nil
	}
	name, ok := m["name"]
	if !ok || jsonKind(name) != "a string" {
		return invalidValue(fieldToolChoice, "tool_choice.name must be a string")
	}
	fn := &object{vals: map[string]json.RawMessage{}}
	fn.set("name", name)
	o := &object{vals: map[string]json.RawMessage{}}
	o.set("type", encodeString("function"))
	o.set("function", fn.encode())
	dst.set(fieldToolChoice, o.encode())
	return nil
}

// text translates text.format into response_format, and text.verbosity
// into verbosity.
func (t *shimTranslation) text(src, dst *object) *RequestError {
	raw, ok := src.get(fieldText)
	if !ok || isNull(raw) {
		return nil
	}
	m, ok := members(raw)
	if !ok {
		return invalidType(fieldText, "an object", raw)
	}
	if v, ok := m["verbosity"]; ok && !isNull(v) {
		dst.set("verbosity", v)
	}
	fraw, ok := m["format"]
	if !ok || isNull(fraw) {
		return nil
	}
	f, ok := members(fraw)
	if !ok {
		return invalidValue(fieldText, "text.format must be an object")
	}
	switch typ, _ := member[string](f, "type"); typ {
	case "text":
	case "json_object":
		dst.set(fieldResponseFormat, json.RawMessage(`{"type":"json_object"}`))
	case "json_schema":
		js := &object{vals: map[string]json.RawMessage{}}
		for _, k := range []string{"name", "schema", "strict", "description"} {
			if v, ok := f[k]; ok && !isNull(v) {
				js.set(k, v)
			}
		}
		o := &object{vals: map[string]json.RawMessage{}}
		o.set("type", encodeString("json_schema"))
		o.set("json_schema", js.encode())
		dst.set(fieldResponseFormat, o.encode())
	default:
		t.refuse(shimUnsupported(fieldText, fmt.Sprintf("text.format of type %q is", safeName(typ))))
	}
	return nil
}

// marshalShim encodes v as JSON without escaping <, > and &, so the
// client's text keeps its spelling, as encodeString does.
func marshalShim(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// responsesUsage is the usage object of the Responses API.
type responsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	InputTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int64 `json:"total_tokens"`
}

// ResponsesUsage normalizes a Responses API usage object into Usage, the
// gateway's accounting form: input tokens are prompt tokens (cached and
// written tokens included, as in chat), output tokens are completion
// tokens (reasoning included). It returns nil when raw is absent, null or
// not a usage object.
func ResponsesUsage(raw json.RawMessage) *Usage {
	if len(raw) == 0 || isNull(raw) {
		return nil
	}
	var u responsesUsage
	if json.Unmarshal(raw, &u) != nil {
		return nil
	}
	out := &Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
	if out.TotalTokens == 0 {
		out.TotalTokens = u.InputTokens + u.OutputTokens
	}
	if d := u.InputTokensDetails; d != nil {
		out.PromptTokensDetails = &PromptTokensDetails{CachedTokens: d.CachedTokens, CacheWriteTokens: d.CacheWriteTokens}
	}
	if d := u.OutputTokensDetails; d != nil {
		out.CompletionTokensDetails = &CompletionTokensDetails{ReasoningTokens: d.ReasoningTokens}
	}
	return out
}

// ResponseUsageOf returns the normalized usage of a Responses API object
// (see ResponsesUsage): a response body, whose usage member it reads, or
// nil.
func ResponseUsageOf(body []byte) *Usage {
	var r struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	return ResponsesUsage(r.Usage)
}

// InputSize describes the input a native deployment is sent, for the
// routing and admission estimates: the body's size, less the
// encrypted_content of replayed reasoning items (OpenAI's own state, not
// prompt text: counting it would inflate every turn of an agent loop),
// and its image parts (input_image, in input, instructions and function
// call outputs, by URL or by file_id), with the bytes of their inline data
// URLs. Everything else, input_file data and built-in tool items included,
// counts at its byte size: a pessimistic estimate, so that admission and
// cost caps never undershoot what the upstream bills.
func (r *ResponsesRequest) InputSize() (bytes, images, inline int) {
	bytes = 2
	for k, v := range r.obj.vals {
		bytes += len(k) + len(v) + 4
	}
	var walk func(raw json.RawMessage)
	walk = func(raw json.RawMessage) {
		items, _ := decodeField[[]json.RawMessage](raw, len(raw) > 0)
		for _, it := range items {
			m, ok := members(it)
			if !ok {
				continue
			}
			typ, _ := member[string](m, "type")
			if typ == "reasoning" {
				bytes -= len(m["encrypted_content"])
				continue
			}
			if typ == "input_image" {
				images++
				if url, _ := member[string](m, "image_url"); strings.HasPrefix(url, "data:") {
					inline += len(url)
				}
				continue
			}
			for _, k := range []string{"content", "output"} {
				if jsonKind(m[k]) == "an array" {
					walk(m[k])
				}
			}
		}
	}
	for _, f := range []string{fieldInput, fieldInstructions} {
		if raw, ok := r.obj.get(f); ok && jsonKind(raw) == "an array" {
			walk(raw)
		}
	}
	return max(bytes, 0), images, inline
}

// IsResponsesBody reports whether data looks like a Responses API request
// rather than a chat one: a JSON object with input and no messages. The
// explain endpoint takes both.
func IsResponsesBody(data []byte) bool {
	o, err := parseObject(data)
	if err != nil {
		return false
	}
	_, hasInput := o.get(fieldInput)
	_, hasMessages := o.get(fieldMessages)
	return hasInput && !hasMessages
}
