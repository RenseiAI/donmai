package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
)

// TestChooseModel_Table pins the mapping rule documented on ChooseModel.
func TestChooseModel_Table(t *testing.T) {
	t.Parallel()
	neon := []string{"gemini-4-neon-xhigh", "gemini-4-neon-high", "gemini-4-neon-medium", "gemini-4-neon-low", "gemini-pro-orchestrator-neon", "gemini-4-neon-turbo"}
	for _, tc := range []struct {
		name    string
		model   string
		effort  agent.EffortLevel
		offered []string
		current string
		want    string
		applied agent.EffortLevel
		ok      bool
	}{
		{"low", "gemini-4-neon", agent.EffortLow, neon, "", "gemini-4-neon-low", agent.EffortLow, true},
		{"medium", "gemini-4-neon", agent.EffortMedium, neon, "", "gemini-4-neon-medium", agent.EffortMedium, true},
		{"high", "gemini-4-neon", agent.EffortHigh, neon, "", "gemini-4-neon-high", agent.EffortHigh, true},
		{"xhigh", "gemini-4-neon", agent.EffortXHigh, neon, "", "gemini-4-neon-xhigh", agent.EffortXHigh, true},
		{"max clamps down to xhigh", "gemini-4-neon", agent.EffortMax, neon, "", "gemini-4-neon-xhigh", agent.EffortXHigh, true},
		{"tie goes to the lower level", "m", agent.EffortMedium, []string{"m-high", "m-low"}, "", "m-low", agent.EffortLow, true},
		{"clamps up when nothing is lower", "m", agent.EffortLow, []string{"m-xhigh", "m-high"}, "", "m-high", agent.EffortHigh, true},
		{"no effort keeps the current variant", "gemini-4-neon", "", neon, "gemini-4-neon-high", "gemini-4-neon-high", agent.EffortHigh, true},
		{"no effort, current elsewhere: nearest to medium", "gemini-4-neon", "", neon, "gemini-pro-orchestrator-neon", "gemini-4-neon-medium", agent.EffortMedium, true},
		{"no effort, low/medium/high/xhigh in any order: medium", "m", "", []string{"m-xhigh", "m-high", "m-low", "m-medium"}, "", "m-medium", agent.EffortMedium, true},
		{"no effort, low/high: tie to the lower", "m", "", []string{"m-high", "m-low"}, "", "m-low", agent.EffortLow, true},
		{"no effort, only above medium: the nearest", "m", "", []string{"m-max", "m-high"}, "", "m-high", agent.EffortHigh, true},
		{"unknown effort is no effort", "gemini-4-neon", "minimal", neon, "gemini-4-neon-low", "gemini-4-neon-low", agent.EffortLow, true},
		{"no effort, bare name offered", "m", "", []string{"m-high", "m"}, "", "m", "", true},
		{"model with no effort variants ignores effort", "gemini-pro-orchestrator-neon", agent.EffortHigh, neon, "", "gemini-pro-orchestrator-neon", "", true},
		{"exact full name keeps its own effort", "gemini-4-neon-high", agent.EffortLow, neon, "", "gemini-4-neon-high", agent.EffortHigh, true},
		{"unknown suffix is passed over, exact name honored", "gemini-4-neon-turbo", agent.EffortHigh, neon, "", "gemini-4-neon-turbo", "", true},
		{"absent model", "gemini-4-flash", agent.EffortHigh, neon, "gemini-4-neon-medium", "", "", false},
		{"prefix is not a match", "gemini-4", agent.EffortHigh, neon, "", "", "", false},
		{"unknown suffix is never a variant", "gemini-4-neon", agent.EffortHigh, []string{"gemini-4-neon-turbo", "gemini-4-neon-ultra"}, "", "", "", false},
		{"nothing offered", "gemini-4-neon", agent.EffortHigh, nil, "", "", "", false},
		{"empty model chooses nothing", "", agent.EffortHigh, neon, "gemini-4-neon-low", "", "", false},
	} {
		got, ok := ChooseModel(tc.model, tc.effort, tc.offered, tc.current)
		if ok != tc.ok || got.Value != tc.want || got.Effort != tc.applied {
			t.Errorf("%s: ChooseModel(%q, %q) = %+v, %v; want %q %q %v", tc.name, tc.model, tc.effort, got, ok, tc.want, tc.applied, tc.ok)
		}
	}
}

