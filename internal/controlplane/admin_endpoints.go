package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"switchyard/internal/apierror"
	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/providers"
	"switchyard/internal/schema"
	"switchyard/internal/server"
)

// The admin API of tenant endpoints (DESIGN §17.3, docs/admin-api.md): a
// database tenant's own provider endpoints, checked against the egress
// policy's URL rules when they are stored, and at every connection by
// the gateway.

// Error codes and audit actions of tenant endpoints.
const (
	codeEndpointMissing  = "endpoint_not_found"
	codeEndpointsOff     = "endpoints_disabled"
	codeEndpointLimit    = "endpoint_limit"
	codeEgressDenied     = "egress_denied"
	codeModelConflict    = "model_name_conflict"
	codeEndpointUnusable = "endpoint_unreachable"

	auditEndpointCreate  = "endpoint.create"
	auditEndpointReplace = "endpoint.replace"
	auditEndpointDelete  = "endpoint.delete"
)

// Endpoint field limits.
const (
	maxBaseURLLen       = 2048
	maxUpstreamModelLen = 256
	maxEndpointTags     = 32
)

// endpointObject is an endpoint as the admin API shows it.
type endpointObject struct {
	Object         string              `json:"object"`
	ID             string              `json:"id"`
	Tenant         string              `json:"tenant"`
	Wire           string              `json:"wire"`
	BaseURL        string              `json:"base_url"`
	Auth           string              `json:"auth"`
	Timeouts       endpointTimeoutsDTO `json:"timeouts"`
	MaxConcurrency int                 `json:"max_concurrency"`
	Tags           []string            `json:"tags"`
	Models         []endpointModelJSON `json:"models"`
	// Provider is the endpoint's provider id in routing, and Credential
	// the provider of its credential ("endpoint:<id>").
	Provider           string `json:"provider"`
	CredentialProvider string `json:"credential_provider"`
	// Credential is "removed" on a replace that moved the endpoint to
	// another origin, wire or auth mode: its key was deleted and shredded
	// in the same write, and must be stored again (P17 review A5).
	Credential string `json:"credential,omitempty"`
	// Conflicts lists the endpoint's tenant-only models whose names the
	// operator has since given to a catalog model or alias: the tenant's
	// own model keeps serving that name for the tenant.
	Conflicts []string   `json:"conflicts,omitempty"`
	Status    string     `json:"status"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
	Version   int64      `json:"version"`
	// Verified is set on a create or replace with ?verify=true: the
	// endpoint answered through the egress policy.
	Verified *bool `json:"verified,omitempty"`
}

// endpointTimeoutsDTO is an endpoint's timeouts as Go durations; an
// absent one is the operator's default.
type endpointTimeoutsDTO struct {
	Connect    string `json:"connect,omitempty"`
	FirstToken string `json:"first_token,omitempty"`
	Idle       string `json:"idle,omitempty"`
	Total      string `json:"total,omitempty"`
}

// endpointBody is the body of POST /admin/v1/tenants/{id}/endpoints, and
// of PUT, which replaces the whole endpoint (id excluded).
type endpointBody struct {
	ID             string              `json:"id"`
	Wire           string              `json:"wire"`
	BaseURL        string              `json:"base_url"`
	Auth           string              `json:"auth"`
	Timeouts       endpointTimeoutsDTO `json:"timeouts"`
	MaxConcurrency int                 `json:"max_concurrency"`
	Tags           []string            `json:"tags"`
	Models         []endpointModelJSON `json:"models"`
}

func (a *Admin) endpointObjectOf(e *Endpoint, cat *catalog.Catalog) endpointObject {
	o := endpointObject{
		Object: "endpoint", ID: e.ID, Tenant: e.TenantID, Wire: e.Wire, BaseURL: e.BaseURL, Auth: e.Auth,
		Timeouts: endpointTimeoutsDTO{
			Connect: durText(e.Timeouts.Connect), FirstToken: durText(e.Timeouts.FirstToken),
			Idle: durText(e.Timeouts.Idle), Total: durText(e.Timeouts.Total),
		},
		MaxConcurrency: e.MaxConcurrency, Tags: slices.Clone(e.Tags), Models: endpointModelsToJSON(e.Models),
		Provider: e.ProviderID(), CredentialProvider: EndpointProvider(e.ID),
		Status: credentialActive, CreatedAt: timePtr(e.CreatedAt), UpdatedAt: timePtr(e.UpdatedAt),
		DeletedAt: timePtr(e.DeletedAt), Version: e.Version,
	}
	if o.Tags == nil {
		o.Tags = []string{}
	}
	if e.Deleted() {
		o.Status = credentialDeleted
	}
	if cat != nil {
		for i := range e.Models {
			n := e.Models[i].Name
			if n == "" {
				continue
			}
			_, virtual := cat.VirtualTarget(n)
			if _, err := cat.Resolve(n); err == nil || virtual {
				o.Conflicts = append(o.Conflicts, "model "+n+" shadows catalog model or alias "+n)
			}
		}
	}
	return o
}

// catalog returns the catalog of the configuration in force, or nil when
// it cannot be built (validation guarantees it can).
func (a *Admin) catalog() *catalog.Catalog {
	cat, err := catalog.New(a.o.Config())
	if err != nil {
		return nil
	}
	return cat
}

// durText formats a timeout, "" for unset.
func durText(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

// endpointError maps a store error of an endpoint to its answer.
func endpointError(r *http.Request, err error) adminError {
	switch {
	case errors.Is(err, ErrNotFound):
		return adminError{status: http.StatusNotFound, code: codeEndpointMissing, message: "The endpoint does not exist."}
	case errors.Is(err, ErrLimit):
		return adminError{status: http.StatusConflict, code: codeEndpointLimit,
			message: "The tenant has as many endpoints as the gateway allows (control_plane.endpoints.max_per_tenant); delete one first."}
	}
	return storeError(r, err, "endpoint")
}

// endpointsOff is the answer to an endpoint write with endpoints off.
var endpointsOff = adminError{status: http.StatusNotFound, code: codeEndpointsOff,
	message: "Tenant endpoints are disabled (control_plane.endpoints.enabled is false)."}

// endpointTarget checks an endpoint request's path, as credentialTarget
// does: the tenant is the actor's (404 otherwise) and a database tenant
// (409 read_only_source: the operator declares a configuration tenant's
// providers in the file); ep, when asked for, is a valid id.
func (a *Admin) endpointTarget(r *http.Request, withEndpoint bool) (tenant, ep string, attrs []slog.Attr, e *adminError) {
	tenant, attrs = pathID(r, "tenant")
	if !inScope(r, tenant) {
		nf := storeError(r, ErrNotFound, "tenant")
		return "", "", attrs, &nf
	}
	if withEndpoint {
		ep = r.PathValue("endpoint")
		if !config.ValidID(ep) {
			nf := endpointError(r, ErrNotFound)
			return "", "", attrs, &nf
		}
		attrs = append(attrs, slog.String("endpoint_id", ep))
	}
	if configTenant(a.o.Config(), tenant) != nil {
		ro := readOnly("tenant")
		ro.message = "The tenant comes from the configuration file: declare its providers there (providers, models) and reload."
		return "", "", attrs, &ro
	}
	return tenant, ep, attrs, nil
}

// endpointWritable refuses an endpoint write without a store, with
// endpoints off, or while the control plane cannot vouch for a write.
func (a *Admin) endpointWritable() *adminError {
	switch {
	case a.o.Store == nil:
		return &disabled
	case !a.o.Config().ControlPlane.Endpoints.Enabled || a.o.Egress == nil:
		return &endpointsOff
	}
	return a.writable()
}

func (a *Admin) listEndpoints(w http.ResponseWriter, r *http.Request) {
	tenant, _, _, e := a.endpointTarget(r, false)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, err := a.o.Store.GetTenant(ctx, tenant); err != nil {
		fail(w, r, "", storeError(r, err, "tenant"))
		return
	}
	rows, err := a.o.Store.ListEndpoints(ctx, tenant, Page{After: p.After, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
	if err != nil {
		fail(w, r, "", endpointError(r, err))
		return
	}
	items := make([]endpointObject, 0, len(rows))
	cat := a.catalog()
	for i := range rows {
		items = append(items, a.endpointObjectOf(&rows[i], cat))
	}
	more := len(items) > p.Limit
	if more {
		items = items[:p.Limit]
	}
	list(w, items, more, func(o *endpointObject) string { return o.ID })
}

func (a *Admin) getEndpoint(w http.ResponseWriter, r *http.Request) {
	tenant, id, _, e := a.endpointTarget(r, true)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	ep, err := a.o.Store.GetEndpoint(ctx, tenant, id)
	if err != nil {
		fail(w, r, "", endpointError(r, err))
		return
	}
	writeJSON(w, http.StatusOK, a.endpointObjectOf(&ep, a.catalog()), ep.Version)
}

func (a *Admin) createEndpoint(w http.ResponseWriter, r *http.Request) {
	a.writeEndpoint(w, r, false)
}

func (a *Admin) replaceEndpoint(w http.ResponseWriter, r *http.Request) {
	a.writeEndpoint(w, r, true)
}

// writeEndpoint serves a create (POST) or a replace (PUT, with If-Match).
func (a *Admin) writeEndpoint(w http.ResponseWriter, r *http.Request, replace bool) {
	action := auditEndpointCreate
	if replace {
		action = auditEndpointReplace
	}
	tenantID, id, attrs, e := a.endpointTarget(r, replace)
	if e == nil {
		e = a.endpointWritable()
	}
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	want, e := verifyParam(r)
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, action, storeError(r, ErrVersionMismatch, "endpoint"), attrs...)
		return
	}
	var body endpointBody
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	if replace {
		if body.ID != "" && body.ID != id {
			fail(w, r, action, adminError{status: http.StatusBadRequest, code: codeImmutable, param: "id", message: "id cannot be changed."}, attrs...)
			return
		}
		body.ID = id
	} else if body.ID == "" {
		var err error
		if body.ID, err = randomID("ep_"); err != nil {
			fail(w, r, action, endpointError(r, err), attrs...)
			return
		}
	}
	if e := tenantKeyFields(r, body.Tags != nil, false, false); e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	ep, e := a.checkEndpoint(tenantID, &body)
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	if !replace {
		attrs = append(attrs, slog.String("endpoint_id", ep.ID))
	}
	attrs = append(attrs, slog.String("wire", ep.Wire), slog.String("auth", ep.Auth), slog.Int("models", len(ep.Models)))
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, e := a.tenantOf(ctx, r, a.o.Config(), tenantID); e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	if replace {
		cur, err := a.o.Store.GetEndpoint(ctx, tenantID, id)
		switch {
		case err != nil:
			fail(w, r, action, endpointError(r, err), attrs...)
			return
		case cur.Deleted():
			fail(w, r, action, storeError(r, ErrDeleted, "endpoint"), attrs...)
			return
		case ifv != 0 && cur.Version != ifv:
			fail(w, r, action, storeError(r, ErrVersionMismatch, "endpoint"), attrs...)
			return
		}
	}
	verified, e := a.verifyEndpoint(w, r, tenantID, &ep, want)
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	var (
		out     Endpoint
		err     error
		rebound bool
	)
	if replace {
		operator := server.ActorFrom(r.Context()).Operator()
		out, err = a.o.Store.UpdateEndpoint(ctx, tenantID, id, ifv, func(cur *Endpoint) error {
			cur.Wire, cur.BaseURL, cur.Auth, cur.Timeouts = ep.Wire, ep.BaseURL, ep.Auth, ep.Timeouts
			cur.MaxConcurrency, cur.Models = ep.MaxConcurrency, ep.Models
			// Tags are the operator's: a tenant token's replace keeps the
			// row's own, as the write reads them (P17 review B2).
			if operator {
				cur.Tags = ep.Tags
			}
			return nil
		})
	} else {
		out, err = a.o.Store.CreateEndpoint(ctx, ep, a.o.Config().ControlPlane.Endpoints.MaxPerTenant)
	}
	if err != nil {
		fail(w, r, action, endpointError(r, err), attrs...)
		return
	}
	// What the write itself reports: whether it shredded the key.
	rebound = out.KeyRemoved
	if rebound {
		attrs = append(attrs, slog.Bool("credential_removed", true))
		if a.o.Forget != nil {
			a.forgetEndpointKeys(ctx, tenantID, id)
		}
	}
	server.Audit(r, action, server.AuditOK, append(attrs, slog.Bool("verified", verified != nil), slog.Int64("version", out.Version))...)
	a.applied(w, r)
	status := http.StatusOK
	if !replace {
		status = http.StatusCreated
		w.Header().Set("Location", "/admin/v1/tenants/"+tenantID+"/endpoints/"+out.ID)
	}
	o := a.endpointObjectOf(&out, a.catalog())
	o.Verified = verified
	if rebound {
		o.Credential = "removed"
	}
	writeJSON(w, status, o, out.Version)
}

func (a *Admin) deleteEndpoint(w http.ResponseWriter, r *http.Request) {
	tenantID, id, attrs, e := a.endpointTarget(r, true)
	if e == nil && a.o.Store == nil {
		e = &disabled
	}
	if e == nil {
		e = a.writable()
	}
	if e != nil {
		fail(w, r, auditEndpointDelete, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditEndpointDelete, storeError(r, ErrVersionMismatch, "endpoint"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	if _, err := a.o.Store.GetEndpoint(ctx, tenantID, id); err != nil {
		fail(w, r, auditEndpointDelete, endpointError(r, err), attrs...)
		return
	}
	// The endpoint's credential, if any, is deleted and shredded in the
	// same write.
	cred, _ := a.o.Store.ListCredentials(ctx, tenantID, Page{Limit: 1000})
	ep, err := a.o.Store.DeleteEndpoint(ctx, tenantID, id, ifv)
	if err != nil {
		fail(w, r, auditEndpointDelete, endpointError(r, err), attrs...)
		return
	}
	if a.o.Forget != nil {
		for _, c := range cred {
			if c.Provider == EndpointProvider(id) {
				a.o.Forget(c.TenantID, c.ID)
			}
		}
	}
	server.Audit(r, auditEndpointDelete, server.AuditOK, append(attrs, slog.Int64("version", ep.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.endpointObjectOf(&ep, nil), ep.Version)
}

// forgetEndpointKeys drops, from this replica's cache, the plaintext of the
// tenant's credentials of endpoint id that a write deleted.
func (a *Admin) forgetEndpointKeys(ctx context.Context, tenant, id string) {
	rows, err := a.o.Store.ListCredentials(ctx, tenant, Page{Limit: 1000, IncludeDeleted: true})
	if err != nil {
		return
	}
	for _, c := range rows {
		if c.Provider == EndpointProvider(id) && c.Deleted() {
			a.o.Forget(c.TenantID, c.ID)
		}
	}
}

// invalidEndpoint is a 400 invalid_value on param.
func invalidEndpoint(param, msg string) *adminError {
	return &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: param, message: msg}
}

// nativeAuth is each wire's own auth mode, the default.
var nativeAuth = map[string]string{WireOpenAI: AuthBearer, WireAnthropic: AuthXAPIKey, WireGemini: AuthXGoogAPIKey}

// authAllowed reports whether auth is a mode of wire: its own header,
// bearer, api-key or none.
func authAllowed(wire, auth string) bool {
	switch auth {
	case AuthBearer, AuthAPIKey, AuthNone:
		return true
	}
	return auth == nativeAuth[wire]
}

// checkEndpoint validates an endpoint body for tenant and returns the
// endpoint, with defaults applied: the wire's own auth.
func (a *Admin) checkEndpoint(tenant string, b *endpointBody) (Endpoint, *adminError) {
	cfg := a.o.Config()
	ec := &cfg.ControlPlane.Endpoints
	ep := Endpoint{ID: b.ID, TenantID: tenant, Wire: b.Wire, BaseURL: b.BaseURL, Auth: b.Auth, MaxConcurrency: b.MaxConcurrency, Tags: slices.Clone(b.Tags)}
	if !config.ValidID(ep.ID) {
		return ep, invalidEndpoint("id", "id must be 1 to 63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit.")
	}
	if nativeAuth[ep.Wire] == "" {
		return ep, invalidEndpoint("wire", "wire must be openai, anthropic or gemini.")
	}
	if ep.Auth == "" {
		ep.Auth = nativeAuth[ep.Wire]
	}
	if !authAllowed(ep.Wire, ep.Auth) {
		return ep, invalidEndpoint("auth", "auth must be "+nativeAuth[ep.Wire]+" (the wire's own header), bearer, api-key or none.")
	}
	if ep.BaseURL == "" || len(ep.BaseURL) > maxBaseURLLen {
		return ep, invalidEndpoint("base_url", fmt.Sprintf("base_url is required, at most %d characters.", maxBaseURLLen))
	}
	if d := a.o.Egress.CheckURL(ep.BaseURL); d != nil {
		return ep, &adminError{status: http.StatusBadRequest, code: codeEgressDenied, param: "base_url",
			message: "The gateway's egress policy refuses this base_url (" + string(d.Reason) + "): it must be https:// on an allowed port, " +
				"name a public host (not localhost, an .internal or .local name, or a private, loopback or link-local address), and carry no credentials, query or fragment."}
	}
	var err error
	t := &ep.Timeouts
	for _, f := range []struct {
		name string
		text string
		dst  *time.Duration
		max  config.Duration
	}{
		{"connect", b.Timeouts.Connect, &t.Connect, ec.Timeouts.Connect},
		{"first_token", b.Timeouts.FirstToken, &t.FirstToken, ec.Timeouts.FirstToken},
		{"idle", b.Timeouts.Idle, &t.Idle, ec.Timeouts.Idle},
		{"total", b.Timeouts.Total, &t.Total, ec.Timeouts.Total},
	} {
		if f.text == "" {
			continue
		}
		if *f.dst, err = time.ParseDuration(f.text); err != nil || *f.dst <= 0 || *f.dst > f.max.Std() {
			return ep, invalidEndpoint("timeouts."+f.name, "timeouts."+f.name+" must be a positive duration such as \"30s\", at most "+f.max.String()+" (the operator's maximum).")
		}
	}
	if m := ec.MaxConcurrency.Max; ep.MaxConcurrency < 0 || m > 0 && ep.MaxConcurrency > m {
		return ep, invalidEndpoint("max_concurrency", fmt.Sprintf("max_concurrency must be between 0 (the operator's default) and %d.", max(m, 0)))
	}
	if len(ep.Tags) > maxEndpointTags {
		return ep, invalidEndpoint("tags", fmt.Sprintf("at most %d tags.", maxEndpointTags))
	}
	for i, tag := range ep.Tags {
		if !config.ValidTag(tag) {
			return ep, invalidEndpoint(fmt.Sprintf("tags[%d]", i), "tags must be [a-z0-9_-], starting with a letter or digit.")
		}
	}
	if len(b.Models) == 0 || len(b.Models) > ec.MaxModels {
		return ep, invalidEndpoint("models", fmt.Sprintf("models must list 1 to %d models (control_plane.endpoints.max_models).", ec.MaxModels))
	}
	models, perr := endpointModelsFromJSON(b.Models)
	if perr != nil {
		var fe *fieldError
		if errors.As(perr, &fe) {
			return ep, invalidEndpoint(fe.path, fe.Error())
		}
		return ep, invalidEndpoint("models", perr.Error())
	}
	cat, cerr := catalog.New(cfg)
	if cerr != nil {
		return ep, &adminError{status: http.StatusInternalServerError, errType: apierror.TypeServer, code: "internal_error", message: "Could not read the catalog."}
	}
	seen := map[string]bool{}
	for i := range models {
		if e := checkEndpointModel(cat, ep.Wire, fmt.Sprintf("models[%d]", i), &models[i]); e != nil {
			return ep, e
		}
		if name := models[i].ModelName(); seen[name] {
			return ep, invalidEndpoint(fmt.Sprintf("models[%d]", i), "the endpoint lists the model "+name+" twice.")
		} else {
			seen[name] = true
		}
	}
	ep.Models = models
	return ep, nil
}

// checkEndpointModel validates one endpoint model against the catalog.
func checkEndpointModel(cat *catalog.Catalog, wire, base string, m *EndpointModel) *adminError {
	switch {
	case (m.Serves == "") == (m.Name == ""):
		return invalidEndpoint(base, "each model sets exactly one of serves (a catalog model the endpoint also serves) and name (a model of the tenant's own).")
	case m.UpstreamModel == "" || len(m.UpstreamModel) > maxUpstreamModelLen || strings.ContainsFunc(m.UpstreamModel, func(r rune) bool { return r <= ' ' || r == 0x7f }):
		return invalidEndpoint(base+".upstream_model", fmt.Sprintf("upstream_model is required: the model name the endpoint expects, 1 to %d printable characters without spaces.", maxUpstreamModelLen))
	case m.ContextWindow < 0 || m.MaxOutputTokens < 0:
		return invalidEndpoint(base, "context_window and max_output_tokens must not be negative.")
	}
	if !UpstreamModelPathSafe(wire, m.UpstreamModel) {
		return invalidEndpoint(base+".upstream_model", "on the gemini wire, upstream_model goes into the request's URL path: it may not contain \"..\" or a '/' other than a single leading \"models/\".")
	}

	for _, p := range []struct {
		name string
		v    config.Price
	}{{"input", m.Pricing.Input}, {"output", m.Pricing.Output}, {"cached_input", m.Pricing.CachedInput}, {"cache_write", m.Pricing.CacheWrite}} {
		if p.v.IsSet() && p.v.Float64() < 0 {
			return invalidEndpoint(base+".pricing."+p.name, "prices must not be negative.")
		}
	}
	for i, c := range m.Capabilities {
		if !schema.Capability(c).Known() {
			return invalidEndpoint(fmt.Sprintf("%s.capabilities[%d]", base, i), "unknown capability "+fmt.Sprintf("%q", c)+".")
		}
	}
	if m.Serves != "" {
		res, err := cat.Resolve(m.Serves)
		if err != nil || res.Pinned || res.Alias != "" || res.Model.Type != config.ModelTypeChat {
			return invalidEndpoint(base+".serves", "serves must be the id of a chat model of the catalog (not an alias or a model@provider).")
		}
		if m.ContextWindow != 0 || m.MaxOutputTokens != 0 {
			return invalidEndpoint(base, "a served model has its catalog model's context_window and max_output_tokens; leave them out.")
		}
		for i, c := range m.Capabilities {
			if !res.Model.Capabilities.Has(schema.Capability(c)) {
				return invalidEndpoint(fmt.Sprintf("%s.capabilities[%d]", base, i), "a served model's capabilities may only narrow its catalog model's, which lacks "+c+".")
			}
		}
		return nil
	}
	if !config.ValidModelID(m.Name) || strings.ContainsAny(m.Name, "@/") {
		return invalidEndpoint(base+".name", "name must be 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' and '-', starting with a letter or digit; no '/', which policy globs over deployment ids never match across (upstream_model may contain one).")
	}
	_, virtual := cat.VirtualTarget(m.Name)
	if _, err := cat.Resolve(m.Name); err == nil || virtual || catalog.IsVirtual(m.Name) || strings.HasPrefix(m.Name, "auto") {
		return &adminError{status: http.StatusConflict, code: codeModelConflict, param: base + ".name",
			message: "name is a catalog model, an alias or a reserved name (auto…); a tenant's own model may not shadow it. Use serves to add the endpoint to a catalog model."}
	}
	return nil
}

// verifyEndpoint checks, when asked to, that ep answers its models list
// through the egress policy, before anything is stored. It verifies the
// endpoint, not a key: a key is verified with its credential
// (?verify=true there), so an authentication refusal here still shows
// the endpoint is reachable. An endpoint the policy refuses at
// resolution or dial time, or that cannot be reached, gets the same 502
// endpoint_unreachable, so the API reveals nothing of the operator's
// network.
func (a *Admin) verifyEndpoint(w http.ResponseWriter, r *http.Request, tenant string, ep *Endpoint, want bool) (*bool, *adminError) {
	if !want {
		return nil, nil
	}
	if a.o.VerifyEndpoint == nil {
		return nil, &adminError{status: http.StatusBadGateway, errType: apierror.TypeServer, code: codeVerificationFailed, param: "verify",
			message: "This gateway cannot verify endpoints; retry without ?verify=true."}
	}
	if e, ok := a.verifyAllowed(w, tenant); !ok {
		return nil, e
	}
	ctx, cancel := context.WithTimeout(r.Context(), verifyTimeout)
	defer cancel()
	err := a.o.VerifyEndpoint(ctx, ep, "")
	var pe *providers.Error
	if err == nil || errors.As(err, &pe) && pe.Kind == providers.KindAuth {
		ok := true
		return &ok, nil
	}
	return nil, unreachable()
}

// unreachable is the answer to an endpoint that could not be reached, for
// whatever reason (DNS, the egress policy at dial time, TLS, a timeout).
func unreachable() *adminError {
	return &adminError{status: http.StatusBadGateway, errType: apierror.TypeServer, code: codeEndpointUnusable,
		message: "The endpoint could not be reached, or did not answer its model list; nothing was stored. Check its base_url, or create it without ?verify=true."}
}

// endpointOfCredential returns the endpoint a credential's provider names
// ("endpoint:<id>"), which must be one of the tenant's active endpoints
// with an auth mode that sends a key.
func (a *Admin) endpointOfCredential(ctx context.Context, r *http.Request, tenant, provider string) (*Endpoint, *adminError) {
	id, ok := EndpointOf(provider)
	if !ok {
		return nil, nil
	}
	bad := &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "provider",
		message: "provider endpoint:<id> must name one of the tenant's endpoints, whose auth sends a key (not none)."}
	if !config.ValidID(id) {
		return nil, bad
	}
	ep, err := a.o.Store.GetEndpoint(ctx, tenant, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, bad
	case err != nil:
		e := endpointError(r, err)
		return nil, &e
	case ep.Deleted() || ep.Auth == AuthNone:
		return nil, bad
	}
	return &ep, nil
}
