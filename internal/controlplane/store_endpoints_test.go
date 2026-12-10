package controlplane

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// testEndpoint returns a full endpoint id of tenant: every field set.
func testEndpoint(t testing.TB, tenant, id string) Endpoint {
	t.Helper()
	return Endpoint{
		ID: id, TenantID: tenant, Wire: WireOpenAI, BaseURL: "https://acme.openai.azure.com/openai/v1", Auth: AuthAPIKey,
		Timeouts:       EndpointTimeouts{Connect: 2 * time.Second, Total: 90*time.Second + 500*time.Millisecond},
		MaxConcurrency: 4, Tags: []string{"gpu", "eu"},
		Models: []EndpointModel{
			{Serves: "gpt-6", UpstreamModel: "gpt-6-deploy", Capabilities: []string{"tools"},
				Pricing: EndpointPricing{Input: price(t, "0.150"), Output: price(t, "0.60")}},
			{Name: "acme-llama", UpstreamModel: "meta/llama", ContextWindow: 8192, MaxOutputTokens: 1024,
				Pricing: EndpointPricing{Input: price(t, "0"), Output: price(t, "0"), CachedInput: price(t, "0.01"), CacheWrite: price(t, "0.0010")}},
		},
	}
}

// sameEndpoint reports how got differs from want in the fields a caller
// sets, or "".
func sameEndpoint(got, want Endpoint) string {
	switch {
	case got.ID != want.ID || got.TenantID != want.TenantID:
		return "id"
	case got.Wire != want.Wire || got.BaseURL != want.BaseURL || got.Auth != want.Auth:
		return "wire, base_url or auth"
	case got.Timeouts != want.Timeouts:
		return "timeouts"
	case got.MaxConcurrency != want.MaxConcurrency:
		return "max_concurrency"
	case !slices.Equal(got.Tags, want.Tags):
		return "tags"
	case len(got.Models) != len(want.Models):
		return "models"
	}
	for i, g := range got.Models {
		w := want.Models[i]
		if g.Serves != w.Serves || g.Name != w.Name || g.UpstreamModel != w.UpstreamModel ||
			g.ContextWindow != w.ContextWindow || g.MaxOutputTokens != w.MaxOutputTokens || !slices.Equal(g.Capabilities, w.Capabilities) ||
			!g.Pricing.Input.Equal(w.Pricing.Input) || !g.Pricing.Output.Equal(w.Pricing.Output) ||
			!g.Pricing.CachedInput.Equal(w.Pricing.CachedInput) || !g.Pricing.CacheWrite.Equal(w.Pricing.CacheWrite) {
			return "model " + w.ModelName()
		}
	}
	return ""
}

