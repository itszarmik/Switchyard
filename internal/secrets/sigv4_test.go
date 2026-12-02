package secrets

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The known answers below are AWS's published Signature Version 4
// examples (the IAM ListUsers walk-through of the SigV4 documentation and
// the get-vanilla case of its test suite), with the example credentials
// AKIDEXAMPLE / wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY.
const (
	exampleAccessKey = "AKIDEXAMPLE"
	exampleSecretKey = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY" //nolint:gosec // G101: AWS's published example key
)

func TestSigV4KnownAnswers(t *testing.T) {
	at := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	tests := []struct {
		name, method, url, region, service string
		header                             map[string]string
		wantCanonicalHash, wantSignature   string
		wantSigned                         string
	}{
		{
			name: "iam list users", method: http.MethodGet, url: "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08",
			region: "us-east-1", service: "iam",
			header:            map[string]string{"Content-Type": "application/x-www-form-urlencoded; charset=utf-8"},
			wantCanonicalHash: "f536975d06c0309214f805bb90ccff089219ecd68b2577efef23edd43b7e1a59",
			wantSigned:        "content-type;host;x-amz-date",
			wantSignature:     "5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7",
		},
		{
			name: "get-vanilla", method: http.MethodGet, url: "https://example.amazonaws.com/",
			region: "us-east-1", service: "service",
			wantSigned:    "host;x-amz-date",
			wantSignature: "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(tt.method, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tt.header {
				req.Header.Set(k, v)
			}
			signV4(req, nil, awsCredentials{AccessKeyID: exampleAccessKey, SecretAccessKey: exampleSecretKey}, tt.region, tt.service, at)
			if tt.wantCanonicalHash != "" {
				req.Header.Del("Authorization")
				canonical, _ := canonicalRequest(req, nil)
				sum := sha256.Sum256([]byte(canonical))
				if got := hex.EncodeToString(sum[:]); got != tt.wantCanonicalHash {
					t.Errorf("canonical request hash %s, want %s; canonical request:\n%s", got, tt.wantCanonicalHash, canonical)
				}
				signV4(req, nil, awsCredentials{AccessKeyID: exampleAccessKey, SecretAccessKey: exampleSecretKey}, tt.region, tt.service, at)
			}
			want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/" + tt.region + "/" + tt.service + "/aws4_request, SignedHeaders=" +
				tt.wantSigned + ", Signature=" + tt.wantSignature
			if got := req.Header.Get("Authorization"); got != want {
				t.Errorf("Authorization\n got %s\nwant %s", got, want)
			}
		})
	}
}

// The signing key of AWS's "derive a signing key" example.
func TestSigV4SigningKey(t *testing.T) {
	got := hex.EncodeToString(signingKey(exampleSecretKey, "20150830", "us-east-1", "iam"))
	const want = "c4afb1cc5771d871763a393e44b703571b55cc28424d1a5e86da6ed3c154a4b9"
	if got != want {
		t.Errorf("signing key %s, want %s", got, want)
	}
}

func TestSigV4SessionTokenIsSigned(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://kms.eu-west-1.amazonaws.com/", nil)
	req.Header.Set("X-Amz-Target", "TrentService.Encrypt")
	signV4(req, []byte("{}"), awsCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret", SessionToken: "tok"}, "eu-west-1", "kms", time.Unix(0, 0))
	if req.Header.Get("X-Amz-Security-Token") != "tok" {
		t.Error("no X-Amz-Security-Token")
	}
	if a := req.Header.Get("Authorization"); !strings.Contains(a, "SignedHeaders=host;x-amz-date;x-amz-security-token;x-amz-target,") {
		t.Errorf("Authorization %q does not sign the token and target", a)
	}
}

func TestCanonicalQueryEscaping(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://h/?b=a%20b&a=~x&a=%2F", nil)
	if got, want := canonicalQuery(req.URL.Query()), "a=%2F&a=~x&b=a%20b"; got != want {
		t.Errorf("canonical query %q, want %q", got, want)
	}
}
