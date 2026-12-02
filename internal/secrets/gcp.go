package secrets

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"switchyard/internal/config"
)

// The Cloud KMS and Google OAuth settings.
const (
	gcpScope        = "https://www.googleapis.com/auth/cloudkms"
	gcpJWTGrant     = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	gcpMetadataPath = "/computeMetadata/v1/instance/service-accounts/default/token"
	gcpJWTLifetime  = time.Hour
)

// gcpKMS is the Google Cloud KMS backend: the :encrypt and :decrypt
// methods of the REST API with a bearer token, which comes from the
// service-account key file credentials_file (a JWT bearer grant signed
// with RS256), or from the GCE or GKE metadata server. The token is
// cached until shortly before it expires (refetched at most every
// tokenRetry within that margin, the cached one serving meanwhile), and
// dropped at once when Cloud KMS refuses it as a token (401
// UNAUTHENTICATED); a 403 PERMISSION_DENIED is the IAM policy's, which a
// new token would not change (P16 review A24). The Binding is
// the additional authenticated data. A key id is the crypto key version
// KMS reports; Unwrap uses only versions of the configured key or of
// previous_key_ids.
type gcpKMS struct {
	h        *httpCaller
	key      string
	endpoint string
	metadata string
	previous map[string]bool
	sa       *serviceAccount
	now      func() time.Time

	mu          sync.Mutex
	token       string
	expires     time.Time
	refreshAt   time.Time
	lastFetch   time.Time
	failedUntil time.Time
	failure     error
}

// tokenRetry is how often a token within its renewal margin is refetched
// while it still works.
const tokenRetry = 30 * time.Second

// serviceAccount is what a service-account key file holds that the JWT
// grant needs.
type serviceAccount struct {
	email, keyID, tokenURI string
	key                    *rsa.PrivateKey
}

func newGCP(cfg config.GCPKMS, h *httpCaller, o Options) (*gcpKMS, error) {
	g := &gcpKMS{
		h: h, key: cfg.Key, endpoint: strings.TrimRight(cfg.Endpoint, "/"),
		metadata: strings.TrimRight(cfg.MetadataEndpoint, "/"), now: o.Now, previous: map[string]bool{},
	}
	for _, k := range cfg.PreviousKeyIDs {
		g.previous[k] = true
	}
	if cfg.CredentialsFile != "" {
		data, err := o.ReadFile(cfg.CredentialsFile)
		if err != nil {
			return nil, errors.New("secrets: gcp: cannot read credentials_file")
		}
		defer clear(data)
		if g.sa, err = parseServiceAccount(data, cfg.InsecureHTTP); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// parseServiceAccount parses a service-account JSON key file. Errors never
// include its contents.
func parseServiceAccount(data []byte, insecureHTTP bool) (*serviceAccount, error) {
	var f struct {
		Type         string `json:"type"`
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Type != "service_account" || f.ClientEmail == "" {
		return nil, errors.New("secrets: gcp: credentials_file is not a service-account key file")
	}
	u, err := url.Parse(f.TokenURI)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("secrets: gcp: credentials_file has no valid token_uri")
	}
	if u.Scheme == "http" && !insecureHTTP && !config.LoopbackHost(u.Hostname()) {
		return nil, errors.New("secrets: gcp: credentials_file's token_uri is plain http to a remote host; set gcp.insecure_http to allow it")
	}
	block, _ := pem.Decode([]byte(f.PrivateKey))
	if block == nil {
		return nil, errors.New("secrets: gcp: credentials_file has no PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return nil, errors.New("secrets: gcp: credentials_file's private key does not parse")
		}
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("secrets: gcp: credentials_file's private key is not RSA")
	}
	return &serviceAccount{email: f.ClientEmail, keyID: f.PrivateKeyID, tokenURI: f.TokenURI, key: key}, nil
}

// Name implements KMS.
func (g *gcpKMS) Name() string { return config.KMSGCP }

// ActiveKeyID implements KMS: the crypto key, whose primary version Cloud
// KMS uses.
func (g *gcpKMS) ActiveKeyID() string { return g.key }

// accessToken returns the cached token, or a new one. refused, when set,
// is a token Cloud KMS just refused: it is not returned again.
func (g *gcpKMS) accessToken(ctx context.Context, refused string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	valid := g.token != "" && g.token != refused && now.Before(g.expires)
	if valid && (now.Before(g.refreshAt) || now.Before(g.lastFetch.Add(tokenRetry))) {
		return g.token, nil
	}
	if !valid && refused == "" && now.Before(g.failedUntil) {
		return "", g.failure
	}
	g.lastFetch = now
	tok, ttl, err := g.fetchToken(ctx)
	if err != nil {
		if valid {
			return g.token, nil // still works: renew later
		}
		// A failure is remembered briefly, so a burst does not hammer the
		// token endpoint; not one caused by the caller's own context.
		if !callerGone(ctx, err) {
			g.failedUntil, g.failure = now.Add(time.Second), err
		}
		if g.token == refused {
			g.token = ""
		}
		return "", err
	}
	// Renew at the margin, or halfway through a short-lived token.
	g.token, g.expires, g.refreshAt = tok, now.Add(ttl), now.Add(ttl-min(credentialMargin, ttl/2))
	return tok, nil
}

// fetchToken gets a token from the key file's token endpoint or the
// metadata server.
func (g *gcpKMS) fetchToken(ctx context.Context) (string, time.Duration, error) {
	var c call
	if g.sa != nil {
		assertion, err := g.sa.jwt(g.now())
		if err != nil {
			return "", 0, g.h.failed(OpToken, "could not sign the token request")
		}
		body := []byte(url.Values{"grant_type": {gcpJWTGrant}, "assertion": {assertion}}.Encode())
		c = call{op: OpToken, method: http.MethodPost, url: g.sa.tokenURI, body: body,
			header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}}
	} else {
		c = call{op: OpToken, method: http.MethodGet, url: g.metadata + gcpMetadataPath,
			header: http.Header{"Metadata-Flavor": {"Google"}}}
	}
	var tok string
	var ttl time.Duration
	err := g.h.do(ctx, c, nil, func(data []byte) bool {
		var out struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
		}
		if json.Unmarshal(data, &out) != nil || out.AccessToken == "" || out.ExpiresIn <= 0 {
			return false
		}
		tok, ttl = out.AccessToken, time.Duration(out.ExpiresIn)*time.Second
		return true
	})
	return tok, ttl, err
}

