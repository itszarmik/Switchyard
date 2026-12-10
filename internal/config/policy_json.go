package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"
)

// PolicyBody is a policy body as JSON (DESIGN §17.2): the database's
// stored form and the admin API's, with the YAML field names. Each field
// is a pointer, or a list or map, so that one left out is told apart from
// one set to its zero value: a policy that extends another inherits every
// field it leaves out. Prices are decimal strings ("0.05"), durations Go
// duration strings ("30s"). It holds no id: the store and the admin API
// keep that apart.
type PolicyBody struct {
	Extends              *string           `json:"extends,omitempty"`
	Profile              *string           `json:"profile,omitempty"`
	AllowedProfiles      *[]string         `json:"allowed_profiles,omitempty"`
	Allow                *[]string         `json:"allow,omitempty"`
	Deny                 *[]string         `json:"deny,omitempty"`
	Prefer               *[]string         `json:"prefer,omitempty"`
	RequireTags          *[]string         `json:"require_tags,omitempty"`
	Substitution         *SubstitutionBody `json:"substitution,omitempty"`
	RoutingMode          *string           `json:"routing_mode,omitempty"`
	BaselineModel        *string           `json:"baseline_model,omitempty"`
	MaxCostPerRequestUSD *string           `json:"max_cost_per_request_usd,omitempty"`
	OnUnmet              *string           `json:"on_unmet,omitempty"`
	Rules                *[]RuleBody       `json:"rules,omitempty"`
	Shadow               *ShadowBody       `json:"shadow,omitempty"`
	Cache                *CacheBody        `json:"cache,omitempty"`
	PromptCache          *PromptCacheBody  `json:"prompt_cache,omitempty"`
	Hedging              *HedgingBody      `json:"hedging,omitempty"`
	TenantEndpoints      *string           `json:"tenant_endpoints,omitempty"`
}

// SubstitutionBody is a substitution block as JSON.
type SubstitutionBody struct {
	Mode           *string  `json:"mode,omitempty"`
	MaxQualityDrop *float64 `json:"max_quality_drop,omitempty"`
}

// ShadowBody is a shadow block as JSON.
type ShadowBody struct {
	SampleRate *float64 `json:"sample_rate,omitempty"`
}

// CacheBody is a cache block as JSON.
type CacheBody struct {
	Exact    *ExactCacheBody    `json:"exact,omitempty"`
	Semantic *SemanticCacheBody `json:"semantic,omitempty"`
}

// ExactCacheBody is an exact cache block as JSON.
type ExactCacheBody struct {
	Enabled           *bool   `json:"enabled,omitempty"`
	TTL               *string `json:"ttl,omitempty"`
	Scope             *string `json:"scope,omitempty"`
	DeterministicOnly *bool   `json:"deterministic_only,omitempty"`
}

// SemanticCacheBody is a semantic cache block as JSON.
type SemanticCacheBody struct {
	Enabled       *bool    `json:"enabled,omitempty"`
	MinSimilarity *float64 `json:"min_similarity,omitempty"`
	TTL           *string  `json:"ttl,omitempty"`
	MaxChars      *int     `json:"max_chars,omitempty"`
}

// PromptCacheBody is a prompt_cache block as JSON.
type PromptCacheBody struct {
	Affinity    *bool   `json:"affinity,omitempty"`
	Breakpoints *string `json:"breakpoints,omitempty"`
	TTL         *string `json:"ttl,omitempty"`
}

// HedgingBody is a hedging block as JSON.
type HedgingBody struct {
	Enabled           *bool    `json:"enabled,omitempty"`
	Delay             *string  `json:"delay,omitempty"`
	MinDelay          *string  `json:"min_delay,omitempty"`
	MaxExtraCostRatio *float64 `json:"max_extra_cost_ratio,omitempty"`
	BudgetRatio       *float64 `json:"budget_ratio,omitempty"`
}

