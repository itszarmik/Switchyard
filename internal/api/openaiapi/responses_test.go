package openaiapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// TestResponsesEndpoint checks POST /v1/responses over HTTP: a native
// deployment's named events reach the client framed as they were sent, the
// shim's stream is named events without [DONE], and the access log carries
// the endpoint's path.
func TestResponsesEndpoint(t *testing.T) {
	const native = "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	handler := func(_ *upstream, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			sseHeaders(w)
			sse(w, native)
		case "/v1/chat/completions":
			sseHeaders(w)
			sse(w, `data: {"id":"c","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n",
				`data: {"id":"c","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n",
				"data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	t.Run("native", func(t *testing.T) {
		e := newEnv(t, handler)
		resp, body := e.callPath(t, "/v1/responses", `{"model":"gpt-test","input":"Hi","stream":true}`)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Switchyard-Shim") != "" || body != native {
			t.Errorf("status %d, headers %v, body %q", resp.StatusCode, resp.Header, body)
		}
		if got := e.up.got(); len(got) != 1 || got[0].body != `{"model":"upstream-gpt","input":"Hi","stream":true,"store":false}` {
			t.Errorf("upstream %+v", got)
		}
	})
	t.Run("shim", func(t *testing.T) {
		e := newEnv(t, handler, func(c *config.Config) {
			c.Models[0].Capabilities = slices.DeleteFunc(slices.Clone(c.Models[0].Capabilities), func(s string) bool { return s == "responses" })
		})
		resp, body := e.callPath(t, "/v1/responses", `{"model":"gpt-test","input":"Hi","stream":true}`)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Switchyard-Shim") != "chat" || strings.Contains(body, "[DONE]") {
			t.Fatalf("status %d, headers %v, body %q", resp.StatusCode, resp.Header, body)
		}
		frames := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
		var names []string
		for _, f := range frames {
			name, data, ok := strings.Cut(f, "\n")
			if !ok || !strings.HasPrefix(name, "event: ") || !strings.HasPrefix(data, "data: ") || strings.Contains(data, "\n") {
				t.Fatalf("frame %q", f)
			}
			names = append(names, strings.TrimPrefix(name, "event: "))
		}
		if names[0] != "response.created" || names[len(names)-1] != "response.completed" {
			t.Errorf("events %v", names)
		}
		waitFor(t, "the responses request line", func() bool {
			for _, l := range e.logs.find(t, "request") {
				if l["path"] == "/v1/responses" {
					return l["deployment"] == "gpt-test@fake" && l["requested_model"] == "gpt-test"
				}
			}
			return false
		})
	})
	t.Run("stateless routes", func(t *testing.T) {
		e := newEnv(t, handler)
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/v1/responses/resp_1"},
			{http.MethodDelete, "/v1/responses/resp_1"},
			{http.MethodGet, "/v1/responses/resp_1/input_items"},
			{http.MethodPost, "/v1/responses/resp_1/cancel"},
			{http.MethodPost, "/v1/responses/input_tokens"},
		} {
			req, _ := http.NewRequest(tc.method, e.url+tc.path, strings.NewReader(`{}`))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var env struct {
				Error struct{ Type, Code, Message string }
			}
			_ = json.Unmarshal(data, &env)
			if resp.StatusCode != http.StatusNotFound || env.Error.Type != "invalid_request_error" || env.Error.Code != "unsupported_endpoint" ||
				!strings.Contains(env.Error.Message, "Switchyard does not") {
				t.Errorf("%s %s: %d %s", tc.method, tc.path, resp.StatusCode, data)
			}
		}
		if got := e.up.got(); len(got) != 0 {
			t.Errorf("upstream %+v", got)
		}
	})
}
