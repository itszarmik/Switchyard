package policy

import (
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"time"

	"switchyard/internal/config"
	"switchyard/internal/policy/expr"
	"switchyard/internal/policy/glob"
)

// defaultPolicyID is the policy a tenant without a policy uses, if defined.
const defaultPolicyID = "default"

// Warnings for header values that were ignored (DESIGN §5).
const (
	warnProfileNotAllowed = HeaderProfile + " ignored: the profile is not allowed by this policy"
	warnProfileModel      = HeaderProfile + " ignored: the model field already selects a profile"
	warnProfileBudget     = HeaderProfile + " ignored: the budget's soft profile is in force"
	warnMaxCost           = HeaderMaxCostUSD + " ignored: a header may only lower the policy's cost cap"
	warnMinQuality        = HeaderMinQuality + " ignored: a header may only raise the policy's quality bar"
	warnMinQualityCeiling = HeaderMinQuality + " ignored: it is above the quality bar of every profile this policy allows"
	warnMinQualityBudget  = HeaderMinQuality + " ignored: it is above the quality bar of the budget's soft profile"
	warnMaxTTFT           = HeaderMaxTTFTMs + " ignored: a header may only lower the policy's latency target"
	// warnProfileRule is followed by the rule's name.
	warnProfileRule = "the requested profile is replaced by the profile of policy rule "
)

// Engine resolves the effective policy of a request (DESIGN §13). It is
// immutable and safe for concurrent use; build a new one on reload.
type Engine struct {
	profiles       map[string]config.Profile
	profileNames   []string
	defaultProfile string
	policies       map[string]*compiled
	builtin        *compiled
	// config holds the configuration's own policies, by id: an overlay
	// (WithPolicies) adds the database's to policies, never here.
	config map[string]*compiled
}

// compiled is a policy with its defaults applied and its money converted.
type compiled struct {
	id                               string
	profile                          string
	allowedProfiles                  []string
	allow, deny, prefer, requireTags []string
	substitution                     string
	maxQualityDrop                   float64
	routingMode                      string
	baseline                         string
	capNano                          int64
	onUnmet                          string
	sampleRate                       float64
	// cache is the policy's cache block with defaults applied, and
	// promptCache its prompt_cache block.
	cache       config.CachePolicy
	promptCache config.PromptCachePolicy
	// hedging is the policy's hedging block with defaults applied.
	hedging config.HedgingPolicy
	// noTenantEndpoints is tenant_endpoints: deny.
	noTenantEndpoints bool
	// governance and quality are the policy's rules of each layer, in
	// order (see config.IsQualityRule).
	governance, quality []rule
	// maxSelectableQuality is the highest min_quality among the profiles
	// callers may select, the most X-Switchyard-Min-Quality may ask for.
	maxSelectableQuality float64
	// hash is the policy's content hash (config.PolicyHash), chain its
	// inheritance chain, and owner the tenant a tenant policy belongs to
	// ("" for every other policy). src is the flattened policy it was
	// compiled from.
	hash  string
	chain []string
	owner string
	src   *config.Policy
	// when reports whether a rule has a when expression, and readsTime
	// whether one reads time.hour or time.weekday.
	when, readsTime bool
}

// rule is a policy rule with its cost cap converted.
type rule struct {
	*config.Rule
	// prog is the rule's compiled when expression, or nil.
	prog *expr.Program
	// model, headers and tags are the match block's globs, compiled; limit,
	// for a rule a tenant wrote, is the longest value a glob matches
	// (expr.MaxTenantGlobSubject), 0 for none.
	model   *glob.Pattern
	headers []namedGlob
	tags    []namedGlob
	limit   int
	// tenant reports whether a tenant wrote the rule (DESIGN §13.4).
	tenant bool
	// capNano is the rule's max_cost_per_request_usd in nano-USD, or 0
	// when the rule keeps the policy's cap.
	capNano int64
	// cache is the rule's set.cache with defaults applied, or nil when the
	// rule keeps the policy's cache block; promptCache is the same for
	// set.prompt_cache, and hedging for set.hedging.
	cache       *config.CachePolicy
	promptCache *config.PromptCachePolicy
	hedging     *config.HedgingPolicy
}