// RuleBody is a policy rule as JSON.
type RuleBody struct {
	Name string `json:"name"`
	// From is, in an answer only, the ancestor a rule is inherited from,
	// when the rule is shown by name alone; a body may not set it.
	From  string         `json:"from,omitempty"`
	When  string         `json:"when,omitempty"`
	Match *RuleMatchBody `json:"match,omitempty"`
	Set   *OverrideBody  `json:"set,omitempty"`
}

// RuleMatchBody is a rule's match block as JSON. stream, has_tools and
// has_images are JSON booleans.
type RuleMatchBody struct {
	Model             string            `json:"model,omitempty"`
	Profile           string            `json:"profile,omitempty"`
	Task              string            `json:"task,omitempty"`
	DifficultyGte     float64           `json:"difficulty_gte,omitempty"`
	DifficultyLt      float64           `json:"difficulty_lt,omitempty"`
	Key               string            `json:"key,omitempty"`
	KeyTags           []string          `json:"key_tags,omitempty"`
	Header            map[string]string `json:"header,omitempty"`
	Tags              map[string]string `json:"tags,omitempty"`
	Stream            *bool             `json:"stream,omitempty"`
	HasTools          *bool             `json:"has_tools,omitempty"`
	HasImages         *bool             `json:"has_images,omitempty"`
	EstInputTokensGte int64             `json:"est_input_tokens_gte,omitempty"`
}

// OverrideBody is what a rule sets, as JSON. A list left out keeps the
// policy's; an empty one replaces it.
type OverrideBody struct {
	Profile              string            `json:"profile,omitempty"`
	MinQuality           float64           `json:"min_quality,omitempty"`
	Prefer               *[]string         `json:"prefer,omitempty"`
	Allow                *[]string         `json:"allow,omitempty"`
	Deny                 *[]string         `json:"deny,omitempty"`
	RequireTags          *[]string         `json:"require_tags,omitempty"`
	Substitution         *SubstitutionBody `json:"substitution,omitempty"`
	RoutingMode          string            `json:"routing_mode,omitempty"`
	MaxCostPerRequestUSD string            `json:"max_cost_per_request_usd,omitempty"`
	OnUnmet              string            `json:"on_unmet,omitempty"`
	Cache                *CacheBody        `json:"cache,omitempty"`
	PromptCache          *PromptCacheBody  `json:"prompt_cache,omitempty"`
	Hedging              *HedgingBody      `json:"hedging,omitempty"`
}

// BodyError is a field of a policy body that cannot be used: a price or
// duration that does not parse, with its path in the body.
type BodyError struct {
	Path, Msg string
}

func (e *BodyError) Error() string { return e.Path + ": " + e.Msg }

// DecodePolicyBody decodes data, a JSON policy body, strictly: an unknown
// field, a value of the wrong type or trailing data is an error.
func DecodePolicyBody(data []byte) (PolicyBody, error) {
	var b PolicyBody
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return PolicyBody{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return PolicyBody{}, errors.New("unexpected data after the policy body")
	}
	return b, nil
}

