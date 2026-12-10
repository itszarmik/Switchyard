package policy

import (
	"encoding/json"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"switchyard/internal/config"
)

// Review round 1, A1: a configuration policy that extends another is
// flattened when the configuration loads; a database policy that extends
// it must inherit its own fields, not have it merged onto its parent
// again.

// configChain has a configuration policy (cchild) that extends another
// configuration policy (cparent) and overrides fields of it.
const configChain = catalog + `
policies:
  - id: cparent
    baseline_model: m
  - id: cchild
    extends: cparent
    max_cost_per_request_usd: "0.01"
    deny: ["m@b"]
    on_unmet: reject
routing:
  profiles:
    cheap: {min_quality: 0.65}
    balanced: {min_quality: 0.8}
`

func TestDatabasePolicyOverConfigChainKeepsItsFields(t *testing.T) {
	e, cfg := newEngine(t, configChain)
	o := overlay(t, e, cfg, map[string]string{"ops": `{"extends":"cchild"}`})
	r := Request{Model: "auto"}
	want, err := o.Resolve(config.Tenant{ID: "x", Policy: "cchild"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := o.Resolve(config.Tenant{ID: "x", Policy: "ops"}, "", r)
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxCostPerRequestNano != want.MaxCostPerRequestNano || len(got.Deny) != len(want.Deny) || got.OnUnmet != want.OnUnmet {
		t.Errorf("ops (extends cchild): cap %d deny %v on_unmet %q; cchild: cap %d deny %v on_unmet %q",
			got.MaxCostPerRequestNano, got.Deny, got.OnUnmet, want.MaxCostPerRequestNano, want.Deny, want.OnUnmet)
	}
	if got.PolicyHash != want.PolicyHash {
		t.Errorf("ops sets nothing of its own, yet its hash %s differs from cchild's %s", got.PolicyHash, want.PolicyHash)
	}
}

func TestTenantPolicyOverConfigChainFlattensItsBase(t *testing.T) {
	_, cfg := newEngine(t, configChain)
	ps := dbPolicies(t, cfg, map[string]string{"~acme.mine": `{"extends":"cchild"}`})
	if got := ps[0].MaxCostPerRequestUSD.String(); got != "0.01" {
		t.Errorf("flattened ~acme.mine cost cap = %q, want the base cchild's 0.01", got)
	}
	if got := ps[0].Chain(); strings.Join(got, ",") != "~acme.mine,cchild,cparent" {
		t.Errorf("chain = %v", got)
	}
}

func TestConfigAncestorEditChangesDatabaseHash(t *testing.T) {
	hashOf := func(text string) string {
		e, cfg := newEngine(t, text)
		o := overlay(t, e, cfg, map[string]string{"ops": `{"extends":"cchild"}`})
		return o.PolicyHash("ops")
	}
	base := hashOf(configChain)
	for name, edited := range map[string]string{
		"child's cap":  strings.Replace(configChain, `"0.01"`, `"0.02"`, 1),
		"root's model": strings.Replace(configChain, "  - id: cparent\n    baseline_model: m\n", "  - id: cparent\n    baseline_model: m\n    prefer: [\"m@a\"]\n", 1),
	} {
		if hashOf(edited) == base {
			t.Errorf("editing the config ancestor (%s) kept the database policy's hash %s", name, base)
		}
	}
}

// exampleConfig loads configs/switchyard.example.yaml with every
// variable set.
func exampleConfig(t *testing.T) *config.Config {
	t.Helper()
	root := filepath.Join("..", "..")
	snap, err := config.Load(filepath.Join(root, "configs", "switchyard.example.yaml"), config.LoadOptions{
		LookupEnv: func(k string) (string, bool) {
			v, ok := map[string]string{"ANTHROPIC_API_KEY": "x", "DATABASE_URL": "postgres://u:p@localhost/db",
				"GEMINI_API_KEY": "x", "OPENAI_API_KEY": "x", "TOGETHER_API_KEY": "x"}[k]
			return v, ok
		},
		ReadFile: os.ReadFile,
		Glob:     filepath.Glob,
	})
	if err != nil {
		t.Fatalf("load the example config: %v", err)
	}
	return snap.Config()
}

// fullBody returns p's full body as JSON, without its id and extends.
func fullBody(p *config.Policy) string {
	b := config.NewPolicyBody(p, false)
	b.Extends = nil
	data, _ := json.Marshal(b)
	return string(data)
}

// TestDatabaseChildFlattensLikeConfigChain is the differential test of
// A1: for every policy of the example config (chains included) and for
// generated configuration chains, a database policy that extends a
// configuration policy flattens exactly like the same chain written
// entirely in the configuration, and editing any configuration ancestor
// changes the database policy's hash.
func TestDatabaseChildFlattensLikeConfigChain(t *testing.T) {
	cfg := exampleConfig(t)
	for i := range cfg.Policies {
		p := &cfg.Policies[i]
		ps := dbPolicies(t, cfg, map[string]string{"db-child": `{"extends":"` + p.ID + `"}`})
		if got, want := fullBody(ps[0]), fullBody(p); got != want {
			t.Errorf("example %s: a database child that sets nothing flattens to\n%s\nnot\n%s", p.ID, got, want)
		}
		if ps[0].Chain()[1] != p.ID || len(ps[0].Chain()) != len(p.Chain())+1 {
			t.Errorf("example %s: chain %v over %v", p.ID, ps[0].Chain(), p.Chain())
		}
	}

	rng := rand.New(rand.NewPCG(18, 1))
	clean := func(body string) string {
		// The test catalog has no embedding model for the semantic cache.
		return strings.ReplaceAll(body, `"semantic":{"enabled":true`, `"semantic":{"enabled":false`)
	}
	withID := func(id, body string) string { return `{"id":"` + id + `",` + strings.TrimPrefix(body, "{") }
	files := map[string]string{}
	load := func(text string) *config.Config {
		files["cfg.yaml"] = text
		snap, err := config.Load("cfg.yaml", config.LoadOptions{
			LookupEnv: func(string) (string, bool) { return "", false },
			ReadFile: func(name string) ([]byte, error) {
				if s, ok := files[filepath.Clean(name)]; ok {
					return []byte(s), nil
				}
				return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
			},
			Glob: func(string) ([]string, error) { return nil, nil },
		})
		if err != nil {
			t.Fatalf("config.Load:\n%v\n%s", err, text)
		}
		return snap.Config()
	}
	profiles := "routing:\n  profiles:\n    cheap: {min_quality: 0.65}\n    balanced: {min_quality: 0.8}\n    quality: {min_quality: 0.92}\n    fast: {min_quality: 0.8, objective: latency, max_ttft_ms: 800}\n"
	for i := range 150 {
		depth := 1 + rng.IntN(3) // config chains of 1 to 3 policies
		bodies := []string{clean(randomPolicy(rng, ""))}
		for d := 1; d < depth; d++ {
			bodies = append(bodies, clean(randomPolicy(rng, "c"+string(rune('0'+d-1)))))
		}
		leaf := "c" + string(rune('0'+depth-1))
		child := clean(randomPolicy(rng, leaf))
		yaml := func(root string) string {
			s := catalog + profiles + "policies:\n"
			for d, b := range bodies {
				if d == 0 {
					b = root
				}
				s += "  - " + withID("c"+string(rune('0'+d)), b) + "\n"
			}
			return s + "  - " + withID("all-config", child) + "\n"
		}
		cfg := load(yaml(bodies[0]))
		ps := dbPolicies(t, cfg, map[string]string{"db-child": child})
		var inConfig *config.Policy
		for j := range cfg.Policies {
			if cfg.Policies[j].ID == "all-config" {
				inConfig = &cfg.Policies[j]
			}
		}
		if got, want := fullBody(ps[0]), fullBody(inConfig); got != want {
			t.Fatalf("case %d: database child of %s flattens to\n%s\nthe same chain in config to\n%s\nbodies %v child %s", i, leaf, got, want, bodies, child)
		}
		// Editing the configuration's root (a rule, which every
		// descendant inherits) changes the database child's hash.
		rule := `{"name":"edited","match":{"key":"zz"},"set":{"min_quality":0.1}}`
		root := strings.Replace(bodies[0], `"rules":[]`, `"rules":[`+rule+`]`, 1)
		if root == bodies[0] {
			root = strings.Replace(bodies[0], `"rules":[`, `"rules":[`+rule+`,`, 1)
		}
		edited := load(yaml(root))
		eps := dbPolicies(t, edited, map[string]string{"db-child": child})
		if config.PolicyHash(eps[0]) == config.PolicyHash(ps[0]) {
			t.Fatalf("case %d: editing the config root kept the database child's hash", i)
		}
	}
}

// TestProfileEditChangesHash: the content hash covers the definitions of
// the profiles a policy can select, so a profile edit on a reload changes
// cached auto-routed keys; a profile the policy cannot select does not.
func TestProfileEditChangesHash(t *testing.T) {
	hashOf := func(text string) (string, string) {
		e, cfg := newEngine(t, text)
		o := overlay(t, e, cfg, map[string]string{"ops": `{"extends":"cchild","allowed_profiles":["cheap"],"profile":"cheap"}`})
		if got, want := o.PolicyHash("ops"), config.PolicyHashIn(cfg, dbPolicies(t, cfg, map[string]string{"ops": `{"extends":"cchild","allowed_profiles":["cheap"],"profile":"cheap"}`})[0]); got != want {
			t.Errorf("engine hash %s, admin hash %s", got, want)
		}
		return o.PolicyHash("cchild"), o.PolicyHash("ops")
	}
	child, ops := hashOf(configChain)
	child2, ops2 := hashOf(strings.Replace(configChain, "cheap: {min_quality: 0.65}", "cheap: {min_quality: 0.7}", 1))
	if child == child2 || ops == ops2 {
		t.Error("editing a selectable profile kept the hash")
	}
	child3, ops3 := hashOf(strings.Replace(configChain, "balanced: {min_quality: 0.8}", "balanced: {min_quality: 0.85}", 1))
	if child == child3 {
		t.Error("cchild allows every profile: editing balanced must change its hash")
	}
	if ops != ops3 && strings.Contains(configChain, "default_profile") {
		t.Error("a profile ops cannot select changed its hash")
	}
}