// New builds an engine from a configuration. A loaded configuration has
// already been validated; New still reports the problems that would make
// resolution wrong, such as a reference to an unknown profile, so that a
// configuration built by hand fails early. Missing routing defaults
// (profiles, default_profile) and policy defaults are filled in.
func New(cfg *config.Config) (*Engine, error) {
	profiles := cfg.Routing.Profiles
	if len(profiles) == 0 {
		profiles = config.DefaultProfiles()
	}
	e := &Engine{
		profiles:       make(map[string]config.Profile, len(profiles)),
		defaultProfile: cfg.Routing.DefaultProfile,
		policies:       make(map[string]*compiled, len(cfg.Policies)),
		config:         make(map[string]*compiled, len(cfg.Policies)),
	}
	for name, p := range profiles {
		if p.Objective == "" {
			p.Objective = ObjectiveCost
		}
		e.profiles[name] = p
		e.profileNames = append(e.profileNames, name)
	}
	slices.Sort(e.profileNames)
	if e.defaultProfile == "" {
		e.defaultProfile = config.DefaultProfileName
	}
	var errs []error
	if _, ok := e.profiles[e.defaultProfile]; !ok {
		errs = append(errs, fmt.Errorf("routing.default_profile %q is not a profile", e.defaultProfile))
	}
	e.builtin = &compiled{
		substitution:   SubstitutionPinned,
		maxQualityDrop: config.DefaultMaxQualityDrop,
		routingMode:    ModeEnforce,
		onUnmet:        OnUnmetBestEffort,
		cache:          config.CachePolicyWithDefaults(config.CachePolicy{}),
		promptCache:    config.PromptCachePolicyWithDefaults(config.PromptCachePolicy{}),
		hedging:        config.HedgingPolicyWithDefaults(config.HedgingPolicy{}),
	}
	e.builtin.maxSelectableQuality = e.maxQuality(e.allowed(e.builtin))
	e.builtin.hash = config.ContentHash(&config.Policy{
		Substitution: config.Substitution{Mode: SubstitutionPinned, MaxQualityDrop: config.DefaultMaxQualityDrop},
		RoutingMode:  ModeEnforce, OnUnmet: OnUnmetBestEffort, TenantEndpoints: config.TenantEndpointsAllow,
		Cache: e.builtin.cache, PromptCache: e.builtin.promptCache, Hedging: e.builtin.hedging,
	}, e.profiles, e.defaultProfile)
	for i := range cfg.Policies {
		c, err := e.compile(&cfg.Policies[i])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, dup := e.policies[c.id]; dup {
			errs = append(errs, fmt.Errorf("policy %q is defined twice", c.id))
			continue
		}
		e.policies[c.id], e.config[c.id] = c, c
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	return e, nil
}

// compile checks p's references and fills its defaults.
func (e *Engine) compile(p *config.Policy) (*compiled, error) {
	if p.ID == "" {
		return nil, errors.New("a policy has no id")
	}
	c := &compiled{
		id:              p.ID,
		profile:         p.Profile,
		allowedProfiles: p.AllowedProfiles,
		allow:           p.Allow,
		deny:            p.Deny,
		prefer:          p.Prefer,
		requireTags:     p.RequireTags,
		substitution:    cmpOr(p.Substitution.Mode, SubstitutionPinned),
		maxQualityDrop:  p.Substitution.MaxQualityDrop,
		routingMode:     cmpOr(p.RoutingMode, ModeEnforce),
		baseline:        p.BaselineModel,
		capNano:         priceNano(p.MaxCostPerRequestUSD),
		onUnmet:         cmpOr(p.OnUnmet, OnUnmetBestEffort),
		sampleRate:      p.Shadow.SampleRate,
		cache:           config.CachePolicyWithDefaults(p.Cache),
		promptCache:     config.PromptCachePolicyWithDefaults(p.PromptCache),
		hedging:         config.HedgingPolicyWithDefaults(p.Hedging),
		// noTenantEndpoints is tenant_endpoints: deny; allow is the default.
		noTenantEndpoints: p.TenantEndpoints == config.TenantEndpointsDeny,
		hash:              config.ContentHash(p, e.profiles, e.defaultProfile),
		chain:             p.Meta.Chain,
		src:               p,
	}
	if tn, _, ok := config.TenantPolicyOf(p.ID); ok {
		c.owner = tn
	}
	if p.Substitution.Mode == "" && p.Substitution.MaxQualityDrop == 0 {
		// Not loaded through config.Load, which always sets the mode.
		c.maxQualityDrop = config.DefaultMaxQualityDrop
	}
	refs := []struct{ what, name string }{{"profile", p.Profile}}
	for _, a := range p.AllowedProfiles {
		refs = append(refs, struct{ what, name string }{"allowed_profiles entry", a})
	}
	for i := range p.Rules {
		r := rule{Rule: &p.Rules[i], capNano: priceNano(p.Rules[i].Set.MaxCostPerRequestUSD)}
		r.tenant = config.TenantAuthored(p.ID, &p.Rules[i])
		if r.tenant {
			r.limit = expr.MaxTenantGlobSubject
		}
		if err := r.compileMatch(); err != nil {
			return nil, fmt.Errorf("policy %q: rule %s: %w", p.ID, r.Name, err)
		}
		quality := config.IsQualityRule(&r.Match)
		if r.WhenExpr != "" {
			prog, err := expr.CompileWith(r.WhenExpr, expr.Options{Tenant: r.tenant})
			if err != nil {
				return nil, fmt.Errorf("policy %q: rule %s: when: %w", p.ID, r.Name, err)
			}
			r.prog, c.when = prog, true
			c.readsTime = c.readsTime || prog.ReadsTime()
			quality = quality || prog.ReadsContent()
		}
		if s := p.Rules[i].Set.Cache; s != nil {
			c := config.CachePolicyWithDefaults(*s)
			r.cache = &c
		}
		if s := p.Rules[i].Set.PromptCache; s != nil {
			pc := config.PromptCachePolicyWithDefaults(*s)
			r.promptCache = &pc
		}
		if s := p.Rules[i].Set.Hedging; s != nil {
			h := config.HedgingPolicyWithDefaults(*s)
			r.hedging = &h
		}
		refs = append(refs, struct{ what, name string }{"rule " + r.Name + " profile", r.Set.Profile})
		if !quality {
			c.governance = append(c.governance, r)
			continue
		}
		s := &r.Set
		if s.Profile != "" || s.Allow != nil || s.Deny != nil || s.RequireTags != nil || s.Substitution != (config.Substitution{}) ||
			s.RoutingMode != "" || r.capNano != 0 || s.OnUnmet != "" || s.Cache != nil || s.PromptCache != nil || s.Hedging != nil {
			return nil, fmt.Errorf("policy %q: rule %s matches on task, difficulty or input size, so it may only set min_quality and prefer", p.ID, r.Name)
		}
		c.quality = append(c.quality, r)
	}
	for _, ref := range refs {
		if _, ok := e.profiles[ref.name]; ref.name != "" && !ok {
			return nil, fmt.Errorf("policy %q: %s %q is not a profile", p.ID, ref.what, ref.name)
		}
	}
	c.maxSelectableQuality = e.maxQuality(e.allowed(c))
	return c, nil
}

// maxQuality returns the highest min_quality among the named profiles that
// exist.
func (e *Engine) maxQuality(names []string) float64 {
	q := 0.0
	for _, n := range names {
		if p, ok := e.profiles[n]; ok {
			q = max(q, p.MinQuality)
		}
	}
	return q
}

// cmpOr returns v, or def if v is empty.
func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ProfileNames returns the names of every profile in force, sorted.
func (e *Engine) ProfileNames() []string { return slices.Clone(e.profileNames) }

// SelectableProfiles returns the profiles the caller (tenant and key) may
// select with "auto:<profile>", sorted: the base policy's allowed_profiles,
// or every profile when it sets none. It is empty when the base policy has
// no baseline_model, since auto routing is then disabled. The gateway lists
// them as virtual models in /v1/models.
func (e *Engine) SelectableProfiles(tenant config.Tenant, keyID string) ([]string, error) {
	pol, err := e.base(tenant, keyID)
	if err != nil {
		return nil, err
	}
	if pol.owner == "" {
		if pol.baseline == "" {
			return nil, nil
		}
		return e.allowed(pol), nil
	}
	parent, err := e.tenantBase(tenant)
	if err != nil {
		return nil, err
	}
	if parent.baseline == "" {
		return nil, nil
	}
	child := e.allowed(pol)
	return slices.DeleteFunc(e.allowed(parent), func(n string) bool { return !slices.Contains(child, n) }), nil
}

// TenantEndpointsAllowed reports whether the base policy of the key keyID
// of tenant lets its traffic use the tenant's own endpoints
// (tenant_endpoints, which rules do not change); false when the policy
// cannot be resolved.
func (e *Engine) TenantEndpointsAllowed(tenant config.Tenant, keyID string) bool {
	pol, err := e.base(tenant, keyID)
	if err == nil && pol.owner != "" {
		// tenant_endpoints is the operator's (DESIGN §13.4).
		pol, err = e.tenantBase(tenant)
	}
	return err == nil && !pol.noTenantEndpoints
}

// allowed returns the profiles callers may select under pol, sorted.
func (e *Engine) allowed(pol *compiled) []string {
	if len(pol.allowedProfiles) == 0 {
		return slices.Clone(e.profileNames)
	}
	out := slices.Clone(pol.allowedProfiles)
	slices.Sort(out)
	return out
}

// selectable reports whether name exists and pol lets callers select it.
func (e *Engine) selectable(pol *compiled, name string) (exists, allowed bool) {
	if _, ok := e.profiles[name]; !ok {
		return false, false
	}
	return true, len(pol.allowedProfiles) == 0 || slices.Contains(pol.allowedProfiles, name)
}

// Resolve returns the effective policy for request r from the key keyID of
// tenant (DESIGN §13):
//
//   - the base policy is the key's policy, else the tenant's, else the
//     policy named "default", else the built-in policy;
//   - its rules form two layers (see config.IsQualityRule): the first
//     governance rule whose conditions all hold applies its overrides, and
//     then the first quality rule whose conditions all hold applies its
//     min_quality and prefer on top, so that a quality rule, which the
//     request's content or the client's hints can reach, never stops a
//     governance rule from applying;
//   - the profile is the governance rule's, which replaces the one the
//     request selects with a warning; else the one the request selects
//     (r.Profile, from "auto:<profile>", else the X-Switchyard-Profile
//     header); else the policy's; else routing.default_profile;
//   - constraints come from that profile, then the rules' min_quality, then
//     header tightening, which can only narrow them. X-Switchyard-Min-Quality
//     may ask for at most the highest min_quality among the profiles the
//     caller may select.
//
// r.Profile must name a profile the policy allows, or Resolve returns a
// *ModelNotSupportedError. A malformed policy header is an
// *InvalidHeaderError. A header value that would loosen the policy, or go
// beyond what the caller may select, or an X-Switchyard-Profile the policy
// does not allow, is ignored and recorded in Effective.Warnings. If keyID
// is empty, r.KeyID is used.
//
// Resolve does not check that the policy allows auto routing at all; the
// gateway calls CheckAuto for auto requests.
func (e *Engine) Resolve(tenant config.Tenant, keyID string, r Request) (Effective, error) {
	return e.resolve(tenant, keyID, r, "")
}

// ResolveDowngraded is Resolve for an auto request whose budget's soft
// threshold has been crossed (DESIGN §9.5): softProfile replaces the
// selected, rule and policy profiles. Rule min_quality and header
// tightening still apply on top of it, with X-Switchyard-Min-Quality
// asking for at most softProfile's min_quality.
func (e *Engine) ResolveDowngraded(tenant config.Tenant, keyID string, r Request, softProfile string) (Effective, error) {
	if softProfile == "" {
		return Effective{}, errors.New("policy: empty soft profile")
	}
	return e.resolve(tenant, keyID, r, softProfile)
}

func (e *Engine) resolve(tenant config.Tenant, keyID string, r Request, soft string) (Effective, error) {
	pol, err := e.base(tenant, keyID)
	if err != nil {
		return Effective{}, err
	}
	if keyID == "" {
		keyID = r.KeyID
	}
	if pol.owner == "" {
		hv, err := parseHeaders(r.Headers)
		if err != nil {
			return Effective{}, err
		}
		eff, _, err := e.resolveWith(pol, keyID, &r, soft, hv)
		return eff, err
	}
	// A tenant policy: the operator's policy for the tenant, tightened by
	// the tenant's (DESIGN §13.4).
	parent, err := e.tenantBase(tenant)
	if err != nil {
		return Effective{}, err
	}
	// The headers are parsed once per request: each lookup is a pass over
	// every header the request sends.
	hv, err := parseHeaders(r.Headers)
	if err != nil {
		return Effective{}, err
	}
	pe, forced, err := e.resolveWith(parent, keyID, &r, soft, hv)
	if err != nil {
		return Effective{}, err
	}
	ce, _, err := e.resolveWith(pol, keyID, &r, soft, hv)
	if err != nil {
		return Effective{}, err
	}
	return tightenTenant(e, parent, pe, ce, forced, soft, hv), nil
}

// resolveWith resolves r under the compiled policy pol, from the key
// keyID, with soft the budget's soft profile or "" (see Resolve). It also
// reports whether the profile in force was forced on the request: by the
// soft profile or by the governance rule in force. hv are r's parsed
// policy headers.
func (e *Engine) resolveWith(pol *compiled, keyID string, r *Request, soft string, hv headerValues) (Effective, bool, error) {
	var warnings []string

	requested, fromHeader := "", false
	if r.Profile != "" {
		if exists, ok := e.selectable(pol, r.Profile); !ok {
			return Effective{}, false, profileError(r.Profile, exists, e.allowed(pol))
		}
		requested = r.Profile
	}
	if hv.hasProfile {
		_, ok := e.selectable(pol, hv.profile)
		switch {
		case requested != "":
			if hv.profile != requested {
				warnings = append(warnings, warnProfileModel)
			}
		case !ok:
			warnings = append(warnings, warnProfileNotAllowed+" (allowed: "+strings.Join(e.allowed(pol), ", ")+")")
		default:
			requested, fromHeader = hv.profile, true
		}
	}

	m := matcher{pol: pol, keyID: keyID, requested: requested}
	gov := m.first(pol.governance, r)
	qual := m.first(pol.quality, r)
	m.release()

	var profile string
	switch {
	case soft != "":
		profile = soft
		if fromHeader && requested != soft {
			warnings = append(warnings, warnProfileBudget)
		}
	case gov != nil && gov.Set.Profile != "":
		// Rules are trusted operator config: a rule's profile wins over
		// the client's choice, which is only a request.
		profile = gov.Set.Profile
		if requested != "" && requested != profile {
			warnings = append(warnings, warnProfileRule+gov.Name)
		}
	case requested != "":
		profile = requested
	case pol.profile != "":
		profile = pol.profile
	default:
		profile = e.defaultProfile
	}
	prof, ok := e.profiles[profile]
	if !ok {
		return Effective{}, false, fmt.Errorf("policy: profile %q is not defined", profile)
	}
	ceiling, ceilingWarning := pol.maxSelectableQuality, warnMinQualityCeiling
	if soft != "" {
		ceiling, ceilingWarning = prof.MinQuality, warnMinQualityBudget
	}

	eff := Effective{
		PolicyID:    pol.id,
		PolicyHash:  pol.hash,
		PolicyChain: pol.chain,
		Profile:     profile,
		Constraints: Constraints{
			MinQuality: prof.MinQuality,
			Objective:  prof.Objective,
			MaxTTFT:    time.Duration(prof.MaxTTFTMs) * time.Millisecond,
		},
		AllowedProfiles:       slices.Clone(pol.allowedProfiles),
		Allow:                 slices.Clone(pol.allow),
		Deny:                  slices.Clone(pol.deny),
		Prefer:                slices.Clone(pol.prefer),
		RequireTags:           slices.Clone(pol.requireTags),
		Substitution:          pol.substitution,
		MaxQualityDrop:        pol.maxQualityDrop,
		RoutingMode:           pol.routingMode,
		BaselineModel:         pol.baseline,
		MaxCostPerRequestNano: pol.capNano,
		OnUnmet:               pol.onUnmet,
		ShadowSampleRate:      pol.sampleRate,
		Cache:                 pol.cache,
		PromptCache:           pol.promptCache,
		Hedging:               pol.hedging,
		NoTenantEndpoints:     pol.noTenantEndpoints,
	}
	if gov != nil {
		applyOverride(&eff, gov)
	}
	if qual != nil {
		applyQualityOverride(&eff, qual)
	}
	warnings = append(warnings, tighten(&eff, hv, ceiling, ceilingWarning)...)
	eff.Warnings = warnings
	return eff, soft != "" || gov != nil && gov.Set.Profile != "", nil
}

// envPool holds the environments of when expressions, so that evaluating
// one allocates nothing: an expression's closures take the environment by
// pointer, which would otherwise escape to the heap on every request.
var envPool = sync.Pool{New: func() any { return new(expr.Env) }}

// matcher finds the first matching rule of a layer for one request,
// filling the environment of when expressions once, on the first rule
// that has one.
//
// The request is passed to each call rather than kept in the matcher:
// escape analysis does not tell a struct's fields apart, and the strings
// that go into the pooled environment would otherwise take the request
// to the heap with them.
type matcher struct {
	pol              *compiled
	keyID, requested string
	env              *expr.Env
}

// first returns the first of rules whose conditions all hold (see
// matchFailure) and whose when expression, if any, holds, or nil.
func (m *matcher) first(rules []rule, r *Request) *rule {
	for i := range rules {
		ru := &rules[i]
		if ru.matchFailure(r, m.keyID, m.requested) != "" {
			continue
		}
		if ru.prog != nil && !ru.prog.Eval(m.environment(r)) {
			continue
		}
		return ru
	}
	return nil
}

// environment returns the request's expression environment, filling it
// from the pool on first use.
func (m *matcher) environment(r *Request) *expr.Env {
	if m.env == nil {
		m.env = envPool.Get().(*expr.Env)
		fillEnv(m.env, m.pol, r, m.keyID, m.requested)
	}
	return m.env
}

// release returns the environment to the pool, cleared so that it keeps
// no request data alive.
func (m *matcher) release() {
	if m.env != nil {
		*m.env = expr.Env{}
		envPool.Put(m.env)
		m.env = nil
	}
}

// fillEnv fills env with the facts of r from the key keyID, requested
// being the profile the request selected; the clock only when one of
// pol's expressions reads it.
func fillEnv(env *expr.Env, pol *compiled, r *Request, keyID, requested string) {
	*env = expr.Env{
		Model: r.Model, Profile: requested, Task: r.Task, Difficulty: r.Difficulty,
		KeyID: keyID, KeyTags: r.KeyTags, Tags: r.Tags, Header: r.Headers,
		Stream: r.Stream, HasTools: r.HasTools, HasImages: r.HasImages, EstInputTokens: r.EstInputTokens,
	}
	if pol.readsTime {
		now := r.Now
		if now.IsZero() {
			now = time.Now()
		}
		now = now.UTC()
		env.Hour, env.Weekday = now.Hour(), int(now.Weekday())
	}
}

// Known reports whether the base policy of tenant's key keyID is
// defined: the key's policy when it sets one, else the tenant's, else the
// "default" policy or the built-in defaults. Resolve fails for a key
// whose base policy is not.
func (e *Engine) Known(tenant config.Tenant, keyID string) bool {
	_, err := e.base(tenant, keyID)
	return err == nil
}

// base returns the base policy of the key keyID of tenant.
func (e *Engine) base(tenant config.Tenant, keyID string) (*compiled, error) {
	id := tenant.Policy
	for i := range tenant.Keys {
		if k := &tenant.Keys[i]; k.ID == keyID && k.Policy != "" {
			id = k.Policy
			break
		}
	}
	if id == "" {
		if p := e.policies[defaultPolicyID]; p != nil {
			return p, nil
		}
		return e.builtin, nil
	}
	p := e.policies[id]
	if p == nil || p.owner != "" && p.owner != tenant.ID {
		// Another tenant's policy is as unknown as a missing one.
		return nil, fmt.Errorf("policy: tenant %q uses unknown policy %q", tenant.ID, id)
	}
	if p.owner != "" {
		if _, err := e.tenantBase(tenant); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// tenantBase returns the policy the operator assigned to tenant, which
// its own policies tighten: the tenant's policy, else the policy named
// "default", else the built-in policy. A tenant policy cannot be one.
func (e *Engine) tenantBase(tenant config.Tenant) (*compiled, error) {
	id := tenant.Policy
	if id == "" {
		if p := e.policies[defaultPolicyID]; p != nil {
			return p, nil
		}
		return e.builtin, nil
	}
	p := e.policies[id]
	if p == nil || p.owner != "" {
		return nil, fmt.Errorf("policy: tenant %q uses unknown policy %q", tenant.ID, id)
	}
	return p, nil
}

// applyOverride applies what the governance rule g sets to eff. Rules are
// trusted operator config, so they may loosen the policy as well as
// tighten it. Zero values and nil slices keep the policy's value; an empty
// list replaces it. The profile was chosen already.
func applyOverride(eff *Effective, g *rule) {
	s := &g.Set
	eff.MatchedRule = g.Name
	if s.MinQuality > 0 {
		eff.Constraints.MinQuality = s.MinQuality
		eff.Constraints.QualityFloor = s.MinQuality
	}
	if s.Prefer != nil {
		eff.Prefer = slices.Clone(s.Prefer)
	}
	if s.Allow != nil {
		eff.Allow = slices.Clone(s.Allow)
	}
	if s.Deny != nil {
		eff.Deny = slices.Clone(s.Deny)
	}
	if s.RequireTags != nil {
		eff.RequireTags = slices.Clone(s.RequireTags)
	}
	if s.Substitution.Mode != "" {
		eff.Substitution = s.Substitution.Mode
	}
	if s.Substitution.MaxQualityDrop > 0 {
		eff.MaxQualityDrop = s.Substitution.MaxQualityDrop
	}
	if s.RoutingMode != "" {
		eff.RoutingMode = s.RoutingMode
	}
	if g.capNano > 0 {
		eff.MaxCostPerRequestNano = g.capNano
	}
	if s.OnUnmet != "" {
		eff.OnUnmet = s.OnUnmet
	}
	if g.cache != nil {
		eff.Cache = *g.cache
	}
	if g.promptCache != nil {
		eff.PromptCache = *g.promptCache
	}
	if g.hedging != nil {
		eff.Hedging = *g.hedging
	}
}

// applyQualityOverride applies what the quality rule q sets to eff, on top
// of the governance rule: min_quality and prefer, the only fields a
// quality rule may set.
func applyQualityOverride(eff *Effective, q *rule) {
	eff.MatchedQualityRule = q.Name
	if q.Set.MinQuality > 0 {
		eff.Constraints.MinQuality = q.Set.MinQuality
		eff.Constraints.QualityFloor = q.Set.MinQuality
	}
	if q.Set.Prefer != nil {
		eff.Prefer = slices.Clone(q.Set.Prefer)
	}
}

// tighten applies the header values that narrow eff and returns a warning
// for each one that would have loosened it. A value equal to the policy's
// changes nothing and is not a warning. X-Switchyard-Min-Quality may raise
// the bar up to ceiling; a higher value is ignored with ceilingWarning, so
// that it cannot ask for more than the profiles the caller may select. An
// accepted value also raises the quality floor.
func tighten(eff *Effective, hv headerValues, ceiling float64, ceilingWarning string) []string {
	var warnings []string
	if c := hv.maxCostNano; c > 0 {
		switch cur := eff.MaxCostPerRequestNano; {
		case cur == 0 || c < cur:
			eff.MaxCostPerRequestNano = c
		case c > cur:
			warnings = append(warnings, warnMaxCost)
		}
	}
	if hv.hasMinQuality {
		c := &eff.Constraints
		switch q := hv.minQuality; {
		case q < c.MinQuality:
			warnings = append(warnings, warnMinQuality)
		case q > c.MinQuality && q > ceiling:
			warnings = append(warnings, ceilingWarning)
		default:
			c.MinQuality = q
			c.QualityFloor = max(c.QualityFloor, q)
		}
	}
	if t := hv.maxTTFT; t > 0 {
		switch cur := eff.Constraints.MaxTTFT; {
		case cur == 0 || t < cur:
			eff.Constraints.MaxTTFT = t
		case t > cur:
			warnings = append(warnings, warnMaxTTFT)
		}
	}
	return warnings
}

// namedGlob is a header's or a tag's compiled glob.
type namedGlob struct {
	name string
	// canon is a header's canonical name (net/http's form), which a
	// request's headers are looked up by.
	canon string
	pat   *glob.Pattern
}

// compileMatch compiles the rule's match globs.
func (ru *rule) compileMatch() error {
	m := &ru.Match
	var err error
	if m.Model != "" {
		if ru.model, err = glob.Compile(m.Model); err != nil {
			return fmt.Errorf("match.model: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Header)) {
		g, err := glob.Compile(m.Header[name])
		if err != nil {
			return fmt.Errorf("match.header: %w", err)
		}
		ru.headers = append(ru.headers, namedGlob{name: name, canon: textproto.CanonicalMIMEHeaderKey(name), pat: g})
	}
	for _, k := range slices.Sorted(maps.Keys(m.Tags)) {
		g, err := glob.Compile(m.Tags[k])
		if err != nil {
			return fmt.Errorf("match.tags: %w", err)
		}
		ru.tags = append(ru.tags, namedGlob{name: k, pat: g})
	}
	return nil
}

// globMatch reports whether s matches g, within the rule's limit on what a
// tenant's glob reads.
func (ru *rule) globMatch(g *glob.Pattern, s string) bool {
	return (ru.limit == 0 || len(s) <= ru.limit) && g.Match(s)
}

// headerMatches reports whether some value of the header in h matches g.
// The header is looked up by its canonical name, the form net/http gives
// every request header: one map lookup, however many headers a request
// sends (review round 2, A10). An operator's rule also matches a
// differently cased key of a map built by hand (names match
// case-insensitively); a tenant's never scans the map. For a rule a
// tenant wrote, a header whose values add up to more than the rule's
// limit matches nothing, so the glob work per condition stays bounded
// however many values a request sends.
func (ru *rule) headerMatches(h map[string][]string, ng *namedGlob) bool {
	vs, ok := h[ng.canon]
	if !ok && !ru.tenant {
		for k, kvs := range h {
			if headerNameEqual(k, ng.name) {
				vs = append(vs[:len(vs):len(vs)], kvs...)
			}
		}
	}
	if ru.limit > 0 {
		total := 0
		for _, v := range vs {
			total += len(v)
		}
		if total > ru.limit {
			return false
		}
	}
	for _, v := range vs {
		if ru.globMatch(ng.pat, v) {
			return true
		}
	}
	return false
}

// matchFailure returns the first condition of the rule's match block that
// fails for r, from the key keyID, with requested the profile the request
// selected ("" for none), or "" when all hold. Header names match
// case-insensitively; header and tag values match their globs
// case-sensitively.
func (ru *rule) matchFailure(r *Request, keyID, requested string) string {
	m := &ru.Match
	switch {
	case ru.model != nil && !ru.globMatch(ru.model, r.Model):
		return "match.model"
	case m.Profile != "" && m.Profile != requested:
		return "match.profile"
	case m.Task != "" && m.Task != r.Task:
		return "match.task"
	case m.DifficultyGte > 0 && r.Difficulty < m.DifficultyGte:
		return "match.difficulty_gte"
	case m.DifficultyLt > 0 && r.Difficulty >= m.DifficultyLt:
		return "match.difficulty_lt"
	case m.Key != "" && m.Key != keyID:
		return "match.key"
	case !boolMatches(m.Stream, r.Stream):
		return "match.stream"
	case !boolMatches(m.HasTools, r.HasTools):
		return "match.has_tools"
	case !boolMatches(m.HasImages, r.HasImages):
		return "match.has_images"
	case m.EstInputTokensGte > 0 && r.EstInputTokens < m.EstInputTokensGte:
		return "match.est_input_tokens_gte"
	}
	for _, t := range m.KeyTags {
		if !slices.Contains(r.KeyTags, t) {
			return "match.key_tags"
		}
	}
	for i := range ru.headers {
		if !ru.headerMatches(r.Headers, &ru.headers[i]) {
			return "match.header"
		}
	}
	for _, t := range ru.tags {
		if v, ok := r.Tags[t.name]; !ok || !ru.globMatch(t.pat, v) {
			return "match.tags"
		}
	}
	return ""
}

// boolMatches reports whether v holds for a condition c of "", "true" or
// "false".
func boolMatches(c string, v bool) bool {
	switch c {
	case "true":
		return v
	case "false":
		return !v
	default:
		return true
	}
}
