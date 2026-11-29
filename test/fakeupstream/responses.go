package fakeupstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// The Responses API (POST /v1/responses), answered like chat completions:
// the same canned text, JSON, tool calls and token counts, in the
// Responses shapes. The fake is stateless, like the gateway in front of
// it: previous_response_id and conversation get a 400.

// ResponseID is the id of the response the fake sends for request seq
// (the digits of its x-request-id).
func ResponseID(seq string) string { return "resp_fake" + seq }

// parseResponsesRequest decodes and validates a Responses request the way
// OpenAI does for the fields the fake uses, into the chat request it is
// answered as.
func parseResponsesRequest(body []byte) (chatRequest, *apiError) {
	bad := func(param, code, format string, args ...any) *apiError {
		return &apiError{status: http.StatusBadRequest, message: fmt.Sprintf(format, args...),
			typ: typeInvalidRequest, param: param, code: code}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return chatRequest{}, bad("", "", "We could not parse the JSON body of your request.")
	}
	present := func(k string) bool { v, ok := raw[k]; return ok && string(v) != nullJSON }
	req := chatRequest{n: 1, parallel: true}
	if !present("model") || json.Unmarshal(raw["model"], &req.model) != nil {
		return req, bad("model", "missing_required_parameter", "Missing required parameter: 'model'.")
	}
	if !present("input") {
		return req, bad("input", "missing_required_parameter", "Missing required parameter: 'input'.")
	}
	for _, f := range []string{"previous_response_id", "conversation"} {
		if present(f) {
			return req, bad(f, "previous_response_not_found", "The fake stores no responses.")
		}
	}
	req.promptBytes = len(raw["input"])
	if present("stream") && json.Unmarshal(raw["stream"], &req.stream) != nil {
		return req, bad("stream", "invalid_type", "Invalid type for 'stream': expected a boolean.")
	}
	if present("tools") {
		var tools []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(raw["tools"], &tools) != nil {
			return req, bad("tools", "invalid_type", "Invalid type for 'tools': expected an array of objects.")
		}
		for _, t := range tools {
			if t.Type == "function" {
				req.tools = append(req.tools, t.Name)
			}
		}
	}
	if present("tool_choice") {
		var forced struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		switch {
		case json.Unmarshal(raw["tool_choice"], &req.toolChoice) == nil:
		case json.Unmarshal(raw["tool_choice"], &forced) == nil && forced.Type == "function":
			req.toolChoice, req.forcedTool = "function", forced.Name
		default:
			return req, bad("tool_choice", "invalid_type", "Invalid type for 'tool_choice'.")
		}
	}
	if present("parallel_tool_calls") && json.Unmarshal(raw["parallel_tool_calls"], &req.parallel) != nil {
		return req, bad("parallel_tool_calls", "invalid_type", "Invalid type for 'parallel_tool_calls': expected a boolean.")
	}
	if present("text") {
		var text struct {
			Format struct {
				Type string `json:"type"`
			} `json:"format"`
		}
		if json.Unmarshal(raw["text"], &text) != nil {
			return req, bad("text", "invalid_type", "Invalid type for 'text': expected an object.")
		}
		req.jsonMode = text.Format.Type == "json_object" || text.Format.Type == "json_schema"
	}
	return req, nil
}

// responses serves POST /v1/responses.
func (s *Server) responses(ctx context.Context, out *responder, body []byte) {
	b := s.nextBehavior()
	for name, values := range b.Header {
		out.w.Header()[name] = append([]string(nil), values...)
	}
	if !s.hold(ctx, b) {
		return
	}
	if b.Status != 0 {
		if !s.sleep(ctx, b.TTFT) {
			return
		}
		out.scripted(b.Status, b.Body)
		return
	}
	req, aerr := parseResponsesRequest(body)
	if aerr != nil {
		out.error(aerr.status, *aerr)
		return
	}
	if len(s.opts.Models) > 0 && !slices.Contains(s.opts.Models, req.model) {
		out.error(http.StatusNotFound, apiError{
			message: fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", req.model),
			typ:     typeInvalidRequest, code: "model_not_found",
		})
		return
	}
	seq := strings.TrimPrefix(out.w.Header().Get("X-Request-Id"), "req_fake_")
	p := newPlan(req, seq)
	if u := b.Usage; u != nil {
		p.usage = usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.PromptTokens + u.CompletionTokens}
		p.usage.PromptTokensDetails.CachedTokens = u.CachedTokens
		p.usage.PromptTokensDetails.CacheWriteTokens = u.CacheWriteTokens
	}
	r := newResponsePlan(p, seq, b.FinishReason)
	if req.stream {
		s.responsesStream(ctx, out, b, r)
		return
	}
	if !s.sleep(ctx, b.TTFT) {
		return
	}
	if b.Fault != FaultNone {
		s.fault(ctx, out, b.Fault)
		return
	}
	out.w.Header().Set("Content-Type", "application/json")
	out.writeHeader(http.StatusOK)
	out.write(withExtra(mustMarshal(r.object(r.status, true)), b.ExtraFields))
}

