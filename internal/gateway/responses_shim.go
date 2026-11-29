package gateway

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"switchyard/internal/schema"
)

// The Responses API's stream events (DESIGN §5.1 has their order).
const (
	eventCreated        = "response.created"
	eventInProgress     = "response.in_progress"
	eventCompleted      = "response.completed"
	eventIncomplete     = "response.incomplete"
	eventFailed         = "response.failed"
	eventItemAdded      = "response.output_item.added"
	eventItemDone       = "response.output_item.done"
	eventPartAdded      = "response.content_part.added"
	eventPartDone       = "response.content_part.done"
	eventTextDelta      = "response.output_text.delta"
	eventTextDone       = "response.output_text.done"
	eventRefusalDelta   = "response.refusal.delta"
	eventRefusalDone    = "response.refusal.done"
	eventArgumentsDelta = "response.function_call_arguments.delta"
	eventArgumentsDone  = "response.function_call_arguments.done"
	eventError          = "error"
	statusCompleted     = "completed"
	statusIncomplete    = "incomplete"
	statusInProgress    = "in_progress"
	statusFailed        = "failed"
	itemMessage         = "message"
	itemFunctionCall    = "function_call"
	partOutputText      = "output_text"
	partRefusal         = "refusal"
	codeResponseServer  = "server_error" // ResponseError.code of a failed stream
	finishLength        = "length"
	reasonMaxOutput     = "max_output_tokens"
	reasonContentFilter = "content_filter"
	responseObject      = "response"
	roleAssistant       = "assistant"
)

// responsesShim translates chat answers into Responses API objects, and a
// chat stream into the Responses event stream. It is stateful (the
// stream's items, indexes and sequence numbers), so one is made per
// request; the request's echo fields (instructions, tools, text and the
// rest) come from req.
//
// The answer becomes, in order of first appearance: a message item for
// the text or refusal, when there is any (a new one when text resumes
// after a tool call in a stream), and one function_call item per tool
// call, whose call_id is the chat tool call's id (so the Gemini
// adapter's ids, which carry thought signatures, round-trip). The shim
// returns no reasoning items. finish_reason length and content_filter make
// the response incomplete, with incomplete_details.reason
// max_output_tokens and content_filter.
type responsesShim struct {
	req *schema.ResponsesRequest
	// model is the response's model until a chat answer names one: the
	// model the client asked for.
	model string
	now   func() time.Time

	// The stream's state.
	started      bool
	seq          int64
	id           string
	createdAt    int64
	items        []*shimItem
	msg          *shimItem
	calls        map[int]*shimItem // by chat tool-call index
	finishReason string            // the chat finish_reason
	usage        *schema.Usage
}

var _ converter = (*responsesShim)(nil)

// shimItem is one output item being built.
type shimItem struct {
	kind  string // itemMessage or itemFunctionCall
	id    string
	index int // output_index
	// A message's content parts, in order; text and refusal point into
	// them.
	parts         []*shimPart
	text, refusal *shimPart
	// A function call's call_id, name and arguments.
	callID, name string
	args         strings.Builder
}

// shimPart is one content part of a message item.
type shimPart struct {
	kind     string // partOutputText or partRefusal
	index    int    // content_index
	text     strings.Builder
	logprobs []json.RawMessage
}

func newResponsesShim(req *schema.ResponsesRequest, model string) *responsesShim {
	return &responsesShim{req: req, model: model, now: time.Now, calls: map[int]*shimItem{}}
}

