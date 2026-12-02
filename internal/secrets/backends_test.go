package secrets

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/config"
	"switchyard/test/fakekms"
)

// Secrets the fakes hold; none may appear in an error.
const (
	vaultToken  = "hvs.fake-vault-token-0123456789"
	awsKeyID    = "AKIAFAKEACCESSKEY01"
	awsSecret   = "fake/aws/secret/access/key/0123456789"
	webIdentity = "eyJfake.web-identity.token"
	gcpKey      = "projects/p/locations/global/keyRings/r/cryptoKeys/switchyard"
)

// backend is one KMS backend against its fake, for the table-driven
// tests.
type backend struct {
	name string
	// kms is the backend as configured to pass; bad is the same backend
	// with a credential the fake refuses.
	kms, bad KMS
	// fake controls the fake: its call counts, rotation and failures.
	fake interface {
		Calls(op string) int
		Rotate() int
		SetStatus(int)
		SetDelay(time.Duration)
	}
	// secrets are the values no error may hold.
	secrets []string
	// transparent is set for AWS: its key rotation keeps the key's ARN and
	// decrypts every older ciphertext itself, so a rewrap moves nothing
	// (it moves credentials to another key_id).
	transparent bool
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// backends starts a fake of each remote backend and returns the backends
// configured against them.
func backends(t *testing.T) []backend {
	t.Helper()
	timeout := config.Duration(500 * time.Millisecond)
	dir := t.TempDir()

	vault := fakekms.NewVault(vaultToken, "transit")
	t.Cleanup(vault.Close)
	vcfg := config.KMS{Backend: config.KMSVault, Timeout: timeout, Vault: config.VaultKMS{
		Address: vault.URL, Token: config.NewSecret(vaultToken), Mount: "transit", Key: "switchyard"}}
	vbad := vcfg
	vbad.Vault.Token = config.NewSecret("hvs.wrong-token-0123456789")
	// The token file variant: read from a file, read again on a 403.
	tokFile := filepath.Join(dir, "vault-token")
	if err := os.WriteFile(tokFile, []byte(vaultToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vfile := vcfg
	vfile.Vault.Token, vfile.Vault.TokenFile = config.Secret{}, tokFile

	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	t.Cleanup(aws.Close)
	acfg := config.KMS{Backend: config.KMSAWS, Timeout: timeout, AWS: config.AWSKMS{
		KeyID: aws.Alias, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}}
	static := env(map[string]string{"AWS_ACCESS_KEY_ID": awsKeyID, "AWS_SECRET_ACCESS_KEY": awsSecret})
	wrongSecret := env(map[string]string{"AWS_ACCESS_KEY_ID": awsKeyID, "AWS_SECRET_ACCESS_KEY": "not-the-secret-0123456789"})
	webFile := filepath.Join(dir, "web-identity")
	if err := os.WriteFile(webFile, []byte(webIdentity), 0o600); err != nil {
		t.Fatal(err)
	}
	aws.SetWebIdentity("arn:aws:iam::111122223333:role/switchyard", webIdentity)
	web := env(map[string]string{"AWS_ROLE_ARN": "arn:aws:iam::111122223333:role/switchyard", "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})
	webBad := env(map[string]string{"AWS_ROLE_ARN": "arn:aws:iam::111122223333:role/other", "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})

	gcp := fakekms.NewGCP(gcpKey)
	t.Cleanup(gcp.Close)
	gcfg := config.KMS{Backend: config.KMSGCP, Timeout: timeout, GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}
	saFile := filepath.Join(dir, "sa.json")
	if err := os.WriteFile(saFile, gcp.ServiceAccountKey(), 0o600); err != nil {
		t.Fatal(err)
	}
	gsa := gcfg
	gsa.GCP.CredentialsFile = saFile
	// A key file of another account, whose JWT the token endpoint refuses.
	other := fakekms.NewGCP(gcpKey)
	t.Cleanup(other.Close)
	otherFile := filepath.Join(dir, "other.json")
	otherKey := strings.ReplaceAll(string(other.ServiceAccountKey()), other.URL, gcp.URL)
	if err := os.WriteFile(otherFile, []byte(otherKey), 0o600); err != nil {
		t.Fatal(err)
	}
	gbad := gcfg
	gbad.GCP.CredentialsFile = otherFile

	mk := func(cfg config.KMS, getenv func(string) string) KMS {
		k, err := New(cfg, Options{Getenv: getenv})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	return []backend{
		{name: "vault", kms: mk(vcfg, nil), bad: mk(vbad, nil), fake: vault, secrets: []string{vaultToken, "hvs.wrong-token"}},
		{name: "vault token file", kms: mk(vfile, nil), bad: mk(vbad, nil), fake: vault, secrets: []string{vaultToken}},
		{name: "aws static", kms: mk(acfg, static), bad: mk(acfg, wrongSecret), fake: aws, secrets: []string{awsSecret, "not-the-secret"}, transparent: true},
		{name: "aws web identity", kms: mk(acfg, web), bad: mk(acfg, webBad), fake: aws, secrets: []string{webIdentity}, transparent: true},
		{name: "gcp metadata", kms: mk(gcfg, nil), bad: mk(gbad, nil), fake: gcp, secrets: []string{"ya29."}},
		{name: "gcp service account", kms: mk(gsa, nil), bad: mk(gbad, nil), fake: gcp, secrets: []string{"ya29.", "PRIVATE KEY"}},
	}
}

func TestBackendsRoundTrip(t *testing.T) {
	ctx := context.Background()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			s, err := Seal(ctx, b.kms, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
			if err != nil {
				t.Fatal(err)
			}
			if s.Backend != b.kms.Name() || s.KeyID == "" {
				t.Errorf("sealed backend %q key %q", s.Backend, s.KeyID)
			}
			pt, err := Open(ctx, b.kms, &s, testBinding)
			if err != nil || string(pt) != "sk-tenant-secret-0123456789abcdef" {
				t.Fatalf("Open = %q, %v", pt, err)
			}
			// Moved to another tenant, it does not open, whether the KMS
			// binds the context (aws, gcp) or only the envelope does.
			if _, err := Open(ctx, b.kms, &s, Binding{Tenant: "globex", Credential: "cred_1", Provider: "openai"}); err == nil {
				t.Error("a moved credential opened")
			}
			if b.kms.Name() != config.KMSVault {
				if _, err := b.kms.Unwrap(ctx, s.WrappedDEK, s.KeyID, Binding{Tenant: "globex"}); err == nil {
					t.Error("the KMS unwrapped a data key under another binding")
				}
			}
		})
	}
}

func TestBackendsRefuseBadCredentials(t *testing.T) {
	ctx := context.Background()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			_, err := Seal(ctx, b.bad, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("Seal with a bad credential: %v", err)
			}
			if e.Status != http.StatusForbidden && e.Status != http.StatusBadRequest && e.Status != http.StatusUnauthorized {
				t.Errorf("status %d", e.Status)
			}
			for _, s := range append(b.secrets, "sk-tenant") {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error %q holds a secret", err)
				}
			}
		})
	}
}

func TestBackendsTimeoutsAndOutages(t *testing.T) {
	ctx := context.Background()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			s, err := Seal(ctx, b.kms, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
			if err != nil {
				t.Fatal(err)
			}
			b.fake.SetDelay(2 * time.Second)
			start := time.Now()
			_, err = Open(ctx, b.kms, &s, testBinding)
			b.fake.SetDelay(0)
			var e *Error
			if !errors.As(err, &e) || !e.Timeout || time.Since(start) > 1500*time.Millisecond {
				t.Errorf("a slow KMS: %v after %s", err, time.Since(start))
			}
			b.fake.SetStatus(http.StatusServiceUnavailable)
			_, err = Open(ctx, b.kms, &s, testBinding)
			b.fake.SetStatus(0)
			if !errors.As(err, &e) || e.Status != http.StatusServiceUnavailable || strings.Contains(err.Error(), "injected") {
				t.Errorf("a failing KMS: %v", err)
			}
		})
	}
}

