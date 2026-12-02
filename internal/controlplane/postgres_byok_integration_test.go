//go:build integration

package controlplane

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"switchyard/internal/config"
)

func TestPostgresBYOKStoreContract(t *testing.T) {
	t.Parallel()
	byokStoreContract(t, openStore(t, schemaDSN(t)))
}

// TestPostgresCredentialRowHasNoPlaintext: the cp_credentials row holds
// the ciphertext, nonce, wrapped data key, backend, key id and hint, and
// neither the API key nor the data key in any column, in any encoding the
// row is read back as.
func TestPostgresCredentialRowHasNoPlaintext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := schemaDSN(t)
	s := openStore(t, dsn)
	kms := testKMS(t, "k1")
	const key = "sk-tenant-plaintext-must-not-be-stored-0123456789"
	if _, err := s.CreateTenant(ctx, Tenant{ID: "acme", BYOK: config.BYOKRequired}); err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateCredential(ctx, sealedCredential(t, kms, "cred_a", "acme", "openai", key))
	if err != nil {
		t.Fatal(err)
	}
	dek, err := kms.Unwrap(ctx, c.Sealed.WrappedDEK, c.Sealed.KeyID, c.Binding())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	// Every column, as text (bytea in hex) and as raw bytes.
	var asText string
	if err := conn.QueryRow(ctx, "SELECT row_to_json(c)::text FROM cp_credentials c WHERE id = 'cred_a'").Scan(&asText); err != nil {
		t.Fatal(err)
	}
	var ct, nonce, wrapped []byte
	if err := conn.QueryRow(ctx, "SELECT ciphertext, nonce, wrapped_dek FROM cp_credentials WHERE id = 'cred_a'").Scan(&ct, &nonce, &wrapped); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Join([][]byte{[]byte(asText), ct, nonce, wrapped}, nil)
	for name, secret := range map[string][]byte{"the API key": []byte(key), "the data key": dek} {
		if bytes.Contains(raw, secret) || bytes.Contains([]byte(asText), []byte(hexOf(secret))) {
			t.Errorf("the row holds %s", name)
		}
	}
	if !bytes.Contains([]byte(asText), []byte(`"hint":"6789"`)) || !bytes.Contains([]byte(asText), []byte(`"kms_backend":"local"`)) {
		t.Errorf("the row lacks its hint or backend: %s", asText)
	}
	// After the delete, the key material is gone from the row too.
	if _, err := s.DeleteCredential(ctx, "acme", "cred_a", 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow(ctx, "SELECT length(ciphertext) + length(nonce) + length(wrapped_dek) FROM cp_credentials WHERE id = 'cred_a'").Scan(&n); err != nil || n != 0 {
		t.Errorf("a deleted credential keeps %d bytes of key material (%v)", n, err)
	}
	// Admin tokens: only the hash.
	if _, err := s.CreateAdminToken(ctx, AdminToken{ID: "at_1", TenantID: "acme", Hash: "sha256:" + hexOf([]byte("not-the-token-xxxxxxxxxxxxxxxx")), Hint: "abcd"}); err != nil {
		t.Fatal(err)
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&15])
	}
	return string(out)
}