// Policy returns the body as a policy with the id id, with the fields it
// sets recorded (Policy.IsSet) and no defaults applied. A price or
// duration that does not parse is a *BodyError.
func (b *PolicyBody) Policy(id string) (Policy, error) {
	p := Policy{ID: id}
	set := map[string]bool{}
	str := func(path string, src *string, dst *string) {
		if src != nil {
			*dst, set[path] = *src, true
		}
	}
	list := func(path string, src *[]string, dst *[]string) {
		if src != nil {
			*dst, set[path] = cloneList(*src), true
		}
	}
	str("extends", b.Extends, &p.Extends)
	str("profile", b.Profile, &p.Profile)
	list("allowed_profiles", b.AllowedProfiles, &p.AllowedProfiles)
	list("allow", b.Allow, &p.Allow)
	list("deny", b.Deny, &p.Deny)
	list("prefer", b.Prefer, &p.Prefer)
	list("require_tags", b.RequireTags, &p.RequireTags)
	if s := b.Substitution; s != nil {
		decodeSubstitution("substitution", s, &p.Substitution, set)
	}
	str("routing_mode", b.RoutingMode, &p.RoutingMode)
	str("baseline_model", b.BaselineModel, &p.BaselineModel)
	if v := b.MaxCostPerRequestUSD; v != nil {
		pr, err := parseBodyPrice("max_cost_per_request_usd", *v)
		if err != nil {
			return Policy{}, err
		}
		p.MaxCostPerRequestUSD, set["max_cost_per_request_usd"] = pr, true
	}
	str("on_unmet", b.OnUnmet, &p.OnUnmet)
	if s := b.Shadow; s != nil && s.SampleRate != nil {
		p.Shadow.SampleRate, set["shadow.sample_rate"] = *s.SampleRate, true
	}
	if c := b.Cache; c != nil {
		if err := decodeCache("cache", c, &p.Cache, set); err != nil {
			return Policy{}, err
		}
	}
	if c := b.PromptCache; c != nil {
		decodePromptCache("prompt_cache", c, &p.PromptCache, set)
	}
	if h := b.Hedging; h != nil {
		if err := decodeHedging("hedging", h, &p.Hedging, set); err != nil {
			return Policy{}, err
		}
	}
	str("tenant_endpoints", b.TenantEndpoints, &p.TenantEndpoints)
	if b.Rules != nil {
		set["rules"] = true
		p.Rules = make([]Rule, 0, len(*b.Rules))
		for i := range *b.Rules {
			r, err := decodeRule(indexPath("rules", i), &(*b.Rules)[i], set)
			if err != nil {
				return Policy{}, err
			}
			p.Rules = append(p.Rules, r)
		}
	}
	p.Meta.Set = set
	return p, nil
}

func cloneList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return append([]string{}, s...)
}

func parseBodyPrice(path, v string) (Price, error) {
	pr, err := ParsePrice(v)
	if err != nil {
		return Price{}, &BodyError{Path: path, Msg: "must be a decimal amount of USD as a string, such as \"0.05\""}
	}
	return pr, nil
}

func parseBodyDuration(path, v string) (Duration, error) {
	if _, err := strconv.ParseFloat(v, 64); err == nil {
		return 0, &BodyError{Path: path, Msg: "must be a duration such as \"30s\", with its unit"}
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, &BodyError{Path: path, Msg: "must be a non-negative duration such as \"30s\""}
	}
	return Duration(d), nil
}

func decodeSubstitution(base string, s *SubstitutionBody, dst *Substitution, set map[string]bool) {
	if s.Mode != nil {
		dst.Mode, set[base+".mode"] = *s.Mode, true
	}
	if s.MaxQualityDrop != nil {
		dst.MaxQualityDrop, set[base+".max_quality_drop"] = *s.MaxQualityDrop, true
	}
}

func decodeCache(base string, c *CacheBody, dst *CachePolicy, set map[string]bool) error {
	if e := c.Exact; e != nil {
		b := base + ".exact"
		if e.Enabled != nil {
			dst.Exact.Enabled, set[b+".enabled"] = *e.Enabled, true
		}
		if e.TTL != nil {
			d, err := parseBodyDuration(b+".ttl", *e.TTL)
			if err != nil {
				return err
			}
			dst.Exact.TTL, set[b+".ttl"] = d, true
		}
		if e.Scope != nil {
			dst.Exact.Scope, set[b+".scope"] = *e.Scope, true
		}
		if e.DeterministicOnly != nil {
			dst.Exact.DeterministicOnly, set[b+".deterministic_only"] = *e.DeterministicOnly, true
		}
	}
	if s := c.Semantic; s != nil {
		b := base + ".semantic"
		if s.Enabled != nil {
			dst.Semantic.Enabled, set[b+".enabled"] = *s.Enabled, true
		}
		if s.MinSimilarity != nil {
			dst.Semantic.MinSimilarity, set[b+".min_similarity"] = *s.MinSimilarity, true
		}
		if s.TTL != nil {
			d, err := parseBodyDuration(b+".ttl", *s.TTL)
			if err != nil {
				return err
			}
			dst.Semantic.TTL, set[b+".ttl"] = d, true
		}
		if s.MaxChars != nil {
			dst.Semantic.MaxChars, set[b+".max_chars"] = *s.MaxChars, true
		}
	}
	return nil
}