// shimAnswer is what the shim reads from a chat completion or chunk.
type shimAnswer struct {
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index    int          `json:"index"`
		Message  shimChatTurn `json:"message"`
		Delta    shimChatTurn `json:"delta"`
		Logprobs *struct {
			Content []json.RawMessage `json:"content"`
		} `json:"logprobs"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *schema.Usage `json:"usage"`
}

type shimChatTurn struct {
	Content   *string `json:"content"`
	Refusal   *string `json:"refusal"`
	ToolCalls []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// response implements converter: a chat.completion becomes a response
// object, built as the stream builds one.
func (s *responsesShim) response(body []byte) ([]byte, error) {
	var c shimAnswer
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, err
	}
	s.begin(c.Created, c.Model)
	for _, ch := range c.Choices {
		if ch.Index != 0 {
			continue
		}
		m := ch.Message
		if m.Content != nil && *m.Content != "" {
			p := s.textPart()
			p.text.WriteString(*m.Content)
			if ch.Logprobs != nil {
				p.logprobs = append(p.logprobs, ch.Logprobs.Content...)
			}
		}
		if m.Refusal != nil && *m.Refusal != "" {
			s.refusalPart().text.WriteString(*m.Refusal)
		}
		for i, tc := range m.ToolCalls {
			it := s.call(i, tc.ID, tc.Function.Name)
			it.args.WriteString(tc.Function.Arguments)
		}
		if ch.FinishReason != nil {
			s.finishReason = *ch.FinishReason
		}
	}
	s.usage = c.Usage
	status, _ := s.outcome()
	return encodeJSON(s.object(status, s.output(status), nil)), nil
}

// begin starts the response: its id, creation time and model.
func (s *responsesShim) begin(created int64, model string) {
	s.started = true
	s.id = newID("resp_")
	s.createdAt = created
	if s.createdAt <= 0 {
		s.createdAt = s.now().Unix()
	}
	if model != "" {
		s.model = model
	}
}

// chunk implements converter: one chat chunk becomes the events of what it
// adds. The first chunk opens the stream with response.created and
// response.in_progress; a chunk that is not valid JSON is skipped.
func (s *responsesShim) chunk(ex Exchange, c *schema.ChatChunk) error {
	var a shimAnswer
	if err := json.Unmarshal(c.Raw, &a); err != nil {
		return nil //nolint:nilerr // an unreadable chunk is skipped, not a failure
	}
	if err := s.open(ex, a.Created, a.Model); err != nil {
		return err
	}
	if c.Usage != nil {
		s.usage = c.Usage
	}
	for _, ch := range a.Choices {
		if ch.Index != 0 {
			continue
		}
		d := ch.Delta
		if d.Content != nil && *d.Content != "" {
			var lp []json.RawMessage
			if ch.Logprobs != nil {
				lp = ch.Logprobs.Content
			}
			if err := s.textDelta(ex, *d.Content, lp); err != nil {
				return err
			}
		}
		if d.Refusal != nil && *d.Refusal != "" {
			if err := s.refusalDelta(ex, *d.Refusal); err != nil {
				return err
			}
		}
		for _, tc := range d.ToolCalls {
			if err := s.callDelta(ex, tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments); err != nil {
				return err
			}
		}
		if ch.FinishReason != nil {
			s.finishReason = *ch.FinishReason
		}
	}
	return nil
}

// open sends response.created and response.in_progress, once.
func (s *responsesShim) open(ex Exchange, created int64, model string) error {
	if s.started {
		return nil
	}
	s.begin(created, model)
	pending := encodeJSON(s.object(statusInProgress, []json.RawMessage{}, nil))
	if err := s.emit(ex, eventCreated, &evResponse{Response: pending}); err != nil {
		return err
	}
	return s.emit(ex, eventInProgress, &evResponse{Response: pending})
}

// finish implements converter: every item is closed, in output order, and
// response.completed (or response.incomplete) carries the whole response
// and its usage. No [DONE] follows.
func (s *responsesShim) finish(ex Exchange) error {
	if err := s.open(ex, 0, ""); err != nil {
		return err
	}
	status, _ := s.outcome()
	for _, it := range s.items {
		if err := s.close(ex, it, status); err != nil {
			return err
		}
	}
	name := eventCompleted
	if status == statusIncomplete {
		name = eventIncomplete
	}
	return s.emit(ex, name, &evResponse{Response: encodeJSON(s.object(status, s.output(status), nil))})
}

// fail implements converter: response.failed, with the items so far
// (incomplete) and the error.
func (s *responsesShim) fail(ex Exchange, err error) error {
	if oerr := s.open(ex, 0, ""); oerr != nil {
		return oerr
	}
	failure := &responseError{Code: codeResponseServer, Message: streamFailure(err)}
	return s.emit(ex, eventFailed, &evResponse{Response: encodeJSON(s.object(statusFailed, s.output(statusIncomplete), failure))})
}

// textPart returns the message's output_text part, adding the message and
// the part as needed (without events).
func (s *responsesShim) textPart() *shimPart {
	m := s.message()
	if m.text == nil {
		m.text = &shimPart{kind: partOutputText, index: len(m.parts)}
		m.parts = append(m.parts, m.text)
	}
	return m.text
}

// refusalPart returns the message's refusal part, as textPart does.
func (s *responsesShim) refusalPart() *shimPart {
	m := s.message()
	if m.refusal == nil {
		m.refusal = &shimPart{kind: partRefusal, index: len(m.parts)}
		m.parts = append(m.parts, m.refusal)
	}
	return m.refusal
}

// message returns the message item, adding it as needed.
func (s *responsesShim) message() *shimItem {
	if s.msg == nil {
		s.msg = &shimItem{kind: itemMessage, id: newID("msg_"), index: len(s.items)}
		s.items = append(s.items, s.msg)
	}
	return s.msg
}

// call returns the function_call item of chat tool call i, adding it with
// callID (or a new id when the upstream sent none) and name as needed.
func (s *responsesShim) call(i int, callID, name string) *shimItem {
	if it, ok := s.calls[i]; ok {
		return it
	}
	if callID == "" {
		callID = newID("call_")
	}
	it := &shimItem{kind: itemFunctionCall, id: newID("fc_"), index: len(s.items), callID: callID, name: name}
	s.items = append(s.items, it)
	s.calls[i] = it
	return it
}

// textDelta sends a text delta, opening the message and its output_text
// part first.
func (s *responsesShim) textDelta(ex Exchange, delta string, logprobs []json.RawMessage) error {
	s.resumeAfterCalls()
	newItem := s.msg == nil
	m := s.message()
	if newItem {
		if err := s.emit(ex, eventItemAdded, &evItem{OutputIndex: m.index, Item: encodeJSON(s.messageItem(m, statusInProgress, false))}); err != nil {
			return err
		}
	}
	newPart := m.text == nil
	p := s.textPart()
	if newPart {
		if err := s.emit(ex, eventPartAdded, &evPart{ItemID: m.id, OutputIndex: m.index, ContentIndex: p.index, Part: encodeJSON(partJSON(p.kind, "", nil))}); err != nil {
			return err
		}
	}
	p.text.WriteString(delta)
	p.logprobs = append(p.logprobs, logprobs...)
	return s.emit(ex, eventTextDelta, &evTextDelta{
		evPartRef: evPartRef{ItemID: m.id, OutputIndex: m.index, ContentIndex: p.index},
		Delta:     delta, Logprobs: nonNil(logprobs),
	})
}

// refusalDelta sends a refusal delta, opening the message and its refusal
// part first.
func (s *responsesShim) refusalDelta(ex Exchange, delta string) error {
	s.resumeAfterCalls()
	newItem := s.msg == nil
	m := s.message()
	if newItem {
		if err := s.emit(ex, eventItemAdded, &evItem{OutputIndex: m.index, Item: encodeJSON(s.messageItem(m, statusInProgress, false))}); err != nil {
			return err
		}
	}
	newPart := m.refusal == nil
	p := s.refusalPart()
	if newPart {
		if err := s.emit(ex, eventPartAdded, &evPart{ItemID: m.id, OutputIndex: m.index, ContentIndex: p.index, Part: encodeJSON(partJSON(p.kind, "", nil))}); err != nil {
			return err
		}
	}
	p.text.WriteString(delta)
	return s.emit(ex, eventRefusalDelta, &evRefusalDelta{evPartRef: evPartRef{ItemID: m.id, OutputIndex: m.index, ContentIndex: p.index}, Delta: delta})
}

// resumeAfterCalls starts a new message item for text that arrives after
// a function call item: the output keeps the order the model produced, as
// the API's own does, instead of folding the text into the first message.
func (s *responsesShim) resumeAfterCalls() {
	if s.msg != nil && s.items[len(s.items)-1] != s.msg {
		s.msg = nil
	}
}

// callDelta sends what a tool-call delta adds: the function_call item
// when the call first appears, then any arguments.
func (s *responsesShim) callDelta(ex Exchange, i int, callID, name, args string) error {
	it, ok := s.calls[i]
	if !ok {
		it = s.call(i, callID, name)
		if err := s.emit(ex, eventItemAdded, &evItem{OutputIndex: it.index, Item: encodeJSON(callItem(it, statusInProgress, false))}); err != nil {
			return err
		}
	} else if name != "" && it.args.Len() == 0 {
		// A name streamed in pieces, before any arguments.
		it.name += name
	}
	if args == "" {
		return nil
	}
	it.args.WriteString(args)
	return s.emit(ex, eventArgumentsDelta, &evArgumentsDelta{ItemID: it.id, OutputIndex: it.index, Delta: args})
}

// close sends the events that finish one item: for a message, each part's
// done events; for a function call, its arguments; then the item itself.
func (s *responsesShim) close(ex Exchange, it *shimItem, status string) error {
	if it.kind == itemFunctionCall {
		if err := s.emit(ex, eventArgumentsDone, &evArgumentsDone{ItemID: it.id, OutputIndex: it.index, Arguments: it.args.String()}); err != nil {
			return err
		}
		return s.emit(ex, eventItemDone, &evItem{OutputIndex: it.index, Item: encodeJSON(callItem(it, status, true))})
	}
	for _, p := range it.parts {
		ref := evPartRef{ItemID: it.id, OutputIndex: it.index, ContentIndex: p.index}
		var err error
		if p.kind == partRefusal {
			err = s.emit(ex, eventRefusalDone, &evRefusalDone{evPartRef: ref, Refusal: p.text.String()})
		} else {
			err = s.emit(ex, eventTextDone, &evTextDone{evPartRef: ref, Text: p.text.String(), Logprobs: nonNil(p.logprobs)})
		}
		if err != nil {
			return err
		}
		if err := s.emit(ex, eventPartDone, &evPart{ItemID: it.id, OutputIndex: it.index, ContentIndex: p.index, Part: encodeJSON(partJSON(p.kind, p.text.String(), p.logprobs))}); err != nil {
			return err
		}
	}
	return s.emit(ex, eventItemDone, &evItem{OutputIndex: it.index, Item: encodeJSON(s.messageItem(it, status, true))})
}

// outcome returns the response's status and, for an incomplete one, its
// incomplete_details.reason.
func (s *responsesShim) outcome() (status, reason string) {
	switch s.finishReason {
	case finishLength:
		return statusIncomplete, reasonMaxOutput
	case finishContentFilter:
		return statusIncomplete, reasonContentFilter
	}
	return statusCompleted, ""
}

// output renders the items, each with status (completed, or incomplete
// when the response is).
func (s *responsesShim) output(status string) []json.RawMessage {
	itemStatus := statusCompleted
	if status != statusCompleted {
		itemStatus = statusIncomplete
	}
	out := make([]json.RawMessage, 0, len(s.items))
	for _, it := range s.items {
		if it.kind == itemFunctionCall {
			out = append(out, encodeJSON(callItem(it, itemStatus, true)))
		} else {
			out = append(out, encodeJSON(s.messageItem(it, itemStatus, true)))
		}
	}
	return out
}

// Wire shapes, in the API's field order.
type (
	responseError struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	responseUsage struct {
		InputTokens        int64 `json:"input_tokens"`
		InputTokensDetails struct {
			CachedTokens     int64 `json:"cached_tokens"`
			CacheWriteTokens int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokens        int64 `json:"output_tokens"`
		OutputTokensDetails struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
		TotalTokens int64 `json:"total_tokens"`
	}
	responseObj struct {
		ID                 string            `json:"id"`
		Object             string            `json:"object"`
		CreatedAt          int64             `json:"created_at"`
		Status             string            `json:"status"`
		CompletedAt        *int64            `json:"completed_at"`
		Background         bool              `json:"background"`
		Error              *responseError    `json:"error"`
		IncompleteDetails  *incompleteDetail `json:"incomplete_details"`
		Instructions       json.RawMessage   `json:"instructions"`
		MaxOutputTokens    json.RawMessage   `json:"max_output_tokens"`
		Model              string            `json:"model"`
		Output             []json.RawMessage `json:"output"`
		ParallelToolCalls  json.RawMessage   `json:"parallel_tool_calls"`
		PreviousResponseID *string           `json:"previous_response_id"`
		Reasoning          json.RawMessage   `json:"reasoning"`
		SafetyIdentifier   json.RawMessage   `json:"safety_identifier"`
		PromptCacheKey     json.RawMessage   `json:"prompt_cache_key"`
		ServiceTier        json.RawMessage   `json:"service_tier"`
		Store              bool              `json:"store"`
		Temperature        json.RawMessage   `json:"temperature"`
		Text               json.RawMessage   `json:"text"`
		ToolChoice         json.RawMessage   `json:"tool_choice"`
		Tools              json.RawMessage   `json:"tools"`
		TopLogprobs        json.RawMessage   `json:"top_logprobs"`
		TopP               json.RawMessage   `json:"top_p"`
		Truncation         string            `json:"truncation"`
		Usage              *responseUsage    `json:"usage"`
		User               json.RawMessage   `json:"user"`
		Metadata           json.RawMessage   `json:"metadata"`
	}
	incompleteDetail struct {
		Reason string `json:"reason"`
	}
	messageItem struct {
		ID      string            `json:"id"`
		Type    string            `json:"type"`
		Status  string            `json:"status"`
		Content []json.RawMessage `json:"content"`
		Role    string            `json:"role"`
	}
	callItemJSON struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		Status    string `json:"status"`
		Arguments string `json:"arguments"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
	}
	textPartJSON struct {
		Type        string            `json:"type"`
		Annotations []json.RawMessage `json:"annotations"`
		Logprobs    []json.RawMessage `json:"logprobs"`
		Text        string            `json:"text"`
	}
	refusalPartJSON struct {
		Type    string `json:"type"`
		Refusal string `json:"refusal"`
	}
)

