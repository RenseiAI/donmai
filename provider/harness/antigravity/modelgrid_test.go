package antigravity

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// TestModelSurfaces_Grid pins every combination of the two model surfaces,
// each absent, empty, unreadable ("bad"), offering the asked model ("a")
// or offering only another model ("other"), for a model asked and for an
// effort asked alone. A surface is chosen only when it is readable and
// offers at least one model, the option before the list; the write goes
// to the surface that was read.
func TestModelSurfaces_Grid(t *testing.T) {
	t.Parallel()
	const (
		uns = ModelSelectionUnsupported
		sel = ModelSelected
		not = ModelNotOffered
		na  = ModelEffortNotApplicable
	)
	for _, tc := range []struct {
		opt, list, surface string // surface: "opt", "list" or "" (none chosen)
		model, effort      string // outcome for the model asked, for the effort alone
		readError          string // "opt", "list", "both" or ""
	}{
		{"", "", "", uns, uns, ""},
		{"", "empty", "", uns, uns, ""},
		{"", "bad", "", uns, uns, "list"},
		{"", "a", "list", sel, sel, ""},
		{"", "other", "list", not, na, ""},
		{"empty", "", "", uns, uns, ""},
		{"empty", "empty", "", uns, uns, ""},
		{"empty", "bad", "", uns, uns, "list"},
		{"empty", "a", "list", sel, sel, ""},
		{"empty", "other", "list", not, na, ""},
		{"bad", "", "", uns, uns, "opt"},
		{"bad", "empty", "", uns, uns, "opt"},
		{"bad", "bad", "", uns, uns, "both"},
		{"bad", "a", "list", sel, sel, "opt"},
		{"bad", "other", "list", not, na, "opt"},
		{"a", "", "opt", sel, sel, ""},
		{"a", "empty", "opt", sel, sel, ""},
		{"a", "bad", "opt", sel, sel, "list"},
		{"a", "a", "opt", sel, sel, ""},
		{"a", "other", "opt", sel, sel, ""},
		{"other", "", "opt", not, na, ""},
		{"other", "empty", "opt", not, na, ""},
		{"other", "bad", "opt", not, na, "list"},
		{"other", "a", "opt", not, na, ""},
		{"other", "other", "opt", not, na, ""},
	} {
		for _, req := range []struct {
			model   string
			outcome string
		}{{"gemini-4-neon", tc.model}, {"", tc.effort}} {
			name := "opt=" + tc.opt + ",list=" + tc.list + ",model=" + req.model
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var flags []string
				if tc.opt != "" {
					flags = append(flags, "opt-"+tc.opt)
				}
				if tc.list != "" {
					flags = append(flags, "list-"+tc.list)
				}
				f := newFixture(t, nil)
				spec := f.spec(strings.Join(flags, ","), "echo ran")
				spec.Model, spec.Effort = req.model, agent.EffortHigh
				h := f.spawn(spec)
				evs := drain(t, h)
				term := terminalOf(t, evs)
				if refused := req.outcome == not; term.Success == refused || (refused && term.ErrorSubtype != string(ConditionModelNotEntitled)) {
					t.Errorf("terminal = %+v", term)
				}
				s, _ := selectionOf(t, evs)
				surface := map[string]string{"opt": ModelSurfaceConfigOption, "list": ModelSurfaceModelList}[tc.surface]
				if s.Outcome != req.outcome || s.Surface != surface {
					t.Errorf("outcome %q surface %q, want %q %q", s.Outcome, s.Surface, req.outcome, surface)
				}
				var wantRead []string
				if tc.readError == "opt" || tc.readError == "both" {
					wantRead = append(wantRead, ModelSurfaceConfigOption)
				}
				if tc.readError == "list" || tc.readError == "both" {
					wantRead = append(wantRead, ModelSurfaceModelList)
				}
				var gotRead []string
				for _, part := range strings.Split(s.ReadError, "; ") {
					if k, _, ok := strings.Cut(part, ": "); ok {
						gotRead = append(gotRead, k)
					}
				}
				if !slices.Equal(gotRead, wantRead) {
					t.Errorf("read error %q, want failures of %v", s.ReadError, wantRead)
				}
				var wantModel, wantConfig []string
				if req.outcome == sel {
					switch tc.surface {
					case "opt":
						wantConfig = []string{"model=gemini-4-neon-high"}
					case "list":
						wantModel = []string{"gemini-4-neon-high"}
					}
				}
				r := f.readReport()
				if !slices.Equal(r.ModelSets, wantModel) || !slices.Equal(r.ConfigSets, wantConfig) {
					t.Errorf("set_model %v, set_config_option %v; want %v %v", r.ModelSets, r.ConfigSets, wantModel, wantConfig)
				}
			})
		}
	}
}

// TestModelSurfaces_ReadErrorIsBounded: a 5000-character option id and a
// 100 KB malformed list each leave a read failure within the bound, with
// no program identifier repeated.
func TestModelSurfaces_ReadErrorIsBounded(t *testing.T) {
	t.Parallel()
	for _, script := range []string{"models-longid", "modellist-huge", "models-longid,modellist-huge"} {
		f := newFixture(t, nil)
		spec := f.spec(script, "echo ran")
		spec.Model = "gemini-4-neon"
		s, _ := selectionOf(t, drain(t, f.spawn(spec)))
		if s.Outcome != ModelSelectionUnsupported || s.ReadError == "" || len(s.ReadError) > MaxReadErrorBytes ||
			strings.Contains(s.ReadError, strings.Repeat("m", 50)) || strings.Contains(s.ReadError, strings.Repeat("x", 50)) {
			t.Errorf("%s: outcome %q, read error (%d bytes) %q", script, s.Outcome, len(s.ReadError), s.ReadError)
		}
	}
	long := strings.Repeat("é", MaxReadErrorBytes)
	if got := boundReadError(long); len(got) > MaxReadErrorBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, ReadErrorCutMarker) {
		t.Errorf("bound of %d bytes = %d bytes, valid %v: %q", len(long), len(got), utf8.ValidString(got), got)
	}
	if got := boundReadError("short"); got != "short" {
		t.Errorf("short text changed: %q", got)
	}
}

// TestModelSurfaces_BlankIDsCountAsOffered pins today's reading of entries
// whose id is blank: they count as offered, so a surface that offers only
// them is chosen, and a model asked through it is not offered (the session
// is refused as model_not_entitled) rather than unsupported.
func TestModelSurfaces_BlankIDsCountAsOffered(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]acp.SessionState{
		"option": {ConfigOptions: []acp.SessionConfigOption{{
			ID: "model", Category: "model", Type: "select", CurrentValue: json.RawMessage(`""`),
			Options: json.RawMessage(`[{"value":"","name":"Blank"}]`),
		}}},
		"list": {ModelsRaw: json.RawMessage(`{"currentModelId":"","availableModels":[{"modelId":"","name":"Blank"}]}`)},
	} {
		s, _, failures := offeredModels(state)
		if s == nil || !slices.Equal(s.offered, []string{""}) || len(failures) != 0 {
			t.Fatalf("%s: surface %+v, read failures %v", name, s, failures)
		}
		if c, ok := ChooseModel("gemini-4-neon", agent.EffortHigh, s.offered, s.current); ok {
			t.Errorf("%s: a blank entry matched the asked model: %+v", name, c)
		}
	}
}
