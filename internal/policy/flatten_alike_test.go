package policy

import (
	"encoding/json"
	"io/fs"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"switchyard/internal/config"
)

func tryLoad(text string) (*config.Config, error) {
	files := map[string]string{"cfg.yaml": text}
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
		return nil, err
	}
	return snap.Config(), nil
}

// Review round 1 (reviewer A): a parent and child given as config YAML (JSON flow mappings) and
// as database bodies flatten to the same policy (same content hash).
func TestConfigAndDatabaseFlattenAlike(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 5))
	same, skipped := 0, 0
	for i := range 1500 {
		pb := randomPolicy(rng, "")
		cb := randomPolicy(rng, "cp")
		text := strings.Replace(mainConfig, "policies:\n", "policies:\n  - {\"id\":\"cp\","+pb[1:]+"\n  - {\"id\":\"cc\","+cb[1:]+"\n", 1)
		cfg, err := tryLoad(text)
		if err != nil {
			if skipped < 3 {
				t.Log(err)
			}
			skipped++
			continue
		}
		var want *config.Policy
		for j := range cfg.Policies {
			if cfg.Policies[j].ID == "cc" {
				want = &cfg.Policies[j]
			}
		}
		// The same two bodies from the database, over a config without them.
		base, err := tryLoad(mainConfig)
		if err != nil {
			t.Fatal(err)
		}
		got := dbPolicies(t, base, map[string]string{"cp": pb, "cc": cb})
		var g *config.Policy
		for _, p := range got {
			if p.ID == "cc" {
				g = p
			}
		}
		if config.PolicyHash(want) != config.PolicyHash(g) {
			wb, _ := jsonBody(want)
			gb, _ := jsonBody(g)
			t.Fatalf("case %d: config and database flatten differently\nparent %s\nchild %s\nconfig   %s\ndatabase %s", i, pb, cb, wb, gb)
		}
		same++
	}
	t.Logf("%d compared, %d skipped (config refused)", same, skipped)
	if same < 200 {
		t.Errorf("only %d compared", same)
	}
}

func jsonBody(p *config.Policy) (string, error) {
	b := config.NewPolicyBody(p, false)
	data, err := jsonMarshal(b)
	return string(data), err
}

var jsonMarshal = func(v any) ([]byte, error) { return json.Marshal(v) }
