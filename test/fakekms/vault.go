package fakekms

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
)

// Vault is a fake HashiCorp Vault with a Transit engine: POST
// /v1/<mount>/encrypt/<key> and /v1/<mount>/decrypt/<key>, which require
// the token in X-Vault-Token (403 "permission denied" otherwise, as Vault
// answers). Ciphertexts are "vault:v<N>:<base64>". Every Transit key
// shares the fake's key versions.
type Vault struct {
	*base
	srv       *httptest.Server
	tokMu     sync.Mutex
	token     string
	namespace string
	mount     string
	// URL is the fake's address.
	URL string
}

// NewVault starts a fake Vault that accepts token on the Transit engine
// mounted at mount.
func NewVault(token, mount string) *Vault {
	v := &Vault{base: newBase(), token: token, mount: mount}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	v.URL = v.srv.URL
	return v
}

// Close stops the fake.
func (v *Vault) Close() { v.srv.Close() }

// SetToken changes the token the fake accepts.
func (v *Vault) SetToken(token string) {
	v.tokMu.Lock()
	v.token = token
	v.tokMu.Unlock()
}

// SetNamespace puts the Transit mount in an Enterprise namespace: requests
// must name it in X-Vault-Namespace. With none (the default), a request
// naming any namespace is refused.
func (v *Vault) SetNamespace(ns string) {
	v.tokMu.Lock()
	v.namespace = ns
	v.tokMu.Unlock()
}

func (v *Vault) currentNamespace() string {
	v.tokMu.Lock()
	defer v.tokMu.Unlock()
	return v.namespace
}

func (v *Vault) currentToken() string {
	v.tokMu.Lock()
	defer v.tokMu.Unlock()
	return v.token
}

func (v *Vault) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/v1/" + v.mount + "/"
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	op, key, _ := strings.Cut(rest, "/")
	if !ok || r.Method != http.MethodPost || key == "" || (op != "encrypt" && op != "decrypt") {
		vaultError(w, http.StatusNotFound, "no handler for route")
		return
	}
	if r.Header.Get("X-Vault-Namespace") != v.currentNamespace() {
		v.count("denied")
		vaultError(w, http.StatusForbidden, "permission denied")
		return
	}
	if r.Header.Get("X-Vault-Token") != v.currentToken() {
		v.count("denied")
		vaultError(w, http.StatusForbidden, "permission denied")
		return
	}
	if v.injected(w, r, op) {
		return
	}
	var in struct {
		Plaintext  string `json:"plaintext"`
		Ciphertext string `json:"ciphertext"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		vaultError(w, http.StatusBadRequest, "invalid request")
		return
	}
	aad := []byte("transit:" + key)
	if op == "encrypt" {
		pt, err := base64.StdEncoding.DecodeString(in.Plaintext)
		if err != nil {
			vaultError(w, http.StatusBadRequest, "plaintext must be base64")
			return
		}
		ver, ct := v.seal(pt, aad)
		writeVault(w, map[string]any{"ciphertext": "vault:v" + strconv.Itoa(ver) + ":" + base64.StdEncoding.EncodeToString(ct), "key_version": ver})
		return
	}
	rest, ok = strings.CutPrefix(in.Ciphertext, "vault:v")
	n, b64, ok2 := strings.Cut(rest, ":")
	ver, err := strconv.Atoi(n)
	ct, err2 := base64.StdEncoding.DecodeString(b64)
	if !ok || !ok2 || err != nil || err2 != nil {
		vaultError(w, http.StatusBadRequest, "invalid ciphertext")
		return
	}
	pt, err := v.open(ver, ct, aad)
	if err != nil {
		vaultError(w, http.StatusBadRequest, "cipher: message authentication failed")
		return
	}
	writeVault(w, map[string]any{"plaintext": base64.StdEncoding.EncodeToString(pt)})
}

func writeVault(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func vaultError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{msg}})
}