func decodePromptCache(base string, c *PromptCacheBody, dst *PromptCachePolicy, set map[string]bool) {
	if c.Affinity != nil {
		dst.Affinity, set[base+".affinity"] = clonePtr(c.Affinity), true
	}
	if c.Breakpoints != nil {
		dst.Breakpoints, set[base+".breakpoints"] = *c.Breakpoints, true
	}
	if c.TTL != nil {
		dst.TTL, set[base+".ttl"] = *c.TTL, true
	}
}

func decodeHedging(base string, h *HedgingBody, dst *HedgingPolicy, set map[string]bool) error {
	if h.Enabled != nil {
		dst.Enabled, set[base+".enabled"] = *h.Enabled, true
	}
	if h.Delay != nil {
		dst.Delay, set[base+".delay"] = *h.Delay, true
	}
	if h.MinDelay != nil {
		d, err := parseBodyDuration(base+".min_delay", *h.MinDelay)
		if err != nil {
			return err
		}
		dst.MinDelay, set[base+".min_delay"] = &d, true
	}
	if h.MaxExtraCostRatio != nil {
		dst.MaxExtraCostRatio, set[base+".max_extra_cost_ratio"] = *h.MaxExtraCostRatio, true
	}
	if h.BudgetRatio != nil {
		dst.BudgetRatio, set[base+".budget_ratio"] = *h.BudgetRatio, true
	}
	return nil
}

func boolText(b *bool) string {
	switch {
	case b == nil:
		return ""
	case *b:
		return "true"
	}
	return "false"
}

func textBool(s string) *bool {
	switch s {
	case "true":
		v := true
		return &v
	case "false":
		v := false
		return &v
	}
	return nil
}

func decodeRule(base string, rb *RuleBody, set map[string]bool) (Rule, error) {
	if rb.From != "" {
		return Rule{}, &BodyError{Path: base + ".from", Msg: "is set by the gateway in answers only"}
	}
	r := Rule{Name: rb.Name, WhenExpr: rb.When}
	if m := rb.Match; m != nil {
		r.Match = RuleMatch{
			Model: m.Model, Profile: m.Profile, Task: m.Task, DifficultyGte: m.DifficultyGte, DifficultyLt: m.DifficultyLt,
			Key: m.Key, KeyTags: m.KeyTags, Header: m.Header, Tags: m.Tags,
			Stream: boolText(m.Stream), HasTools: boolText(m.HasTools), HasImages: boolText(m.HasImages),
			EstInputTokensGte: m.EstInputTokensGte,
		}
	}
	if s := rb.Set; s != nil {
		o := &r.Set
		o.Profile, o.MinQuality, o.RoutingMode, o.OnUnmet = s.Profile, s.MinQuality, s.RoutingMode, s.OnUnmet
		for _, l := range []struct {
			src *[]string
			dst *[]string
		}{{s.Prefer, &o.Prefer}, {s.Allow, &o.Allow}, {s.Deny, &o.Deny}, {s.RequireTags, &o.RequireTags}} {
			if l.src != nil {
				*l.dst = cloneList(*l.src)
			}
		}
		if sb := s.Substitution; sb != nil {
			decodeSubstitution(base+".set.substitution", sb, &o.Substitution, set)
		}
		if s.MaxCostPerRequestUSD != "" {
			pr, err := parseBodyPrice(base+".set.max_cost_per_request_usd", s.MaxCostPerRequestUSD)
			if err != nil {
				return Rule{}, err
			}
			o.MaxCostPerRequestUSD = pr
		}
		if c := s.Cache; c != nil {
			o.Cache = &CachePolicy{}
			if err := decodeCache(base+".set.cache", c, o.Cache, set); err != nil {
				return Rule{}, err
			}
		}
		if c := s.PromptCache; c != nil {
			o.PromptCache = &PromptCachePolicy{}
			decodePromptCache(base+".set.prompt_cache", c, o.PromptCache, set)
		}
		if h := s.Hedging; h != nil {
			o.Hedging = &HedgingPolicy{}
			if err := decodeHedging(base+".set.hedging", h, o.Hedging, set); err != nil {
				return Rule{}, err
			}
		}
	}
	return r, nil
}

