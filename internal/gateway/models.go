package gateway

import (
	"context"
	"maps"
	"slices"

	"switchyard/internal/auth"
	"switchyard/internal/config"
)

// ListModels serves GET /v1/models: every catalog model (chat and
// embedding) in config order, then the virtual models the caller may use,
// then every alias in name order, then the caller's tenant's own models
// (tenant endpoints) in name order. The virtual models are "auto" and
// "auto:<profile>" for each profile the caller's policy lets it select;
// a policy without a baseline_model allows none. The caller is the
// principal the auth middleware stored in ctx, or the default policy's
// caller without one.
func (g *snapshot) ListModels(ctx context.Context) []Model {
	models := g.catalog.Models()
	aliases := g.catalog.Aliases()
	var virtual []string
	tenant, keyID, tenantID := config.Tenant{}, "", ""
	// One directory load for the whole request: its caller, its policy
	// engine and its endpoints (review round 2).
	dir := g.directory()
	if p, ok := auth.FromContext(ctx); ok {
		keyID, tenantID = p.KeyID, p.TenantID
		if p.Tenant == nil {
			p, _ = dir.Caller(p.TenantID, p.KeyID)
		}
		if p.Tenant != nil {
			tenant = *p.Tenant
		}
	}
	eng := g.engineIn(dir)
	if profiles, err := eng.SelectableProfiles(tenant, keyID); err == nil && len(profiles) > 0 {
		virtual = append(virtual, "auto")
		for _, p := range profiles {
			virtual = append(virtual, "auto:"+p)
		}
	}
	out := make([]Model, 0, len(models)+len(virtual)+len(aliases))
	for _, m := range models {
		out = append(out, Model{ID: m.ID, Created: g.created})
	}
	for _, id := range virtual {
		out = append(out, Model{ID: id, Created: g.created})
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		out = append(out, Model{ID: name, Created: g.created})
	}
	// The caller's own tenant-only models (DESIGN §17.3), never another
	// tenant's; one that has the name of a catalog model or alias is
	// listed once.
	// A policy with tenant_endpoints: deny hides them.
	if tenantID == "" || !eng.TenantEndpointsAllowed(tenant, keyID) {
		return out
	}
	if ov, _ := g.overlayIn(dir, tenantID); ov != nil {
		for _, name := range slices.Sorted(maps.Keys(ov.models)) {
			if _, alias := aliases[name]; alias {
				continue // listed already
			}
			if _, err := g.catalog.Resolve(name); err != nil {
				out = append(out, Model{ID: name, Created: g.created})
			}
		}
	}
	return out
}
