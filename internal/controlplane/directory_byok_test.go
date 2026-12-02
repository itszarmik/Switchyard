package controlplane

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/config"
)

// TestDirectoryBYOK: the directory indexes the database tenants'
// credentials (sealed) by provider and authenticates their admin tokens:
// expired tokens and stale directories refused, and a skipped tenant's
// credentials and tokens left out with it.
func TestDirectoryBYOK(t *testing.T) {
	kms := testKMS(t, "k1")
	clk := newClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	const live, expired, skipped = "sya_live-token-0123456789abcdefghijkl", "sya_expired-token-0123456789abcdefgh", "sya_skipped-token-0123456789abcdefgh"
	cfg := testConfig(config.Tenant{ID: "cfgt"})
	d := data([]Tenant{{ID: "acme", BYOK: config.BYOKRequired}, {ID: "cfgt"}, {ID: "dangling", Policy: "nope"}}, nil)
	c := sealedCredential(t, kms, "c1", "acme", "a", "sk-acme-0123456789")
	c2 := sealedCredential(t, kms, "c2", "dangling", "a", "sk-dangling-0123456789")
	d.Credentials = map[string]*Credential{"c1": &c, "c2": &c2}
	d.AdminTokens = map[string]*AdminToken{
		"t1": {ID: "t1", TenantID: "acme", Hash: auth.HashKey(live)},
		"t2": {ID: "t2", TenantID: "acme", Hash: auth.HashKey(expired), ExpiresAt: clk.now().Add(time.Minute)},
		"t3": {ID: "t3", TenantID: "dangling", Hash: auth.HashKey(skipped)},
		"t4": {ID: "t4", TenantID: "cfgt", Hash: auth.HashKey("sya_collides-with-config-0123456789ab")},
	}
	var last atomic.Int64
	last.Store(clk.now().UnixNano())
	dir := Build(BuildOptions{Config: cfg, Data: d, Now: clk.now, LastSync: &last, MaxStaleness: 10 * time.Second})

	if got := dir.Credentials("acme"); got["a"] == nil || got["a"].ID != "c1" || len(got["a"].Sealed.WrappedDEK) == 0 {
		t.Errorf("acme's credentials %v", got)
	}
	if dir.Credentials("dangling") != nil || dir.Credentials("cfgt") != nil {
		t.Error("a skipped tenant's credentials are indexed")
	}
	if tn, ok := dirTenantBYOK(dir, "acme"); !ok || tn != config.BYOKRequired {
		t.Errorf("acme's byok %q", tn)
	}
	for _, tc := range []struct {
		token, tenant, id string
		res               auth.Result
	}{
		{live, "acme", "t1", auth.OK},
		{expired, "acme", "t2", auth.OK},
		{skipped, "", "", auth.Unknown},
		{"sya_collides-with-config-0123456789ab", "", "", auth.Unknown},
		{"sya_unknown-0123456789abcdefghijklmnop", "", "", auth.Unknown},
		{"sy_not-an-admin-token", "", "", auth.Unknown},
		{"sya_" + strings.Repeat("x", 300), "", "", auth.Unknown},
	} {
		tenant, id, res := dir.CheckAdminToken(tc.token)
		if tenant != tc.tenant || id != tc.id || res != tc.res {
			t.Errorf("%.12s: %q %q %v, want %q %q %v", tc.token, tenant, id, res, tc.tenant, tc.id, tc.res)
		}
	}
	clk.add(2 * time.Minute)
	if _, _, res := dir.CheckAdminToken(expired); res != auth.Expired {
		t.Errorf("past its expiry: %v", res)
	}
	clk.add(time.Minute) // past max_staleness since the last sync
	if _, _, res := dir.CheckAdminToken(live); res != auth.Stale {
		t.Errorf("stale: %v", res)
	}
}

// dirTenantBYOK returns a directory tenant's byok mode.
func dirTenantBYOK(d *Directory, id string) (string, bool) {
	t, _, ok := d.Tenant(id)
	if !ok {
		return "", false
	}
	return t.BYOK, true
}

// TestSyncerBYOK: credentials and admin tokens are synced like keys,
// sealed: a write reaches the replica's data, a delete or revocation
// removes it, and nothing in the data is plaintext.
func TestSyncerBYOK(t *testing.T) {
	store := NewMemoryStore(nil)
	rep := newReplica(t, store, store, time.Hour)
	ctx := t.Context()
	kms := testKMS(t, "k1")
	if _, err := store.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	c, err := store.CreateCredential(ctx, sealedCredential(t, kms, "c1", "acme", "a", "sk-acme-plaintext-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := store.CreateAdminToken(ctx, AdminToken{ID: "t1", TenantID: "acme", Hash: auth.HashKey("sya_x-0123456789abcdefghijklmnopqrst")})
	if err != nil {
		t.Fatal(err)
	}
	rep.s.Kick()
	if !rep.s.WaitVersion(ctx, tok.Version) {
		t.Fatal("no sync")
	}
	data := rep.s.Data()
	if data.Credentials["acme/c1"] == nil || data.AdminTokens["t1"] == nil {
		t.Fatalf("synced %+v", data)
	}
	if strings.Contains(string(data.Credentials["acme/c1"].Sealed.Ciphertext), "sk-acme") {
		t.Fatal("the synced data holds the plaintext")
	}
	if _, err := store.DeleteCredential(ctx, "acme", "c1", c.Version); err != nil {
		t.Fatal(err)
	}
	rev, err := store.RevokeAdminToken(ctx, "t1", 0)
	if err != nil {
		t.Fatal(err)
	}
	rep.s.Kick()
	if !rep.s.WaitVersion(ctx, rev.Version) {
		t.Fatal("no sync")
	}
	if data := rep.s.Data(); data.Credentials["acme/c1"] != nil || data.AdminTokens["t1"] != nil {
		t.Errorf("after the delete and revocation: %+v", data)
	}
}