// Event payloads. Each starts with type and sequence_number (see emit).
type (
	evResponse struct {
		evHead
		Response json.RawMessage `json:"response"`
	}
	evItem struct {
		evHead
		OutputIndex int             `json:"output_index"`
		Item        json.RawMessage `json:"item"`
	}
	evPart struct {
		evHead
		ItemID       string          `json:"item_id"`
		OutputIndex  int             `json:"output_index"`
		ContentIndex int             `json:"content_index"`
		Part         json.RawMessage `json:"part"`
	}
	evPartRef struct {
		ItemID       string `json:"item_id"`
		OutputIndex  int    `json:"output_index"`
		ContentIndex int    `json:"content_index"`
	}
	evTextDelta struct {
		evHead
		evPartRef
		Delta    string            `json:"delta"`
		Logprobs []json.RawMessage `json:"logprobs"`
	}
	evTextDone struct {
		evHead
		evPartRef
		Text     string            `json:"text"`
		Logprobs []json.RawMessage `json:"logprobs"`
	}
	evRefusalDelta struct {
		evHead
		evPartRef
		Delta string `json:"delta"`
	}
	evRefusalDone struct {
		evHead
		evPartRef
		Refusal string `json:"refusal"`
	}
	evArgumentsDelta struct {
		evHead
		ItemID      string `json:"item_id"`
		OutputIndex int    `json:"output_index"`
		Delta       string `json:"delta"`
	}
	evArgumentsDone struct {
		evHead
		ItemID      string `json:"item_id"`
		OutputIndex int    `json:"output_index"`
		Arguments   string `json:"arguments"`
	}
)

