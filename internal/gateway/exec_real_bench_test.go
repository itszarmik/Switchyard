package gateway

import (
	"testing"

	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/providers/openai"
	"switchyard/test/fakeupstream"
)

// BenchmarkRealStreamMiss: a cacheable streaming miss (exact cache
// on, no-store) through the real OpenAI adapter and a fake upstream.
func BenchmarkRealStreamMiss(b *testing.B) {
	f := fakeupstream.New(fakeupstream.Options{DisableRecording: true})
	defer f.Close()
	e := newCacheEnv(&testing.T{}, exactOn, nil, CacheOptions{}, nil)
	ad, err := openai.New(config.Provider{ID: "a", Type: "openai", BaseURL: f.BaseURL(), APIKey: config.NewSecret("sk-test")}, providers.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer ad.CloseIdleConnections()
	e.g.current().adapters["a"] = ad
	h := hdr(HeaderCache, "no-store")
	b.ReportAllocs()
	for b.Loop() {
		if res := e.do(EndpointChatCompletions, streamReq, h); res.status != 200 {
			b.Fatalf("status %d", res.status)
		}
	}
}
