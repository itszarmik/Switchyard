package app

import (
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	byoksecrets "switchyard/internal/secrets"
)

type countingKMS struct {
	byoksecrets.KMS
	unwraps atomic.Int64
}

func (c *countingKMS) Unwrap(ctx context.Context, w []byte, id string, b byoksecrets.Binding) ([]byte, error) {
	c.unwraps.Add(1)
	return c.KMS.Unwrap(ctx, w, id, b)
}

// P16 review A20: a synced rewrap (same payload, a new wrapping and
// version) keeps the resolver's plaintext, so it costs no KMS call and
// keeps stale serving; a replaced or deleted key is forgotten.
func TestRewrapSyncKeepsCache(t *testing.T) {
	kek := func(b byte) config.Secret {
		return config.NewSecret(base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(b), 32))))
	}
	lcfg := config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: kek('a')}, {ID: "k2", Key: kek('b')}}, Active: "k1"}
	l1, err := byoksecrets.NewLocal(lcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	lcfg.Active = "k2"
	l2, err := byoksecrets.NewLocal(lcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	kms := &countingKMS{KMS: l1}
	r := byoksecrets.NewCredentialResolver(byoksecrets.ResolverOptions{KMS: kms})
	d := &directory{creds: r}
	ctx := context.Background()
	resolve := func(c *controlplane.Credential) int64 {
		t.Helper()
		before := kms.unwraps.Load()
		ref := c.Ref()
		if _, err := r.Resolve(ctx, &ref); err != nil {
			t.Fatal(err)
		}
		return kms.unwraps.Load() - before
	}

	c := &controlplane.Credential{ID: "c1", TenantID: "acme", Provider: "openai", Version: 5}
	if c.Sealed, err = byoksecrets.Seal(ctx, l1, []byte("sk-acme-key-0123456789"), c.Binding()); err != nil {
		t.Fatal(err)
	}
	resolve(c)
	moved, changed, err := byoksecrets.Rewrap(ctx, l2, &c.Sealed, c.Binding())
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	c2 := *c
	c2.Sealed, c2.Version = moved, 9
	data := func(cs ...*controlplane.Credential) *controlplane.Data {
		m := map[string]*controlplane.Credential{}
		for _, c := range cs {
			m[c.Key()] = c
		}
		return &controlplane.Data{Credentials: m}
	}
	d.forgetChanged(data(c), data(&c2))
	if n := resolve(&c2); n != 0 {
		t.Errorf("a synced rewrap cost %d KMS unwrap(s); the payload is unchanged", n)
	}
	if c.Fingerprint() != c2.Fingerprint() {
		t.Error("a rewrap changed the credential's fingerprint")
	}

	// A replaced key is forgotten at the sync.
	c3 := c2
	c3.Version = 10
	if c3.Sealed, err = byoksecrets.Seal(ctx, l1, []byte("sk-acme-new-key-0123456789"), c.Binding()); err != nil {
		t.Fatal(err)
	}
	if c3.Fingerprint() == c2.Fingerprint() {
		t.Error("a replaced key kept the fingerprint")
	}
	d.forgetChanged(data(&c2), data(&c3))
	if n := resolve(&c2); n != 1 {
		t.Errorf("the replaced key's plaintext was kept: %d unwraps", n)
	}
	// A deleted one too.
	d.forgetChanged(data(&c2), data())
	if n := resolve(&c2); n != 1 {
		t.Errorf("the deleted key's plaintext was kept: %d unwraps", n)
	}
}

// P16 review A30: the sync publishes the directory without a deleted
// credential, then forgets it with a tombstone, so a request still
// holding the previous directory is served but cannot cache the deleted
// key again.
func TestSyncedDeleteIsATombstone(t *testing.T) {
	l, err := byoksecrets.NewLocal(config.LocalKMS{Keys: []config.LocalKEK{{ID: "k1", Key: config.NewSecret(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))}}, Active: "k1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kms := &countingKMS{KMS: l}
	r := byoksecrets.NewCredentialResolver(byoksecrets.ResolverOptions{KMS: kms})
	d, err := newDirectory(&config.Config{}, prometheus.NewRegistry(), slog.New(slog.DiscardHandler), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	d.creds = r
	ctx := context.Background()
	c := &controlplane.Credential{ID: "c1", TenantID: "acme", Provider: "openai", Version: 5}
	if c.Sealed, err = byoksecrets.Seal(ctx, l, []byte("sk-acme-leaked-key-0123456789"), c.Binding()); err != nil {
		t.Fatal(err)
	}
	tenants := map[string]*controlplane.Tenant{"acme": {ID: "acme", BYOK: config.BYOKRequired, Version: 1}}
	d.setData(&controlplane.Data{Version: 5, Tenants: tenants, Credentials: map[string]*controlplane.Credential{c.Key(): c}})
	old := d.holder.Load()
	if old.Credentials("acme")["openai"] == nil {
		t.Fatal("the credential is not in the directory")
	}
	ref := c.Ref()
	if _, err := r.Resolve(ctx, &ref); err != nil {
		t.Fatal(err)
	}
	d.setData(&controlplane.Data{Version: 6, Tenants: tenants, Credentials: map[string]*controlplane.Credential{}})
	if d.holder.Load().Credentials("acme")["openai"] != nil {
		t.Fatal("the deleted credential is still in the published directory")
	}
	// A request that loaded the previous directory resolves it now.
	stale := old.Credentials("acme")["openai"].Ref()
	before := kms.unwraps.Load()
	for range 2 {
		if _, err := r.Resolve(ctx, &stale); err != nil {
			t.Fatal(err)
		}
	}
	if n := kms.unwraps.Load() - before; n != 2 {
		t.Fatalf("%d unwraps for two resolutions of the deleted key, want 2: its plaintext was cached again", n)
	}
}
