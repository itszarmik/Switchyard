package router

import (
	"slices"
	"strings"
	"testing"

	"switchyard/internal/catalog"
	"switchyard/internal/config"
	"switchyard/internal/schema"
)

// TestExtraCapabilities checks Input.Extra, the Responses API's view: a
// candidate the hook gives tools to passes the capability filter without
// them in its catalog list, has nothing dropped for them, and says why in
// the explanation; a candidate the hook gives nothing is excluded as
// before, and without the hook (every other endpoint) nothing changes.
func TestExtraCapabilities(t *testing.T) {
	c := buildCatalog(t, []pspec{{id: "openai"}, {id: "other"}}, []mspec{{
		id: "gpt", caps: []string{"streaming", "json_schema", "responses"},
		quality: map[string]float64{"general": 0.9},
		deps: []dspec{
			{provider: "openai", in: "1", out: "1"},
			{provider: "other", in: "0.5", out: "0.5"},
		},
	}})
	r := New(c, newTracker(), config.Routing{})
	in := concreteInput(t, c, "gpt")
	in.Required = schema.CapabilitySet{schema.CapTools: {}, schema.CapParallelTools: {}, schema.CapJSONSchema: {}}
	in.Drop = true // parallel_tools is droppable: it must be met, not dropped

	_, err := r.Decide(in)
	if err == nil {
		t.Fatal("without Extra, a deployment without tools was planned")
	}

	in.Extra = &ExtraCapabilities{Why: "native Responses API", Of: func(d *catalog.Deployment) schema.CapabilitySet {
		if d.Provider == "openai" {
			return schema.CapabilitySet{schema.CapTools: {}, schema.CapParallelTools: {}, schema.CapForcedTools: {}}
		}
		return nil
	}}
	dec, err := r.Decide(in)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if ids := planIDs(dec.Plan); !slices.Equal(ids, []string{"gpt@openai"}) || len(dec.Plan[0].Dropped) != 0 {
		t.Fatalf("plan %v, dropped %v", ids, dec.Plan[0].Dropped)
	}
	ex := reasons(dec.Explanation)
	if !strings.Contains(ex["gpt@other"], "tools") {
		t.Errorf("gpt@other excluded by %q", ex["gpt@other"])
	}
	for _, ci := range dec.Explanation.Candidates {
		if ci.Deployment == "gpt@openai" && !slices.Contains(ci.Notes, "capabilities from the native Responses API: parallel_tools, tools") {
			t.Errorf("notes %v", ci.Notes)
		}
		if ci.Deployment == "gpt@other" && slices.ContainsFunc(ci.Notes, func(n string) bool { return strings.HasPrefix(n, NoteExtraCapabilities) }) {
			t.Errorf("gpt@other notes %v", ci.Notes)
		}
	}

	// Capabilities beyond the hook's stay required: json_schema is the
	// model's, vision is not given.
	in.Required[schema.CapVision] = struct{}{}
	if _, err := r.Decide(in); err == nil {
		t.Error("vision was satisfied by the hook")
	}
}
