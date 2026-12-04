package controlplane

import (
	"cmp"
	"slices"

	"switchyard/internal/config"
)

// indexEndpoints indexes data's active endpoints of the database tenants
// in tenants (those the directory keeps), sorted by id; those of a
// skipped or deleted tenant are left out, as its keys are.
func (d *Directory) indexEndpoints(data *Data, tenants map[string]*config.Tenant) {
	for _, e := range data.Endpoints {
		if tenants[e.TenantID] == nil || e.Deleted() {
			continue
		}
		if d.endpoints == nil {
			d.endpoints = make(map[string][]*Endpoint)
		}
		d.endpoints[e.TenantID] = append(d.endpoints[e.TenantID], e)
	}
	for _, es := range d.endpoints {
		slices.SortFunc(es, func(a, b *Endpoint) int { return cmp.Compare(a.ID, b.ID) })
	}
}

// Endpoints returns the database tenant's active endpoints, sorted by id,
// or nil when it has none. The slice and the endpoints are shared;
// callers must not modify them. It does not allocate, so the gateway may
// call it on every request.
func (d *Directory) Endpoints(tenant string) []*Endpoint {
	if d == nil {
		return nil
	}
	return d.endpoints[tenant]
}
