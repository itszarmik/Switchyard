package fakekms

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GCP is a fake Google Cloud KMS (POST /v1/<key>:encrypt and :decrypt),
// with a fake metadata server
// (/computeMetadata/v1/instance/service-accounts/default/token, which
// requires Metadata-Flavor: Google) and a fake OAuth token endpoint
// (/token, the JWT bearer grant of a service account: an RS256 JWT,
// verified with the account's public key). KMS calls need a bearer token
// one of them issued (401 UNAUTHENTICATED otherwise). The additional
// authenticated data is authenticated: decrypting with other data fails.
type GCP struct {
	*base
	srv *httptest.Server
	// URL is the KMS endpoint, which also serves the metadata server and
	// the token endpoint.
	URL string
	// Key is the fake's crypto key.
	Key string

	mu     sync.Mutex
	tokens map[string]time.Time
	sa     *rsa.PrivateKey
	email  string
	seq    int
}

// NewGCP starts a fake Cloud KMS with the crypto key key.
func NewGCP(key string) *GCP {
	g := &GCP{base: newBase(), Key: key, tokens: map[string]time.Time{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	g.URL = g.srv.URL
	return g
}

// Close stops the fake.
func (g *GCP) Close() { g.srv.Close() }

// ServiceAccountKey makes a service account whose JWTs the token endpoint
// accepts, and returns its JSON key file.
func (g *GCP) ServiceAccountKey() []byte {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	g.mu.Lock()
	g.sa, g.email = k, "switchyard@fake-project.iam.gserviceaccount.com"
	g.mu.Unlock()
	f, _ := json.Marshal(map[string]string{
		"type": "service_account", "client_email": g.email, "private_key_id": "fake-key-1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":   g.URL + "/token",
	})
	return f
}

// RevokeTokens forgets every token issued, as their expiry would.
func (g *GCP) RevokeTokens() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tokens = map[string]time.Time{}
}

// issue returns a new access token.
func (g *GCP) issue(w http.ResponseWriter) {
	g.mu.Lock()
	g.seq++
	tok := "ya29.fake-" + strconv.Itoa(g.seq)
	g.tokens[tok] = time.Now().Add(time.Hour)
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": 3599, "token_type": "Bearer"})
}

func (g *GCP) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/computeMetadata/v1/instance/service-accounts/default/token":
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "Missing Metadata-Flavor:Google header.", http.StatusForbidden)
			return
		}
		if g.injected(w, r, "token") {
			return
		}
		g.issue(w)
		return
	case "/token":
		if g.injected(w, r, "token") {
			return
		}
		if !g.validGrant(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		g.issue(w)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	key, method, ok2 := strings.Cut(path, ":")
	if !ok || !ok2 || r.Method != http.MethodPost {
		gcpError(w, http.StatusNotFound, "NOT_FOUND")
		return
	}
	if !g.authorized(r) {
		g.count("denied")
		gcpError(w, http.StatusUnauthorized, "UNAUTHENTICATED")
		return
	}
	if key != g.Key {
		gcpError(w, http.StatusNotFound, "NOT_FOUND")
		return
	}
	if g.injected(w, r, method) {
		return
	}
	var in struct {
		Plaintext  []byte `json:"plaintext"`
		Ciphertext []byte `json:"ciphertext"`
		AAD        []byte `json:"additionalAuthenticatedData"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in) != nil {
		gcpError(w, http.StatusBadRequest, "INVALID_ARGUMENT")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "encrypt":
		ver, ct := g.seal(in.Plaintext, in.AAD)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": key + "/cryptoKeyVersions/" + strconv.Itoa(ver), "ciphertext": append([]byte{byte(ver)}, ct...), //nolint:gosec // G115: a fake's few key versions
		})
	case "decrypt":
		if len(in.Ciphertext) < 1 {
			gcpError(w, http.StatusBadRequest, "INVALID_ARGUMENT")
			return
		}
		pt, err := g.open(int(in.Ciphertext[0]), in.Ciphertext[1:], in.AAD)
		if err != nil {
			gcpError(w, http.StatusBadRequest, "INVALID_ARGUMENT")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"plaintext": pt})
	default:
		gcpError(w, http.StatusNotFound, "NOT_FOUND")
	}
}

// authorized reports whether the request carries a token the fake issued.
func (g *GCP) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	g.mu.Lock()
	defer g.mu.Unlock()
	exp, known := g.tokens[tok]
	return ok && known && time.Now().Before(exp)
}

// validGrant checks a JWT bearer grant: RS256 with the service account's
// key, for the cloudkms scope, addressed to the token endpoint, unexpired.
func (g *GCP) validGrant(r *http.Request) bool {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	form, err := url.ParseQuery(string(body))
	if err != nil || form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		return false
	}
	parts := strings.Split(form.Get("assertion"), ".")
	if len(parts) != 3 {
		return false
	}
	g.mu.Lock()
	sa, email := g.sa, g.email
	g.mu.Unlock()
	if sa == nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&sa.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Iss, Scope, Aud string
		Exp             int64
	}
	h, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	c, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	if err1 != nil || err2 != nil || json.Unmarshal(h, &header) != nil || json.Unmarshal(c, &claims) != nil {
		return false
	}
	return header.Alg == "RS256" && claims.Iss == email && strings.Contains(claims.Scope, "cloudkms") &&
		claims.Aud == g.URL+"/token" && time.Now().Unix() < claims.Exp
}

func gcpError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "status": code, "message": "fake " + code}})
}
