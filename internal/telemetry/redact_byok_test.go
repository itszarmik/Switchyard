package telemetry

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// The credential patterns of bring your own key (DESIGN §16.2): tenant
// admin tokens, Vault tokens and Google access tokens are scrubbed from
// any log text.
func TestRedactsBYOKTokens(t *testing.T) {
	for _, secret := range []string{
		"sya_Zm9vYmFyYmF6cXV4MDEyMzQ1Njc4OWFiY2RlZmdo",
		"hvs.CAESIJlQ0fakefakefakefakefake0123",
		"ya29.a0AfH6SMfakefakefakefakefake0123",
	} {
		var buf bytes.Buffer
		log := slog.New(NewRedactingHandler(slog.NewJSONHandler(&buf, nil), nil))
		log.Info("kms call failed: "+secret, "detail", "token "+secret)
		if strings.Contains(buf.String(), secret) {
			t.Errorf("%q survived: %s", secret[:6], buf.String())
		}
	}
}

// P16 review A10: KMS credentials in header form, and legacy Vault tokens
// in text; ordinary text with "s." is left alone.
func TestRedactsKMSHeadersAndLegacyVaultTokens(t *testing.T) {
	secrets := map[string]string{
		"X-Vault-Token":        "s.Ab3dEf6hIj9kLm2nOp5qRs8t",
		"X-Amz-Security-Token": "IQoJb3JpZ2luX2VjEJr//////////wEaCXVzLWVhc3QtMSJHMEUCIQD",
	}
	h := http.Header{}
	for k, v := range secrets {
		h.Set(k, v)
	}
	var buf bytes.Buffer
	log := slog.New(NewRedactingHandler(slog.NewJSONHandler(&buf, nil), nil))
	log.Info("kms request", "headers", h)
	for k, v := range secrets {
		if strings.Contains(buf.String(), v) {
			t.Errorf("%s survived the scrubber: %s", k, buf.String())
		}
	}
}

func TestLegacyVaultPatternLeavesTextAlone(t *testing.T) {
	logLine := func(msg string) string {
		var buf bytes.Buffer
		slog.New(NewRedactingHandler(slog.NewJSONHandler(&buf, nil), nil)).Info(msg)
		return buf.String()
	}
	for _, text := range []string{"this is a sentence. it has dots.", "versions 1.2 and 3.4", "costs.Abcdefghijklmnopqrstuvwx"} {
		if strings.Contains(logLine(text), Redacted) {
			t.Errorf("%q was redacted", text)
		}
	}
	if strings.Contains(logLine("token s.Ab3dEf6hIj9kLm2nOp5qRs8t here"), "Ab3dEf6") {
		t.Error("a legacy Vault token survived")
	}
}
