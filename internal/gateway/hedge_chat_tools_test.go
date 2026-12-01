package gateway

import (
	"testing"
	"time"

	"switchyard/internal/config"
)

// TestHedgeChatSideEffects: the chat path's hedge skip (H1), which no
// regression test covers: a function tool is still hedged; a hosted tool
// and web_search_options are not.
func TestHedgeChatSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		hedged      bool
	}{
		{"function tool", `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`, true},
		{"hosted tool", `,"tools":[{"type":"mcp","server_label":"x","server_url":"https://x.example/mcp"}]`, false},
		{"web_search_options", `,"web_search_options":{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fastRouting()
			r.Fallback.RetriesPerDeployment = 0
			e := newExecEnv(t, r, func(c *config.Config) {
				hedgePolicy("10ms", nil)(c)
				c.Models[0].Capabilities = append(c.Models[0].Capabilities, "tools", "web_search")
				for i := range c.Models[0].Deployments {
					c.Models[0].Deployments[i].Capabilities = nil
				}
			})
			e.a.script(step{delay: 60 * time.Millisecond})
			res := e.do(EndpointChatCompletions, `{"model":"m","messages":[{"role":"user","content":"hi"}]`+tc.extra+`}`, bounded)
			hedged := e.b.count()+e.c.count() > 0
			t.Logf("status %d, calls %s, hedge %q, skipped_tools %v", res.status, e.calls(), res.info.Hedge, hedgeCount(t, e, "m@a", hedgeSkippedTools))
			if res.status == 200 && hedged != tc.hedged {
				t.Errorf("hedged %v, want %v", hedged, tc.hedged)
			}
		})
	}
}