// evHead is the start of every event payload.
type evHead struct {
	Type           string `json:"type"`
	SequenceNumber int64  `json:"sequence_number"`
}

// headed is an event payload, whose head emit fills in.
type headed interface{ head() *evHead }

func (h *evHead) head() *evHead { return h }

// emit sends one event named name, with its type and the next
// sequence_number, from 0, set on payload.
func (s *responsesShim) emit(ex Exchange, name string, payload headed) error {
	*payload.head() = evHead{Type: name, SequenceNumber: s.seq}
	s.seq++
	return ex.SendEvent(name, encodeJSON(payload))
}

// object renders the response object: status, the output items and, for
// a failed response, its error; with the request's echo fields, and the
// API's defaults for those the client did not set.
func (s *responsesShim) object(status string, output []json.RawMessage, failure *responseError) responseObj {
	field := func(name, def string) json.RawMessage {
		if raw, ok := s.req.Field(name); ok && !isNullJSON(raw) {
			return raw
		}
		if def == "" {
			return nil // null
		}
		return json.RawMessage(def)
	}
	o := responseObj{
		ID: s.id, Object: responseObject, CreatedAt: s.createdAt, Status: status,
		Error:             failure,
		Instructions:      field("instructions", ""),
		MaxOutputTokens:   field("max_output_tokens", ""),
		Model:             s.model,
		Output:            output,
		ParallelToolCalls: field("parallel_tool_calls", "true"),
		Reasoning:         field("reasoning", `{"effort":null,"summary":null}`),
		SafetyIdentifier:  field("safety_identifier", ""),
		PromptCacheKey:    field("prompt_cache_key", ""),
		ServiceTier:       field("service_tier", ""),
		Temperature:       field("temperature", "1"),
		Text:              field("text", `{"format":{"type":"text"}}`),
		ToolChoice:        field("tool_choice", `"auto"`),
		Tools:             field("tools", "[]"),
		TopLogprobs:       field("top_logprobs", ""),
		TopP:              field("top_p", "1"),
		Truncation:        "disabled",
		User:              field("user", ""),
		Metadata:          field("metadata", "{}"),
	}
	if status == statusCompleted {
		t := s.now().Unix()
		o.CompletedAt = &t
	}
	if status == statusIncomplete {
		_, reason := s.outcome()
		o.IncompleteDetails = &incompleteDetail{Reason: reason}
	}
	if status != statusInProgress && s.usage != nil {
		o.Usage = responsesUsageOf(s.usage)
	}
	return o
}

