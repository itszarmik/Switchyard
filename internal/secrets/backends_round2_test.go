package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/test/fakekms"
)

// retargetTransport rewrites the KeyId of Encrypt answers once armed, as
// AWS reports after the alias was re-pointed to another key, and records
// the encryption contexts of the Encrypt calls.
type retargetTransport struct {
	armed  atomic.Bool
	newARN string
	mu     sync.Mutex
	ctxs   []map[string]string
}

func (rt *retargetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("X-Amz-Target") == "TrentService.Encrypt" && r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var in struct {
			EncryptionContext map[string]string `json:"EncryptionContext"`
		}
		_ = json.Unmarshal(b, &in)
		rt.mu.Lock()
		rt.ctxs = append(rt.ctxs, in.EncryptionContext)
		rt.mu.Unlock()
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || !rt.armed.Load() || r.Header.Get("X-Amz-Target") != "TrentService.Encrypt" || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["KeyId"] = rt.newARN
	b, _ = json.Marshal(m)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	return resp, nil
}

func newAWSWith(t *testing.T, aws *fakekms.AWS, keyID string, previous []string, client *http.Client) KMS {
	t.Helper()
	k, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: keyID, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL, PreviousKeyIDs: previous}},
		Options{Client: client, Getenv: env(map[string]string{"AWS_ACCESS_KEY_ID": awsKeyID, "AWS_SECRET_ACCESS_KEY": awsSecret})})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// P16 review A21: with key_id an alias, re-pointing the alias (AWS's
// manual rotation; the configuration does not change) keeps the
// credentials under its previous key working on every replica, and a
// rewrap moves them to the new target. A key of another account stays
// refused; with key_id a key ARN the allow-list stays strict.
func TestAWSAliasRetargetKeepsExistingCredentials(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	const newARN = "arn:aws:kms:eu-west-1:111122223333:key/99999999-new-key-target"
	rt := &retargetTransport{newARN: newARN}
	k := newAWSWith(t, aws, aws.Alias, nil, &http.Client{Transport: rt})
	ctx := context.Background()
	old, err := Seal(ctx, k, []byte("sk-existing-tenant-key"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	if got := ActiveKey(ctx, k); got != aws.KeyARN {
		t.Fatalf("active key %q, want the alias's target %q", got, aws.KeyARN)
	}
	rt.armed.Store(true) // the operator re-points the alias
	other := Binding{Tenant: "acme", Credential: "c2", Provider: "openai"}
	if _, err := Seal(ctx, k, []byte("sk-some-new-credential"), other); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, k, &old, testBinding); err != nil {
		t.Fatalf("a credential under the alias's previous key is refused after the alias moved: %v", err)
	}
	// A restarted replica too.
	if _, err := Open(ctx, newAWSWith(t, aws, aws.Alias, nil, &http.Client{Transport: rt}), &old, testBinding); err != nil {
		t.Fatalf("restarted replica: %v", err)
	}
	// The rewrap compares against the alias's current target.
	if got := ActiveKey(ctx, k); got != newARN {
		t.Fatalf("active key after the re-point %q, want %q", got, newARN)
	}
	// The alias probe's encryption context has no empty value.
	rt.mu.Lock()
	for _, c := range rt.ctxs {
		for key, v := range c {
			if v == "" {
				t.Errorf("an Encrypt with an empty encryption context value %q", key)
			}
		}
	}
	rt.mu.Unlock()

	// Fail closed: another account's key, another region's, an alias ARN.
	foreign := old
	for _, id := range []string{
		"arn:aws:kms:eu-west-1:999999999999:key/" + "11112222-3333-4444-5555-666677778888",
		"arn:aws:kms:us-east-1:111122223333:key/11112222-3333-4444-5555-666677778888",
		"arn:aws:kms:eu-west-1:111122223333:alias/other",
	} {
		foreign.KeyID = id
		if _, err := Open(ctx, k, &foreign, testBinding); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("key %s: %v, want ErrUnknownKey", id, err)
		}
	}
	// key_id an ARN: only that key, a bare previous key id, or nothing.
	strict := newAWSWith(t, aws, newARN, nil, nil)
	if _, err := Open(ctx, strict, &old, testBinding); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("an ARN-pinned key_id accepted another key: %v", err)
	}
	if old.KeyID != aws.KeyARN {
		t.Fatalf("sealed under %s", old.KeyID)
	}
	_, bare, _ := strings.Cut(aws.KeyARN, ":key/")
	withPrev := newAWSWith(t, aws, newARN, []string{bare}, nil)
	if _, err := Open(ctx, withPrev, &old, testBinding); err != nil {
		t.Errorf("a bare key id in previous_key_ids does not cover its ARN: %v", err)
	}
}