// responsesStream sends r as named server-sent events, without [DONE].
func (s *Server) responsesStream(ctx context.Context, out *responder, b Behavior, r *responsePlan) {
	h := out.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	out.writeHeader(http.StatusOK)
	if out.flush() != nil {
		return
	}
	events := r.events()
	for i, ev := range events {
		delay := b.ChunkDelay
		if i == 0 {
			delay = b.TTFT
		}
		if !s.sleep(ctx, delay) {
			return
		}
		if b.Fault != FaultNone && i == b.FaultAfterChunks {
			s.fault(ctx, out, b.Fault)
			return
		}
		if !out.namedEvent(ev.name, ev.data) {
			return
		}
	}
	if b.Fault != FaultNone && b.FaultAfterChunks >= len(events) {
		s.fault(ctx, out, b.Fault)
	}
}

// namedEvent writes one named SSE event, flushes it, and reports whether
// both succeeded.
func (o *responder) namedEvent(name string, data []byte) bool {
	frame := make([]byte, 0, len(name)+len(data)+16)
	frame = append(frame, "event: "...)
	frame = append(frame, name...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, data...)
	frame = append(frame, "\n\n"...)
	if !o.write(frame) || o.flush() != nil {
		return false
	}
	o.s.update(o.rec, func(r *Request) { r.Chunks++ })
	return true
}

// responsePlan is a plan in the Responses shapes.
type responsePlan struct {
	p      *plan
	id     string
	msgID  string
	status string // completed, or incomplete for finish reason length
}

func newResponsePlan(p *plan, seq, finish string) *responsePlan {
	r := &responsePlan{p: p, id: ResponseID(seq), msgID: "msg_fake" + seq, status: "completed"}
	if finish == "length" {
		r.status = "incomplete"
	}
	return r
}

