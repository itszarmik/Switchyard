package controlplane

import (
	"errors"
	"net/http"

	"switchyard/internal/config"
	"switchyard/internal/server"
)

// Tenant admin tokens on the admin API (DESIGN §17.2): a tenant token
// reaches only the routes Routes marks Tenant, and on them only its own
// tenant's objects. Another tenant's object answers 404, exactly as a
// missing one does, so a token cannot probe what other tenants have.

// inScope reports whether the request's actor may act on tenant's
// objects: the operator always, a tenant token for its own tenant only.
func inScope(r *http.Request, tenant string) bool {
	return server.ActorFrom(r.Context()).Allows(tenant)
}

// keyInScope refuses, as missing, a tenant token's request for a key of
// another tenant, configuration keys included; it runs before anything
// else looks at the key, so the answer never tells another tenant's key
// (or a configuration key) from an unknown id. The operator's requests
// read nothing.
func (a *Admin) keyInScope(r *http.Request, id string) *adminError {
	actor := server.ActorFrom(r.Context())
	if actor.Operator() {
		return nil
	}
	if ct, _ := configKey(a.o.Config(), id); ct != nil && ct.ID != actor.TenantID && r.URL.Query().Get("source") != sourceDatabase {
		e := storeError(r, ErrNotFound, "key")
		return &e
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	k, err := a.o.Store.GetKey(ctx, id)
	if err == nil && !inScope(r, k.TenantID) {
		err = ErrNotFound
	}
	if err != nil {
		e := storeError(r, err, "key")
		return &e
	}
	return nil
}

// tenantKeyFields refuses, for a tenant token, a key write that sets what
// only the operator may: tags (which policy rules match), a policy or a
// rate limit. A tenant may set a key's id, hash and expiry.
func tenantKeyFields(r *http.Request, tags, policy, rateLimit bool) *adminError {
	if server.ActorFrom(r.Context()).Operator() {
		return nil
	}
	param := ""
	switch {
	case tags:
		param = "tags"
	case policy:
		param = "policy"
	case rateLimit:
		param = "rate_limit"
	default:
		return nil
	}
	return &adminError{status: http.StatusForbidden, code: codeForbiddenScope, param: param,
		message: "A tenant admin token cannot set " + param + "; only the operator's admin token can."}
}

// listOwnTenant serves GET /admin/v1/tenants for a tenant token: its own
// tenant, when it is on the page asked for.
func (a *Admin) listOwnTenant(w http.ResponseWriter, r *http.Request, id string, p Page) {
	var items []tenantObject
	if a.o.Store != nil && id > p.After {
		ctx, cancel := storeCtx(r)
		defer cancel()
		t, err := a.o.Store.GetTenant(ctx, id)
		switch {
		case err == nil && (p.IncludeDeleted || !t.Deleted()):
			items = append(items, a.dbTenantObject(&t))
		case err != nil && !errors.Is(err, ErrNotFound):
			fail(w, r, "", storeError(r, err, "tenant"))
			return
		}
	}
	list(w, items, false, func(t *tenantObject) string { return t.ID })
}

// byokMode is a tenant's byok mode as the admin API shows it: off for "".
func byokMode(m string) string {
	if m == "" {
		return config.BYOKOff
	}
	return m
}