// jwt returns the signed JWT of a token request at now.
func (sa *serviceAccount) jwt(now time.Time) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if sa.keyID != "" {
		header["kid"] = sa.keyID
	}
	claims := map[string]any{"iss": sa.email, "scope": gcpScope, "aud": sa.tokenURI, "iat": now.Unix(), "exp": now.Add(gcpJWTLifetime).Unix()}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, sa.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// post calls method (encrypt or decrypt) on the crypto key key and hands
// the answer to decode. When Cloud KMS refuses the token (401, or an
// UNAUTHENTICATED status), it is dropped and the call retried once with a
// new one.
func (g *gcpKMS) post(ctx context.Context, op, key, method string, body any, decode func([]byte) bool) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return g.h.failed(op, "could not encode the request")
	}
	defer clear(raw)
	refused := ""
	for attempt := 0; ; attempt++ {
		tok, err := g.accessToken(ctx, refused)
		if err != nil {
			return err
		}
		err = g.h.do(ctx, call{op: op, method: http.MethodPost, url: g.endpoint + "/v1/" + key + ":" + method, body: raw,
			header: http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + tok}}}, gcpReason, decode)
		var e *Error
		if attempt == 0 && errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Reason == "UNAUTHENTICATED") {
			refused = tok
			continue
		}
		return err
	}
}

// gcpReason is the status name of a failed answer ("PERMISSION_DENIED"),
// when it is a safe identifier.
func gcpReason(_ int, body []byte) string {
	var e struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	return safeCode(e.Error.Status)
}

// Wrap implements KMS.
func (g *gcpKMS) Wrap(ctx context.Context, dek []byte, b Binding) ([]byte, string, error) {
	var out struct {
		Name       string `json:"name"`
		Ciphertext []byte `json:"ciphertext"`
	}
	in := map[string][]byte{"plaintext": dek, "additionalAuthenticatedData": b.AAD()}
	err := g.post(ctx, OpWrap, g.key, "encrypt", in, func(data []byte) bool {
		return json.Unmarshal(data, &out) == nil && len(out.Ciphertext) > 0 && out.Name != ""
	})
	if err != nil {
		return nil, "", err
	}
	return out.Ciphertext, out.Name, nil
}

// Unwrap implements KMS, on the crypto key of keyID's version, which must
// be the configured key or one of previous_key_ids (fail closed: a row
// pointing at a key of someone else's choosing is refused).
func (g *gcpKMS) Unwrap(ctx context.Context, wrapped []byte, keyID string, b Binding) ([]byte, error) {
	key, _, _ := strings.Cut(keyID, "/cryptoKeyVersions/")
	if !gcpKeyName(key) {
		return nil, g.h.failed(OpUnwrap, "the key id is not a Cloud KMS key version")
	}
	if key != g.key && !g.previous[key] {
		return nil, &Error{Backend: config.KMSGCP, Op: OpUnwrap, Reason: "the key id is neither key nor one of previous_key_ids", err: ErrUnknownKey}
	}
	var dek []byte
	in := map[string][]byte{"ciphertext": wrapped, "additionalAuthenticatedData": b.AAD()}
	err := g.post(ctx, OpUnwrap, key, "decrypt", in, func(data []byte) bool {
		var out struct {
			Plaintext []byte `json:"plaintext"`
		}
		ok := json.Unmarshal(data, &out) == nil && len(out.Plaintext) > 0
		dek = out.Plaintext
		return ok
	})
	if err != nil {
		clear(dek)
		return nil, err
	}
	return dek, nil
}

// gcpKeyName reports whether s is a crypto key's resource name.
func gcpKeyName(s string) bool {
	parts := strings.Split(s, "/")
	return len(parts) == 8 && parts[0] == "projects" && parts[2] == "locations" && parts[4] == "keyRings" && parts[6] == "cryptoKeys" &&
		parts[1] != "" && parts[3] != "" && parts[5] != "" && parts[7] != ""
}