// TestRule5_ModelOnlyFromOfferedValues: whatever is asked, the chosen name
// is one the program offered, and a choice is refused only when the model
// is absent from the offered values (never because of the effort).
func TestRule5_ModelOnlyFromOfferedValues(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed makes the property check repeatable.
	names := []string{"a", "a-low", "a-medium", "a-high", "a-xhigh", "a-max", "a-turbo", "b", "b-high", "a-b-low"}
	efforts := append([]agent.EffortLevel{"", "minimal"}, agent.EffortLevels()...)
	for i := 0; i < 5000; i++ {
		var offered []string
		for _, n := range names {
			if r.IntN(2) == 0 {
				offered = append(offered, n)
			}
		}
		model := names[r.IntN(len(names))]
		effort := efforts[r.IntN(len(efforts))]
		got, ok := ChooseModel(model, effort, offered, names[r.IntN(len(names))])
		if ok && !slices.Contains(offered, got.Value) {
			t.Fatalf("ChooseModel(%q, %q, %v) chose %q, not offered", model, effort, offered, got.Value)
		}
		family := slices.ContainsFunc(offered, func(v string) bool {
			base, _, isVariant := splitEffort(v)
			return v == model || (isVariant && base == model)
		})
		if ok != family {
			t.Fatalf("ChooseModel(%q, %q, %v) ok=%v, want %v", model, effort, offered, ok, family)
		}
	}
}

func selectionOf(t *testing.T, evs []agent.Event) (ModelSelection, *agent.SystemEvent) {
	t.Helper()
	var sel ModelSelection
	var applied *agent.SystemEvent
	found := false
	for _, ev := range evs {
		se, ok := ev.(agent.SystemEvent)
		if !ok {
			continue
		}
		switch se.Subtype {
		case SystemSubtypeModelSelection:
			found = true
			if err := json.Unmarshal([]byte(se.Message), &sel); err != nil {
				t.Fatalf("model selection record: %v", err)
			}
		case agent.SystemSubtypeAppliedReasoningEffort:
			applied = &se
		}
	}
	if !found {
		t.Fatalf("no model selection record; kinds %v", kinds(evs))
	}
	return sel, applied
}

// TestModelSelection_Fixtures drives a session against the stub's offered
// values for each effort, for a model with no effort variants, for an
// effort alone and for an absent model.
func TestModelSelection_Fixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script, model string
		effort              agent.EffortLevel
		chosen              string
		applied             agent.EffortLevel
		outcome             string
		set                 []string
	}{
		{"low", "models", "gemini-4-neon", agent.EffortLow, "gemini-4-neon-low", agent.EffortLow, ModelSelected, []string{"model=gemini-4-neon-low"}},
		{"medium is current", "models", "gemini-4-neon", agent.EffortMedium, "gemini-4-neon-medium", agent.EffortMedium, ModelAlreadyCurrent, nil},
		{"high", "models", "gemini-4-neon", agent.EffortHigh, "gemini-4-neon-high", agent.EffortHigh, ModelSelected, []string{"model=gemini-4-neon-high"}},
		{"xhigh", "models", "gemini-4-neon", agent.EffortXHigh, "gemini-4-neon-xhigh", agent.EffortXHigh, ModelSelected, []string{"model=gemini-4-neon-xhigh"}},
		{"max clamps", "models", "gemini-4-neon", agent.EffortMax, "gemini-4-neon-xhigh", agent.EffortXHigh, ModelSelected, []string{"model=gemini-4-neon-xhigh"}},
		{"no effort", "models", "gemini-4-neon", "", "gemini-4-neon-medium", agent.EffortMedium, ModelAlreadyCurrent, nil},
		{"no effort variants", "models", "gemini-pro-orchestrator-neon", agent.EffortHigh, "gemini-pro-orchestrator-neon", "", ModelSelected, []string{"model=gemini-pro-orchestrator-neon"}},
		{"effort only", "models", "", agent.EffortHigh, "gemini-4-neon-high", agent.EffortHigh, ModelSelected, []string{"model=gemini-4-neon-high"}},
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
			sel, applied := selectionOf(t, evs)
			if sel.Chosen != tc.chosen || sel.AppliedEffort != tc.applied || sel.Outcome != tc.outcome {
				t.Errorf("selection = %+v", sel)
			}
			if applied == nil || agent.EffortLevel(applied.Message) != tc.applied {
				t.Errorf("applied effort event = %+v, want %q", applied, tc.applied)
			}
			if got := f.readReport().ConfigSets; !slices.Equal(got, tc.set) {
				t.Errorf("set_config_option calls = %v, want %v", got, tc.set)
			}
			if tc.script == "models" && (!slices.Equal(sel.Offered, stubModelValues) || sel.OptionID != "model" || sel.Current != stubModelCurrent) {
				t.Errorf("offered %v option %q current %q", sel.Offered, sel.OptionID, sel.Current)
			}
			if l := h.Launch(); l.ModelRequested != tc.model || l.ModelApplied != (tc.chosen != "") {
				t.Errorf("launch record model %q applied %v", l.ModelRequested, l.ModelApplied)
			}
		})
	}
}

