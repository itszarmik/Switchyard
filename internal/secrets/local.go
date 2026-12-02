package secrets

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"time"

	"switchyard/internal/config"
)

// localLabel starts the AAD of a data key the local backend wraps.
const localLabel = "switchyard/kek/local/v1"

// Local is the local KMS backend: AES-256-GCM key-encryption keys from the
// configuration, for development and small installations. A wrapped data
// key is a 12-byte nonce followed by the GCM ciphertext, bound to the key
// id and the credential's Binding. Several keys may be configured, so
// that a rotation keeps the old ones readable until a rewrap.
type Local struct {
	keys    map[string]cipher.AEAD
	active  string
	metrics *Metrics
}

var _ KMS = (*Local)(nil)

// NewLocal returns the local backend of cfg, which has been validated.
// The key values are decoded once and not kept as text.
func NewLocal(cfg config.LocalKMS, m *Metrics) (*Local, error) {
	l := &Local{keys: make(map[string]cipher.AEAD, len(cfg.Keys)), active: cfg.Active, metrics: m}
	for _, k := range cfg.Keys {
		raw, err := config.DecodeKEK(k.Key)
		if err != nil {
			return nil, fmt.Errorf("secrets: local key %s: %w", k.ID, err)
		}
		gcm, err := newGCM(raw)
		clear(raw)
		if err != nil {
			return nil, err
		}
		l.keys[k.ID] = gcm
	}
	if l.keys[l.active] == nil {
		return nil, fmt.Errorf("secrets: the active local key %s is not configured", cfg.Active)
	}
	return l, nil
}

// Name implements KMS.
func (l *Local) Name() string { return config.KMSLocal }

// ActiveKeyID implements KMS.
func (l *Local) ActiveKeyID() string { return l.active }

// localAAD binds a wrapped data key to its key id and b.
func localAAD(keyID string, b Binding) []byte {
	out := make([]byte, 0, 64)
	out = append(out, localLabel...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(keyID))) //nolint:gosec // G115: ids are at most 63 bytes
	out = append(out, keyID...)
	return append(out, b.AAD()...)
}

// Wrap implements KMS.
func (l *Local) Wrap(_ context.Context, dek []byte, b Binding) ([]byte, string, error) {
	start := time.Now()
	gcm := l.keys[l.active]
	out := make([]byte, NonceBytes, NonceBytes+len(dek)+gcm.Overhead())
	if _, err := rand.Read(out); err != nil {
		l.metrics.request(config.KMSLocal, OpWrap, err, time.Since(start))
		return nil, "", fmt.Errorf("secrets: generate a nonce: %w", err)
	}
	out = gcm.Seal(out, out[:NonceBytes], dek, localAAD(l.active, b))
	l.metrics.request(config.KMSLocal, OpWrap, nil, time.Since(start))
	return out, l.active, nil
}

// Unwrap implements KMS. An unknown key id is an *Error; a wrapped key that
// does not open is ErrOpen.
func (l *Local) Unwrap(_ context.Context, wrapped []byte, keyID string, b Binding) ([]byte, error) {
	start := time.Now()
	dek, err := l.unwrap(wrapped, keyID, b)
	l.metrics.request(config.KMSLocal, OpUnwrap, err, time.Since(start))
	return dek, err
}

func (l *Local) unwrap(wrapped []byte, keyID string, b Binding) ([]byte, error) {
	gcm := l.keys[keyID]
	if gcm == nil {
		return nil, &Error{Backend: config.KMSLocal, Op: OpUnwrap, Reason: "the key id is not configured (was an old key removed before a rewrap?)", err: ErrUnknownKey}
	}
	if len(wrapped) < NonceBytes+gcm.Overhead() {
		return nil, ErrOpen
	}
	dek, err := gcm.Open(nil, wrapped[:NonceBytes], wrapped[NonceBytes:], localAAD(keyID, b))
	if err != nil {
		return nil, ErrOpen
	}
	return dek, nil
}
