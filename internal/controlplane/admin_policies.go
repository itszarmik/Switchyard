package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	"switchyard/internal/server"
)

// The admin API of database policies (DESIGN §13, §17.2,
// docs/admin-api.md): operator policies under /admin/v1/policies, managed
// with the operator token, and tenant policies under
// /admin/v1/tenants/{id}/policies, managed by the operator or the
// tenant's own tokens, which can only tighten the policy the operator
// assigned to the tenant.

// Error codes and audit actions of policies.
const (
	codePolicyMissing     = "policy_not_found"
	codePoliciesOff       = "policies_disabled"
	codePolicyLimit       = "policy_limit"
	codePolicyInUse       = "policy_in_use"
	codePolicyReferenced  = "policy_id_referenced"
	codeOperatorOnly      = "operator_only_field"
	codeFeatureNotEnabled = "feature_not_enabled"
	codeBreaksChildren    = "policy_breaks_children"

	auditPolicyCreate  = "policy.create"
	auditPolicyReplace = "policy.replace"
	auditPolicyDelete  = "policy.delete"
)

// Features reports which of the gateway's features that a policy can use
// are running on this replica: they are wired at startup, so a database
// policy that needs one that is not running is refused rather than
// silently doing nothing (DESIGN §17.2).
type Features struct {
	ExactCache, SemanticCache, Shadow, PromptCacheAffinity bool
}

// policyRequest is the body of a policy create (with id, or name for a
// tenant policy) or replace (PUT, which replaces the whole policy).
type policyRequest struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	config.PolicyBody
}