// TestModelSelection_NotOffered: a model the program's model option does
// not offer ends the session with model_not_entitled before any turn: the
// prompt is never sent, no option is set, no other model is tried, and the
// observation names what was offered.
func TestModelSelection_NotOffered(t *testing.T) {
	t.Parallel()
	for script, reason := range map[string]string{"models": ModelNotEntitledInstruction} {
		f := newFixture(t, nil)
		spec := f.spec(script, "echo ran")
		spec.Model, spec.Effort = "gemini-4-flash", agent.EffortHigh
		h := f.spawn(spec)
		evs := drain(t, h)
		if err := conformance.CheckEventContract(evs); err != nil {
			t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
		}
		term := terminalOf(t, evs)
		if term.Success || term.ErrorSubtype != string(ConditionModelNotEntitled) || len(term.Errors) != 1 || term.Errors[0] != reason {
			t.Fatalf("%q: terminal = %+v", script, term)
		}
		if c := h.Condition(); c == nil || c.Kind != ConditionModelNotEntitled || c.Instruction != reason {
			t.Errorf("%q: condition = %+v", script, c)
		}
		sel, applied := selectionOf(t, evs)
		if sel.Outcome != ModelNotOffered || sel.Chosen != "" || applied != nil || sel.RequestedModel != "gemini-4-flash" {
			t.Errorf("%q: selection %+v applied %+v", script, sel, applied)
		}
		if script == "models" && !slices.Equal(sel.Offered, stubModelValues) {
			t.Errorf("offered = %v", sel.Offered)
		}
		r := f.readReport()
		if r.Prompts != 0 || len(r.ConfigSets) != 0 {
			t.Errorf("%q: prompts %d, config sets %v; want none", script, r.Prompts, r.ConfigSets)
		}
		if h.Launch().ModelApplied {
			t.Errorf("%q: launch record says the model was applied", script)
		}
	}
}

// TestSubagents_Projection: the program's own sub-agents, marked by the
// protocol, become sub-agent events; a child's tool calls carry the
// delegating call's id; nothing without that marking is projected.
func TestSubagents_Projection(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "subagent"))
	evs := drain(t, h)
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
	}
	if !f.readReport().Subagents {
		t.Fatal("the subagents capability was not advertised")
	}
	type row struct {
		kind              agent.EventKind
		id, parent, child string
		phase             agent.SubagentPhase
	}
	var got []row
	for _, ev := range evs {
		switch e := ev.(type) {
		case agent.ToolUseEvent:
			got = append(got, row{kind: e.Kind(), id: e.ToolUseID, parent: e.ParentToolUseID})
		case agent.ToolResultEvent:
			got = append(got, row{kind: e.Kind(), id: e.ToolUseID, parent: e.ParentToolUseID})
		case agent.SubagentEvent:
			got = append(got, row{kind: e.Kind(), id: e.ToolUseID, child: e.ChildSessionID, phase: e.Phase})
		case agent.AssistantTextEvent:
			if strings.Contains(e.Text, "child text") {
				t.Errorf("a child's message reached the parent's text: %q", e.Text)
			}
		}
	}
	want := []row{
		{kind: agent.EventToolUse, id: "t1"},
		{kind: agent.EventSubagent, id: "t1", child: "stub-child-1", phase: agent.SubagentStarted},
		{kind: agent.EventToolUse, id: "stub-child-1/c1", parent: "t1"},
		{kind: agent.EventToolResult, id: "stub-child-1/c1", parent: "t1"},
		{kind: agent.EventToolUse, id: "stub-child-1/c2", parent: "t1"},
		{kind: agent.EventSubagent, id: "stub-child-1/c2", child: "stub-grandchild-1", phase: agent.SubagentStarted},
		{kind: agent.EventToolResult, id: "stub-child-1/c2", parent: "t1"},
		{kind: agent.EventSubagent, id: "stub-child-1/c2", child: "stub-grandchild-1", phase: agent.SubagentCompleted},
		{kind: agent.EventToolUse, id: "t2"},
		{kind: agent.EventToolResult, id: "t2"},
		{kind: agent.EventToolResult, id: "t1"},
		{kind: agent.EventSubagent, id: "t1", child: "stub-child-1", phase: agent.SubagentCompleted},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("projection\n got %+v\nwant %+v", got, want)
	}
	if term := terminalOf(t, evs); !term.Success || term.Message != "Done." {
		t.Errorf("terminal = %+v", term)
	}
}

