package antigravity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
)

// TestModelSurfaces drives selection through each model surface the
// program may offer: the older model list alone, both surfaces with
// different values (the configuration option wins), and unreadable
// surfaces (never a refusal; the session runs on the program's default
// unless a readable surface remains).
func TestModelSurfaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script, model string
		effort              agent.EffortLevel
		surface, outcome    string
		surfaces            []string
		chosen              string
		modelSets           []string
		configSets          []string
		readError           string
	}{
		{
			"list: a model only the list offers", "modellist", "gemini-4-flash", "", ModelSurfaceModelList, ModelSelected,
			[]string{ModelSurfaceModelList},
			"gemini-4-flash",
			[]string{"gemini-4-flash"},
			nil, "",
		},
		{
			"list: effort clamps among the listed variants", "modellist", "gemini-4-neon", agent.EffortXHigh, ModelSurfaceModelList, ModelSelected,
			[]string{ModelSurfaceModelList},
			"gemini-4-neon-high",
			[]string{"gemini-4-neon-high"},
			nil, "",
		},
		{
			"list: the current variant is not set again", "modellist", "gemini-4-neon", agent.EffortLow, ModelSurfaceModelList, ModelAlreadyCurrent,
			[]string{ModelSurfaceModelList},
			"gemini-4-neon-low", nil, nil, "",
		},
		{
			"list: effort only keeps the current model", "modellist", "", agent.EffortHigh, ModelSurfaceModelList, ModelSelected,
			[]string{ModelSurfaceModelList},
			"gemini-4-neon-high",
			[]string{"gemini-4-neon-high"},
			nil, "",
		},
		{
			"both: the option wins", "models,modellist", "gemini-4-neon", agent.EffortXHigh, ModelSurfaceConfigOption, ModelSelected,
			[]string{ModelSurfaceConfigOption, ModelSurfaceModelList},
			"gemini-4-neon-xhigh", nil,
			[]string{"model=gemini-4-neon-xhigh"},
			"",
		},
		{
			"unreadable option, no list", "models-bad", "gemini-4-neon", agent.EffortHigh, "", ModelSelectionUnsupported,
			[]string{ModelSurfaceConfigOption},
			"", nil, nil, ModelSurfaceConfigOption + ": ",
		},
		{
			"unreadable list, no option", "modellist-bad", "gemini-4-neon", agent.EffortHigh, "", ModelSelectionUnsupported,
			[]string{ModelSurfaceModelList},
			"", nil, nil, ModelSurfaceModelList + ": ",
		},
		{
			"unreadable option, readable list", "models-bad,modellist", "gemini-4-flash", "", ModelSurfaceModelList, ModelSelected,
			[]string{ModelSurfaceConfigOption, ModelSurfaceModelList},
			"gemini-4-flash",
			[]string{"gemini-4-flash"},
			nil, ModelSurfaceConfigOption + ": ",
		},
		{
			"readable option, unreadable list", "models,modellist-bad", "gemini-4-neon", agent.EffortHigh, ModelSurfaceConfigOption, ModelSelected,
			[]string{ModelSurfaceConfigOption, ModelSurfaceModelList},
			"gemini-4-neon-high", nil,
			[]string{"model=gemini-4-neon-high"},
			ModelSurfaceModelList + ": ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec(tc.script, "echo ran")
			spec.Model, spec.Effort = tc.model, tc.effort
			h := f.spawn(spec)
			evs := drain(t, h)
			if err := conformance.CheckEventContract(evs); err != nil {
				t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
			}
			if term := terminalOf(t, evs); !term.Success || term.Message != "ran" {
				t.Fatalf("terminal = %+v", term)
			}
			if c := h.Condition(); c != nil {
				t.Errorf("condition = %+v, want none", c)
			}
			sel, _ := selectionOf(t, evs)
			if sel.Surface != tc.surface || sel.Outcome != tc.outcome || sel.Chosen != tc.chosen || !slices.Equal(sel.Surfaces, tc.surfaces) {
				t.Errorf("selection = %+v", sel)
			}
			if (tc.readError == "") != (sel.ReadError == "") || !strings.HasPrefix(sel.ReadError, tc.readError) {
				t.Errorf("read error = %q, want prefix %q", sel.ReadError, tc.readError)
			}
			if tc.outcome == ModelSelectionUnsupported && (sel.Note != ModelSelectionUnsupportedNote || len(sel.Offered) != 0 || h.Launch().ModelApplied) {
				t.Errorf("unsupported: note %q offered %v applied %v", sel.Note, sel.Offered, h.Launch().ModelApplied)
			}
			if tc.chosen != "" && !h.Launch().ModelApplied {
				t.Errorf("launch record does not say the model was applied")
			}
			r := f.readReport()
			if !slices.Equal(r.ModelSets, tc.modelSets) || !slices.Equal(r.ConfigSets, tc.configSets) || r.Prompts != 1 {
				t.Errorf("set_model %v, set_config_option %v, prompts %d", r.ModelSets, r.ConfigSets, r.Prompts)
			}
		})
	}
}

// TestModelSurfaces_NotOffered: a model the chosen surface does not offer
// is refused before any turn, also when the other surface lists it.
func TestModelSurfaces_NotOffered(t *testing.T) {
	t.Parallel()
	for script, model := range map[string]string{"modellist": "gemini-4-pro", "models,modellist": "gemini-4-flash"} {
		f := newFixture(t, nil)
		spec := f.spec(script, "echo ran")
		spec.Model = model
		h := f.spawn(spec)
		evs := drain(t, h)
		if term := terminalOf(t, evs); term.Success || term.ErrorSubtype != string(ConditionModelNotEntitled) {
			t.Fatalf("%s: terminal = %+v", script, term)
		}
		if sel, _ := selectionOf(t, evs); sel.Outcome != ModelNotOffered || sel.Chosen != "" {
			t.Errorf("%s: selection = %+v", script, sel)
		}
		if r := f.readReport(); r.Prompts != 0 || len(r.ModelSets) != 0 || len(r.ConfigSets) != 0 {
			t.Errorf("%s: prompts %d, set_model %v, set_config_option %v", script, r.Prompts, r.ModelSets, r.ConfigSets)
		}
	}
}

// TestModelSurfaces_SetModelFails: a program that refuses session/set_model
// fails the spawn; no prompt is sent.
func TestModelSurfaces_SetModelFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("modellist,modellist-seterror", "echo ran")
	spec.Model = "gemini-4-flash"
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := f.provider.Spawn(ctx, spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("Spawn = %v; want a spawn failure", err)
	}
	if r := f.readReport(); r.Prompts != 0 || !slices.Equal(r.ModelSets, []string{"gemini-4-flash"}) {
		t.Errorf("prompts %d, set_model %v", r.Prompts, r.ModelSets)
	}
}
