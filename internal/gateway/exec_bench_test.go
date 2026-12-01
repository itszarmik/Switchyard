package gateway

import (
	"testing"
)

// BenchmarkExecute measures a whole chat request through the executor
// against the scripted adapter, without hedging: the path every request
// without a hedging policy takes, whose allocations P15 must not raise.
func BenchmarkExecute(b *testing.B) {
	for _, stream := range []bool{false, true} {
		name := "json"
		if stream {
			name = "stream"
		}
		b.Run(name, func(b *testing.B) {
			e := newExecEnv(&testing.T{}, fastRouting(), nil)
			b.ReportAllocs()
			for b.Loop() {
				if res := e.chat(stream); res.status != 200 {
					b.Fatalf("status %d", res.status)
				}
			}
		})
	}
}

// BenchmarkCacheableStreamMiss: a streaming miss with an exact key
// (cache on, X-Switchyard-Cache: no-store so that every request misses).
func BenchmarkCacheableStreamMiss(b *testing.B) {
	e := newCacheEnv(&testing.T{}, exactOn, nil, CacheOptions{}, nil)
	h := hdr(HeaderCache, "no-store")
	b.ReportAllocs()
	for b.Loop() {
		if res := e.do(EndpointChatCompletions, streamReq, h); res.status != 200 {
			b.Fatalf("status %d", res.status)
		}
	}
}