func TestBackendsRewrapAfterRotation(t *testing.T) {
	ctx := context.Background()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			s, err := Seal(ctx, b.kms, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
			if err != nil {
				t.Fatal(err)
			}
			if _, changed, err := Rewrap(ctx, b.kms, &s, testBinding); err != nil || changed {
				t.Fatalf("rewrap before a rotation: changed %v, %v", changed, err)
			}
			b.fake.Rotate()
			moved, changed, err := Rewrap(ctx, b.kms, &s, testBinding)
			if b.transparent {
				if err != nil || changed {
					t.Fatalf("rewrap after a transparent rotation: changed %v, %v", changed, err)
				}
			} else if err != nil || !changed || moved.KeyID == s.KeyID {
				t.Fatalf("rewrap after a rotation: %q -> %q, changed %v, %v", s.KeyID, moved.KeyID, changed, err)
			}
			for _, x := range []Sealed{s, moved} {
				if pt, err := Open(ctx, b.kms, &x, testBinding); err != nil || string(pt) != "sk-tenant-secret-0123456789abcdef" {
					t.Errorf("Open of key %s: %v", x.KeyID, err)
				}
			}
		})
	}
}

func TestBackendMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	vault := fakekms.NewVault(vaultToken, "transit")
	defer vault.Close()
	k, err := New(config.KMS{Backend: config.KMSVault, Timeout: config.Duration(time.Second), Vault: config.VaultKMS{
		Address: vault.URL, Token: config.NewSecret(vaultToken), Mount: "transit", Key: "k"}}, Options{Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Seal(context.Background(), k, []byte("secret-value"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	vault.SetStatus(http.StatusInternalServerError)
	_, _ = Open(context.Background(), k, &s, testBinding)
	if got := testutil.ToFloat64(m.requests.WithLabelValues("vault", OpWrap, "ok")); got != 1 {
		t.Errorf("wrap ok = %v", got)
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("vault", OpUnwrap, "error")); got != 1 {
		t.Errorf("unwrap error = %v", got)
	}
}

func TestVaultRereadsTokenFile(t *testing.T) {
	vault := fakekms.NewVault(vaultToken, "transit")
	defer vault.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(vaultToken), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := New(config.KMS{Backend: config.KMSVault, Timeout: config.Duration(time.Second), Vault: config.VaultKMS{
		Address: vault.URL, TokenFile: file, Mount: "transit", Key: "k"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := Seal(ctx, k, []byte("secret-value"), testBinding); err != nil {
		t.Fatal(err)
	}
	// The agent renews the token: the fake accepts only the new one.
	vault.SetToken("hvs.renewed-token-0123456789")
	if err := os.WriteFile(file, []byte("hvs.renewed-token-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Seal(ctx, k, []byte("secret-value"), testBinding); err != nil {
		t.Errorf("after the token file changed: %v", err)
	}
}