// TestRule7_SubagentsAreReadOnly: the adapter never sends anything for a
// child session; every session id it sends is the root session's.
func TestRule7_SubagentsAreReadOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	drain(t, f.spawn(f.spec("", "subagent")))
	r := f.readReport()
	if len(r.SessionIDs) == 0 {
		t.Fatal("the stub saw no session ids; the fixture is not testing what it claims")
	}
	for _, id := range r.SessionIDs {
		if id != "stub-session-1" {
			t.Errorf("the adapter sent a message for session %q", id)
		}
	}
}

// TestAccounting_OnlyWhatTheProgramReports: usage counts are never
// reported (the protocol carries none); the cost is the root session's
// latest cumulative cost in US dollars, never a child's added on top, and
// is absent when none came or it came in another currency.
func TestAccounting_OnlyWhatTheProgramReports(t *testing.T) {
	t.Parallel()
	usd := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		prompt string
		cost   *float64
	}{
		{"hello", nil},
		{"signin-link", nil},
		{"subagent", usd(0.4)},
		{"cost-eur", nil},
		{"cost-noamount", nil},
		{"cost-zero", usd(0)},
		{"foreign-child", nil},
	} {
		f := newFixture(t, nil)
		evs := drain(t, f.spawn(f.spec("", tc.prompt)))
		term := terminalOf(t, evs)
		if (term.ObservedCostUsd == nil) != (tc.cost == nil) || (tc.cost != nil && *term.ObservedCostUsd != *tc.cost) {
			t.Errorf("%s: observed cost = %v, want %v", tc.prompt, term.ObservedCostUsd, tc.cost)
		}
		if term.Cost != nil || term.ObservedTurns != nil {
			t.Errorf("%s: terminal carries figures the program did not report: %+v", tc.prompt, term)
		}
		rec, ok := evs[len(evs)-2].(agent.SystemEvent)
		if !ok || rec.Subtype != agent.SystemSubtypeUsageAccounting {
			t.Fatalf("%s: the event before the terminal is %+v", tc.prompt, evs[len(evs)-2])
		}
		var acc agent.UsageAccounting
		if err := json.Unmarshal([]byte(rec.Message), &acc); err != nil {
			t.Fatal(err)
		}
		want := agent.NewUsageAccounting(false, tc.cost != nil)
		if acc != want || acc.Tokens != agent.UsageNotReported {
			t.Errorf("%s: accounting = %+v, want %+v", tc.prompt, acc, want)
		}
	}
}

// TestModelSelection_SetFails: a program that refuses the selection, or
// answers it with another current value, fails the spawn; no prompt is
// sent.
func TestModelSelection_SetFails(t *testing.T) {
	t.Parallel()
	for _, script := range []string{"models,models-seterror", "models,models-mismatch"} {
		f := newFixture(t, nil)
		spec := f.spec(script, "echo ran")
		spec.Model, spec.Effort = "gemini-4-neon", agent.EffortHigh
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		_, err := f.provider.Spawn(ctx, spec)
		cancel()
		if err == nil || !errors.Is(err, agent.ErrSpawnFailed) {
			t.Fatalf("%s: Spawn = %v; want a spawn failure", script, err)
		}
		if r := f.readReport(); r.Prompts != 0 || !slices.Equal(r.ConfigSets, []string{"model=gemini-4-neon-high"}) {
			t.Errorf("%s: prompts %d, config sets %v", script, r.Prompts, r.ConfigSets)
		}
	}
}

