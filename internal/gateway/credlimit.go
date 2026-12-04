package gateway

import (
	"strings"
	"sync"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/controlplane"
	"switchyard/internal/health"
)

// Per-credential concurrency (DESIGN §17.3): a database credential's
// max_concurrency, bounded by the operator's default and cap
// (control_plane.credentials.max_concurrency), is the most in-flight
// attempts a replica sends with it. Its handle is held next to the
// credential's health; every attempt takes a slot (planEntry.acquire) and
// gives it back however it ends (planEntry.release). A saturated
// credential makes its deployments ineligible (credential_saturated), so
// routing moves on rather than queueing. A credential without a limit
// has no handle and costs nothing.

// credLimits are the replica's credential concurrency handles, by tenant
// and provider ("<tenant>/<provider>"): a tenant has one active credential
// per provider, and keying by provider rather than credential id keeps a
// credential deleted and created again from starting at 0 while attempts
// with the old one are in flight (P17 review B1). It is safe for
// concurrent use.
type credLimits struct {
	cfg     config.ConcurrencyLimit
	tracker *health.Tracker
	mu      sync.RWMutex
	m       map[string]*health.Provider
}

// newCredLimits returns the handles of cfg's limits.
func newCredLimits(cfg config.ConcurrencyLimit, tracker *health.Tracker) *credLimits {
	return &credLimits{cfg: cfg, tracker: tracker, m: map[string]*health.Provider{}}
}

// get returns the handle of credential key with limit n, creating it, or
// updating its limit when the credential's changed.
func (l *credLimits) get(key string, n int) *health.Provider {
	l.mu.RLock()
	p := l.m[key]
	l.mu.RUnlock()
	if p == nil {
		l.mu.Lock()
		if p = l.m[key]; p == nil {
			p = l.tracker.DetachedProvider(labelTenantCredential, n)
			l.m[key] = p
		}
		l.mu.Unlock()
	}
	if p.Max() != n {
		p.SetMax(n)
	}
	// A credential for the provider is in use again: a drop that forget
	// armed for the retired handle is canceled (P17 review B30).
	p.DisarmIdle()
	return p
}

// forget retires the handle of key, the tenant having no credential for
// the provider any more: it is dropped once no attempt holds a slot of
// it, at once or when its last attempt ends (P17 review B23). A
// credential created again for the provider meanwhile shares it until
// then, and gets a fresh handle (at 0, as nothing is in flight) after.
func (l *credLimits) forget(key string) {
	l.mu.RLock()
	p := l.m[key]
	l.mu.RUnlock()
	if p == nil {
		return
	}
	p.OnIdle(func() {
		l.mu.Lock()
		if l.m[key] == p && p.InFlight() == 0 {
			delete(l.m, key)
		}
		l.mu.Unlock()
	})
}

// credLimit returns the concurrency handle of c, or nil when it has no
// limit.
func (g *snapshot) credLimit(c *controlplane.Credential) *health.Provider {
	n := g.credLimits.cfg.Effective(c.MaxConcurrency)
	if n <= 0 {
		return nil
	}
	return g.credLimits.get(c.TenantID+"/"+c.Provider, n)
}

// ForgetCredentialLimit drops the concurrency handle of the tenant's
// credentials for provider, for the app once the tenant has none left
// for it; a handle with attempts in flight stays.
func (g *Gateway) ForgetCredentialLimit(tenant, provider string) {
	g.credLimits.forget(tenant + "/" + provider)
}

// providerLabel is a provider's metric label: "tenant_endpoint" for every
// tenant endpoint, whose id carries tenant-chosen strings.
func providerLabel(provider string) string {
	if strings.HasPrefix(provider, catalog.TenantProviderPrefix) {
		return labelTenantEndpoint
	}
	return provider
}

// deploymentLabel is a deployment's metric label: "tenant_endpoint" for
// a tenant endpoint's.
func deploymentLabel(d *catalog.Deployment) string {
	if d.TenantOwned() {
		return labelTenantEndpoint
	}
	return d.ID
}

// deploymentIDLabel is deploymentLabel for a deployment id.
func deploymentIDLabel(id string) string {
	if strings.Contains(id, "@"+catalog.TenantProviderPrefix) {
		return labelTenantEndpoint
	}
	return id
}

// modelLabel is a deployment's model metric label: the catalog model, or
// "tenant_model" for a tenant-only model.
func modelLabel(d *catalog.Deployment) string {
	if d.TenantOwned() && (len(d.Model.Deployments) == 0 || d.Model.Deployments[0].TenantOwned()) {
		return labelTenantModel
	}
	return d.Model.ID
}