// endpointStoreContract checks the Store contract of tenant endpoints, and
// of credentials' max_concurrency, on a fresh, empty store: MemoryStore
// (TestMemoryStoreEndpointContract) and PostgresStore (its integration
// test).
func endpointStoreContract(t *testing.T, s Store) {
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
	_, err := s.CreateEndpoint(ctx, testEndpoint(t, "nope", "e1"), 0)
	is(err, ErrNotFound)
	_, err = s.CreateTenant(ctx, Tenant{ID: "acme"})
	must(err)
	_, err = s.CreateTenant(ctx, Tenant{ID: "beta"})
	must(err)

	want := testEndpoint(t, "acme", "e1")
	e1, err := s.CreateEndpoint(ctx, want, 2)
	must(err)
	if d := sameEndpoint(e1, want); d != "" || e1.Version <= 0 || e1.CreatedAt.IsZero() || e1.Deleted() {
		t.Fatalf("created endpoint differs in %s: %+v", d, e1)
	}
	if e1.Models[0].Pricing.Input.String() != "0.150" {
		t.Fatalf("price text %q, want 0.150 kept", e1.Models[0].Pricing.Input.String())
	}
	got, err := s.GetEndpoint(ctx, "acme", "e1")
	must(err)
	if d := sameEndpoint(got, want); d != "" || got.Version != e1.Version {
		t.Fatalf("read back endpoint differs in %s: %+v", d, got)
	}
	// What the store returns is a copy.
	got.Models[0].Capabilities[0] = "changed"
	got.Tags[0] = "changed"
	if again, _ := s.GetEndpoint(ctx, "acme", "e1"); sameEndpoint(again, want) != "" {
		t.Fatal("a returned endpoint shares memory with the store")
	}
	_, err = s.GetEndpoint(ctx, "beta", "e1")
	is(err, ErrNotFound)
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e1"), 0)
	is(err, ErrDuplicateID)
	// Ids are per tenant.
	b1, err := s.CreateEndpoint(ctx, Endpoint{ID: "e1", TenantID: "beta", Wire: WireAnthropic, BaseURL: "https://x.example", Auth: AuthNone,
		Models: []EndpointModel{{Name: "m", UpstreamModel: "m"}}}, 0)
	must(err)
	if b1.Tags != nil || b1.Timeouts != (EndpointTimeouts{}) || b1.Models[0].Pricing.Input.IsSet() {
		t.Fatalf("an endpoint without options: %+v", b1)
	}

	// The limit counts the tenant's active endpoints.
	e2, err := s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e2"), 2)
	must(err)
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e3"), 2)
	is(err, ErrLimit)
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e2"), 2)
	is(err, ErrDuplicateID)

	// Update.
	_, err = s.UpdateEndpoint(ctx, "acme", "e1", e1.Version+100, func(*Endpoint) error { return nil })
	is(err, ErrVersionMismatch)
	_, err = s.UpdateEndpoint(ctx, "acme", "nope", 0, func(*Endpoint) error { return nil })
	is(err, ErrNotFound)
	boom := errors.New("boom")
	_, err = s.UpdateEndpoint(ctx, "acme", "e1", 0, func(*Endpoint) error { return boom })
	is(err, boom)
	u1, err := s.UpdateEndpoint(ctx, "acme", "e1", e1.Version, func(e *Endpoint) error {
		e.ID, e.TenantID = "hijack", "beta"
		e.BaseURL, e.Auth, e.MaxConcurrency, e.Tags = "https://other.example/v1", AuthBearer, 0, nil
		e.Timeouts = EndpointTimeouts{Idle: time.Minute}
		e.Models = e.Models[:1]
		e.Models[0].Pricing.Input = price(t, "0.2")
		return nil
	})
	must(err)
	if u1.ID != "e1" || u1.TenantID != "acme" || !u1.CreatedAt.Equal(e1.CreatedAt) || u1.Version <= e2.Version ||
		u1.BaseURL != "https://other.example/v1" || u1.Auth != AuthBearer || u1.MaxConcurrency != 0 || u1.Tags != nil ||
		u1.Timeouts != (EndpointTimeouts{Idle: time.Minute}) || len(u1.Models) != 1 || u1.Models[0].Pricing.Input.String() != "0.2" {
		t.Fatalf("updated %+v", u1)
	}
	if got, _ := s.GetEndpoint(ctx, "acme", "e1"); sameEndpoint(got, u1) != "" {
		t.Fatalf("read back %+v", got)
	}

	// Credentials: max_concurrency, and the endpoint's credential.
	ec := sealedCredential(t, kms, "c_e1", "acme", EndpointProvider("e1"), "sk-endpoint-0123456789")
	ec.MaxConcurrency = 3
	ec, err = s.CreateCredential(ctx, ec)
	must(err)
	if ec.MaxConcurrency != 3 {
		t.Fatalf("credential max_concurrency %d", ec.MaxConcurrency)
	}
	if got, _ := s.GetCredential(ctx, "acme", "c_e1"); got.MaxConcurrency != 3 {
		t.Fatalf("read back max_concurrency %d", got.MaxConcurrency)
	}
	oc, err := s.CreateCredential(ctx, sealedCredential(t, kms, "c_oa", "acme", "openai", "sk-operator-provider-0123456789"))
	must(err)
	oc, err = s.UpdateCredential(ctx, "acme", "c_oa", oc.Version, func(c *Credential) error { c.MaxConcurrency = 7; return nil })
	must(err)
	if oc.MaxConcurrency != 7 {
		t.Fatalf("updated max_concurrency %d", oc.MaxConcurrency)
	}
	if got, _ := s.GetCredential(ctx, "acme", "c_oa"); got.MaxConcurrency != 7 {
		t.Fatalf("read back updated max_concurrency %d", got.MaxConcurrency)
	}
	e2c, err := s.CreateCredential(ctx, sealedCredential(t, kms, "c_e2", "acme", EndpointProvider("e2"), "sk-endpoint2-0123456789"))
	must(err)

	// Listing.
	list, err := s.ListEndpoints(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(list) != 2 || list[0].ID != "e1" || list[1].ID != "e2" {
		t.Fatalf("listed %+v", list)
	}
	list, err = s.ListEndpoints(ctx, "acme", Page{After: "e1", Limit: 10})
	must(err)
	if len(list) != 1 || list[0].ID != "e2" {
		t.Fatalf("listed after e1: %+v", list)
	}
	list, err = s.ListEndpoints(ctx, "acme", Page{Limit: 1})
	must(err)
	if len(list) != 1 || list[0].ID != "e1" {
		t.Fatalf("listed with limit 1: %+v", list)
	}

	// Delete: the endpoint's credential is deleted and shredded in the
	// same write; the tenant's other credentials stay.
	before, err := s.Changes(ctx, 0)
	must(err)
	_, err = s.DeleteEndpoint(ctx, "acme", "e1", u1.Version+100)
	is(err, ErrVersionMismatch)
	d1, err := s.DeleteEndpoint(ctx, "acme", "e1", u1.Version)
	must(err)
	if !d1.Deleted() || d1.Version <= u1.Version {
		t.Fatalf("deleted %+v", d1)
	}
	dc, err := s.GetCredential(ctx, "acme", "c_e1")
	must(err)
	if !dc.Deleted() || dc.Version != d1.Version || len(dc.Sealed.Ciphertext)+len(dc.Sealed.Nonce)+len(dc.Sealed.WrappedDEK) != 0 {
		t.Fatalf("the endpoint's credential after the delete: %+v", dc)
	}
	if got, _ := s.GetCredential(ctx, "acme", "c_oa"); got.Deleted() || got.Version != oc.Version {
		t.Fatalf("another credential changed: %+v", got)
	}
	if got, _ := s.GetCredential(ctx, "acme", "c_e2"); got.Deleted() || got.Version != e2c.Version {
		t.Fatalf("another endpoint's credential changed: %+v", got)
	}
	again, err := s.DeleteEndpoint(ctx, "acme", "e1", 0)
	must(err)
	if again.Version != d1.Version {
		t.Fatalf("deleting again wrote version %d", again.Version)
	}
	_, err = s.UpdateEndpoint(ctx, "acme", "e1", 0, func(*Endpoint) error { return nil })
	is(err, ErrDeleted)
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e1"), 0)
	is(err, ErrDuplicateID)
	// A deleted endpoint does not count toward the limit.
	e3, err := s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e3"), 2)
	must(err)
	list, err = s.ListEndpoints(ctx, "acme", Page{Limit: 10})
	must(err)
	if len(list) != 2 || list[0].ID != "e2" || list[1].ID != "e3" {
		t.Fatalf("listed active %+v", list)
	}
	list, err = s.ListEndpoints(ctx, "acme", Page{Limit: 10, IncludeDeleted: true})
	must(err)
	if len(list) != 3 || list[0].ID != "e1" || !list[0].Deleted() {
		t.Fatalf("listed with deleted %+v", list)
	}

	// Changes: the delete's rows, then a full load without them.
	c, err := s.Changes(ctx, before.Version)
	must(err)
	if c.Version != e3.Version || len(c.Endpoints) != 2 || len(c.Credentials) != 1 || c.Credentials[0].ID != "c_e1" {
		t.Fatalf("changes since %d: version %d, %d endpoints, %+v", before.Version, c.Version, len(c.Endpoints), c.Credentials)
	}
	found := false
	for _, e := range c.Endpoints {
		if e.ID == "e1" {
			found = e.Deleted() && e.Version == d1.Version
		}
	}
	if !found {
		t.Fatalf("the deleted endpoint is not among the changes: %+v", c.Endpoints)
	}
	full, err := s.Changes(ctx, 0)
	must(err)
	if full.Version != e3.Version || full.Head < e3.Version {
		t.Fatalf("full load version %d head %d, want %d", full.Version, full.Head, e3.Version)
	}
	var ids []string
	for _, e := range full.Endpoints {
		ids = append(ids, e.Key())
		if e.Key() == "acme/e2" && sameEndpoint(e, testEndpoint(t, "acme", "e2")) != "" {
			t.Fatalf("full load %+v", e)
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"acme/e2", "acme/e3", "beta/e1"}) {
		t.Fatalf("full load endpoints %v", ids)
	}
	for _, cr := range full.Credentials {
		if cr.ID == "c_oa" && cr.MaxConcurrency != 7 {
			t.Fatalf("synced max_concurrency %d", cr.MaxConcurrency)
		}
	}

	// Deleting the tenant deletes its endpoints in the same write.
	dt, err := s.DeleteTenant(ctx, "acme", 0)
	must(err)
	for _, id := range []string{"e2", "e3"} {
		e, err := s.GetEndpoint(ctx, "acme", id)
		must(err)
		if !e.Deleted() || e.Version != dt.Version {
			t.Fatalf("%s after the tenant's delete: %+v", id, e)
		}
	}
	if e, _ := s.GetEndpoint(ctx, "acme", "e1"); e.Version != d1.Version {
		t.Fatalf("an endpoint deleted before changed: %+v", e)
	}
	if e, _ := s.GetEndpoint(ctx, "beta", "e1"); e.Deleted() {
		t.Fatal("another tenant's endpoint was deleted")
	}
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e9"), 0)
	is(err, ErrDeleted)
	c, err = s.Changes(ctx, e3.Version)
	must(err)
	if len(c.Endpoints) != 2 || c.Head < dt.Version {
		t.Fatalf("the tenant delete changed %d endpoints (head %d)", len(c.Endpoints), c.Head)
	}
}

func TestMemoryStoreEndpointContract(t *testing.T) {
	endpointStoreContract(t, NewMemoryStore(nil))
}

// TestEndpointProvider: an endpoint's credential provider and routing
// provider id.
func TestEndpointProvider(t *testing.T) {
	if p := EndpointProvider("azure"); p != "endpoint:azure" {
		t.Fatalf("provider %q", p)
	}
	if id, ok := EndpointOf("endpoint:azure"); !ok || id != "azure" {
		t.Fatalf("EndpointOf: %q %v", id, ok)
	}
	if _, ok := EndpointOf("openai"); ok {
		t.Fatal("a config provider is an endpoint")
	}
	e := Endpoint{ID: "vllm", TenantID: "acme"}
	if e.ProviderID() != "~acme.vllm" || !IsTenantProvider(e.ProviderID()) || IsTenantProvider("openai") || e.Key() != "acme/vllm" {
		t.Fatalf("ids %q %q", e.ProviderID(), e.Key())
	}
}

// TestEndpointModelsJSON: models round-trip through their stored form,
// prices exactly, and a stored price that is not a decimal is an error
// naming its path.
func TestEndpointModelsJSON(t *testing.T) {
	want := testEndpoint(t, "acme", "e1").Models
	b, err := encodeEndpointModels(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeEndpointModels(b)
	if err != nil {
		t.Fatal(err)
	}
	if d := sameEndpoint(Endpoint{Models: got}, Endpoint{Models: want}); d != "" {
		t.Fatalf("round trip differs in %s: %s", d, b)
	}
	if b, _ := encodeEndpointModels(nil); string(b) != "[]" {
		t.Fatalf("no models encode as %s", b)
	}
	_, err = decodeEndpointModels([]byte(`[{"name":"m","upstream_model":"m","pricing":{"output":"cheap"}}]`))
	var fe *fieldError
	if !errors.As(err, &fe) || fe.path != "models[0].pricing.output" {
		t.Fatalf("bad price: %v", err)
	}
	ts, err := encodeEndpointTimeouts(EndpointTimeouts{Connect: 1500 * time.Millisecond})
	if err != nil || string(ts) != `{"connect":"1.5s"}` {
		t.Fatalf("timeouts encode as %s, %v", ts, err)
	}
	if back, err := decodeEndpointTimeouts(ts); err != nil || back != (EndpointTimeouts{Connect: 1500 * time.Millisecond}) {
		t.Fatalf("timeouts decode %+v, %v", back, err)
	}
	if _, err := decodeEndpointTimeouts([]byte(`{"total":"soon"}`)); err == nil {
		t.Fatal("a bad stored timeout decodes")
	}
}

// endpointKeyBindingContract checks, on a fresh store, that an endpoint's
// key never outlives or follows it (P17 review A5, A6, B4): a replace to
// another origin, wire or auth mode shreds the endpoint's credential in
// the same write, one on the same origin keeps it, and a credential for a
// deleted, unknown or keyless endpoint is refused inside its write.
func endpointKeyBindingContract(t *testing.T, s Store) {
	s.SetConfigPolicies(testConfigPolicy)
	ctx := context.Background()
	kms := testKMS(t, "k1")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.CreateTenant(ctx, Tenant{ID: "acme"})
	must(err)
	_, err = s.CreateEndpoint(ctx, testEndpoint(t, "acme", "e1"), 0)
	must(err)
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "k1", "acme", EndpointProvider("e1"), "sk-endpoint-key-0123456789"))
	must(err)
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "other", "acme", "openai", "sk-other-key-0123456789"))
	must(err)
	// The same URL spelled differently, and another field: the key stays.
	same, err := s.UpdateEndpoint(ctx, "acme", "e1", 0, func(e *Endpoint) error { e.BaseURL += "/"; e.MaxConcurrency = 9; return nil })
	must(err)
	if c, _ := s.GetCredential(ctx, "acme", "k1"); c.Deleted() || same.KeyRemoved {
		t.Fatal("a replace to the same URL shredded the key")
	}
	// Another path on the same origin (a path-routed gateway): shredded.
	path, err := s.UpdateEndpoint(ctx, "acme", "e1", 0, func(e *Endpoint) error { e.BaseURL = "https://acme.openai.azure.com/other/v1"; return nil })
	must(err)
	if c, _ := s.GetCredential(ctx, "acme", "k1"); !c.Deleted() || !path.KeyRemoved {
		t.Fatal("a path change kept the key")
	}
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "k1b", "acme", EndpointProvider("e1"), "sk-endpoint-key-0123456789"))
	must(err)
	// Another host: shredded at the replace's version.
	moved, err := s.UpdateEndpoint(ctx, "acme", "e1", 0, func(e *Endpoint) error { e.BaseURL = "https://elsewhere.example/v1"; return nil })
	must(err)
	c, err := s.GetCredential(ctx, "acme", "k1b")
	must(err)
	if !c.Deleted() || len(c.Sealed.Ciphertext) != 0 || c.Version != moved.Version || !moved.KeyRemoved {
		t.Fatalf("after a move: deleted %v, %d ciphertext bytes, version %d (endpoint %d)", c.Deleted(), len(c.Sealed.Ciphertext), c.Version, moved.Version)
	}
	if o, _ := s.GetCredential(ctx, "acme", "other"); o.Deleted() {
		t.Fatal("another credential was shredded")
	}
	// A credential again, then an auth change: shredded.
	_, err = s.CreateCredential(ctx, sealedCredential(t, kms, "k2", "acme", EndpointProvider("e1"), "sk-endpoint-key-0123456789"))
	must(err)
	_, err = s.UpdateEndpoint(ctx, "acme", "e1", 0, func(e *Endpoint) error { e.Auth = AuthBearer; return nil })
	must(err)
	if c, _ := s.GetCredential(ctx, "acme", "k2"); !c.Deleted() {
		t.Fatal("an auth change kept the key")
	}
	// Refused inside the write: deleted, unknown and keyless endpoints.
	_, err = s.DeleteEndpoint(ctx, "acme", "e1", 0)
	must(err)
	for _, tc := range []struct{ id, provider string }{{"k3", EndpointProvider("e1")}, {"k4", EndpointProvider("nope")}} {
		if _, err := s.CreateCredential(ctx, sealedCredential(t, kms, tc.id, "acme", tc.provider, "sk-endpoint-key-0123456789")); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", tc.provider, err)
		}
	}
	keyless := testEndpoint(t, "acme", "open")
	keyless.Auth = AuthNone
	_, err = s.CreateEndpoint(ctx, keyless, 0)
	must(err)
	if _, err := s.CreateCredential(ctx, sealedCredential(t, kms, "k5", "acme", EndpointProvider("open"), "sk-endpoint-key-0123456789")); !errors.Is(err, ErrNotFound) {
		t.Errorf("keyless endpoint: %v, want ErrNotFound", err)
	}
}

func TestMemoryStoreEndpointKeyBinding(t *testing.T) {
	endpointKeyBindingContract(t, NewMemoryStore(nil))
}
