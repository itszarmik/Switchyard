package fakeupstream_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"switchyard/test/fakeupstream"
)

func postResponses(t *testing.T, s *fakeupstream.Server, body string) response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	r, err := do(ctx, t, http.MethodPost, s.BaseURL()+"/responses", "", body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestResponsesAnswers checks /v1/responses: the chat answers in the
// Responses shapes, a named-event stream that ends with
// response.completed and no [DONE], and the scripted behaviors.
func TestResponsesAnswers(t *testing.T) {
	s := newServer(t, fakeupstream.Options{})
	r := postResponses(t, s, `{"model":"m","input":"Hi","store":false}`)
	type output struct {
		Type, ID string
		CallID   string `json:"call_id"`
		Content  []struct{ Type, Text string }
	}
	var obj struct {
		ID, Object, Status, Model string
		Output                    []output
		Usage                     struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(r.body, &obj); err != nil || r.status != 200 || obj.Object != "response" || obj.Status != "completed" ||
		obj.Model != "m" || len(obj.Output) != 1 || obj.Output[0].Content[0].Text != fakeupstream.Text || obj.Usage.InputTokens <= 0 {
		t.Fatalf("status %d, body %s", r.status, r.body)
	}
	if reqs := s.Requests(); len(reqs) != 1 || reqs[0].Path != "/v1/responses" || string(reqs[0].Body) != `{"model":"m","input":"Hi","store":false}` {
		t.Errorf("recorded %+v", reqs)
	}

	r = postResponses(t, s, `{"model":"m","input":"Hi","tools":[{"type":"function","name":"f"},{"type":"function","name":"g"}]}`)
	obj.Output = nil
	_ = json.Unmarshal(r.body, &obj)
	if len(obj.Output) != 2 || obj.Output[0].Type != "function_call" || obj.Output[1].CallID != fakeupstream.ToolCallID(0, 1) {
		t.Errorf("tool calls %s", r.body)
	}

	r = postResponses(t, s, `{"model":"m","input":"Hi","stream":true,"tools":[{"type":"function","name":"f"}]}`)
	body := string(r.body)
	if !strings.HasPrefix(body, "event: response.created\n") || !strings.Contains(body, "event: response.function_call_arguments.delta\n") ||
		!strings.HasSuffix(body, "\n\n") || strings.Contains(body, "[DONE]") {
		t.Errorf("stream %q", body)
	}
	frames := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
	if last := frames[len(frames)-1]; !strings.HasPrefix(last, "event: response.completed\n") || !strings.Contains(last, `"input_tokens"`) {
		t.Errorf("last event %s", last)
	}
	for i, f := range frames {
		name, data, _ := strings.Cut(f, "\n")
		var d struct {
			Type string
			Seq  int `json:"sequence_number"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &d) != nil || "event: "+d.Type != name || d.Seq != i {
			t.Errorf("frame %d %q", i, f)
		}
	}

	s.Script(fakeupstream.Behavior{FinishReason: "length"})
	r = postResponses(t, s, `{"model":"m","input":"Hi"}`)
	if !strings.Contains(string(r.body), `"status":"incomplete"`) || !strings.Contains(string(r.body), `"max_output_tokens"`) {
		t.Errorf("incomplete %s", r.body)
	}
	s.Script(fakeupstream.Behavior{Status: http.StatusTooManyRequests})
	if r = postResponses(t, s, `{"model":"m","input":"Hi"}`); r.status != 429 {
		t.Errorf("scripted status %d", r.status)
	}
	s.Script(fakeupstream.Behavior{})
	if r = postResponses(t, s, `{"model":"m","input":"Hi","previous_response_id":"resp_1"}`); r.status != 400 {
		t.Errorf("previous_response_id: %d %s", r.status, r.body)
	}
	if r = postResponses(t, s, `{"model":"m"}`); r.status != 400 {
		t.Errorf("no input: %d", r.status)
	}
}
