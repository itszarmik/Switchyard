package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
)

// FormatV1 is the only format of a Sealed: AES-256-GCM under a 32-byte
// DEK, with a 12-byte nonce and the Binding's AAD.
const FormatV1 = 1

// Sizes of the envelope.
const (
	// DEKBytes is the size of a data key.
	DEKBytes = 32
	// NonceBytes is the size of a GCM nonce.
	NonceBytes = 12
	// MaxPlaintext bounds a sealed secret: a provider API key is far
	// shorter.
	MaxPlaintext = 4096
)

// aadLabel starts every credential AAD, with the format version.
const aadLabel = "switchyard/credential/v1"

// Errors of the envelope.
var (
	// ErrOpen is a ciphertext that does not open: tampered with, moved to
	// another tenant, credential or provider, or unwrapped with the wrong
	// key. It says nothing more, on purpose.
	ErrOpen = errors.New("secrets: the credential does not decrypt (tampered with, moved, or sealed under another key)")
	// ErrFormat is a Sealed whose format or sizes are not FormatV1's.
	ErrFormat = errors.New("secrets: the sealed credential has an unknown format")
	// ErrOtherBackend is a Sealed whose DEK another KMS backend wrapped
	// than the one configured: it cannot be unwrapped here.
	ErrOtherBackend = errors.New("secrets: the credential was sealed by another KMS backend than the one configured")
	// ErrUnknownKey is a Sealed whose key id the KMS may not use: a local
	// key no longer configured, or an AWS or Cloud KMS key that is neither
	// the configured one nor one of previous_key_ids.
	ErrUnknownKey = errors.New("secrets: the credential's key id is not one the KMS may use (retired, or not configured)")
)

// Binding is what a sealed credential is bound to: its tenant, its id and
// its provider. They make the AAD of the ciphertext and, where the KMS
// supports it, of the wrapped DEK (AWS's encryption context, Cloud KMS's
// additional authenticated data).
type Binding struct {
	Tenant, Credential, Provider string
}

// AAD returns the additional authenticated data of b: a fixed label with
// the format version, then each field with its length as a 4-byte
// big-endian prefix, so that no two bindings encode alike.
func (b Binding) AAD() []byte {
	out := make([]byte, 0, len(aadLabel)+12+len(b.Tenant)+len(b.Credential)+len(b.Provider))
	out = append(out, aadLabel...)
	for _, f := range [...]string{b.Tenant, b.Credential, b.Provider} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(f))) //nolint:gosec // G115: ids are at most 63 bytes
		out = append(out, f...)
	}
	return out
}

// Context returns b as an AWS KMS encryption context.
func (b Binding) Context() map[string]string {
	return map[string]string{"switchyard:tenant": b.Tenant, "switchyard:credential": b.Credential, "switchyard:provider": b.Provider}
}

// Sealed is a credential as stored: everything but its plaintext and its
// data key.
type Sealed struct {
	// Format is FormatV1.
	Format int
	// Ciphertext is the GCM ciphertext and tag; Nonce its nonce.
	Ciphertext, Nonce []byte
	// WrappedDEK is the data key as the KMS wrapped it.
	WrappedDEK []byte
	// Backend is the KMS backend that wrapped it (KMS.Name), and KeyID
	// the key-encryption key's id as that backend reports it.
	Backend, KeyID string
}

// Seal encrypts plaintext under a fresh data key, which kms wraps, bound to
// b. The data key is zeroed before Seal returns.
func Seal(ctx context.Context, kms KMS, plaintext []byte, b Binding) (Sealed, error) {
	if len(plaintext) == 0 || len(plaintext) > MaxPlaintext {
		return Sealed{}, fmt.Errorf("secrets: a credential must be 1 to %d bytes", MaxPlaintext)
	}
	dek := make([]byte, DEKBytes)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return Sealed{}, fmt.Errorf("secrets: generate a data key: %w", err)
	}
	nonce := make([]byte, NonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return Sealed{}, fmt.Errorf("secrets: generate a nonce: %w", err)
	}
	gcm, err := newGCM(dek)
	if err != nil {
		return Sealed{}, err
	}
	ct := gcm.Seal(nil, nonce, plaintext, b.AAD())
	wrapped, keyID, err := kms.Wrap(ctx, dek, b)
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Format: FormatV1, Ciphertext: ct, Nonce: nonce, WrappedDEK: wrapped, Backend: kms.Name(), KeyID: keyID}, nil
}

// Open decrypts s, which must be bound to b, with its data key unwrapped by
// kms. Any tampering, a binding that is not s's, or a data key that does
// not open it is ErrOpen; a KMS failure is the KMS's error. The data key
// is zeroed before Open returns; the caller owns the plaintext.
func Open(ctx context.Context, kms KMS, s *Sealed, b Binding) ([]byte, error) {
	if err := check(kms, s); err != nil {
		return nil, err
	}
	dek, err := kms.Unwrap(ctx, s.WrappedDEK, s.KeyID, b)
	if err != nil {
		return nil, err
	}
	defer clear(dek)
	if len(dek) != DEKBytes {
		return nil, ErrOpen
	}
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, s.Nonce, s.Ciphertext, b.AAD())
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}

// Rewrap returns s with its data key wrapped by kms's active key, and
// whether that changed anything: the ciphertext and nonce stay. A data
// key already under the active key is left as it is (for the local
// backend without a KMS call; for the others, a fresh wrapping under the
// same key id is discarded), so a rewrap is idempotent.
func Rewrap(ctx context.Context, kms KMS, s *Sealed, b Binding) (Sealed, bool, error) {
	if err := check(kms, s); err != nil {
		return Sealed{}, false, err
	}
	if _, local := kms.(*Local); local && s.KeyID == kms.ActiveKeyID() {
		return *s, false, nil
	}
	dek, err := kms.Unwrap(ctx, s.WrappedDEK, s.KeyID, b)
	if err != nil {
		return Sealed{}, false, err
	}
	defer clear(dek)
	if len(dek) != DEKBytes {
		return Sealed{}, false, ErrOpen
	}
	// The data key must still open the ciphertext: a rewrap never makes a
	// broken credential look sound.
	gcm, err := newGCM(dek)
	if err != nil {
		return Sealed{}, false, err
	}
	pt, err := gcm.Open(nil, s.Nonce, s.Ciphertext, b.AAD())
	clear(pt)
	if err != nil {
		return Sealed{}, false, ErrOpen
	}
	wrapped, keyID, err := kms.Wrap(ctx, dek, b)
	if err != nil {
		return Sealed{}, false, err
	}
	if keyID == s.KeyID {
		return *s, false, nil
	}
	out := *s
	out.WrappedDEK, out.KeyID = wrapped, keyID
	return out, true, nil
}

// check refuses a Sealed that kms cannot open: another backend's, or one
// whose format or sizes are wrong.
func check(kms KMS, s *Sealed) error {
	switch {
	case s.Backend != kms.Name():
		return ErrOtherBackend
	case s.Format != FormatV1 || len(s.Nonce) != NonceBytes || len(s.Ciphertext) < 16 || len(s.WrappedDEK) == 0 || s.KeyID == "":
		return ErrFormat
	}
	return nil
}

// newGCM returns AES-256-GCM under key.
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	return gcm, nil
}
