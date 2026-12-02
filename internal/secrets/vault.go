package secrets

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"switchyard/internal/config"
)

// tokenFileRefresh is how often a Vault token file is read again; a
// refused token reads it again at once.
const tokenFileRefresh = 30 * time.Second

// vaultKMS is the HashiCorp Vault Transit backend: POST
// /v1/<mount>/encrypt/<key> and /decrypt/<key>, with the token in
// X-Vault-Token. A key id is the Transit key's name and the version of
// the ciphertext ("name:v3"); Vault decrypts any version it still keeps,
// and a rotation of the Transit key is picked up by a rewrap, which wraps
// under its latest version.
type vaultKMS struct {
	h         *httpCaller
	base      string // address + "/v1/" + mount + "/"
	key       string
	namespace string
	token     config.Secret
	tokenFile string
	readFile  func(string) ([]byte, error)
	now       func() time.Time

	secrets  *secretSeen
	mu       sync.Mutex
	fileTok  string
	fileRead time.Time
}

func newVault(cfg config.VaultKMS, h *httpCaller, o Options) *vaultKMS {
	return &vaultKMS{
		h: h, base: strings.TrimRight(cfg.Address, "/") + "/v1/" + strings.Trim(cfg.Mount, "/") + "/", key: cfg.Key,
		namespace: cfg.Namespace, token: cfg.Token, tokenFile: cfg.TokenFile, readFile: o.ReadFile, now: o.Now,
		secrets: &secretSeen{on: o.OnSecret},
	}
}

// Name implements KMS.
func (v *vaultKMS) Name() string { return config.KMSVault }

// ActiveKeyID implements KMS: the Transit key's name, whose latest version
// Vault uses.
func (v *vaultKMS) ActiveKeyID() string { return v.key }

// currentToken returns the token: the configured one, or token_file's,
// read again every 30s, or at once with reread (after a refusal).
func (v *vaultKMS) currentToken(reread bool) (string, error) {
	if v.tokenFile == "" {
		return v.token.Value(), nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !reread && v.fileTok != "" && v.now().Sub(v.fileRead) < tokenFileRefresh {
		return v.fileTok, nil
	}
	data, err := v.readFile(v.tokenFile)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		clear(data)
		if v.fileTok != "" {
			return v.fileTok, nil // keep the last good token
		}
		return "", v.h.failed(OpToken, "could not read token_file")
	}
	v.fileTok, v.fileRead = strings.TrimSpace(string(data)), v.now()
	clear(data)
	v.secrets.tell(v.fileTok)
	return v.fileTok, nil
}

// post sends body (JSON) to path (under the mount) and hands the "data"
// of the answer to decode. A 403 with a token file reads the file again
// and retries once.
func (v *vaultKMS) post(ctx context.Context, op, path string, body []byte, decode func(data []byte) bool) error {
	for attempt := 0; ; attempt++ {
		tok, err := v.currentToken(attempt > 0)
		if err != nil {
			return err
		}
		h := http.Header{"Content-Type": {"application/json"}, "X-Vault-Token": {tok}}
		if v.namespace != "" {
			h.Set("X-Vault-Namespace", v.namespace)
		}
		err = v.h.do(ctx, call{op: op, method: http.MethodPost, url: v.base + path, body: body, header: h}, nil, func(b []byte) bool {
			var env struct {
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal(b, &env) != nil {
				return false
			}
			defer clear(env.Data)
			return decode(env.Data)
		})
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusForbidden && v.tokenFile != "" && attempt == 0 {
			continue
		}
		return err
	}
}

// Wrap implements KMS. Transit's ciphertext ("vault:v<N>:…") is the
// wrapped key. The Binding is not sent: the envelope's own AAD binds the
// credential. The data key's base64 form lives only in byte slices that
// are cleared.
func (v *vaultKMS) Wrap(ctx context.Context, dek []byte, _ Binding) ([]byte, string, error) {
	body := make([]byte, 0, len(`{"plaintext":""}`)+base64.StdEncoding.EncodedLen(len(dek)))
	body = append(body, `{"plaintext":"`...)
	body = base64.StdEncoding.AppendEncode(body, dek)
	body = append(body, `"}`...)
	defer clear(body)
	var ct string
	err := v.post(ctx, OpWrap, "encrypt/"+url.PathEscape(v.key), body, func(data []byte) bool {
		var out struct {
			Ciphertext string `json:"ciphertext"`
		}
		ok := json.Unmarshal(data, &out) == nil
		ct = out.Ciphertext
		return ok
	})
	if err != nil {
		return nil, "", err
	}
	ver, ok := vaultVersion(ct)
	if !ok {
		return nil, "", v.h.failed(OpWrap, "the answer has no Transit ciphertext")
	}
	return []byte(ct), v.key + ":v" + strconv.Itoa(ver), nil
}

// Unwrap implements KMS, with the Transit key that keyID names (so a
// credential wrapped under a key the configuration no longer names stays
// readable while Vault keeps that key). The answer's base64 plaintext is
// decoded from the raw bytes, which are cleared.
func (v *vaultKMS) Unwrap(ctx context.Context, wrapped []byte, keyID string, _ Binding) ([]byte, error) {
	name, _, ok := strings.Cut(keyID, ":v")
	if !ok || name == "" {
		return nil, v.h.failed(OpUnwrap, "the key id is not a Vault Transit key id")
	}
	if _, ok := vaultVersion(string(wrapped)); !ok {
		return nil, ErrOpen
	}
	body, err := json.Marshal(map[string]string{"ciphertext": string(wrapped)})
	if err != nil {
		return nil, v.h.failed(OpUnwrap, "could not encode the request")
	}
	var dek []byte
	err = v.post(ctx, OpUnwrap, "decrypt/"+url.PathEscape(name), body, func(data []byte) bool {
		var out struct {
			Plaintext json.RawMessage `json:"plaintext"`
		}
		if json.Unmarshal(data, &out) != nil || len(out.Plaintext) < 2 || out.Plaintext[0] != '"' {
			return false
		}
		defer clear(out.Plaintext)
		b64 := out.Plaintext[1 : len(out.Plaintext)-1]
		d := make([]byte, base64.StdEncoding.DecodedLen(len(b64)))
		n, err := base64.StdEncoding.Decode(d, b64)
		if err != nil {
			clear(d)
			return false
		}
		dek = d[:n]
		return true
	})
	if err != nil {
		return nil, err
	}
	return dek, nil
}

// vaultVersion returns the key version of a Transit ciphertext,
// "vault:v<N>:<base64>".
func vaultVersion(ct string) (int, bool) {
	rest, ok := strings.CutPrefix(ct, "vault:v")
	if !ok {
		return 0, false
	}
	n, _, ok := strings.Cut(rest, ":")
	ver, err := strconv.Atoi(n)
	if !ok || err != nil || ver < 1 {
		return 0, false
	}
	return ver, true
}