// messageItem renders a message item; without full, its content is empty
// (output_item.added).
func (s *responsesShim) messageItem(it *shimItem, status string, full bool) messageItem {
	m := messageItem{ID: it.id, Type: itemMessage, Status: status, Content: []json.RawMessage{}, Role: roleAssistant}
	if full {
		for _, p := range it.parts {
			m.Content = append(m.Content, encodeJSON(partJSON(p.kind, p.text.String(), p.logprobs)))
		}
	}
	return m
}

// callItem renders a function_call item; without full, its arguments are
// empty (output_item.added).
func callItem(it *shimItem, status string, full bool) callItemJSON {
	c := callItemJSON{ID: it.id, Type: itemFunctionCall, Status: status, CallID: it.callID, Name: it.name}
	if full {
		c.Arguments = it.args.String()
	}
	return c
}

// partJSON renders a content part.
func partJSON(kind, text string, logprobs []json.RawMessage) any {
	if kind == partRefusal {
		return refusalPartJSON{Type: partRefusal, Refusal: text}
	}
	return textPartJSON{Type: partOutputText, Annotations: []json.RawMessage{}, Logprobs: nonNil(logprobs), Text: text}
}

// responsesUsageOf renders the gateway's usage in the Responses API's
// shape: prompt tokens are input tokens and completion tokens output
// tokens, with their details. cache_write_tokens is always present, as
// the SDKs' types require.
func responsesUsageOf(u *schema.Usage) *responseUsage {
	out := &responseUsage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
	if out.TotalTokens == 0 {
		out.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if d := u.PromptTokensDetails; d != nil {
		out.InputTokensDetails.CachedTokens = d.CachedTokens
		out.InputTokensDetails.CacheWriteTokens = d.CacheWriteTokens
	}
	if d := u.CompletionTokensDetails; d != nil {
		out.OutputTokensDetails.ReasoningTokens = d.ReasoningTokens
	}
	return out
}

// nonNil returns s, or an empty slice for nil, which encodes as [].
func nonNil(s []json.RawMessage) []json.RawMessage {
	if s == nil {
		return []json.RawMessage{}
	}
	return s
}

// isNullJSON reports whether raw is the JSON literal null.
func isNullJSON(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// newID returns prefix followed by 48 random hex digits, the shape of the
// API's response, item and call ids.
func newID(prefix string) string {
	var b [24]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return prefix + hex.EncodeToString(b[:])
}

// encodeJSON encodes v without escaping <, > and &, so text keeps its
// spelling. The shim's own types always encode.
func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
}