// Responses wire types, in OpenAI's field order.
type (
	respUsage struct {
		InputTokens        int `json:"input_tokens"`
		InputTokensDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokens        int `json:"output_tokens"`
		OutputTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
		TotalTokens int `json:"total_tokens"`
	}
	respText struct {
		Type        string `json:"type"`
		Annotations []any  `json:"annotations"`
		Logprobs    []any  `json:"logprobs"`
		Text        string `json:"text"`
	}
	respMessage struct {
		ID      string     `json:"id"`
		Type    string     `json:"type"`
		Status  string     `json:"status"`
		Content []respText `json:"content"`
		Role    string     `json:"role"`
	}
	respCall struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		Status    string `json:"status"`
		Arguments string `json:"arguments"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
	}
	respObject struct {
		ID                string          `json:"id"`
		Object            string          `json:"object"`
		CreatedAt         int64           `json:"created_at"`
		Status            string          `json:"status"`
		Error             any             `json:"error"`
		IncompleteDetails any             `json:"incomplete_details"`
		Model             string          `json:"model"`
		Output            []any           `json:"output"`
		ParallelToolCalls bool            `json:"parallel_tool_calls"`
		Store             bool            `json:"store"`
		Temperature       float64         `json:"temperature"`
		Text              json.RawMessage `json:"text"`
		ToolChoice        string          `json:"tool_choice"`
		Tools             []any           `json:"tools"`
		TopP              float64         `json:"top_p"`
		Truncation        string          `json:"truncation"`
		Usage             *respUsage      `json:"usage"`
		Metadata          struct{}        `json:"metadata"`
	}
)

// usage returns the plan's usage in the Responses shape.
func (r *responsePlan) usage() *respUsage {
	u := &respUsage{InputTokens: r.p.usage.PromptTokens, OutputTokens: r.p.usage.CompletionTokens, TotalTokens: r.p.usage.TotalTokens}
	u.InputTokensDetails.CachedTokens = r.p.usage.PromptTokensDetails.CachedTokens
	u.InputTokensDetails.CacheWriteTokens = r.p.usage.PromptTokensDetails.CacheWriteTokens
	return u
}

// output returns the output items; without full, they are as
// response.output_item.added sends them (empty content and arguments).
func (r *responsePlan) output(status string, full bool) []any {
	cp := r.p.choices[0]
	var out []any
	if cp.content != nil {
		m := respMessage{ID: r.msgID, Type: "message", Status: status, Content: []respText{}, Role: "assistant"}
		if full {
			m.Content = append(m.Content, respText{Type: "output_text", Annotations: []any{}, Logprobs: []any{}, Text: *cp.content})
		}
		out = append(out, m)
	}
	for i, tc := range cp.toolCalls {
		c := respCall{ID: fmt.Sprintf("fc_fake_%d", i), Type: "function_call", Status: status, CallID: tc.id, Name: tc.name}
		if full {
			c.Arguments = tc.args
		}
		out = append(out, c)
	}
	return out
}

// object returns the response object with status; without full, it has
// no output and no usage (response.created).
func (r *responsePlan) object(status string, full bool) respObject {
	o := respObject{
		ID: r.id, Object: "response", CreatedAt: Created, Status: status, Model: r.p.model, Output: []any{},
		ParallelToolCalls: true, Temperature: 1, Text: json.RawMessage(`{"format":{"type":"text"}}`),
		ToolChoice: "auto", Tools: []any{}, TopP: 1, Truncation: "disabled",
	}
	if full {
		o.Output = r.output(status, true)
		o.Usage = r.usage()
		if status == "incomplete" {
			o.IncompleteDetails = map[string]string{"reason": "max_output_tokens"}
		}
	}
	return o
}

type namedEvent struct {
	name string
	data []byte
}

// events returns the stream: response.created and .in_progress, then each
// item's added, delta, done and item-done events in output order, then
// the terminal event with the whole response and its usage.
func (r *responsePlan) events() []namedEvent {
	var out []namedEvent
	seq := 0
	add := func(name string, fields map[string]any) {
		fields["type"] = name
		fields["sequence_number"] = seq
		seq++
		out = append(out, namedEvent{name: name, data: mustMarshal(fields)})
	}
	add("response.created", map[string]any{"response": r.object("in_progress", false)})
	add("response.in_progress", map[string]any{"response": r.object("in_progress", false)})
	cp := r.p.choices[0]
	index := 0
	if cp.content != nil {
		added := r.output("in_progress", false)[0]
		add("response.output_item.added", map[string]any{"output_index": index, "item": added})
		ref := func(m map[string]any) map[string]any {
			m["item_id"], m["output_index"], m["content_index"] = r.msgID, index, 0
			return m
		}
		add("response.content_part.added", ref(map[string]any{"part": respText{Type: "output_text", Annotations: []any{}, Logprobs: []any{}}}))
		for _, piece := range cp.pieces {
			add("response.output_text.delta", ref(map[string]any{"delta": piece, "logprobs": []any{}}))
		}
		add("response.output_text.done", ref(map[string]any{"text": *cp.content, "logprobs": []any{}}))
		add("response.content_part.done", ref(map[string]any{"part": respText{Type: "output_text", Annotations: []any{}, Logprobs: []any{}, Text: *cp.content}}))
		add("response.output_item.done", map[string]any{"output_index": index, "item": r.output(r.status, true)[0]})
		index++
	}
	full := r.output(r.status, true)
	added := r.output("in_progress", false)
	for _, tc := range cp.toolCalls {
		item := added[index].(respCall)
		add("response.output_item.added", map[string]any{"output_index": index, "item": item})
		for _, piece := range tc.pieces {
			add("response.function_call_arguments.delta", map[string]any{"item_id": item.ID, "output_index": index, "delta": piece})
		}
		add("response.function_call_arguments.done", map[string]any{"item_id": item.ID, "output_index": index, "arguments": tc.args})
		add("response.output_item.done", map[string]any{"output_index": index, "item": full[index]})
		index++
	}
	terminal := "response.completed"
	if r.status == "incomplete" {
		terminal = "response.incomplete"
	}
	add(terminal, map[string]any{"response": r.object(r.status, true)})
	return out
}
