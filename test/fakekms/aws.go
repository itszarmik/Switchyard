package fakekms

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// The fake AWS account's identifiers.
const (
	awsAccount = "111122223333"
	awsKeyUUID = "1234abcd-12ab-34cd-56ef-1234567890ab"
)

// AWS is a fake AWS KMS (the TrentService.Encrypt and Decrypt actions of
// the JSON API at /) and STS (AssumeRoleWithWebIdentity at /sts). Every
// KMS call must carry a valid Signature Version 4 signature for service
// kms in the fake's region, by a known access key (with its session token
// for temporary credentials), dated within 15 minutes: the fake
// recomputes the signature from the request, as AWS does, and answers
// 400 InvalidSignatureException otherwise. The encryption context is
// authenticated: Decrypt with another one fails with
// InvalidCiphertextException.
type AWS struct {
	*base
	srv *httptest.Server
	// URL is the KMS endpoint, STSURL the STS endpoint.
	URL, STSURL string
	// Region is the fake's region; KeyARN its one key's ARN, Alias that
	// key's alias ("alias/switchyard").
	Region, KeyARN, Alias string

	mu sync.Mutex
	// secrets maps access key ids to their secret keys and session tokens;
	// expires the temporary ones to their expiry.
	secrets map[string][2]string
	expires map[string]time.Time
	// webIdentity is the token STS accepts, and role the role ARN.
	webIdentity, role string
	issued            int
}

// NewAWS starts a fake AWS KMS in region that accepts the access key id
// with secret (no session token).
func NewAWS(region, accessKeyID, secret string) *AWS {
	a := &AWS{
		base: newBase(), Region: region, Alias: "alias/switchyard",
		KeyARN:  "arn:aws:kms:" + region + ":" + awsAccount + ":key/" + awsKeyUUID,
		secrets: map[string][2]string{accessKeyID: {secret, ""}}, expires: map[string]time.Time{},
	}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	a.URL, a.STSURL = a.srv.URL, a.srv.URL+"/sts"
	return a
}

// Close stops the fake.
func (a *AWS) Close() { a.srv.Close() }

// ExpireCredentials makes every temporary credential STS issued so far
// expired: KMS answers ExpiredTokenException to them, as AWS does after a
// session revocation or an early expiry.
func (a *AWS) ExpireCredentials() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.expires {
		a.expires[id] = time.Time{}
	}
}

// SetWebIdentity makes STS issue temporary credentials for role to a
// caller with token.
func (a *AWS) SetWebIdentity(role, token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.role, a.webIdentity = role, token
}

func (a *AWS) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/sts" || r.URL.Path == "/sts/" {
		a.serveSTS(w, r)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if r.Method != http.MethodPost || r.URL.Path != "/" {
		awsError(w, http.StatusNotFound, "UnknownOperationException")
		return
	}
	if code := a.verify(r, body); code != "" {
		a.count("denied")
		awsError(w, http.StatusBadRequest, code)
		return
	}
	switch r.Header.Get("X-Amz-Target") {
	case "TrentService.Encrypt":
		if a.injected(w, r, "encrypt") {
			return
		}
		a.encrypt(w, body)
	case "TrentService.Decrypt":
		if a.injected(w, r, "decrypt") {
			return
		}
		a.decrypt(w, body)
	default:
		awsError(w, http.StatusBadRequest, "UnknownOperationException")
	}
}

// resolveKey maps a key id, ARN, alias or alias ARN to the key's ARN.
func (a *AWS) resolveKey(id string) bool {
	return id == a.KeyARN || id == awsKeyUUID || id == a.Alias ||
		id == "arn:aws:kms:"+a.Region+":"+awsAccount+":"+a.Alias
}

// contextAAD is the encryption context, canonically: sorted key=value
// lines.
func contextAAD(ec map[string]string) []byte {
	var lines []string
	for k, v := range ec {
		lines = append(lines, k+"="+v)
	}
	slices.Sort(lines)
	return []byte(strings.Join(lines, "\n"))
}