// P16 review A23: when the alias probe fails (the KMS throttled or down,
// as after a restart), Unwrap reports the KMS's failure, never an unknown
// key; concurrent first unwraps share one probe.
func TestAWSAliasProbeFailureIsNotUnknownKey(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	ctx := context.Background()
	s, err := Seal(ctx, newAWSWith(t, aws, aws.Alias, nil, nil), []byte("sk-tenant-key"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	restarted := newAWSWith(t, aws, aws.Alias, nil, nil)
	aws.SetStatus(http.StatusServiceUnavailable)
	if _, err := Open(ctx, restarted, &s, testBinding); err == nil || errors.Is(err, ErrUnknownKey) {
		t.Fatalf("a KMS outage during the alias probe: %v, want a KMS failure", err)
	}
	aws.SetStatus(0)

	again := newAWSWith(t, aws, aws.Alias, nil, nil)
	aws.SetDelay(50 * time.Millisecond)
	before := aws.Calls("encrypt")
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := Open(ctx, again, &s, testBinding); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := aws.Calls("encrypt") - before; n != 1 {
		t.Errorf("%d alias probes for 16 concurrent first unwraps, want 1", n)
	}
}

// denyDecrypt answers every Decrypt with AccessDeniedException (the key
// policy does not grant the role kms:Decrypt on that key) and counts STS
// calls.
type denyDecrypt struct{ sts atomic.Int64 }

func (d *denyDecrypt) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/sts" || r.URL.Path == "/sts/" {
		d.sts.Add(1)
	}
	if r.Header.Get("X-Amz-Target") == "TrentService.Decrypt" {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}},
			Body: io.NopCloser(bytes.NewReader([]byte(`{"__type":"AccessDeniedException","message":"not authorized"}`)))}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// P16 review A24, A32: a permission error (AccessDeniedException) is
// usually the key policy's, not the session's: under load it costs at
// most one AssumeRoleWithWebIdentity a minute, not one per refused call.
func TestAWSAccessDeniedReassumesAtMostOncePerMinute(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	webFile := t.TempDir() + "/web"
	if err := os.WriteFile(webFile, []byte(webIdentity), 0o600); err != nil {
		t.Fatal(err)
	}
	role := "arn:aws:iam::111122223333:role/switchyard"
	aws.SetWebIdentity(role, webIdentity)
	tr := &denyDecrypt{}
	clk := &clock{t: time.Now()}
	k, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.KeyARN, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}},
		Options{Client: &http.Client{Transport: tr}, Now: clk.now,
			Getenv: env(map[string]string{"AWS_ROLE_ARN": role, "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Seal(ctx, k, []byte("sk-tenant-key"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	deny := func() int64 {
		t.Helper()
		before := tr.sts.Load()
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if _, err := Open(ctx, k, &s, testBinding); err == nil {
					t.Error("a denied Decrypt succeeded")
				}
			})
		}
		wg.Wait()
		return tr.sts.Load() - before
	}
	if n := deny(); n != 1 {
		t.Errorf("%d STS calls for 32 concurrent unwraps refused by the key policy, want 1", n)
	}
	clk.add(30 * time.Second)
	if n := deny(); n != 0 {
		t.Errorf("%d STS calls within the minute, want 0", n)
	}
	clk.add(31 * time.Second)
	if n := deny(); n != 1 {
		t.Errorf("%d STS calls after a minute, want 1", n)
	}
}

// revokedSession answers AccessDeniedException to KMS calls signed with a
// revoked session's access key, as IAM's "Revoke active sessions" (an
// explicit deny on aws:TokenIssueTime) does; new sessions work.
type revokedSession struct {
	mu   sync.Mutex
	dead string
	last atomic.Value
	on   atomic.Bool
}