// NewPolicyBody returns p as a body. With own, it holds only the fields p
// sets (Policy.IsSet) and its own rules, the stored form of a database
// policy; otherwise every field and every rule, inherited ones included,
// the form of a flattened policy.
func NewPolicyBody(p *Policy, own bool) PolicyBody {
	has := func(path string) bool { return !own || p.IsSet(path) }
	var b PolicyBody
	str := func(path, v string) *string {
		if !has(path) {
			return nil
		}
		return &v
	}
	list := func(path string, v []string) *[]string {
		if !has(path) {
			return nil
		}
		c := cloneList(v)
		return &c
	}
	b.Extends = str("extends", p.Extends)
	if p.Extends == "" {
		b.Extends = nil
	}
	b.Profile = str("profile", p.Profile)
	b.AllowedProfiles = list("allowed_profiles", p.AllowedProfiles)
	b.Allow = list("allow", p.Allow)
	b.Deny = list("deny", p.Deny)
	b.Prefer = list("prefer", p.Prefer)
	b.RequireTags = list("require_tags", p.RequireTags)
	b.Substitution = encodeSubstitution("substitution", p.Substitution, has)
	b.RoutingMode = str("routing_mode", p.RoutingMode)
	b.BaselineModel = str("baseline_model", p.BaselineModel)
	if has("max_cost_per_request_usd") && (own || p.MaxCostPerRequestUSD.IsSet()) {
		v := p.MaxCostPerRequestUSD.String()
		b.MaxCostPerRequestUSD = &v
	}
	b.OnUnmet = str("on_unmet", p.OnUnmet)
	if has("shadow.sample_rate") {
		v := p.Shadow.SampleRate
		b.Shadow = &ShadowBody{SampleRate: &v}
	}
	b.Cache = encodeCache("cache", &p.Cache, has)
	b.PromptCache = encodePromptCache("prompt_cache", &p.PromptCache, has)
	b.Hedging = encodeHedging("hedging", &p.Hedging, has)
	b.TenantEndpoints = str("tenant_endpoints", p.TenantEndpoints)
	rules := p.Rules
	if own {
		rules = p.OwnRules()
	}
	if len(rules) > 0 || (has("rules") && own) {
		rs := make([]RuleBody, len(rules))
		for i := range rules {
			ri := i
			rhas := func(path string) bool { return has(indexPath("rules", ri) + "." + path) }
			if !own || i >= len(p.OwnRules()) {
				rhas = func(string) bool { return true }
			}
			rs[i] = encodeRule(&rules[i], rhas, own)
		}
		b.Rules = &rs
	}
	return b
}

func encodeSubstitution(base string, s Substitution, has func(string) bool) *SubstitutionBody {
	var out SubstitutionBody
	if has(base + ".mode") {
		v := s.Mode
		out.Mode = &v
	}
	if has(base + ".max_quality_drop") {
		v := s.MaxQualityDrop
		out.MaxQualityDrop = &v
	}
	if out == (SubstitutionBody{}) {
		return nil
	}
	return &out
}

func durText(d Duration) *string {
	v := d.String()
	return &v
}

