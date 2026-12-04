package router

import (
	"testing"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
)

// BenchmarkNewOverlayExampleCatalog measures what a tenant overlay costs
// over the example configuration's catalog (P17 review C4): one tenant
// endpoint serving two catalog models.
func BenchmarkNewOverlayExampleCatalog(b *testing.B) {
	snap, err := config.Load("../../configs/switchyard.example.yaml", config.LoadOptions{SecretPlaceholders: true})
	if err != nil {
		b.Fatal(err)
	}
	cat, err := catalog.New(snap.Config())
	if err != nil {
		b.Fatal(err)
	}
	r := New(cat, nil, config.Routing{})
	var extra []*catalog.Deployment
	for _, m := range cat.Models()[:2] {
		extra = append(extra, &catalog.Deployment{ID: m.ID + "@~t.e", Model: m, Provider: "~t.e", ProviderType: "openai", Capabilities: m.Capabilities})
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = r.NewOverlay(extra, nil, nil)
	}
}

// BenchmarkNewOverlay200 is BenchmarkNewOverlayExampleCatalog over the
// 200-deployment benchmark catalog.
func BenchmarkNewOverlay200(b *testing.B) {
	cat := benchCatalog(b)
	r := New(cat, nil, config.Routing{})
	var extra []*catalog.Deployment
	for _, m := range cat.Models()[:2] {
		extra = append(extra, &catalog.Deployment{ID: m.ID + "@~t.e", Model: m, Provider: "~t.e", ProviderType: "openai", Capabilities: m.Capabilities})
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = r.NewOverlay(extra, nil, nil)
	}
}
