package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"switchyard/internal/auth"
	"switchyard/internal/reqctx"
)

// Review round 3 (reviewer B's concern): explain, public or admin, never
// decrypts a tenant's stored credential, so that a caller cannot make
// the gateway call the KMS at will; it takes the credential as usable.
// Here the credential cannot be decrypted (sealed under a lost key): a
// chat request finds out, explain never tries.
func TestExplainNeverDecryptsCredentials(t *testing.T) {
	e := newByokEnv(t)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	data, gerr := e.g.current().ExplainRequest(reqctx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(e.logs, nil))), "broken", "k-broken", http.Header{}, []byte(body))
	if gerr != nil {
		t.Fatalf("explain: %s", gerr.Message)
	}
	ctx := reqctx.WithLogger(auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "broken", KeyID: "k-broken"}), slog.New(slog.NewJSONHandler(e.logs, nil)))
	x := &hdrExchange{recExchange: recExchange{body: []byte(body)}}
	e.g.Explain(ctx, x)
	if x.res.status != http.StatusOK {
		t.Fatalf("public explain: %d", x.res.status)
	}
	if strings.Contains(e.logs.text(), "cannot be used") {
		t.Errorf("explain decrypted a credential: %s", e.logs.text())
	}
	if strings.Contains(string(data), reasonCredentialUnavailable) || strings.Contains(x.res.body, reasonCredentialUnavailable) {
		t.Errorf("explain reports the credential unavailable, which only decrypting it shows: %s", data)
	}
	// A chat request does decrypt it, and finds it unusable.
	if r := e.chatAs("broken", "k-broken"); r.status == http.StatusOK || !strings.Contains(e.logs.text(), "cannot be used") {
		t.Errorf("chat: %d", r.status)
	}
}