func encodeCache(base string, c *CachePolicy, has func(string) bool) *CacheBody {
	var e ExactCacheBody
	if has(base + ".exact.enabled") {
		e.Enabled = &c.Exact.Enabled
	}
	if has(base + ".exact.ttl") {
		e.TTL = durText(c.Exact.TTL)
	}
	if has(base + ".exact.scope") {
		e.Scope = &c.Exact.Scope
	}
	if has(base + ".exact.deterministic_only") {
		e.DeterministicOnly = &c.Exact.DeterministicOnly
	}
	var s SemanticCacheBody
	if has(base + ".semantic.enabled") {
		s.Enabled = &c.Semantic.Enabled
	}
	if has(base + ".semantic.min_similarity") {
		s.MinSimilarity = &c.Semantic.MinSimilarity
	}
	if has(base + ".semantic.ttl") {
		s.TTL = durText(c.Semantic.TTL)
	}
	if has(base + ".semantic.max_chars") {
		s.MaxChars = &c.Semantic.MaxChars
	}
	var out CacheBody
	if e != (ExactCacheBody{}) {
		out.Exact = &e
	}
	if s != (SemanticCacheBody{}) {
		out.Semantic = &s
	}
	if out == (CacheBody{}) {
		return nil
	}
	return &out
}

func encodePromptCache(base string, c *PromptCachePolicy, has func(string) bool) *PromptCacheBody {
	var out PromptCacheBody
	if has(base+".affinity") && c.Affinity != nil {
		out.Affinity = clonePtr(c.Affinity)
	}
	if has(base + ".breakpoints") {
		out.Breakpoints = &c.Breakpoints
	}
	if has(base + ".ttl") {
		out.TTL = &c.TTL
	}
	if out == (PromptCacheBody{}) {
		return nil
	}
	return &out
}

func encodeHedging(base string, h *HedgingPolicy, has func(string) bool) *HedgingBody {
	var out HedgingBody
	if has(base + ".enabled") {
		out.Enabled = &h.Enabled
	}
	if has(base + ".delay") {
		out.Delay = &h.Delay
	}
	if has(base+".min_delay") && h.MinDelay != nil {
		out.MinDelay = durText(*h.MinDelay)
	}
	if has(base + ".max_extra_cost_ratio") {
		out.MaxExtraCostRatio = &h.MaxExtraCostRatio
	}
	if has(base + ".budget_ratio") {
		out.BudgetRatio = &h.BudgetRatio
	}
	if out == (HedgingBody{}) {
		return nil
	}
	return &out
}

func encodeRule(r *Rule, has func(string) bool, own bool) RuleBody {
	out := RuleBody{Name: r.Name, When: r.WhenExpr}
	m := &r.Match
	mb := RuleMatchBody{
		Model: m.Model, Profile: m.Profile, Task: m.Task, DifficultyGte: m.DifficultyGte, DifficultyLt: m.DifficultyLt,
		Key: m.Key, KeyTags: m.KeyTags, Header: m.Header, Tags: m.Tags,
		Stream: textBool(m.Stream), HasTools: textBool(m.HasTools), HasImages: textBool(m.HasImages),
		EstInputTokensGte: m.EstInputTokensGte,
	}
	if !emptyMatch(m) {
		out.Match = &mb
	}
	s := &r.Set
	ob := OverrideBody{
		Profile: s.Profile, MinQuality: s.MinQuality, RoutingMode: s.RoutingMode, OnUnmet: s.OnUnmet,
		MaxCostPerRequestUSD: s.MaxCostPerRequestUSD.String(),
	}
	for _, l := range []struct {
		src []string
		dst **[]string
	}{{s.Prefer, &ob.Prefer}, {s.Allow, &ob.Allow}, {s.Deny, &ob.Deny}, {s.RequireTags, &ob.RequireTags}} {
		if l.src != nil {
			c := cloneList(l.src)
			*l.dst = &c
		}
	}
	// A rule's substitution fields are set when not zero: zero keeps the
	// policy's.
	sub := func(path string) bool {
		switch path {
		case "set.substitution.mode":
			return s.Substitution.Mode != ""
		case "set.substitution.max_quality_drop":
			return s.Substitution.MaxQualityDrop != 0
		}
		return false
	}
	ob.Substitution = encodeSubstitution("set.substitution", s.Substitution, sub)
	blockHas := func(path string) bool { return !own || has(path) }
	if s.Cache != nil {
		ob.Cache = encodeCache("set.cache", s.Cache, blockHas)
		if ob.Cache == nil {
			ob.Cache = &CacheBody{}
		}
	}
	if s.PromptCache != nil {
		ob.PromptCache = encodePromptCache("set.prompt_cache", s.PromptCache, blockHas)
		if ob.PromptCache == nil {
			ob.PromptCache = &PromptCacheBody{}
		}
	}
	if s.Hedging != nil {
		ob.Hedging = encodeHedging("set.hedging", s.Hedging, blockHas)
		if ob.Hedging == nil {
			ob.Hedging = &HedgingBody{}
		}
	}
	if !reflectZeroOverride(&ob) {
		out.Set = &ob
	}
	return out
}