func (rs *revokedSession) RoundTrip(r *http.Request) (*http.Response, error) {
	if i := strings.Index(r.Header.Get("Authorization"), "Credential="); i >= 0 {
		id, _, _ := strings.Cut(r.Header.Get("Authorization")[i+len("Credential="):], "/")
		rs.last.Store(id)
		rs.mu.Lock()
		dead := rs.dead
		rs.mu.Unlock()
		if rs.on.Load() && id == dead {
			return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}},
				Body: io.NopCloser(bytes.NewReader([]byte(`{"__type":"AccessDeniedException","message":"explicit deny"}`)))}, nil
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// P16 review A32: after IAM revoked the role's active sessions (calls
// signed with the old session get AccessDeniedException), the backend
// assumes the role again and the call succeeds; static credentials are
// never re-read for it.
func TestAWSRecoversFromRevokedSession(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	webFile := t.TempDir() + "/web"
	if err := os.WriteFile(webFile, []byte(webIdentity), 0o600); err != nil {
		t.Fatal(err)
	}
	role := "arn:aws:iam::111122223333:role/switchyard"
	aws.SetWebIdentity(role, webIdentity)
	tr := &revokedSession{}
	k, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.KeyARN, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}},
		Options{Client: &http.Client{Transport: tr}, Getenv: env(map[string]string{"AWS_ROLE_ARN": role, "AWS_WEB_IDENTITY_TOKEN_FILE": webFile})})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Seal(ctx, k, []byte("sk-tenant-key"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.dead, _ = tr.last.Load().(string)
	tr.mu.Unlock()
	tr.on.Store(true)
	if _, err := Open(ctx, k, &s, testBinding); err != nil {
		t.Fatalf("after the role's sessions were revoked: %v", err)
	}

	// Static credentials: the denial is returned, nothing is retried.
	static := &revokedSession{}
	ks, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
		KeyID: aws.KeyARN, Region: "eu-west-1", Endpoint: aws.URL, STSEndpoint: aws.STSURL}},
		Options{Client: &http.Client{Transport: static}, Getenv: env(map[string]string{"AWS_ACCESS_KEY_ID": awsKeyID, "AWS_SECRET_ACCESS_KEY": awsSecret})})
	if err != nil {
		t.Fatal(err)
	}
	static.dead = awsKeyID
	static.on.Store(true)
	if _, err := Open(ctx, ks, &s, testBinding); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("static credentials denied: %v", err)
	}
}

// P16 review A31: an alias in previous_key_ids would match nothing, so
// the backend refuses it (config validation refuses it first).
func TestAWSPreviousKeyIDsRefuseAliases(t *testing.T) {
	for _, prev := range []string{"alias/old", "arn:aws:kms:eu-west-1:111122223333:alias/old"} {
		_, err := New(config.KMS{Backend: config.KMSAWS, Timeout: config.Duration(time.Second), AWS: config.AWSKMS{
			KeyID: "arn:aws:kms:eu-west-1:111122223333:key/0000aaaa-new", PreviousKeyIDs: []string{prev}, Region: "eu-west-1"}},
			Options{Getenv: env(nil)})
		if err == nil || !strings.Contains(err.Error(), "not aliases") {
			t.Errorf("previous_key_ids [%s]: %v", prev, err)
		}
	}
}

// denyGCP answers every :decrypt with 403 PERMISSION_DENIED.
type denyGCP struct{}

func (denyGCP) RoundTrip(r *http.Request) (*http.Response, error) {
	if bytes.HasSuffix([]byte(r.URL.Path), []byte(":decrypt")) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewReader([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`)))}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// P16 review A24: for Cloud KMS, a 403 PERMISSION_DENIED is IAM's: the
// token is kept.
func TestGCPPermissionDeniedKeepsToken(t *testing.T) {
	gcp := fakekms.NewGCP(gcpKey)
	defer gcp.Close()
	k, err := New(config.KMS{Backend: config.KMSGCP, Timeout: config.Duration(time.Second), GCP: config.GCPKMS{
		Key: gcpKey, Endpoint: gcp.URL, MetadataEndpoint: gcp.URL}}, Options{Client: &http.Client{Transport: denyGCP{}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := Seal(ctx, k, []byte("sk-tenant-secret"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := Open(ctx, k, &s, testBinding); err == nil {
			t.Fatal("a denied decrypt succeeded")
		}
	}
	if n := gcp.Calls("token"); n != 1 {
		t.Errorf("%d token fetches, want 1", n)
	}
}
