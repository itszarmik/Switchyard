package usage

import (
	"context"
	"testing"
	"time"
)

// P16 review B20: shadow and judge calls run on the operator's keys, so a
// report grouped by credential puts their cost under the operator, on the
// request's operator overhead-only event, never under the tenant
// credential that paid for the request itself. The overhead-only event
// carries the request's status, cache status and category, so it does
// not form groups of its own on those.
func TestShadowCostIsOperatorOverhead(t *testing.T) {
	l := NewMemoryLedger()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cost, _ := ParseMoney("0.01")
	shadow, _ := ParseMoney("0.05")
	l.Record(&Event{ID: "r1", Time: now, Tenant: "acme", KeyID: "k", Endpoint: "chat", Status: 200, CacheStatus: CacheStatusMiss,
		CostKnown: true, Cost: cost, Credential: "acme/c1", Category: "general", Provider: "a", Deployment: "m@a"})
	l.Record(&Event{ID: "r1" + OperatorOverheadSuffix, Time: now, Tenant: "acme", KeyID: "k", Endpoint: "chat", Status: 200,
		CacheStatus: CacheStatusMiss, CostKnown: true, Credential: CredentialOperator, Category: "general", OverheadOnly: true})
	if err := l.RecordShadowEval(context.Background(), &ShadowEval{RequestID: "r1", Time: now, Tenant: "acme", KeyID: "k",
		Category: "general", Outcome: "equivalent", Acceptable: true, Cost: shadow}); err != nil {
		t.Fatal(err)
	}
	q := Query{From: now.Add(-time.Hour), To: now.Add(time.Hour), Tenant: "acme"}
	q.GroupBy = []string{GroupByCredential}
	rep, err := l.Report(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Groups) != 2 {
		t.Fatalf("groups %+v", rep.Groups)
	}
	for _, g := range rep.Groups {
		switch g.Key[GroupByCredential] {
		case "acme/c1":
			if !g.Totals.ShadowCostUSD.IsZero() || !g.Totals.OverheadUSD.IsZero() || !g.Totals.CostUSD.Equal(cost) || g.Totals.Requests != 1 {
				t.Errorf("tenant credential: %+v", g.Totals)
			}
			// The evaluation's verdict stays with the request.
			if q := g.Totals.Quality; len(q) == 0 || q[0].Judged != 1 {
				t.Errorf("tenant credential quality %+v", q)
			}
		case CredentialOperator:
			if !g.Totals.ShadowCostUSD.Equal(shadow) || !g.Totals.OverheadUSD.Equal(shadow) || g.Totals.Requests != 0 {
				t.Errorf("operator: %+v", g.Totals)
			}
		default:
			t.Errorf("group %v", g.Key)
		}
	}
	if !rep.Totals.ShadowCostUSD.Equal(shadow) || !rep.Totals.CostUSD.Equal(cost.Add(shadow)) {
		t.Errorf("totals %+v", rep.Totals)
	}
	for _, by := range []string{GroupByStatusClass, GroupByCacheStatus, GroupByCategory} {
		q.GroupBy = []string{by}
		rep, err := l.Report(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Groups) != 1 {
			t.Errorf("group by %s: the overhead-only event forms its own group: %+v", by, rep.Groups)
		}
	}
}