func reflectZeroOverride(o *OverrideBody) bool {
	return o.Profile == "" && o.MinQuality == 0 && o.Prefer == nil && o.Allow == nil && o.Deny == nil &&
		o.RequireTags == nil && o.Substitution == nil && o.RoutingMode == "" && o.MaxCostPerRequestUSD == "" &&
		o.OnUnmet == "" && o.Cache == nil && o.PromptCache == nil && o.Hedging == nil
}

// PolicyHash returns the content hash of p, a flattened policy: the first
// 16 hex digits of the SHA-256 of its full body (NewPolicyBody with every
// field and rule) as JSON, which encoding/json writes in a canonical
// order. Its id and extends are not part of it, so two policies with the
// same content share a hash, and editing a policy or one of its ancestors
// changes the hash of every policy that inherits the edit.
func PolicyHash(p *Policy) string {
	b := NewPolicyBody(p, false)
	b.Extends = nil
	data, err := json.Marshal(b)
	if err != nil {
		panic(fmt.Sprintf("config: policy body does not encode: %v", err)) // only plain values
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// ContentHash returns the content hash of p, a flattened policy, as routing
// uses it in cache keys: its body (PolicyHash) and the definitions of the
// profiles it can select (min_quality, objective, max_ttft_ms of its
// allowed profiles, or of every profile when it allows all, plus its own
// profile, its rules' and defaultProfile), so that editing one of those
// profiles on a reload changes the keys too. profiles are the profiles in
// force.
func ContentHash(p *Policy, profiles map[string]Profile, defaultProfile string) string {
	names := map[string]bool{p.Profile: true, defaultProfile: true}
	if len(p.AllowedProfiles) == 0 {
		for n := range profiles {
			names[n] = true
		}
	}
	for _, n := range p.AllowedProfiles {
		names[n] = true
	}
	for i := range p.Rules {
		names[p.Rules[i].Set.Profile] = true
	}
	delete(names, "")
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	slices.Sort(sorted)
	h := sha256.New()
	h.Write([]byte(PolicyHash(p)))
	for _, n := range sorted {
		pr, ok := profiles[n]
		if !ok {
			fmt.Fprintf(h, ";%s:?", n)
			continue
		}
		obj := pr.Objective
		if obj == "" {
			obj = ObjectiveCost
		}
		fmt.Fprintf(h, ";%s:%s:%s:%d", n, strconv.FormatFloat(pr.MinQuality, 'g', -1, 64), obj, pr.MaxTTFTMs)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// PolicyHashIn is ContentHash with the profiles of c, a loaded
// configuration (the built-in ones when it configures none).
func PolicyHashIn(c *Config, p *Policy) string {
	profiles := c.Routing.Profiles
	if len(profiles) == 0 {
		profiles = DefaultProfiles()
	}
	def := c.Routing.DefaultProfile
	if def == "" {
		def = DefaultProfileName
	}
	return ContentHash(p, profiles, def)
}
