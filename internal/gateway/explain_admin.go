package gateway

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/textproto"

	"switchyard/internal/apierror"
	"switchyard/internal/server"
)

// The operator's explain on the live gateway (review round 2, C1):
// POST /admin/v1/explain explains a request as a key or tenant of the
// directory in force would send it, with the policies in force.

// auditExplain is the audit action of POST /admin/v1/explain.
const auditExplain = "route.explain"

// adminExplainRequest is the body of POST /admin/v1/explain.
type adminExplainRequest struct {
	// Tenant is the tenant to explain as; a tenant admin token's own when
	// it leaves it out.
	Tenant string `json:"tenant"`
	// Key is the key of Tenant to explain as, or "" for a caller of the
	// tenant without key settings or budgets.
	Key string `json:"key"`
	// Headers are the request headers, such as the X-Switchyard-* policy
	// headers and the tags header.
	Headers map[string]string `json:"headers"`
	// Request is the chat completions or Responses request body.
	Request json.RawMessage `json:"request"`
}

// AdminExplainHandler serves POST /admin/v1/explain: the explanation the
// explain endpoint gives, for a request from the key (or a caller of the
// tenant) the body names, routed by the directory and the policies in
// force on this replica, calling no upstream and charging nothing. The
// operator gets the full rule trace, every rule's failing condition
// (as `switchyard route explain` gives offline); a tenant admin token may
// explain only its own tenant's keys, and gets the explain endpoint's
// view: the conditions of its own tenant's rules, the operator's rules by
// name and outcome only. An unknown tenant or key is 400, a request the
// gateway would refuse gets the error it would answer with. It belongs on
// the admin listener, behind HandleAdminTenant. Every call writes an
// audit line (action route.explain) with the tenant and key, never the
// request.
func (g *Gateway) AdminExplainHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { g.current().adminExplain(w, r) })
}

func (g *snapshot) adminExplain(w http.ResponseWriter, r *http.Request) {
	var req adminExplainRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || !jsonObject(req.Request) {
		apierror.WriteParam(w, http.StatusBadRequest, apierror.TypeInvalidRequest, "invalid_request",
			`The body must be a JSON object {"tenant": "<tenant id>", "key": "<key id>", "headers": {"<name>": "<value>"}, "request": {<chat completions or Responses request>}}.`, "")
		server.Audit(r, auditExplain, server.AuditRejected, slog.String("reason", "invalid_body"))
		return
	}
	actor := server.ActorFrom(r.Context())
	if !actor.Operator() && req.Tenant == "" {
		req.Tenant = actor.TenantID
	}
	// One directory load: the caller, its policies, endpoints and
	// credentials. Another tenant is unknown to a tenant admin token.
	dir := g.directory()
	t, _, ok := dir.Tenant(req.Tenant)
	if !ok || req.Tenant == "" || !actor.Allows(req.Tenant) {
		apierror.WriteParam(w, http.StatusBadRequest, apierror.TypeInvalidRequest, "unknown_tenant",
			"The tenant is missing or is not configured.", "tenant")
		// An unknown id is client input; it is not logged.
		server.Audit(r, auditExplain, server.AuditRejected, slog.String("reason", "unknown_tenant"))
		return
	}
	rec := &record{tenant: req.Tenant, keyID: req.Key, caller: t}
	if req.Key != "" {
		p, ok := dir.Caller(req.Tenant, req.Key)
		if !ok {
			apierror.WriteParam(w, http.StatusBadRequest, apierror.TypeInvalidRequest, "unknown_key",
				"The tenant has no such key.", "key")
			server.Audit(r, auditExplain, server.AuditRejected, slog.String("tenant", req.Tenant), slog.String("reason", "unknown_key"))
			return
		}
		rec.caller, rec.scopes = p.Tenant, p.Budgets
	}
	header := make(http.Header, len(req.Headers))
	for k, v := range req.Headers {
		header.Add(textproto.CanonicalMIMEHeaderKey(k), v)
	}
	attrs := []slog.Attr{slog.String("tenant", req.Tenant), slog.String("key_id", req.Key), slog.Bool("full_trace", actor.Operator())}
	data, _, e := g.explain(r.Context(), rec, dir, header, req.Request, actor.Operator())
	if e != nil {
		if e.Body != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.Status)
			_, _ = w.Write(e.Body)
		} else {
			apierror.WriteParam(w, e.Status, e.Type, e.Code, e.Message, e.Param)
		}
		server.Audit(r, auditExplain, server.AuditRejected, append(attrs, slog.String("reason", e.Code))...)
		return
	}
	server.Audit(r, auditExplain, server.AuditOK, attrs...)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// jsonObject reports whether raw is a JSON object.
func jsonObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{'
}
