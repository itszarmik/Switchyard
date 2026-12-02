package secrets

// Regression tests from the P16 review (A11): the fakes check what the
// real services check.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"switchyard/internal/config"
	"switchyard/test/fakekms"
)

// A11: the fake AWS KMS accepts a request whose X-Amz-Target and
// Content-Type headers were added after signing (not in SignedHeaders), and
// one whose X-Amz-Security-Token is unsigned. A regression in the gateway's
// signer that stopped covering those headers would not be caught by the
// fake; AWS's own verification differs per header and service, so the fake
// should require every x-amz-* header present to be signed (the strict
// reading of the SigV4 spec).
func TestFakeAWSRequiresAmzHeadersSigned(t *testing.T) {
	aws := fakekms.NewAWS("eu-west-1", awsKeyID, awsSecret)
	defer aws.Close()
	body := []byte(`{"KeyId":"alias/switchyard","Plaintext":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","EncryptionContext":{"a":"b"}}`)
	req, _ := http.NewRequest(http.MethodPost, aws.URL+"/", bytes.NewReader(body))
	signV4(req, body, awsCredentials{AccessKeyID: awsKeyID, SecretAccessKey: awsSecret}, "eu-west-1", "kms", time.Now())
	// Added after the signature: not covered by it.
	req.Header.Set("X-Amz-Target", "TrentService.Encrypt")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("the fake accepted an Encrypt whose X-Amz-Target is not signed: %s", b)
	}
}

// A11: the fake Vault has no notion of namespaces: a gateway
// that dropped X-Vault-Namespace (Vault Enterprise / HCP Vault, where the
// Transit mount lives in a namespace) would pass every test.
func TestFakeVaultChecksNamespace(t *testing.T) {
	v := fakekms.NewVault(vaultToken, "transit")
	defer v.Close()
	req, _ := http.NewRequest(http.MethodPost, v.URL+"/v1/transit/encrypt/k", bytes.NewReader([]byte(`{"plaintext":"AAAA"}`)))
	req.Header.Set("X-Vault-Token", vaultToken)
	req.Header.Set("X-Vault-Namespace", "some-other-namespace")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("the fake Vault served a request for an arbitrary namespace")
	}
}

// The gateway sends the configured Vault namespace, which the fake
// requires once it has one.
func TestVaultSendsNamespace(t *testing.T) {
	v := fakekms.NewVault(vaultToken, "transit")
	defer v.Close()
	v.SetNamespace("team-a")
	k, err := New(config.KMS{Backend: config.KMSVault, Timeout: config.Duration(time.Second), Vault: config.VaultKMS{
		Address: v.URL, Token: config.NewSecret(vaultToken), Mount: "transit", Key: "k", Namespace: "team-a"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Seal(context.Background(), k, []byte("secret-value-0123"), testBinding); err != nil {
		t.Errorf("with the namespace: %v", err)
	}
}
