package controlplane

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/secrets"
)

// testKMS returns a local KMS with keys k1, active, and k2.
func testKMS(t *testing.T, active string) *secrets.Local {
	t.Helper()
	key := func(b byte) config.Secret {
		return config.NewSecret(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)))
	}
	l, err := secrets.NewLocal(config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: key(1)}, {ID: "k2", Key: key(2)}}, Active: active}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// sealedCredential returns the credential id of tenant for provider with
// key, sealed under kms.
func sealedCredential(t *testing.T, kms secrets.KMS, id, tenant, provider, key string) Credential {
	t.Helper()
	c := Credential{ID: id, TenantID: tenant, Provider: provider, Hint: key[len(key)-4:]}
	s, err := secrets.Seal(context.Background(), kms, []byte(key), c.Binding())
	if err != nil {
		t.Fatal(err)
	}
	c.Sealed = s
	return c
}

// byokStoreContract checks the Store contract of credentials and admin
// tokens on a fresh, empty store: MemoryStore (TestMemoryStoreBYOKContract)
// and PostgresStore (its integration test).
func byokStoreContract(t *testing.T, s Store) {
	s.SetConfigPolicies(testConfigPolicy)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	is := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("error %v, want %v", err, want)
		}
	}
	kms := testKMS(t, "k1")
	acme, err := s.CreateTenant(ctx, Tenant{ID: "acme", BYOK: config.BYOKPreferred})
	must(err)
	if acme.BYOK != config.BYOKPreferred {
		t.Fatalf("tenant byok %q", acme.BYOK)
	}
	_, err = s.CreateTenant(ctx, Tenant{ID: "globex"})
	must(err)
	upd, err := s.UpdateTenant(ctx, "globex", 0, func(t *Tenant) error { t.BYOK = config.BYOKRequired; return nil })
	must(err)
	if upd.BYOK != config.BYOKRequired {
		t.Fatalf("updated byok %q", upd.BYOK)
	}

	// Credentials: create, one active per provider, read back sealed.
	c1 := sealedCredential(t, kms, "cred_a", "acme", "openai", "sk-acme-openai-0123456789")
	got, err := s.CreateCredential(ctx, c1)
	must(err)
	if got.Version <= upd.Version || got.CreatedAt.IsZero() || got.Deleted() || got.Hint != "6789" ||
		!bytes.Equal(got.Sealed.Ciphertext, c1.Sealed.Ciphertext) || got.Sealed.KeyID != "k1" || got.Sealed.Backend != config.KMSLocal {
		t.Fatalf("created %+v", got)
	}
	if pt, err := secrets.Open(ctx, kms, &got.Sealed, got.Binding()); err != nil || string(pt) != "sk-acme-openai-0123456789" {
		t.Fatalf("the stored credential does not open: %v", err)
	}
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "cred_b", "acme", "openai", "sk-other-0123456789"))
	is(err, ErrDuplicateProvider)
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "cred_a", "acme", "anthropic", "sk-other-0123456789"))
	is(err, ErrDuplicateID)
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "cred_x", "nope", "openai", "sk-other-0123456789"))
	is(err, ErrNotFound)
	c2, err := s.CreateCredential(ctx, sealedCredential(t, kms, "cred_g", "globex", "openai", "sk-globex-0123456789"))
	must(err)
	// Credential ids are unique per tenant: globex may use acme's.
	same, err := s.CreateCredential(ctx, sealedCredential(t, kms, "cred_a", "globex", "anthropic", "sk-globex-anthropic-0123456789"))
	must(err)
	if g, err := s.GetCredential(ctx, "globex", "cred_a"); err != nil || g.Provider != "anthropic" || g.Version != same.Version {
		t.Fatalf("globex's cred_a: %+v, %v", g, err)
	}
	if g, err := s.GetCredential(ctx, "acme", "cred_a"); err != nil || g.Provider != "openai" {
		t.Fatalf("acme's cred_a: %+v, %v", g, err)
	}
	_, err = s.GetCredential(ctx, "globex", "cred_g_nope")
	is(err, ErrNotFound)
	// Paging every tenant's credentials by (tenant, id).
	page1, err := s.ListCredentials(ctx, "", Page{Limit: 2})
	must(err)
	if len(page1) != 2 || page1[0].Key() != "acme/cred_a" || page1[1].Key() != "globex/cred_a" {
		t.Fatalf("page 1 %v %v", page1[0].Key(), page1[len(page1)-1].Key())
	}
	page2, err := s.ListCredentials(ctx, "", Page{After: CredentialCursor(&page1[1]), Limit: 2})
	must(err)
	if len(page2) != 1 || page2[0].Key() != "globex/cred_g" {
		t.Fatalf("page 2 %+v", page2)
	}
	gone, err := s.DeleteCredential(ctx, "globex", "cred_a", 0)
	must(err)
	c2.Version = gone.Version // the changes below are those after it
	list, err := s.ListCredentials(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(list) != 1 || list[0].ID != "cred_a" {
		t.Fatalf("acme's credentials %+v", list)
	}
	all, err := s.ListCredentials(ctx, "", Page{Limit: 10})
	must(err)
	if len(all) != 2 || all[0].Key() != "acme/cred_a" || all[1].Key() != "globex/cred_g" {
		t.Fatalf("every credential %+v", all)
	}

	// Replace: a new version, the same id, tenant and provider.
	next := sealedCredential(t, kms, "cred_a", "acme", "openai", "sk-acme-openai-new-9876")
	_, err = s.UpdateCredential(ctx, "acme", "cred_a", got.Version+1000, func(c *Credential) error { return nil })
	is(err, ErrVersionMismatch)
	rep, err := s.UpdateCredential(ctx, "acme", "cred_a", got.Version, func(c *Credential) error {
		c.Sealed, c.Hint = next.Sealed, next.Hint
		c.Provider, c.TenantID = "anthropic", "globex" // ignored: they never change
		return nil
	})
	must(err)
	if rep.Version <= c2.Version || rep.Provider != "openai" || rep.TenantID != "acme" || rep.Hint != "9876" || !rep.CreatedAt.Equal(got.CreatedAt) {
		t.Fatalf("replaced %+v", rep)
	}
	_, err = s.UpdateCredential(ctx, "acme", "nope", 0, func(*Credential) error { return nil })
	is(err, ErrNotFound)

	// Changes carry the credentials, sealed.
	ch, err := s.Changes(ctx, c2.Version)
	must(err)
	if ch.Version != rep.Version || len(ch.Credentials) != 1 || ch.Credentials[0].ID != "cred_a" || len(ch.Credentials[0].Sealed.WrappedDEK) == 0 {
		t.Fatalf("changes %+v", ch)
	}

	// Delete: soft, the key material destroyed, then a new credential for
	// the provider is allowed.
	_, err = s.DeleteCredential(ctx, "acme", "cred_a", 1)
	is(err, ErrVersionMismatch)
	del, err := s.DeleteCredential(ctx, "acme", "cred_a", rep.Version)
	must(err)
	if !del.Deleted() || del.Version <= rep.Version || len(del.Sealed.Ciphertext)+len(del.Sealed.WrappedDEK)+len(del.Sealed.Nonce) != 0 {
		t.Fatalf("deleted %+v", del)
	}
	again, err := s.DeleteCredential(ctx, "acme", "cred_a", 0)
	must(err)
	if again.Version != del.Version {
		t.Fatal("a second delete wrote")
	}
	_, err = s.UpdateCredential(ctx, "acme", "cred_a", 0, func(*Credential) error { return nil })
	is(err, ErrDeleted)
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "cred_a2", "acme", "openai", "sk-acme-again-0123456789"))
	must(err)
	if l, _ := s.ListCredentials(ctx, "acme", Page{Limit: 10, IncludeDeleted: true}); len(l) != 2 {
		t.Fatalf("with deleted: %+v", l)
	}
	full, err := s.Changes(ctx, 0)
	must(err)
	for _, c := range full.Credentials {
		if c.Deleted() {
			t.Fatalf("a full load holds deleted credential %s", c.ID)
		}
	}

	// Admin tokens.
	h := auth.HashKey("sya_token-one")
	exp := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	tok, err := s.CreateAdminToken(ctx, AdminToken{ID: "at_1", TenantID: "acme", Hash: h, Hint: "-one", ExpiresAt: exp})
	must(err)
	if tok.Version <= 0 || tok.Revoked() || !tok.ExpiresAt.Equal(exp) || tok.Hint != "-one" {
		t.Fatalf("created token %+v", tok)
	}
	_, err = s.CreateAdminToken(ctx, AdminToken{ID: "at_2", TenantID: "acme", Hash: h})
	is(err, ErrDuplicateHash)
	_, err = s.CreateAdminToken(ctx, AdminToken{ID: "at_1", TenantID: "acme", Hash: auth.HashKey("sya_x")})
	is(err, ErrDuplicateID)
	_, err = s.CreateAdminToken(ctx, AdminToken{ID: "at_3", TenantID: "nope", Hash: auth.HashKey("sya_y")})
	is(err, ErrNotFound)
	tok2, err := s.CreateAdminToken(ctx, AdminToken{ID: "at_2", TenantID: "acme", Hash: auth.HashKey("sya_token-two")})
	must(err)
	toks, err := s.ListAdminTokens(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(toks) != 2 || toks[0].ID != "at_1" {
		t.Fatalf("tokens %+v", toks)
	}
	_, err = s.RevokeAdminToken(ctx, "at_2", 1)
	is(err, ErrVersionMismatch)
	rev, err := s.RevokeAdminToken(ctx, "at_2", tok2.Version)
	must(err)
	if !rev.Revoked() || rev.Version <= tok2.Version {
		t.Fatalf("revoked %+v", rev)
	}
	if g, err := s.GetAdminToken(ctx, "at_2"); err != nil || !g.Revoked() {
		t.Fatalf("get revoked: %+v, %v", g, err)
	}
	_, err = s.GetAdminToken(ctx, "nope")
	is(err, ErrNotFound)

	// Deleting the tenant revokes its tokens and deletes its credentials,
	// in one write.
	before, err := s.Changes(ctx, 0)
	must(err)
	dt, err := s.DeleteTenant(ctx, "acme", 0)
	must(err)
	c, err := s.Changes(ctx, before.Version)
	must(err)
	for _, cr := range c.Credentials {
		if cr.TenantID == "acme" && (!cr.Deleted() || cr.Version != dt.Version || len(cr.Sealed.Ciphertext) != 0) {
			t.Fatalf("after the tenant's delete: %+v", cr)
		}
	}
	for _, tk := range c.AdminTokens {
		if tk.TenantID == "acme" && (!tk.Revoked() || tk.Version != dt.Version) {
			t.Fatalf("after the tenant's delete: %+v", tk)
		}
	}
	if len(c.AdminTokens) != 1 || len(c.Credentials) != 1 {
		t.Fatalf("the delete changed %d tokens and %d credentials, want 1 and 1", len(c.AdminTokens), len(c.Credentials))
	}
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "cred_z", "acme", "anthropic", "sk-z-0123456789"))
	is(err, ErrDeleted)
	_, err = s.CreateAdminToken(ctx, AdminToken{ID: "at_9", TenantID: "acme", Hash: auth.HashKey("sya_z")})
	is(err, ErrDeleted)
	if c.Head < dt.Version {
		t.Fatalf("head %d below the last write %d", c.Head, dt.Version)
	}
}

func TestMemoryStoreBYOKContract(t *testing.T) {
	byokStoreContract(t, NewMemoryStore(nil))
}
