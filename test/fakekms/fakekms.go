// Package fakekms is a set of fake key management services for tests:
// HashiCorp Vault's Transit engine, AWS KMS (with STS web identity) and
// Google Cloud KMS (with the metadata server and the OAuth token
// endpoint). Each checks authentication the way the real service does:
// Vault the X-Vault-Token header; AWS a Signature Version 4 signature,
// recomputed here independently of the gateway's signer; Cloud KMS a
// bearer token that its metadata server or token endpoint issued, the
// latter only for a JWT signed with the service account's key. Each
// really encrypts, with AES-256-GCM under a key version of its own, so a
// tampered ciphertext, a wrong encryption context or the wrong additional
// authenticated data fails as it would on the real service.
package fakekms

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"time"
)

// base is what the fakes share: their key versions, failure injection
// and call counts.
type base struct {
	mu       sync.Mutex
	versions [][]byte // key material by version - 1
	calls    map[string]int
	status   int           // when not 0, every call answers it
	delay    time.Duration // added before every answer
}

func newBase() *base {
	b := &base{calls: map[string]int{}}
	b.rotate()
	return b
}

// rotate adds a key version; new encryptions use it.
func (b *base) rotate() int {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.versions = append(b.versions, k)
	return len(b.versions)
}

// count records a call of op and returns the injected status and delay.
func (b *base) count(op string) (int, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls[op]++
	return b.status, b.delay
}

// Calls returns the number of calls of op ("encrypt", "decrypt", "token").
func (b *base) Calls(op string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[op]
}

// SetStatus makes every later call answer status (0 turns it off), as an
// outage would.
func (b *base) SetStatus(status int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status = status
}

// SetDelay delays every later answer by d.
func (b *base) SetDelay(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delay = d
}

// Rotate adds a key version, which encrypts from now on; the earlier
// ones still decrypt. It returns the new version.
func (b *base) Rotate() int { return b.rotate() }

// seal encrypts pt under the latest version with aad: version, nonce and
// ciphertext.
func (b *base) seal(pt, aad []byte) (int, []byte) {
	b.mu.Lock()
	v := len(b.versions)
	key := b.versions[v-1]
	b.mu.Unlock()
	gcm := mustGCM(key)
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	return v, gcm.Seal(nonce, nonce, pt, aad)
}

// open decrypts what seal returned for version v.
func (b *base) open(v int, ct, aad []byte) ([]byte, error) {
	b.mu.Lock()
	if v < 1 || v > len(b.versions) {
		b.mu.Unlock()
		return nil, errors.New("no such key version")
	}
	key := b.versions[v-1]
	b.mu.Unlock()
	if len(ct) < 12+16 {
		return nil, errors.New("short ciphertext")
	}
	return mustGCM(key).Open(nil, ct[:12], ct[12:], aad)
}

func mustGCM(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return gcm
}

// injected answers a call with its injected status, after its delay, and
// reports whether it did.
func (b *base) injected(w http.ResponseWriter, r *http.Request, op string) bool {
	status, delay := b.count(op)
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return true
		}
	}
	if status != 0 {
		http.Error(w, `{"errors":["injected failure"]}`, status)
		return true
	}
	return false
}
