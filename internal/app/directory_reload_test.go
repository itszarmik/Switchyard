package app

import (
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/config"
	"switchyard/internal/controlplane"
)

// Review round 3 (reviewer B's concern): a reload builds the directory
// and primes its policies without the directory's lock, so a sync landing
// meanwhile is not blocked; the reload then builds and primes again under
// the lock, and the directory in force holds the sync's data.
func TestSetConfigRebuildsAfterConcurrentSync(t *testing.T) {
	cfg := &config.Config{Tenants: []config.Tenant{{ID: "ct"}}}
	d, err := newDirectory(cfg, prometheus.NewRegistry(), slog.New(slog.DiscardHandler), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	cfg2 := &config.Config{Tenants: []config.Tenant{{ID: "ct"}, {ID: "ct2"}}}
	primed := 0
	var committed *controlplane.Directory
	d.setConfig(cfg2, func(next *controlplane.Directory) {
		primed++
		if primed == 1 {
			// A sync lands while the reload primes, outside the lock.
			d.setData(&controlplane.Data{Version: 7, Tenants: map[string]*controlplane.Tenant{"dbt": {ID: "dbt", Version: 7}}})
		}
		committed = next
	}, func() {})
	got := d.holder.Load()
	if primed != 2 || got != committed {
		t.Fatalf("primed %d times; the directory in force is the last primed: %v", primed, got == committed)
	}
	for _, id := range []string{"ct2", "dbt"} {
		if _, _, ok := got.Tenant(id); !ok {
			t.Errorf("tenant %s missing: the reload's configuration and the sync's data are both in force", id)
		}
	}
}
