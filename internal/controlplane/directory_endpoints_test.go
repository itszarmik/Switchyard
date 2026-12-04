package controlplane

import (
	"testing"
	"time"

	"switchyard/internal/config"
)

// TestDirectoryEndpoints: the directory indexes the active endpoints of
// the database tenants it keeps, sorted by id; a deleted endpoint, and a
// skipped or configuration tenant's, are left out; a tenant without
// endpoints gets nil without allocating.
func TestDirectoryEndpoints(t *testing.T) {
	cfg := testConfig(config.Tenant{ID: "cfgt"})
	d := data([]Tenant{{ID: "acme"}, {ID: "beta"}, {ID: "cfgt"}, {ID: "dangling", Policy: "nope"}}, nil)
	ep := func(tenant, id string, deleted bool) *Endpoint {
		e := testEndpoint(t, tenant, id)
		if deleted {
			e.DeletedAt = time.Unix(1, 0)
		}
		return &e
	}
	d.Endpoints = map[string]*Endpoint{}
	for _, e := range []*Endpoint{
		ep("acme", "zeta", false), ep("acme", "alpha", false), ep("acme", "gone", true),
		ep("cfgt", "x", false), ep("dangling", "x", false), ep("ghost", "x", false),
	} {
		d.Endpoints[e.Key()] = e
	}
	dir := Build(BuildOptions{Config: cfg, Data: d})
	got := dir.Endpoints("acme")
	if len(got) != 2 || got[0].ID != "alpha" || got[1].ID != "zeta" {
		t.Fatalf("acme's endpoints %+v", got)
	}
	for _, tenant := range []string{"beta", "cfgt", "dangling", "ghost", ""} {
		if es := dir.Endpoints(tenant); es != nil {
			t.Errorf("%q has endpoints %+v", tenant, es)
		}
	}
	var nilDir *Directory
	if nilDir.Endpoints("acme") != nil {
		t.Error("a nil directory has endpoints")
	}
	if n := testing.AllocsPerRun(100, func() {
		_ = dir.Endpoints("beta")
		_ = dir.Endpoints("acme")
		_ = nilDir.Endpoints("acme")
	}); n != 0 {
		t.Errorf("Endpoints allocates %v times", n)
	}
	// Without the control plane, no tenant has endpoints.
	if es := Build(BuildOptions{Config: cfg}).Endpoints("cfgt"); es != nil {
		t.Errorf("a configuration-only directory has endpoints %+v", es)
	}
}

// TestSyncerEndpoints: endpoints are synced like credentials: a create
// and an update reach the replica's directory, and a delete removes the
// endpoint and its credential.
func TestSyncerEndpoints(t *testing.T) {
	store := NewMemoryStore(nil)
	rep := newReplica(t, store, store, time.Hour)
	ctx := t.Context()
	kms := testKMS(t, "k1")
	if _, err := store.CreateTenant(ctx, Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	e, err := store.CreateEndpoint(ctx, testEndpoint(t, "acme", "vllm"), 0)
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.CreateCredential(ctx, sealedCredential(t, kms, "c1", "acme", EndpointProvider("vllm"), "sk-vllm-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	sync := func(v int64) {
		t.Helper()
		rep.s.Kick()
		if !rep.s.WaitVersion(ctx, v) {
			t.Fatal("no sync")
		}
	}
	sync(c.Version)
	if es := rep.h.Load().Endpoints("acme"); len(es) != 1 || es[0].Version != e.Version || es[0].BaseURL != e.BaseURL {
		t.Fatalf("synced endpoints %+v", es)
	}
	if rep.h.Load().Credentials("acme")[EndpointProvider("vllm")] == nil {
		t.Fatal("the endpoint's credential is not synced")
	}
	u, err := store.UpdateEndpoint(ctx, "acme", "vllm", 0, func(e *Endpoint) error { e.BaseURL = "https://vllm2.example/v1"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	sync(u.Version)
	if es := rep.h.Load().Endpoints("acme"); len(es) != 1 || es[0].BaseURL != "https://vllm2.example/v1" {
		t.Fatalf("after the update %+v", es)
	}
	del, err := store.DeleteEndpoint(ctx, "acme", "vllm", 0)
	if err != nil {
		t.Fatal(err)
	}
	sync(del.Version)
	dir := rep.h.Load()
	if dir.Endpoints("acme") != nil || dir.Credentials("acme")[EndpointProvider("vllm")] != nil {
		t.Fatalf("after the delete: %+v %+v", dir.Endpoints("acme"), dir.Credentials("acme"))
	}
	if data := rep.s.Data(); len(data.Endpoints) != 0 {
		t.Fatalf("the data keeps %d endpoints", len(data.Endpoints))
	}
}
