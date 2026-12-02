package secrets

// Regression tests from the P16 review (reviewer A's probes): a token or
// temporary credentials the KMS refuses are dropped and fetched again
// (A1), and a token fetch that fails because its caller went away is not
// remembered for others (A2).

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"switchyard/internal/config"
	"switchyard/test/fakekms"
)

// A1 (GCP): a cached access token that Cloud KMS refuses (401:
// the token was revoked, the workload identity binding changed, the
// metadata server rotated the account) is never dropped. The backend keeps
// sending it until 5 minutes before its self-declared expiry, i.e. up to ~55
// minutes of KMS outage, during which every uncached credential is
// credential_unavailable and no credential can be created. Vault re-reads its
// token on 403; GCP and AWS have no equivalent.
func TestGCPRefetchesTokenAfterRefusal(t *testing.T) {
	gcp := fakekms.NewGCP(gcpKey)
	defer gcp.Close()
	k, err := New(config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Seal(ctx, k, []byte("sk-tenant-secret"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	gcp.RevokeTokens()
	// The refused token is dropped and the call retried once, at once.
	if _, err := Open(ctx, k, &s, testBinding); err != nil {
		t.Errorf("after the token was revoked: %v (tokens fetched: %d)", err, gcp.Calls("token"))
	}
	if n := gcp.Calls("token"); n != 2 {
		t.Errorf("%d token fetches, want 2", n)
	}
}

// expiringTransport forwards to the fake but, once armed, answers 400
// ExpiredTokenException to any KMS call signed with the access key id that
// was in use when it was armed, as AWS does after "revoke active sessions"
// or when STS credentials expire earlier than the gateway's clock thinks.
type expiringTransport struct {
	mu      sync.Mutex
	dead    string
	armed   atomic.Bool
	lastKey atomic.Value
}

func (e *expiringTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	auth := r.Header.Get("Authorization")
	if i := strings.Index(auth, "Credential="); i >= 0 {
		id, _, _ := strings.Cut(auth[i+len("Credential="):], "/")
		e.lastKey.Store(id)
		e.mu.Lock()
		dead := e.dead
		e.mu.Unlock()
		if e.armed.Load() && id == dead {
			return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}},
				Body: io.NopCloser(bytes.NewReader([]byte(`{"__type":"ExpiredTokenException","message":"The security token included in the request is expired"}`)))}, nil
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A1 (AWS web identity): temporary credentials that AWS stops
// accepting before the gateway's computed expiry (session revocation, clock
// skew) are kept until 5 minutes before Expiration: up to ~55 minutes of KMS
// outage with no re-assume.
func TestAWSReassumesAfterExpiredSession(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	dir := t.TempDir()
	webFile := filepath.Join(dir, "web-identity")
	if err := os.WriteFile(webFile, []byte(webIdentity), 0o600); err != nil {
		t.Fatal(err)
	}
	role := "arn:aws:iam::111122223333:role/switchyard"
	aws.SetWebIdentity(role, webIdentity)
	tr := &expiringTransport{}
	k, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.Alias, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}},
		Options{Client: &http.Client{Transport: tr}, Getenv: env(map[string]string{"AWS_ROLE_ARN": role, "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Seal(ctx, k, []byte("sk-tenant-secret"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.dead, _ = tr.lastKey.Load().(string)
	tr.mu.Unlock()
	tr.armed.Store(true)
	if _, err := Open(ctx, k, &s, testBinding); err != nil {
		t.Errorf("after AWS expired the session: %v (STS never called again)", err)
	}
}

// A2 (AWS/GCP): the 1-second failure memo of STS / the token
// endpoint stores whatever error the first caller got, including "the request
// was canceled" caused by that caller's own context (an admin request whose
// client went away). Every other caller in that second, with a healthy
// context, gets the canceled error.
func TestGCPTokenFailureOfCanceledCallerIsNotShared(t *testing.T) {
	gcp := fakekms.NewGCP(gcpKey)
	defer gcp.Close()
	gcp.SetDelay(300 * time.Millisecond)
	k, err := New(config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(2 * time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = Seal(ctx, k, []byte("sk-tenant-secret"), testBinding) // caller goes away
	gcp.SetDelay(0)
	if _, err := Seal(context.Background(), k, []byte("sk-tenant-secret"), testBinding); err != nil {
		t.Errorf("a healthy caller right after another caller's cancellation: %v", err)
	}
}

// A1 end to end with the fakes' own revocation: Cloud KMS tokens revoked,
// AWS temporary credentials expired; neither loops on a KMS that keeps
// refusing.
func TestBackendsRecoverFromRevokedCredentials(t *testing.T) {
	ctx := context.Background()
	gcp := fakekms.NewGCP(gcpKey)
	defer gcp.Close()
	g, err := New(config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	webFile := filepath.Join(t.TempDir(), "web-identity")
	if err := os.WriteFile(webFile, []byte(webIdentity), 0o600); err != nil {
		t.Fatal(err)
	}
	role := "arn:aws:iam::111122223333:role/switchyard"
	aws.SetWebIdentity(role, webIdentity)
	a, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.Alias, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}},
		Options{Getenv: env(map[string]string{"AWS_ROLE_ARN": role, "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		k      KMS
		revoke func()
	}{"gcp": {g, gcp.RevokeTokens}, "aws": {a, aws.ExpireCredentials}} {
		s, err := Seal(ctx, c.k, []byte("sk-tenant-secret-0123456789"), testBinding)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		c.revoke()
		if pt, err := Open(ctx, c.k, &s, testBinding); err != nil || string(pt) != "sk-tenant-secret-0123456789" {
			t.Errorf("%s after the revocation: %v", name, err)
		}
	}
	// A KMS that refuses every token: one retry, then the error.
	gcp.SetStatus(http.StatusUnauthorized)
	before := gcp.Calls("token")
	if _, err := Seal(ctx, g, []byte("sk-tenant-secret-0123456789"), testBinding); err == nil {
		t.Error("Seal succeeded against a KMS that refuses everything")
	}
	if n := gcp.Calls("token") - before; n > 1 {
		t.Errorf("%d token fetches for one call against a KMS that refuses everything", n)
	}
}

// The AWS and Cloud KMS backends unwrap only with the configured key or
// one of previous_key_ids (fail closed); a fresh process whose key_id is
// an alias learns the ARN it names before deciding.
func TestUnwrapKeyAllowList(t *testing.T) {
	ctx := context.Background()
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	static := env(map[string]string{"AWS_ACCESS_KEY_ID": awsKeyID, "AWS_SECRET_ACCESS_KEY": awsSecret})
	acfg := config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.Alias, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}}
	k1, err := New(acfg, Options{Getenv: static})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Seal(ctx, k1, []byte("sk-tenant-secret-0123456789"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := New(acfg, Options{Getenv: static}) // a restart: the alias's ARN is not known yet
	if _, err := Open(ctx, k2, &s, testBinding); err != nil {
		t.Errorf("a fresh process, alias key_id: %v", err)
	}
	foreign := s
	foreign.KeyID = "arn:aws:kms:eu-west-1:999999999999:key/attacker"
	if _, err := Open(ctx, k2, &foreign, testBinding); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("a foreign key id: %v, want ErrUnknownKey", err)
	}
	acfg.AWS.PreviousKeyIDs = []string{foreign.KeyID}
	k3, _ := New(acfg, Options{Getenv: static})
	if _, err := Open(ctx, k3, &foreign, testBinding); errors.Is(err, ErrUnknownKey) {
		t.Error("a key of previous_key_ids is refused")
	}

	gcp := fakekms.NewGCP(gcpKey)
	defer gcp.Close()
	gcfg := config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}
	g, _ := New(gcfg, Options{})
	gs, err := Seal(ctx, g, []byte("sk-tenant-secret-0123456789"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	gforeign := gs
	gforeign.KeyID = "projects/other/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
	if _, err := Open(ctx, g, &gforeign, testBinding); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("gcp, a foreign key: %v, want ErrUnknownKey", err)
	}
	gcfg.GCP.PreviousKeyIDs = []string{"projects/other/locations/global/keyRings/r/cryptoKeys/k"}
	g2, _ := New(gcfg, Options{})
	if _, err := Open(ctx, g2, &gforeign, testBinding); errors.Is(err, ErrUnknownKey) {
		t.Error("gcp, a key of previous_key_ids is refused")
	}
}

// A 2xx answer that does not decode counts as an error in the metrics.
func TestUndecodableAnswerIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()
	m, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	k, _ := New(config.KMS{Backend: config.KMSVault, Timeout: config.Duration(time.Second), Vault: config.VaultKMS{
		Address: srv.URL, Token: config.NewSecret(vaultToken), Mount: "transit", Key: "k"}}, Options{Metrics: m})
	if _, err := Seal(context.Background(), k, []byte("secret-value-0123"), testBinding); err == nil {
		t.Fatal("Seal succeeded")
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("vault", OpWrap, "error")); got != 1 {
		t.Errorf("wrap errors %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("vault", OpWrap, "ok")); got != 0 {
		t.Errorf("wrap ok %v, want 0", got)
	}
}

// Vault token files and AWS environment credentials are handed to the
// log scrubber, once each.
func TestKMSCredentialsReachTheScrubber(t *testing.T) {
	vault := fakekms.NewVault(vaultToken, "transit")
	defer vault.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(vaultToken), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	on := func(v string) { mu.Lock(); got = append(got, v); mu.Unlock() }
	k, _ := New(config.KMS{Backend: config.KMSVault, Timeout: config.Duration(time.Second), Vault: config.VaultKMS{
		Address: vault.URL, TokenFile: file, Mount: "transit", Key: "k"}}, Options{OnSecret: on})
	for range 2 {
		if _, err := Seal(context.Background(), k, []byte("secret-value-0123"), testBinding); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != vaultToken {
		t.Errorf("OnSecret got %d values", len(got))
	}
}

// A token with little lifetime left (the metadata server hands out cached
// tokens down to a few minutes) is not refetched on every call: renewal
// starts halfway through a short token, at most every tokenRetry while
// the token still works.
func TestGCPShortTokenNotRefetchedEveryCall(t *testing.T) {
	var fetches atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			fetches.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.short","expires_in":240}`))
			return
		}
		_, _ = w.Write([]byte(`{"name":"` + gcpKey + `/cryptoKeyVersions/1","ciphertext":"AAAA"}`))
	}))
	defer srv.Close()
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	k, err := New(config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: srv.URL, MetadataEndpoint: srv.URL}}, Options{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	wrap := func() {
		if _, _, err := k.Wrap(context.Background(), make([]byte, 32), testBinding); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 {
		wrap()
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("%d fetches for 10 calls of a fresh 4-minute token", n)
	}
	clk.add(2*time.Minute + time.Second) // past halfway
	for range 10 {
		wrap()
	}
	if n := fetches.Load(); n != 2 {
		t.Errorf("%d fetches after halfway, want 2", n)
	}
}
