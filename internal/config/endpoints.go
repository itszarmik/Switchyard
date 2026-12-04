package config

import (
	"fmt"
	"slices"
	"strings"

	"switchyard/internal/egress"
)

// Tenant endpoints (DESIGN §17.3): control_plane.endpoints, the egress
// policy, control_plane.credentials.max_concurrency and the policies'
// tenant_endpoints.

// Values of a policy's tenant_endpoints.
const (
	TenantEndpointsAllow = "allow"
	TenantEndpointsDeny  = "deny"
)

// Tenant endpoint limits' defaults.
const (
	// DefaultEndpointsPerTenant is control_plane.endpoints.max_per_tenant.
	DefaultEndpointsPerTenant = 10
	// DefaultEndpointModels is control_plane.endpoints.max_models.
	DefaultEndpointModels = 20
	// MaxEndpointsPerTenant and MaxEndpointModels bound what an operator
	// may allow: each endpoint holds a connection pool and health state
	// per replica.
	MaxEndpointsPerTenant = 100
	MaxEndpointModels     = 200
)

// Metric labels that stand for every tenant endpoint, tenant-only model
// and tenant credential (DESIGN §17.3); no provider or model may have one
// as its id, or its series would merge with the tenants'.
const (
	LabelTenantEndpoint   = "tenant_endpoint"
	LabelTenantModel      = "tenant_model"
	LabelTenantCredential = "tenant_credential" //nolint:gosec // G101: a label, not a credential
)

// ReservedMetricLabel reports whether id is one of the tenant metric
// buckets.
func ReservedMetricLabel(id string) bool {
	return id == LabelTenantEndpoint || id == LabelTenantModel || id == LabelTenantCredential
}

// DefaultEndpointConcurrency is the default of
// control_plane.endpoints.max_concurrency.default: an endpoint's in-flight
// requests per replica when the tenant sets none.
const DefaultEndpointConcurrency = 32

// DefaultEndpointResponseBytes is control_plane.endpoints.max_response_bytes.
const DefaultEndpointResponseBytes = 64 << 20

// applyEndpointDefaults fills control_plane.endpoints's defaults and
// control_plane.policies' tenant_endpoints.
func applyEndpointDefaults(c *Config) {
	e := &c.ControlPlane.Endpoints
	setDefault(&e.MaxPerTenant, DefaultEndpointsPerTenant)
	setDefault(&e.MaxModels, DefaultEndpointModels)
	if e.MaxConcurrency.Default == 0 {
		e.MaxConcurrency.Default = DefaultEndpointConcurrency
		if m := e.MaxConcurrency.Max; m > 0 && m < DefaultEndpointConcurrency {
			e.MaxConcurrency.Default = m
		}
	}
	setDefault(&e.MaxResponseBytes, ByteSize(DefaultEndpointResponseBytes))
	t := &e.Timeouts
	setDefault(&t.Connect, Duration(defaultConnectTimeout))
	setDefault(&t.FirstToken, Duration(defaultFirstTokenTimeout))
	setDefault(&t.Idle, Duration(defaultIdleChunkTimeout))
	setDefault(&t.Total, Duration(defaultTotalTimeout))
	if len(e.Egress.AllowedPorts) == 0 {
		e.Egress.AllowedPorts = []int{egress.DefaultPort}
	}
	for i := range c.Policies {
		setDefault(&c.Policies[i].TenantEndpoints, TenantEndpointsAllow)
	}
}

// EgressConfig returns the egress policy's settings as package egress
// takes them.
func (e *Egress) EgressConfig() egress.Config {
	return egress.Config{
		AllowCIDRs:   slices.Clone(e.AllowCIDRs),
		DenyCIDRs:    slices.Clone(e.DenyCIDRs),
		AllowHosts:   slices.Clone(e.AllowHosts),
		AllowedPorts: slices.Clone(e.AllowedPorts),
		AllowHTTP:    e.AllowHTTP,
	}
}

// validateEndpoints checks control_plane.endpoints, the egress policy,
// control_plane.credentials.max_concurrency and every policy's
// tenant_endpoints.
func (st *loadState) validateEndpoints(c *Config) {
	for i := range c.Policies {
		p := &c.Policies[i]
		if p.TenantEndpoints != "" {
			st.checkOneOf(indexPath("policies", i)+".tenant_endpoints", p.TenantEndpoints, TenantEndpointsAllow, TenantEndpointsDeny)
		}
	}
	st.checkConcurrencyLimit("control_plane.credentials.max_concurrency", c.ControlPlane.Credentials.MaxConcurrency)

	e := &c.ControlPlane.Endpoints
	base := "control_plane.endpoints"
	if e.Enabled && !c.ControlPlane.Enabled {
		st.errorAt(base+".enabled", "requires control_plane.enabled: tenant endpoints are stored in the control plane's database")
	}
	if e.MaxPerTenant < 1 || e.MaxPerTenant > MaxEndpointsPerTenant {
		st.errorAt(base+".max_per_tenant", fmt.Sprintf("must be between 1 and %d, got %d", MaxEndpointsPerTenant, e.MaxPerTenant))
	}
	if e.MaxModels < 1 || e.MaxModels > MaxEndpointModels {
		st.errorAt(base+".max_models", fmt.Sprintf("must be between 1 and %d, got %d", MaxEndpointModels, e.MaxModels))
	}
	st.checkConcurrencyLimit(base+".max_concurrency", e.MaxConcurrency)
	if l := e.LoopID; l != "" && (len(l) > 128 || strings.ContainsFunc(l, func(r rune) bool { return r <= ' ' || r > '~' })) {
		st.errorAt(base+".loop_id", "must be 1 to 128 printable ASCII characters without spaces")
	}
	if e.MaxResponseBytes < 1<<20 {
		st.errorAt(base+".max_response_bytes", "must be at least 1MiB")
	}
	t := &e.Timeouts
	st.checkPositive(base+".timeouts.connect", t.Connect)
	st.checkPositive(base+".timeouts.first_token", t.FirstToken)
	st.checkPositive(base+".timeouts.idle", t.Idle)
	st.checkPositive(base+".timeouts.total", t.Total)
	for _, p := range egress.Check(e.Egress.EgressConfig()) {
		st.errorAt(base+".egress."+p.Path, p.Message)
	}
	if e.Egress.AllowHTTP {
		st.warnAt(base+".egress.allow_http", "lets tenants' requests and keys travel unencrypted; allow it only for networks you trust, such as a VPC range in allow_cidrs")
	}
}

// checkConcurrencyLimit checks a default and cap of tenants'
// max_concurrency: neither negative, and the default within the cap.
func (st *loadState) checkConcurrencyLimit(base string, l ConcurrencyLimit) {
	if l.Default < 0 {
		st.errorAt(base+".default", fmt.Sprintf("must not be negative, got %d", l.Default))
	}
	if l.Max < 0 {
		st.errorAt(base+".max", fmt.Sprintf("must not be negative, got %d", l.Max))
	}
	if l.Max > 0 && l.Default > l.Max {
		st.errorAt(base+".default", fmt.Sprintf("must be at most max (%d), got %d", l.Max, l.Default))
	}
}

// ValidModelID reports whether id follows a catalog model id's rules
// (models[].id), which a tenant-only model's name follows too: 1 to 128
// characters from [A-Za-z0-9._:/-], starting with a letter or digit.
func ValidModelID(id string) bool { return modelIDRE.MatchString(id) }

// ValidTag reports whether t follows a tag's rules: [a-z0-9_-], starting
// with a letter or digit.
func ValidTag(t string) bool { return tagRE.MatchString(t) }