// policyObject is a policy as the admin API shows it.
type policyObject struct {
	Object string `json:"object"`
	// ID is the policy's id: an operator or configuration policy's id, or
	// a tenant policy's "~<tenant>.<name>", which keys name.
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Tenant string `json:"tenant,omitempty"`
	Source string `json:"source"`
	// Policy is the policy's own fields; Flattened (on a dry run, and on
	// a read of a policy in force) every field with what it inherits.
	Policy    config.PolicyBody  `json:"policy"`
	Flattened *config.PolicyBody `json:"flattened,omitempty"`
	Chain     []string           `json:"chain,omitempty"`
	Hash      string             `json:"hash,omitempty"`
	// Skipped is why the directory in force skips the policy, if it does
	// (a reload made it invalid).
	Skipped  string   `json:"skipped,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	DryRun   bool     `json:"dry_run,omitempty"`
	// BreaksChildren lists, on a dry run of a replace, the database
	// policies that extend this one and would no longer validate (and so
	// be skipped, their tenants failing closed).
	BreaksChildren []string   `json:"breaks_children,omitempty"`
	Status         string     `json:"status"`
	CreatedAt      *time.Time `json:"created_at"`
	UpdatedAt      *time.Time `json:"updated_at"`
	DeletedAt      *time.Time `json:"deleted_at"`
	Version        int64      `json:"version"`
}

// policyObjectOf shows a database policy, with what the directory in
// force knows of it.
func (a *Admin) policyObjectOf(r *http.Request, p *Policy) policyObject {
	o := policyObject{
		Object: "policy", ID: p.ID, Tenant: p.TenantID, Source: auth.SourceDatabase, Status: statusActive,
		CreatedAt: timePtr(p.CreatedAt), UpdatedAt: timePtr(p.UpdatedAt), DeletedAt: timePtr(p.DeletedAt), Version: p.Version,
	}
	if p.TenantID != "" {
		o.Name = p.Name()
	}
	if b, err := config.DecodePolicyBody(p.Body); err == nil {
		o.Policy = b
	}
	if p.Deleted() {
		o.Status = credentialDeleted
		return o
	}
	if a.o.Directory != nil {
		set := a.o.Directory().Policies()
		if f := set.Get(p.ID); f != nil && set.rows[p.ID] != nil && set.rows[p.ID].Version == p.Version {
			o.Flattened, o.Chain = flattenedView(r, f)
			o.Hash = config.PolicyHashIn(a.o.Config(), f)
		}
		o.Skipped = set.Skipped(p.ID)
	}
	return o
}

// flattenedView returns the flattened policy f and its chain as the
// request's actor may see them: everything for the operator; for a tenant
// token, the rules it inherits from policies that are not its tenant's by
// name and source only, and the chain up to its base, so that a base
// shared by several tenants never shows one tenant's identifiers to
// another (review round 1, B4).
func flattenedView(r *http.Request, f *config.Policy) (*config.PolicyBody, []string) {
	b := config.NewPolicyBody(f, false)
	chain := f.Chain()
	actor := server.ActorFrom(r.Context())
	if actor.Operator() {
		return &b, chain
	}
	own := func(id string) bool {
		t, _, ok := config.TenantPolicyOf(id)
		return ok && t == actor.TenantID
	}
	if b.Rules != nil {
		rules := *b.Rules
		for i := range rules {
			from := f.Rules[i].From
			if from == "" && own(f.ID) || own(from) {
				continue
			}
			if from == "" {
				from = f.ID
			}
			rules[i] = config.RuleBody{Name: rules[i].Name, From: from}
		}
	}
	for i, id := range chain {
		if !own(id) {
			chain = chain[:i+1] // the base, and nothing above it
			break
		}
	}
	return &b, chain
}

// configPolicyObject shows a configuration policy, read only.
func configPolicyObject(cfg *config.Config, p *config.Policy) policyObject {
	b := config.NewPolicyBody(p, false)
	return policyObject{Object: "policy", ID: p.ID, Source: auth.SourceConfig, Policy: b, Chain: p.Chain(),
		Hash: config.PolicyHashIn(cfg, p), Status: statusActive}
}

// policyError maps a store error of a policy to its answer.
func policyError(r *http.Request, err error) adminError {
	var inUse *InUseError
	var refd *ReferencedError
	switch {
	case errors.As(err, &refd):
		return adminError{status: http.StatusConflict, code: codePolicyReferenced, param: "id",
			message: "The id is already named by " + strings.TrimPrefix(refd.Error(), "controlplane: the policy id is already referenced by ") +
				", which would route by this policy from now on. Point them elsewhere first, or repeat with ?adopt=true to give them this policy."}
	case errors.Is(err, ErrNotFound):
		return adminError{status: http.StatusNotFound, code: codePolicyMissing, message: "The policy does not exist."}
	case errors.Is(err, ErrLimit):
		return adminError{status: http.StatusConflict, code: codePolicyLimit,
			message: "There are as many policies as the gateway allows (control_plane.policies.max_per_tenant, or max_operator for operator policies); delete one first."}
	case errors.As(err, &inUse):
		return adminError{status: http.StatusConflict, code: codePolicyInUse,
			message: "The policy is in use by " + strings.TrimPrefix(inUse.Error(), "controlplane: the policy is in use by ") + "; point them elsewhere first."}
	case errors.Is(err, ErrUnknownPolicy):
		return adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "extends",
			message: "extends names a policy that does not exist or is out of scope (another tenant's policy, or a tenant policy above an operator policy)."}
	case errors.Is(err, ErrPolicyCycle):
		return adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "extends",
			message: fmt.Sprintf("extends would form a cycle, or a chain more than %d deep.", config.MaxExtendsDepth)}
	}
	return storeError(r, err, "policy")
}

// policiesOff is the answer to a policy write with database policies off.
var policiesOff = adminError{status: http.StatusNotFound, code: codePoliciesOff,
	message: "Database policies are disabled (control_plane.policies.enabled is false): only the configuration's policies are in force, and the database's can only be listed, read and deleted."}

// policyWritable refuses a policy write without a store, with database
// policies off, or while the control plane cannot vouch for a write.
func (a *Admin) policyWritable() *adminError {
	switch {
	case a.o.Store == nil:
		return &disabled
	case !a.o.Config().ControlPlane.Policies.Enabled:
		return &policiesOff
	}
	return a.writable()
}

// storeWritable refuses a write without a store, or while the control
// plane cannot vouch for a write.
func (a *Admin) storeWritable() *adminError {
	if a.o.Store == nil {
		return &disabled
	}
	return a.writable()
}

// policyTarget resolves the policy a request addresses: an operator
// policy (tenant "") from {policy}, or a tenant's policy from {id} and
// {policy}, whose tenant must be the actor's (404 otherwise) and a
// database tenant (409 read_only_source). withPolicy says whether the
// path names one; id is then its full id.
func (a *Admin) policyTarget(r *http.Request, tenantScoped, withPolicy bool) (tenant, id string, attrs []slog.Attr, e *adminError) {
	if tenantScoped {
		tenant, attrs = pathID(r, "tenant")
		if !inScope(r, tenant) {
			nf := storeError(r, ErrNotFound, "tenant")
			return "", "", attrs, &nf
		}
		if configTenant(a.o.Config(), tenant) != nil {
			ro := readOnly("tenant")
			ro.message = "The tenant comes from the configuration file: its policy is the configuration's; database policies belong to database tenants."
			return "", "", attrs, &ro
		}
	}
	if withPolicy {
		name := r.PathValue("policy")
		if !config.ValidID(name) {
			nf := policyError(r, ErrNotFound)
			return "", "", attrs, &nf
		}
		id = name
		if tenantScoped {
			id = config.TenantPolicyID(tenant, name)
		}
		attrs = append(attrs, slog.String("policy_id", id))
	}
	return tenant, id, attrs, nil
}

func (a *Admin) listOperatorPolicies(w http.ResponseWriter, r *http.Request) {
	a.listPolicies(w, r, false)
}
func (a *Admin) listTenantPolicies(w http.ResponseWriter, r *http.Request) {
	a.listPolicies(w, r, true)
}

// listPolicies lists the operator's policies, the configuration's
// included (source config, read only), or a tenant's.
func (a *Admin) listPolicies(w http.ResponseWriter, r *http.Request, tenantScoped bool) {
	tenant, _, _, e := a.policyTarget(r, tenantScoped, false)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	p, e := page(r)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	var fromConfig []policyObject
	if !tenantScoped {
		cfg := a.o.Config()
		for i := range cfg.Policies {
			if cfg.Policies[i].ID > p.After {
				fromConfig = append(fromConfig, configPolicyObject(cfg, &cfg.Policies[i]))
			}
		}
	}
	var fromDB []policyObject
	if a.o.Store != nil {
		ctx, cancel := storeCtx(r)
		defer cancel()
		if tenantScoped {
			if _, err := a.o.Store.GetTenant(ctx, tenant); err != nil {
				fail(w, r, "", storeError(r, err, "tenant"))
				return
			}
		}
		after := p.After
		if tenantScoped && after != "" {
			after = config.TenantPolicyID(tenant, after)
		}
		rows, err := a.o.Store.ListPolicies(ctx, tenant, Page{After: after, Limit: p.Limit + 1, IncludeDeleted: p.IncludeDeleted})
		if err != nil {
			fail(w, r, "", policyError(r, err))
			return
		}
		for i := range rows {
			fromDB = append(fromDB, a.policyObjectOf(r, &rows[i]))
		}
	} else if tenantScoped {
		fail(w, r, "", disabled)
		return
	}
	key := func(o *policyObject) string {
		if o.Name != "" {
			return o.Name
		}
		return o.ID
	}
	slices.SortFunc(fromConfig, func(x, y policyObject) int { return strings.Compare(x.ID, y.ID) })
	items, more := merge(fromConfig, fromDB, key, p.Limit)
	list(w, items, more, key)
}

func (a *Admin) getOperatorPolicy(w http.ResponseWriter, r *http.Request) { a.getPolicy(w, r, false) }
func (a *Admin) getTenantPolicy(w http.ResponseWriter, r *http.Request)   { a.getPolicy(w, r, true) }

func (a *Admin) getPolicy(w http.ResponseWriter, r *http.Request, tenantScoped bool) {
	_, id, _, e := a.policyTarget(r, tenantScoped, true)
	if e != nil {
		fail(w, r, "", *e)
		return
	}
	if !tenantScoped {
		if p := configPolicy(a.o.Config(), id); p != nil && r.URL.Query().Get("source") != sourceDatabase {
			writeJSON(w, http.StatusOK, configPolicyObject(a.o.Config(), p), 0)
			return
		}
	}
	if a.o.Store == nil {
		fail(w, r, "", policyError(r, ErrNotFound))
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	p, err := a.o.Store.GetPolicy(ctx, id)
	if err == nil && (p.TenantID != "") != tenantScoped {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, r, "", policyError(r, err))
		return
	}
	writeJSON(w, http.StatusOK, a.policyObjectOf(r, &p), p.Version)
}

// configPolicy returns cfg's policy id, or nil.
func configPolicy(cfg *config.Config, id string) *config.Policy {
	for i := range cfg.Policies {
		if cfg.Policies[i].ID == id {
			return &cfg.Policies[i]
		}
	}
	return nil
}

func (a *Admin) createOperatorPolicy(w http.ResponseWriter, r *http.Request) {
	a.writePolicy(w, r, false, false)
}
func (a *Admin) replaceOperatorPolicy(w http.ResponseWriter, r *http.Request) {
	a.writePolicy(w, r, false, true)
}
func (a *Admin) createTenantPolicy(w http.ResponseWriter, r *http.Request) {
	a.writePolicy(w, r, true, false)
}
func (a *Admin) replaceTenantPolicy(w http.ResponseWriter, r *http.Request) {
	a.writePolicy(w, r, true, true)
}

// dryRunParam parses ?dry_run=.
func dryRunParam(r *http.Request) (bool, *adminError) {
	v := r.URL.Query().Get("dry_run")
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "dry_run", message: "dry_run must be true or false."}
	}
	return b, nil
}

// writePolicy serves a create (POST) or a replace (PUT, with If-Match),
// or with ?dry_run=true validates the body and answers the flattened
// policy and its hash without storing anything.
func (a *Admin) writePolicy(w http.ResponseWriter, r *http.Request, tenantScoped, replace bool) {
	action := auditPolicyCreate
	if replace {
		action = auditPolicyReplace
	}
	tenantID, id, attrs, e := a.policyTarget(r, tenantScoped, replace)
	dry := false
	if e == nil {
		dry, e = dryRunParam(r)
	}
	if e == nil {
		if dry {
			if a.o.Store == nil {
				e = &disabled
			} else if !a.o.Config().ControlPlane.Policies.Enabled {
				e = &policiesOff
			}
		} else {
			e = a.policyWritable()
		}
	}
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, action, storeError(r, ErrVersionMismatch, "policy"), attrs...)
		return
	}
	var body policyRequest
	if e := decodeBody(w, r, &body); e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	if !replace {
		if id, e = a.newPolicyID(&body, tenantScoped, tenantID); e != nil {
			fail(w, r, action, *e, attrs...)
			return
		}
		attrs = append(attrs, slog.String("policy_id", id))
	} else if body.ID != "" && body.ID != id || body.Name != "" && body.Name != r.PathValue("policy") {
		fail(w, r, action, adminError{status: http.StatusBadRequest, code: codeImmutable, param: "id", message: "A policy's id or name cannot be changed."}, attrs...)
		return
	}
	cfg := a.o.Config()
	ctx, cancel := storeCtx(r)
	defer cancel()
	var tenant *Tenant
	if tenantScoped {
		t, e := a.tenantOf(ctx, r, cfg, tenantID)
		if e != nil {
			fail(w, r, action, *e, attrs...)
			return
		}
		tenant = &t
	}
	if replace {
		cur, err := a.o.Store.GetPolicy(ctx, id)
		switch {
		case err == nil && (cur.TenantID != "") != tenantScoped:
			err = ErrNotFound
		case err == nil && cur.Deleted():
			err = ErrDeleted
		case err == nil && ifv != 0 && cur.Version != ifv:
			err = ErrVersionMismatch
		}
		if err != nil {
			fail(w, r, action, policyError(r, err), attrs...)
			return
		}
	}
	p, flat, warnings, e := a.checkPolicy(ctx, r, cfg, tenant, id, &body.PolicyBody)
	if e != nil {
		fail(w, r, action, *e, attrs...)
		return
	}
	stored, err := json.Marshal(config.NewPolicyBody(&p, true))
	if err != nil {
		fail(w, r, action, policyError(r, err), attrs...)
		return
	}
	// A replace that would invalidate policies extending this one (they
	// would be skipped and their tenants fail closed) is refused unless
	// ?force=true; a dry run lists them (review round 1).
	var broken []string
	if replace {
		broken = a.brokenChildren(cfg, id, &p)
		force, ferr := strconv.ParseBool(r.URL.Query().Get("force"))
		if ferr != nil {
			force = false
		}
		if len(broken) > 0 && !dry && !force {
			fail(w, r, action, adminError{status: http.StatusConflict, code: codeBreaksChildren, param: "extends",
				message: "This change would invalidate policies that extend this one, which would be skipped and their tenants' keys refused: " +
					strings.Join(broken, ", ") + ". Change them first, or repeat with ?force=true."}, attrs...)
			return
		}
	}
	if dry {
		fb, chain := flattenedView(r, flat)
		o := policyObject{Object: "policy", ID: id, Tenant: tenantID, Source: auth.SourceDatabase, Policy: config.NewPolicyBody(&p, true),
			Flattened: fb, Chain: chain, Hash: config.PolicyHashIn(cfg, flat), Warnings: warnings, DryRun: true, Status: "valid",
			BreaksChildren: broken}
		if tenantID != "" {
			o.Name = r.PathValue("policy")
			if !replace {
				o.Name = body.Name
			}
		}
		// A dry run is audited as the write it tries (review round 1,
		// B2), so that probing leaves a trace.
		server.Audit(r, action, server.AuditOK, append(attrs, slog.Bool("dry_run", true), slog.String("hash", o.Hash))...)
		writeJSON(w, http.StatusOK, o, 0)
		return
	}
	var out Policy
	if replace {
		out, err = a.o.Store.UpdatePolicy(ctx, id, ifv, func(cur *Policy) error {
			cur.Extends, cur.Body = p.Extends, stored
			return nil
		})
	} else {
		limit := cfg.ControlPlane.Policies.MaxOperator
		if tenantScoped {
			limit = cfg.ControlPlane.Policies.MaxPerTenant
		}
		// An id that tenants, keys or policies already name (one a
		// reload removed from the configuration, say) is taken only with
		// ?adopt=true (review round 2, B12): they would route by it.
		adopt, aerr := strconv.ParseBool(r.URL.Query().Get("adopt"))
		adopt = adopt && aerr == nil
		if adopt {
			attrs = append(attrs, slog.Bool("adopt", true))
		}
		out, err = a.o.Store.CreatePolicy(ctx, Policy{ID: id, TenantID: tenantID, Extends: p.Extends, Body: stored},
			CreatePolicyOptions{Limit: limit, Adopt: adopt})
	}
	if err != nil {
		fail(w, r, action, policyError(r, err), attrs...)
		return
	}
	server.Audit(r, action, server.AuditOK, append(attrs, slog.String("extends", p.Extends),
		slog.Int("rules", len(p.Rules)), slog.String("hash", config.PolicyHashIn(cfg, flat)), slog.Int64("version", out.Version))...)
	a.applied(w, r)
	status := http.StatusOK
	if !replace {
		status = http.StatusCreated
		loc := "/admin/v1/policies/" + id
		if tenantScoped {
			loc = "/admin/v1/tenants/" + tenantID + "/policies/" + out.Name()
		}
		w.Header().Set("Location", loc)
	}
	o := a.policyObjectOf(r, &out)
	if o.Flattened == nil {
		o.Flattened, o.Chain = flattenedView(r, flat)
		o.Hash = config.PolicyHashIn(cfg, flat)
	}
	o.Warnings = warnings
	writeJSON(w, status, o, out.Version)
}

// newPolicyID returns the id of a policy to create: an operator policy's
// id, which may not be a configuration policy's or "default", or a tenant
// policy's "~<tenant>.<name>".
func (a *Admin) newPolicyID(body *policyRequest, tenantScoped bool, tenant string) (string, *adminError) {
	if tenantScoped {
		if body.ID != "" {
			return "", &adminError{status: http.StatusBadRequest, code: codeInvalidBody, param: "id", message: "A tenant policy is created by name; its id is ~<tenant>.<name>."}
		}
		if !config.ValidID(body.Name) {
			return "", invalidEndpoint("name", "name is required: 1 to 63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit.")
		}
		return config.TenantPolicyID(tenant, body.Name), nil
	}
	if body.Name != "" {
		return "", &adminError{status: http.StatusBadRequest, code: codeInvalidBody, param: "name", message: "An operator policy is created by id."}
	}
	switch {
	case !config.ValidID(body.ID):
		return "", invalidEndpoint("id", "id is required: 1 to 63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit.")
	case body.ID == ReservedPolicyID:
		return "", &adminError{status: http.StatusConflict, code: codeIDConflict, param: "id",
			message: "The policy \"default\" applies to every tenant without one; only the configuration may define it."}
	case configPolicy(a.o.Config(), body.ID) != nil:
		return "", &adminError{status: http.StatusConflict, code: codeIDConflict, param: "id",
			message: "The configuration defines a policy with this id; the configuration's wins, so a database policy may not use it."}
	}
	return body.ID, nil
}

// brokenChildren returns the database policies (in the directory in
// force) that extend the policy id, directly or not, and would no longer
// validate if id's own fields became p's, sorted.
func (a *Admin) brokenChildren(cfg *config.Config, id string, p *config.Policy) []string {
	if a.o.Directory == nil {
		return nil
	}
	set := a.o.Directory().Policies()
	if set == nil {
		return nil
	}
	raw := func(pid string) *config.Policy {
		switch {
		case pid == id:
			return p
		case configPolicy(cfg, pid) != nil:
			return configPolicy(cfg, pid)
		}
		return set.raw[pid]
	}
	descends := func(pid string) bool {
		for cur, n := pid, 0; cur != "" && n <= config.MaxExtendsDepth+1; n++ {
			r := set.raw[cur]
			if r == nil {
				return false
			}
			if r.Extends == id {
				return true
			}
			cur = r.Extends
		}
		return false
	}
	res := config.NewPolicyResolver(raw)
	var out []string
	for _, pid := range slices.Sorted(maps.Keys(set.raw)) {
		if pid == id || !descends(pid) || set.flat[pid] == nil {
			continue // only children in force now can be broken
		}
		f, err := res.Resolve(pid)
		if err != nil || len(config.Errors(config.CheckPolicy(cfg, f))) > 0 {
			out = append(out, pid)
		}
	}
	return out
}

// operatorOnlyPaths are the fields of a tenant policy that stay the
// operator's (DESIGN §13.4): its body may not set them.
var operatorOnlyPaths = []string{"routing_mode", "baseline_model", "shadow.sample_rate", "tenant_endpoints"}

// checkPolicy validates the body b of the policy id (of tenant, or an
// operator policy when tenant is nil) against cfg and the database's
// policies, and returns it as stored (its own fields), flattened, and
// the validation's warnings.
func (a *Admin) checkPolicy(ctx context.Context, r *http.Request, cfg *config.Config, tenant *Tenant, id string, b *config.PolicyBody) (config.Policy, *config.Policy, []string, *adminError) {
	p, err := b.Policy(id)
	if err != nil {
		var be *config.BodyError
		if errors.As(err, &be) {
			return p, nil, nil, invalidEndpoint(be.Path, be.Path+": "+be.Msg)
		}
		return p, nil, nil, invalidEndpoint("", err.Error())
	}
	if tenant != nil {
		for _, f := range operatorOnlyPaths {
			if p.IsSet(f) {
				return p, nil, nil, &adminError{status: http.StatusBadRequest, code: codeOperatorOnly, param: f,
					message: f + " is the operator's: a tenant policy always takes it from the policy the operator assigned to the tenant."}
			}
		}
		for i := range p.Rules {
			if p.Rules[i].Set.RoutingMode != "" {
				param := "rules[" + strconv.Itoa(i) + "].set.routing_mode"
				return p, nil, nil, &adminError{status: http.StatusBadRequest, code: codeOperatorOnly, param: param,
					message: "routing_mode is the operator's: a tenant policy's rules may not set it."}
			}
		}
	}
	if n := cfg.ControlPlane.Policies.MaxRules; len(p.Rules) > n {
		return p, nil, nil, invalidEndpoint("rules", fmt.Sprintf("a policy may have at most %d rules of its own (control_plane.policies.max_rules).", n))
	}
	if e := checkExtends(cfg, tenant, &p); e != nil {
		return p, nil, nil, e
	}
	var storeErr error
	res := config.NewPolicyResolver(func(pid string) *config.Policy {
		if pid == id {
			return &p
		}
		if cp := configPolicy(cfg, pid); cp != nil {
			return cp
		}
		row, err := a.o.Store.GetPolicy(ctx, pid)
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			storeErr = err
			return nil
		case row.Deleted():
			return nil
		}
		if t, _, isTenant := config.TenantPolicyOf(pid); isTenant && (tenant == nil || t != tenant.ID) {
			return nil // another tenant's: as unknown as a missing one
		}
		rp, err := row.Config()
		if err != nil {
			return nil
		}
		return &rp
	})
	flat, err := res.Resolve(id)
	if storeErr != nil {
		e := policyError(r, storeErr)
		return p, nil, nil, &e
	}
	if err != nil {
		if tenant != nil {
			// The chain may run through the operator's policies: say
			// nothing of them.
			return p, nil, nil, &errTenantExtends
		}
		return p, nil, nil, invalidEndpoint("extends", err.Error())
	}
	if tenant != nil {
		if e := checkTenantRoot(cfg, tenant, flat); e != nil {
			return p, nil, nil, e
		}
	}
	// A feature that is not running is the answer before anything the
	// configuration lacks for it.
	if e := a.checkFeatures(&p); e != nil {
		return p, nil, nil, e
	}
	all := config.CheckPolicy(cfg, flat)
	if e := problems(config.Errors(all), ""); e != nil {
		return p, nil, nil, e
	}
	var warnings []string
	for _, w := range all {
		if w.Severity == config.SeverityWarning {
			warnings = append(warnings, strings.TrimPrefix(w.Path+": "+w.Message, ": "))
		}
	}
	return p, flat, warnings, nil
}

// checkExtends checks what p extends, before flattening: an operator
// policy extends nothing, a configuration policy or an operator policy;
// a tenant policy its tenant's base policy or one of its own.
func checkExtends(cfg *config.Config, tenant *Tenant, p *config.Policy) *adminError {
	ext := p.Extends
	if tenant != nil {
		// A tenant names its base or one of its own policies, checked
		// before anything is looked up, with one answer for everything
		// else, so that it learns nothing of other policies (review round
		// 1, B2).
		base := tenantBaseID(cfg, tenant)
		t, _, own := config.TenantPolicyOf(ext)
		if ext == p.ID || ext != base && (!own || t != tenant.ID) {
			return &errTenantExtends
		}
		return nil
	}
	if ext == "" {
		return nil
	}
	if ext == p.ID {
		return invalidEndpoint("extends", "a policy cannot extend itself.")
	}
	_, _, isTenant := config.TenantPolicyOf(ext)
	switch {
	case isTenant:
		return invalidEndpoint("extends", "extends must name a configuration policy or an operator policy.")
	case !config.ValidID(ext):
		return invalidEndpoint("extends", "extends must be a policy id.")
	}
	return nil
}

// errTenantExtends is the one answer to a tenant policy's extends that is
// neither its tenant's base nor one of its tenant's policies, or whose
// chain cannot be resolved.
var errTenantExtends = adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "extends",
	message: "extends must be the policy the operator assigned to this tenant (its policy, as GET /admin/v1/tenants/{id} shows it; empty for none), " +
		"or one of the tenant's own policies, ~<tenant>.<name>, that exists, without a cycle and at most 4 extends deep."}

// tenantBaseID returns the id of the policy the operator assigned to
// tenant: its policy, else "default" when the configuration defines it,
// else "" (the built-in defaults).
func tenantBaseID(cfg *config.Config, tenant *Tenant) string {
	if tenant.Policy != "" {
		return tenant.Policy
	}
	if configPolicy(cfg, ReservedPolicyID) != nil {
		return ReservedPolicyID
	}
	return ""
}

// checkTenantRoot checks that the tenant policy flat, flattened, roots in
// the policy the operator assigned to tenant (DESIGN §13.4): the first
// ancestor that is not one of the tenant's own policies must be that base
// (the tenant's policy, else "default" when the configuration defines it),
// and with no base, the chain must hold only the tenant's own policies.
func checkTenantRoot(cfg *config.Config, tenant *Tenant, flat *config.Policy) *adminError {
	base := tenantBaseID(cfg, tenant)
	root := ""
	for _, id := range flat.Chain() {
		if _, _, own := config.TenantPolicyOf(id); !own {
			root = id
			break
		}
	}
	if root == base {
		return nil
	}
	// Through one of its own policies, which roots elsewhere (the
	// operator has since changed the tenant's base).
	return &errTenantExtends
}

// checkFeatures refuses a policy whose own fields, or own rules, turn on a
// feature that is not running on this gateway: 400 feature_not_enabled
// naming it (DESIGN §17.2).
func (a *Admin) checkFeatures(p *config.Policy) *adminError {
	if a.o.Features == nil {
		return nil
	}
	f := a.o.Features()
	type use struct {
		on      bool
		running bool
		name    string
		param   string
	}
	uses := []use{
		{p.IsSet("cache.exact.enabled") && p.Cache.Exact.Enabled, f.ExactCache, "the exact cache", "cache.exact.enabled"},
		{p.IsSet("cache.semantic.enabled") && p.Cache.Semantic.Enabled, f.SemanticCache, "the semantic cache", "cache.semantic.enabled"},
		{p.IsSet("shadow.sample_rate") && p.Shadow.SampleRate > 0, f.Shadow, "shadow sampling", "shadow.sample_rate"},
		{p.IsSet("prompt_cache.affinity") && p.PromptCache.AffinityOn(), f.PromptCacheAffinity, "prompt-cache affinity", "prompt_cache.affinity"},
	}
	for i, ru := range p.OwnRules() {
		base := "rules[" + strconv.Itoa(i) + "].set."
		if c := ru.Set.Cache; c != nil {
			uses = append(uses, use{c.Exact.Enabled, f.ExactCache, "the exact cache", base + "cache.exact.enabled"},
				use{c.Semantic.Enabled, f.SemanticCache, "the semantic cache", base + "cache.semantic.enabled"})
		}
		if pc := ru.Set.PromptCache; pc != nil && pc.Affinity != nil && *pc.Affinity {
			uses = append(uses, use{true, f.PromptCacheAffinity, "prompt-cache affinity", base + "prompt_cache.affinity"})
		}
	}
	for _, u := range uses {
		if u.on && !u.running {
			return &adminError{status: http.StatusBadRequest, code: codeFeatureNotEnabled, param: u.param,
				message: u.name + " is not running on this gateway; turning it on needs the configuration change and restart described in docs/configuration.md."}
		}
	}
	return nil
}

func (a *Admin) deleteOperatorPolicy(w http.ResponseWriter, r *http.Request) {
	a.deletePolicy(w, r, false)
}
func (a *Admin) deleteTenantPolicy(w http.ResponseWriter, r *http.Request) {
	a.deletePolicy(w, r, true)
}

func (a *Admin) deletePolicy(w http.ResponseWriter, r *http.Request, tenantScoped bool) {
	_, id, attrs, e := a.policyTarget(r, tenantScoped, true)
	if e == nil && r.URL.Query().Has("dry_run") {
		// A dry run of a delete means nothing; refuse it rather than
		// delete (review round 1, B7).
		e = &adminError{status: http.StatusBadRequest, code: codeInvalidValue, param: "dry_run",
			message: "dry_run is not supported on DELETE; nothing was deleted."}
	}
	if e == nil {
		// A delete works with database policies off too, so that the
		// operator can clean up (review round 1, B1).
		e = a.storeWritable()
	}
	if e == nil && !tenantScoped && configPolicy(a.o.Config(), id) != nil && r.URL.Query().Get("source") != sourceDatabase {
		ro := readOnly("policy")
		e = &ro
	}
	if e != nil {
		fail(w, r, auditPolicyDelete, *e, attrs...)
		return
	}
	ifv, ok := ifMatch(r)
	if !ok {
		fail(w, r, auditPolicyDelete, storeError(r, ErrVersionMismatch, "policy"), attrs...)
		return
	}
	ctx, cancel := storeCtx(r)
	defer cancel()
	cur, err := a.o.Store.GetPolicy(ctx, id)
	if err == nil && (cur.TenantID != "") != tenantScoped {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, r, auditPolicyDelete, policyError(r, err), attrs...)
		return
	}
	// The referrers are checked within the delete's own write.
	p, err := a.o.Store.DeletePolicy(ctx, id, ifv)
	if err != nil {
		fail(w, r, auditPolicyDelete, policyError(r, err), attrs...)
		return
	}
	server.Audit(r, auditPolicyDelete, server.AuditOK, append(attrs, slog.Int64("version", p.Version))...)
	a.applied(w, r)
	writeJSON(w, http.StatusOK, a.policyObjectOf(r, &p), p.Version)
}

// policyRefs returns, for CheckTenantWith, the database policies a tenant
// (keyTenant "") or a key of keyTenant may name among ids: operator
// policies, and for a key its own tenant's. It reads them from the store
// before the write, which checks them again within itself.
func (a *Admin) policyRefs(ctx context.Context, keyTenant string, ids ...string) (func(string) *config.Policy, error) {
	known := map[string]*config.Policy{}
	if a.o.Store == nil || !a.o.Config().ControlPlane.Policies.Enabled {
		// Database policies off: only the configuration's may be named.
		return nil, nil
	}
	cfg := a.o.Config()
	for _, id := range ids {
		if id == "" || configPolicy(cfg, id) != nil {
			continue
		}
		row, err := a.o.Store.GetPolicy(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			continue
		case err != nil:
			return nil, err
		case row.Deleted(), row.TenantID != "" && (keyTenant == "" || row.TenantID != keyTenant):
			continue
		}
		known[id] = &config.Policy{ID: id, BaselineModel: "-"}
	}
	return func(id string) *config.Policy { return known[id] }, nil
}

// tenantKeyPolicy refuses, for a tenant token, a key policy it may not
// set (DESIGN §13.4): it may assign its own tenant's policies (or none),
// and only to a key whose policy is none or one of its own; a policy the
// operator assigned to the key, and the tenant's base policy, stay the
// operator's.
func tenantKeyPolicy(r *http.Request, tenant, current, next string) *adminError {
	if server.ActorFrom(r.Context()).Operator() {
		return nil
	}
	own := func(id string) bool {
		t, _, ok := config.TenantPolicyOf(id)
		return id == "" || ok && t == tenant
	}
	if own(current) && own(next) {
		return nil
	}
	return &adminError{status: http.StatusForbidden, code: codeForbiddenScope, param: "policy",
		message: "A tenant admin token can assign only its tenant's own policies (~" + tenant + ".<name>), to keys that have none or one of them; other policies are the operator's to assign."}
}