// TestSubagents_OnlyTheRootFeedsTheTurn: updates from a session that is
// neither the root nor an announced descendant are never the root's, an
// announcement made elsewhere is ignored, and no child can claim the root.
func TestSubagents_OnlyTheRootFeedsTheTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prompt, message string
	}{
		{"foreign-child", ""},
		{"announce-elsewhere", "ok"},
		{"announce-root", "still here"},
	} {
		f := newFixture(t, nil)
		evs := drain(t, f.spawn(f.spec("", tc.prompt)))
		if err := conformance.CheckEventContract(evs); err != nil {
			t.Fatalf("%s: event contract: %v; kinds %v", tc.prompt, err, kinds(evs))
		}
		term := terminalOf(t, evs)
		if !term.Success || term.Message != tc.message || term.ObservedCostUsd != nil {
			t.Errorf("%s: terminal = %+v", tc.prompt, term)
		}
		for _, ev := range evs {
			switch e := ev.(type) {
			case agent.AssistantTextEvent:
				if e.Text != tc.message {
					t.Errorf("%s: another session's text became the root's: %q", tc.prompt, e.Text)
				}
			case agent.ToolUseEvent, agent.ToolResultEvent, agent.SubagentEvent:
				t.Errorf("%s: another session's work was projected: %+v", tc.prompt, e)
			}
		}
	}
}

// TestSubagents_ForeignAnnouncementCannotHideANotice: an announcement made
// on a session that is neither the root nor a known child is ignored, so
// the announced session's traffic stays foreign and cannot stop the root's
// own suspension notice from ending the session.
func TestSubagents_ForeignAnnouncementCannotHideANotice(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "suspended-elsewhere"))
	term := terminalOf(t, drain(t, h))
	if term.Success || term.ErrorSubtype != string(ConditionAccessSuspended) {
		t.Fatalf("terminal = %+v, want %s", term, ConditionAccessSuspended)
	}
	if c := h.Condition(); c == nil || c.Kind != ConditionAccessSuspended {
		t.Errorf("Condition() = %+v", c)
	}
}

// TestModelSelection_Unsupported: a program that offers no model selection
// is not a refusal. The session runs on the program's default, and the
// selection record says unsupported with what was asked; nothing is set,
// no condition is recorded and the launch record does not claim the model.
func TestModelSelection_Unsupported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, model string
		effort      agent.EffortLevel
	}{
		{"model", "gemini-4-neon", ""},
		{"model and effort", "gemini-4-neon", agent.EffortHigh},
		{"effort only", "", agent.EffortHigh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec("", "echo ran")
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
			sel, applied := selectionOf(t, evs)
			if sel.Outcome != ModelSelectionUnsupported || sel.RequestedModel != tc.model || sel.RequestedEffort != tc.effort ||
				sel.Chosen != "" || sel.AppliedEffort != "" || sel.OptionID != "" || len(sel.Offered) != 0 {
				t.Errorf("selection = %+v", sel)
			}
			if note := selectionNote(t, evs); note != ModelSelectionUnsupportedNote {
				t.Errorf("selection note = %q", note)
			}
			if applied == nil || applied.Message != "" {
				t.Errorf("applied effort event = %+v, want not applied", applied)
			}
			if l := h.Launch(); l.ModelRequested != tc.model || l.ModelApplied {
				t.Errorf("launch record model %q applied %v", l.ModelRequested, l.ModelApplied)
			}
			if r := f.readReport(); r.Prompts != 1 || len(r.ConfigSets) != 0 {
				t.Errorf("prompts %d, config sets %v", r.Prompts, r.ConfigSets)
			}
		})
	}
}

// selectionNote is the note of the session's model selection record.
func selectionNote(t *testing.T, evs []agent.Event) string {
	t.Helper()
	for _, ev := range evs {
		if se, ok := ev.(agent.SystemEvent); ok && se.Subtype == SystemSubtypeModelSelection {
			var raw struct {
				Note string `json:"note"`
			}
			if err := json.Unmarshal([]byte(se.Message), &raw); err != nil {
				t.Fatalf("model selection record: %v", err)
			}
			return raw.Note
		}
	}
	return ""
}
