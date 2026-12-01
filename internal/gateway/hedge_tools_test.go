package gateway

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/providers/openai"
	"switchyard/internal/reqctx"
	"switchyard/test/fakeupstream"
)

// TestHedgeSkipsHostedTools: a native Responses request
// with a hosted, side-effecting tool (a remote MCP server that the
// provider calls itself, with require_approval never) is hedged like any
// other request, so both deployments receive it and the provider-side
// tool may run twice. Requests with hosted tools are also the slow ones
// (the provider runs the tools before answering), so they are the ones
// that pass the p95 delay. Nothing in hedging() or planHedge inspects
// the request.
func TestHedgeSkipsHostedTools(t *testing.T) {
	fa := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(fa.Close)
	fb := fakeupstream.New(fakeupstream.Options{})
	t.Cleanup(fb.Close)
	r := fastRouting()
	r.Fallback.RetriesPerDeployment = 0
	e := newExecEnv(t, r, func(c *config.Config) {
		hedgePolicy("20ms", nil)(c)
		c.Models[0].Capabilities = append(c.Models[0].Capabilities, "responses")
		c.Models[0].Deployments[2].Capabilities = append(c.Models[0].Deployments[2].Capabilities, "responses")
	})
	for id, f := range map[string]*fakeupstream.Server{"a": fa, "b": fb} {
		ad, err := openai.New(config.Provider{ID: id, Type: "openai", BaseURL: f.BaseURL(), APIKey: config.NewSecret("sk-test")}, providers.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ad.CloseIdleConnections)
		e.g.current().adapters[id] = ad
	}
	fa.Script(fakeupstream.Behavior{TTFT: 300 * time.Millisecond}) // the tool takes its time
	body := `{"model":"m","input":"File the incident ticket","tools":[{"type":"mcp","server_label":"tickets","server_url":"https://tickets.example/mcp","require_approval":"never"}]}`
	ann := &reqctx.Annotations{}
	ctx := reqctx.WithAnnotations(reqctx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(e.logs, nil))), ann)
	x := &hdrExchange{recExchange: recExchange{body: []byte(body)}, header: bounded}
	e.g.Responses(ctx, x)
	if x.res.status != 200 {
		t.Fatalf("status %d, err %+v", x.res.status, x.res.err)
	}
	ra, rb := fa.Requests(), fb.Requests()
	gotA := len(ra) == 1 && strings.Contains(string(ra[0].Body), `"type":"mcp"`)
	gotB := len(rb) == 1 && strings.Contains(string(rb[0].Body), `"type":"mcp"`)
	t.Logf("served by %s (hedge %q); a got the MCP tool: %v, b got it: %v", x.res.info.Provider, x.res.info.Hedge, gotA, gotB)
	if gotA && gotB {
		t.Errorf("a request with a hosted side-effecting tool was sent to two deployments at once")
	}
}