func (a *AWS) encrypt(w http.ResponseWriter, body []byte) {
	var in struct {
		KeyID             string            `json:"KeyId"`
		Plaintext         []byte            `json:"Plaintext"`
		EncryptionContext map[string]string `json:"EncryptionContext"`
	}
	if json.Unmarshal(body, &in) != nil || len(in.Plaintext) == 0 {
		awsError(w, http.StatusBadRequest, "ValidationException")
		return
	}
	if !a.resolveKey(in.KeyID) {
		awsError(w, http.StatusBadRequest, "NotFoundException")
		return
	}
	ver, ct := a.seal(in.Plaintext, contextAAD(in.EncryptionContext))
	blob := append([]byte{'F', byte(ver)}, ct...) //nolint:gosec // G115: a fake's few key versions
	writeAWS(w, map[string]any{"CiphertextBlob": blob, "KeyId": a.KeyARN, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"})
}

func (a *AWS) decrypt(w http.ResponseWriter, body []byte) {
	var in struct {
		KeyID             string            `json:"KeyId"`
		CiphertextBlob    []byte            `json:"CiphertextBlob"`
		EncryptionContext map[string]string `json:"EncryptionContext"`
	}
	if json.Unmarshal(body, &in) != nil || len(in.CiphertextBlob) < 2 || in.CiphertextBlob[0] != 'F' {
		awsError(w, http.StatusBadRequest, "InvalidCiphertextException")
		return
	}
	if in.KeyID != "" && in.KeyID != a.KeyARN {
		awsError(w, http.StatusBadRequest, "IncorrectKeyException")
		return
	}
	pt, err := a.open(int(in.CiphertextBlob[1]), in.CiphertextBlob[2:], contextAAD(in.EncryptionContext))
	if err != nil {
		awsError(w, http.StatusBadRequest, "InvalidCiphertextException")
		return
	}
	writeAWS(w, map[string]any{"Plaintext": pt, "KeyId": a.KeyARN, "EncryptionAlgorithm": "SYMMETRIC_DEFAULT"})
}

// verify checks the request's Signature Version 4 signature and returns
// the AWS error code of a bad one, or "".
func (a *AWS) verify(r *http.Request, body []byte) string {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 ")
	if !ok {
		return "MissingAuthenticationTokenException"
	}
	fields := map[string]string{}
	for f := range strings.SplitSeq(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(f), "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[2] != a.Region || cred[3] != "kms" || cred[4] != "aws4_request" {
		return "InvalidSignatureException"
	}
	a.mu.Lock()
	sec, known := a.secrets[cred[0]]
	exp, temporary := a.expires[cred[0]]
	a.mu.Unlock()
	if !known {
		return "UnrecognizedClientException"
	}
	if sec[1] != "" && r.Header.Get("X-Amz-Security-Token") != sec[1] {
		return "UnrecognizedClientException"
	}
	if temporary && !time.Now().Before(exp) {
		return "ExpiredTokenException"
	}
	amzDate := r.Header.Get("X-Amz-Date")
	at, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil || amzDate[:8] != cred[1] || time.Since(at).Abs() > 15*time.Minute {
		return "InvalidSignatureException"
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	if !slices.Contains(signed, "host") || !slices.Contains(signed, "x-amz-date") {
		return "InvalidSignatureException"
	}
	// Every x-amz-* header present, and the content type, must be signed
	// (the strict reading of SigV4): one added after signing is refused.
	for name := range r.Header {
		ln := strings.ToLower(name)
		if (strings.HasPrefix(ln, "x-amz-") || ln == "content-type") && !slices.Contains(signed, ln) {
			return "InvalidSignatureException"
		}
	}
	var hb strings.Builder
	for _, h := range signed {
		v := r.Header.Get(h)
		if h == "host" {
			v = r.Host
		}
		hb.WriteString(h + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	sum := sha256.Sum256(body)
	canonical := r.Method + "\n" + "/" + "\n" + "" + "\n" + hb.String() + "\n" + fields["SignedHeaders"] + "\n" + hex.EncodeToString(sum[:])
	scope := strings.Join(cred[1:], "/")
	csum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(csum[:])
	k := mac([]byte("AWS4"+sec[0]), cred[1])
	k = mac(k, cred[2])
	k = mac(k, cred[3])
	k = mac(k, "aws4_request")
	want := hex.EncodeToString(mac(k, toSign))
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return "InvalidSignatureException"
	}
	return ""
}

func mac(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// serveSTS answers AssumeRoleWithWebIdentity with temporary credentials,
// which the KMS then accepts with their session token.
func (a *AWS) serveSTS(w http.ResponseWriter, r *http.Request) {
	if a.injected(w, r, "token") {
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	form, err := url.ParseQuery(string(body))
	a.mu.Lock()
	role, tok := a.role, a.webIdentity
	a.mu.Unlock()
	if err != nil || form.Get("Action") != "AssumeRoleWithWebIdentity" || form.Get("RoleArn") != role || role == "" ||
		form.Get("WebIdentityToken") != tok || form.Get("RoleSessionName") == "" {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`))
		return
	}
	a.mu.Lock()
	a.issued++
	id := "ASIAFAKE" + strings.Repeat("0", 8) + string(rune('A'+a.issued%26))
	secret, session := "tmpsecret"+id, "session"+id
	a.secrets[id] = [2]string{secret, session}
	a.expires[id] = time.Now().Add(time.Hour)
	a.mu.Unlock()
	type creds struct {
		AccessKeyID     string `xml:"AccessKeyId"`
		SecretAccessKey string `xml:"SecretAccessKey"`
		SessionToken    string `xml:"SessionToken"`
		Expiration      string `xml:"Expiration"`
	}
	var out struct {
		XMLName xml.Name `xml:"AssumeRoleWithWebIdentityResponse"`
		Result  struct {
			Credentials creds `xml:"Credentials"`
		} `xml:"AssumeRoleWithWebIdentityResult"`
	}
	out.Result.Credentials = creds{id, secret, session, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	var buf bytes.Buffer
	_ = xml.NewEncoder(&buf).Encode(out)
	w.Header().Set("Content-Type", "text/xml")
	_, _ = w.Write(buf.Bytes())
}

func writeAWS(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(v)
}

func awsError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": "fake " + code})
}
