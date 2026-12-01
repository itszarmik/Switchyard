package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"switchyard/internal/auth"
	"switchyard/internal/cache"
	"switchyard/internal/config"
	"switchyard/internal/reqctx"
)

// TestCoalescedStreamNotSharedWhenDowngraded: the exact cache never
// writes an auto answer routed with a budget's soft profile, because the
// key holds the profile asked for, before the downgrade (cacheTarget,
// cacheEntry; security review M4), and the JSON coalescer shares only a
// cacheable answer. The stream coalescer shares whatever the leader
// streams: a leader whose key crossed its soft threshold (downgraded to
// small) serves its downgraded stream to a follower of another key of the
// same tenant whose own route is not downgraded.
func TestCoalescedStreamNotSharedWhenDowngraded(t *testing.T) {
	e := newTierEnv(t, func(c *config.Config) {
		c.Policies[0].Cache = exactOn
		c.Tenants[0].Keys = append(c.Tenants[0].Keys, config.APIKey{ID: "k2"})
		c.Tenants[0].Budgets = []config.Budget{{
			Scope: config.BudgetScopeKey, Window: config.BudgetWindowDay, LimitUSD: mustPriceS("1"),
			SoftAt: 0.5, SoftProfile: "cheap", OnExhausted: config.BudgetBlock,
		}}
	}, nil)
	k1 := e.g.current().testScopes("t1", "k1")
	if _, err := e.store.Admit(context.Background(), k1, 600_000, e.now); err != nil {
		t.Fatal(err)
	}
	do := func(key string) exchangeResult {
		h := http.Header{}
		h.Set(HeaderDifficulty, "0.6")
		h.Set(HeaderCache, "no-store") // nothing written, so every request misses
		ann := &reqctx.Annotations{}
		ctx := reqctx.WithAnnotations(reqctx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(e.logs, nil))), ann)
		ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "t1", KeyID: key})
		x := &hdrExchange{recExchange: recExchange{body: []byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}],"stream":true}`)}, header: h}
		e.g.ChatCompletions(ctx, x)
		x.res.ann = annotations(ann)
		return x.res
	}
	// k2 alone, for reference: not downgraded.
	ref := do("k2")
	release := make(chan struct{})
	e.s.script(step{hold: release})
	var wg sync.WaitGroup
	var leader, follower exchangeResult
	wg.Go(func() { leader = do("k1") })
	waitFor(t, "the leader's call", func() bool { return e.s.inFlightNow() == 1 })
	wg.Go(func() { follower = do("k2") })
	waitFor(t, "the follower", func() bool { return e.g.cache.streams.Followers() == 1 })
	close(release)
	wg.Wait()
	t.Logf("k2 alone: model %s route %s; leader k1: model %s route %s; follower k2: model %s cache %s",
		ref.info.Model, ref.info.RouteReason, leader.info.Model, leader.info.RouteReason, follower.info.Model, follower.info.Cache)
	if leader.info.RouteReason == reasonBudgetDowngrade && follower.info.Cache == cache.StatusCoalesced && ref.info.Model != follower.info.Model {
		t.Errorf("k2 (not downgraded; alone it gets %s) was served k1's downgraded %s stream", ref.info.Model, follower.info.Model)
	}
}
