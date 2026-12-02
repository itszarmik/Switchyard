package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// testKEK returns a base64 key-encryption key made of b.
func testKEK(b byte) config.Secret {
	return config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)))
}

// newTestLocalConfig is a local KMS with keys k1, active, and k2.
func newTestLocalConfig() config.LocalKMS {
	return config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: testKEK(1)}, {ID: "k2", Key: testKEK(2)}}, Active: "k1"}
}

// newTestLocal returns a local KMS with keys k1 and k2, active.
func newTestLocal(t *testing.T, active string) *Local {
	t.Helper()
	cfg := newTestLocalConfig()
	cfg.Active = active
	l, err := NewLocal(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

var testBinding = Binding{Tenant: "acme", Credential: "cred_1", Provider: "openai"}

func TestSealOpenRoundTrip(t *testing.T) {
	ctx := context.Background()
	kms := newTestLocal(t, "k1")
	const key = "sk-tenant-secret-0123456789abcdef"
	s, err := Seal(ctx, kms, []byte(key), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	if s.Format != FormatV1 || s.Backend != config.KMSLocal || s.KeyID != "k1" || len(s.Nonce) != NonceBytes {
		t.Errorf("sealed %+v", s)
	}
	for name, field := range map[string][]byte{"ciphertext": s.Ciphertext, "wrapped dek": s.WrappedDEK, "nonce": s.Nonce} {
		if bytes.Contains(field, []byte(key)) {
			t.Errorf("the %s holds the plaintext", name)
		}
	}
	got, err := Open(ctx, kms, &s, testBinding)
	if err != nil || string(got) != key {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestSealUsesAFreshDEKAndNonce(t *testing.T) {
	ctx := context.Background()
	kms := newTestLocal(t, "k1")
	a, err1 := Seal(ctx, kms, []byte("same-plaintext-key"), testBinding)
	b, err2 := Seal(ctx, kms, []byte("same-plaintext-key"), testBinding)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.Nonce, b.Nonce) || bytes.Equal(a.Ciphertext, b.Ciphertext) || bytes.Equal(a.WrappedDEK, b.WrappedDEK) {
		t.Error("two seals share a nonce, a ciphertext or a wrapped key")
	}
	da, err1 := kms.Unwrap(ctx, a.WrappedDEK, a.KeyID, testBinding)
	db, err2 := kms.Unwrap(ctx, b.WrappedDEK, b.KeyID, testBinding)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	if len(da) != DEKBytes || bytes.Equal(da, db) {
		t.Error("two seals share a data key")
	}
}

func TestOpenRefusesTampering(t *testing.T) {
	ctx := context.Background()
	kms := newTestLocal(t, "k1")
	sealed, err := Seal(ctx, kms, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(b []byte, i int) []byte {
		out := bytes.Clone(b)
		out[i] ^= 1
		return out
	}
	tests := []struct {
		name    string
		mutate  func(*Sealed)
		binding Binding
		want    error
	}{
		{"ciphertext", func(s *Sealed) { s.Ciphertext = flip(s.Ciphertext, 0) }, testBinding, ErrOpen},
		{"tag", func(s *Sealed) { s.Ciphertext = flip(s.Ciphertext, len(s.Ciphertext)-1) }, testBinding, ErrOpen},
		{"nonce", func(s *Sealed) { s.Nonce = flip(s.Nonce, 3) }, testBinding, ErrOpen},
		{"wrapped dek", func(s *Sealed) { s.WrappedDEK = flip(s.WrappedDEK, 20) }, testBinding, ErrOpen},
		{"wrapped dek nonce", func(s *Sealed) { s.WrappedDEK = flip(s.WrappedDEK, 0) }, testBinding, ErrOpen},
		{"key id of another key", func(s *Sealed) { s.KeyID = "k2" }, testBinding, ErrOpen},
		{"unknown key id", func(s *Sealed) { s.KeyID = "k9" }, testBinding, nil},
		{"backend", func(s *Sealed) { s.Backend = config.KMSVault }, testBinding, ErrOtherBackend},
		{"format", func(s *Sealed) { s.Format = 2 }, testBinding, ErrFormat},
		{"short nonce", func(s *Sealed) { s.Nonce = s.Nonce[:8] }, testBinding, ErrFormat},
		{"another tenant", nil, Binding{Tenant: "globex", Credential: "cred_1", Provider: "openai"}, ErrOpen},
		{"another credential", nil, Binding{Tenant: "acme", Credential: "cred_2", Provider: "openai"}, ErrOpen},
		{"another provider", nil, Binding{Tenant: "acme", Credential: "cred_1", Provider: "anthropic"}, ErrOpen},
		{"shifted fields", nil, Binding{Tenant: "acmecred_1", Credential: "", Provider: "openai"}, ErrOpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := sealed
			s.Ciphertext, s.Nonce, s.WrappedDEK = bytes.Clone(s.Ciphertext), bytes.Clone(s.Nonce), bytes.Clone(s.WrappedDEK)
			if tt.mutate != nil {
				tt.mutate(&s)
			}
			pt, err := Open(ctx, kms, &s, tt.binding)
			if err == nil {
				t.Fatalf("Open succeeded: %q", pt)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("error %v, want %v", err, tt.want)
			}
			if strings.Contains(err.Error(), "sk-tenant") {
				t.Errorf("error %q holds the plaintext", err)
			}
		})
	}
}

func TestBindingAADIsUnambiguous(t *testing.T) {
	a := Binding{Tenant: "ab", Credential: "c", Provider: "p"}.AAD()
	b := Binding{Tenant: "a", Credential: "bc", Provider: "p"}.AAD()
	if bytes.Equal(a, b) {
		t.Error("two bindings encode alike")
	}
}

func TestSealRefusesEmptyAndHugeSecrets(t *testing.T) {
	kms := newTestLocal(t, "k1")
	for _, n := range []int{0, MaxPlaintext + 1} {
		if _, err := Seal(context.Background(), kms, make([]byte, n), testBinding); err == nil {
			t.Errorf("Seal of %d bytes succeeded", n)
		}
	}
}

func TestRewrapLocal(t *testing.T) {
	ctx := context.Background()
	old := newTestLocal(t, "k1")
	s, err := Seal(ctx, old, []byte("sk-tenant-secret-0123456789abcdef"), testBinding)
	if err != nil {
		t.Fatal(err)
	}
	// k2 becomes active: k1's credentials stay readable until a rewrap.
	kms := newTestLocal(t, "k2")
	if pt, err := Open(ctx, kms, &s, testBinding); err != nil || string(pt) != "sk-tenant-secret-0123456789abcdef" {
		t.Fatalf("the old key does not stay readable: %v", err)
	}
	moved, changed, err := Rewrap(ctx, kms, &s, testBinding)
	if err != nil || !changed || moved.KeyID != "k2" {
		t.Fatalf("Rewrap = %+v, %v, %v", moved, changed, err)
	}
	if !bytes.Equal(moved.Ciphertext, s.Ciphertext) || !bytes.Equal(moved.Nonce, s.Nonce) {
		t.Error("a rewrap changed the ciphertext")
	}
	if pt, err := Open(ctx, kms, &moved, testBinding); err != nil || string(pt) != "sk-tenant-secret-0123456789abcdef" {
		t.Fatalf("Open after rewrap: %v", err)
	}
	again, changed, err := Rewrap(ctx, kms, &moved, testBinding)
	if err != nil || changed || !bytes.Equal(again.WrappedDEK, moved.WrappedDEK) {
		t.Errorf("a second rewrap changed something: %v, %v", changed, err)
	}
	// A rewrap never blesses a broken credential.
	broken := moved
	broken.Ciphertext = bytes.Clone(moved.Ciphertext)
	broken.Ciphertext[0] ^= 1
	if _, _, err := Rewrap(ctx, old, &broken, testBinding); !errors.Is(err, ErrOpen) {
		t.Errorf("rewrap of a tampered credential: %v", err)
	}
}

func TestNewLocalRefusesBadKeys(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.LocalKMS
	}{
		{"short key", config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: config.NewSecret("c2hvcnQ=")}}, Active: "k1"}},
		{"not base64", config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: config.NewSecret("!!!!")}}, Active: "k1"}},
		{"no active key", config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: testKEK(1)}}, Active: "k2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewLocal(tt.cfg, nil)
			if err == nil {
				t.Fatal("NewLocal succeeded")
			}
			if strings.Contains(err.Error(), "c2hvcnQ") {
				t.Errorf("error %q echoes the key", err)
			}
		})
	}
}
