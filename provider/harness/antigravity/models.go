package antigravity

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// ConditionModelNotEntitled means the program lists its models and does
// not offer the requested model on this sign-in. The session ends before its
// turn; no other model is tried and nothing is retried. A program that
// offers no model selection at all is not a refusal (ModelSelectionUnsupported).
const ConditionModelNotEntitled ConditionKind = "model_not_entitled"

// ModelNotEntitledInstruction is the fixed text of a model refusal.
const ModelNotEntitledInstruction = "The program does not offer the requested model on this sign-in. The session was not started; no other model was tried and nothing was retried."

// ModelSelectionUnsupportedNote is the note of a ModelSelectionUnsupported
// selection record.
const ModelSelectionUnsupportedNote = "The program offers no model to choose from: no model configuration option or model list, or only ones that are empty or cannot be read. The session runs on the program's default model; the requested model and effort were not applied."

// SystemSubtypeModelSelection is the SystemEvent subtype carrying the
// session's ModelSelection as JSON. It follows the launch record whenever
// the session asked for a model or an effort.
const SystemSubtypeModelSelection = "harness_model_selection"

// Model selection outcomes.
const (
	// ModelSelected: the chosen value was set with session/set_config_option.
	ModelSelected = "selected"
	// ModelAlreadyCurrent: the chosen value was already the program's
	// current value; nothing was sent.
	ModelAlreadyCurrent = "already_current"
	// ModelNotOffered: the requested model is not among the offered values.
	// The session ends with ConditionModelNotEntitled.
	ModelNotOffered = "not_offered"
	// ModelEffortNotApplicable: only an effort was requested and the
	// program's current model has no effort variants among the offered
	// values. Nothing was sent; the effort is not refused, it has nothing
	// to apply to.
	ModelEffortNotApplicable = "effort_not_applicable"
	// ModelSelectionUnsupported: no surface offers any model: no model
	// configuration option and no model list, or only ones that are empty
	// or cannot be read (ReadError). A missing capability is not a missing
	// entitlement, and an empty or unreadable list says nothing about one:
	// nothing is sent or refused, and the session runs on the program's
	// default model and effort.
	ModelSelectionUnsupported = "unsupported"
)

// ModelSelection is the observation of one session's model selection:
// what was asked, what the program offered at session/new, and what was
// chosen. Model names are the program's own public names.
type ModelSelection struct {
	RequestedModel  string            `json:"requestedModel,omitempty"`
	RequestedEffort agent.EffortLevel `json:"requestedEffort,omitempty"`
	// Surface is the surface the model was chosen through
	// (ModelSurfaceConfigOption or ModelSurfaceModelList); Surfaces lists
	// every surface the program offered, readable, empty or not; ReadError
	// holds the read failure of each offered surface that could not be
	// read, bounded to MaxReadErrorBytes.
	Surface   string   `json:"surface,omitempty"`
	Surfaces  []string `json:"surfaces,omitempty"`
	ReadError string   `json:"readError,omitempty"`
	// OptionID is the id of the program's model option; empty when the
	// model is not chosen through one.
	OptionID string   `json:"optionId,omitempty"`
	Offered  []string `json:"offered"`
	// Current is the program's value before selection.
	Current string `json:"current,omitempty"`
	Chosen  string `json:"chosen,omitempty"`
	// AppliedEffort is the effort the chosen name carries; empty when it
	// names none.
	AppliedEffort agent.EffortLevel `json:"appliedEffort,omitempty"`
	Outcome       string            `json:"outcome"`
	// Note explains an outcome in words; set for ModelSelectionUnsupported.
	Note string `json:"note,omitempty"`
}

// ModelChoice is one of the program's offered model names and the effort
// that name carries (empty when it names none).
type ModelChoice struct {
	Value  string
	Effort agent.EffortLevel
}

// ChooseModel maps a catalogue model and an effort to one of the model
// names the program offered. The program names effort inside the model
// name, as <model>-<effort>. The rule, applied only to the offered values:
//
//  1. The effort variants of model are the offered values equal to
//     model + "-" + L, for L an agent effort level (low, medium, high,
//     xhigh, max). Every other offered value is passed over, never treated
//     as a match.
//  2. With variants and a known effort, the variant whose level is nearest
//     to the effort on that ladder is chosen. On a tie the lower level wins,
//     so a clamp never spends more than was asked. Effort is never refused.
//  3. With variants and no effort (empty or not a known level): model
//     itself when it is offered as an exact name, else the program's
//     current value when it is one of the variants, else the variant
//     nearest to the middle level, medium, by rule 2 (ties to the lower).
//     Never the first in the program's order.
//  4. Without variants, model is chosen when it is offered as an exact
//     name (a model with no effort variants, or a full name with its effort
//     already in it). The effort cannot be applied; the choice reports the
//     level the name itself ends with, if any.
//  5. Otherwise the model is not offered: ok is false, and the caller
//     refuses the session. There is no fallback to another model.
//
// An empty model chooses nothing (ok is false); see effortOnlyModel for a
// session that asks only for an effort.
func ChooseModel(model string, effort agent.EffortLevel, offered []string, current string) (ModelChoice, bool) {
	if model == "" {
		return ModelChoice{}, false
	}
	exact := false
	var levels []agent.EffortLevel
	for _, v := range offered {
		if v == model {
			exact = true
			continue
		}
		if base, level, ok := splitEffort(v); ok && base == model && !containsLevel(levels, level) {
			levels = append(levels, level)
		}
	}
	if len(levels) > 0 {
		variant := func(l agent.EffortLevel) ModelChoice { return ModelChoice{Value: model + "-" + string(l), Effort: l} }
		if effort.Known() {
			return variant(nearestLevel(levels, effort)), true
		}
		if exact {
			return ModelChoice{Value: model}, true
		}
		if base, level, ok := splitEffort(current); ok && base == model && containsLevel(levels, level) {
			return variant(level), true
		}
		return variant(nearestLevel(levels, agent.EffortMedium)), true
	}
	if exact {
		_, level, _ := splitEffort(model)
		return ModelChoice{Value: model, Effort: level}, true
	}
	return ModelChoice{}, false
}

// effortOnlyModel returns the catalogue model of the program's current
// value, when that value is an effort variant: a session that asks only
// for an effort keeps the program's model and changes only its effort.
func effortOnlyModel(current string, offered []string) (string, bool) {
	base, _, ok := splitEffort(current)
	if !ok {
		return "", false
	}
	for _, v := range offered {
		if v == current {
			return base, true
		}
	}
	return "", false
}

// splitEffort splits a name of the form <model>-<level>.
func splitEffort(name string) (string, agent.EffortLevel, bool) {
	for _, l := range agent.EffortLevels() {
		suffix := "-" + string(l)
		if len(name) > len(suffix) && strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix), l, true
		}
	}
	return "", "", false
}

func containsLevel(levels []agent.EffortLevel, l agent.EffortLevel) bool {
	for _, x := range levels {
		if x == l {
			return true
		}
	}
	return false
}

func levelIndex(l agent.EffortLevel) int {
	for i, x := range agent.EffortLevels() {
		if x == l {
			return i
		}
	}
	return -1
}

// nearestLevel is the level of levels nearest to want; ties go to the
// lower level.
func nearestLevel(levels []agent.EffortLevel, want agent.EffortLevel) agent.EffortLevel {
	w := levelIndex(want)
	best, bestDist := agent.EffortLevel(""), 0
	for _, l := range levels {
		i := levelIndex(l)
		d := i - w
		if d < 0 {
			d = -d
		}
		if best == "" || d < bestDist || (d == bestDist && i < levelIndex(best)) {
			best, bestDist = l, d
		}
	}
	return best
}

// modelOption finds the program's model option among the session's
// configuration options: a select option in the "model" category, else a
// select option whose id is "model".
func modelOption(opts []acp.SessionConfigOption) (acp.SessionConfigOption, bool) {
	for _, byID := range []bool{false, true} {
		for _, o := range opts {
			if o.Type != "select" {
				continue
			}
			if (!byID && o.Category == "model") || (byID && o.ID == "model") {
				return o, true
			}
		}
	}
	return acp.SessionConfigOption{}, false
}

// modelRequest is what the session asked for and what selection observed.
type modelRequest struct {
	model     string
	effort    agent.EffortLevel
	selection *ModelSelection
}

func (r modelRequest) wanted() bool { return r.model != "" || r.effort != "" }

// requestedModel is the session's model: the endpoint binding's model when
// set, else Spec.Model.
func requestedModel(spec agent.Spec) string {
	if spec.Endpoint != nil && spec.Endpoint.Model != "" {
		return spec.Endpoint.Model
	}
	return spec.Model
}

// selectModel applies the session's model and effort through the surface
// offeredModels picks, choosing only among the values that surface offered
// at session/new. A model it does not offer records the
// ConditionModelNotEntitled condition and returns nil: the session then
// ends before its turn. Without a readable surface nothing is chosen or
// refused; the selection is recorded as ModelSelectionUnsupported.
func (h *Handle) selectModel(ctx context.Context, sid string, state acp.SessionState) error {
	r := &h.model
	if !r.wanted() {
		return nil
	}
	sel := &ModelSelection{RequestedModel: r.model, RequestedEffort: r.effort, Offered: []string{}}
	r.selection = sel
	surface, offered, readFailures := offeredModels(state)
	sel.Surfaces = offered
	sel.ReadError = boundReadError(h.mapper.guard(strings.Join(readFailures, "; ")))
	if surface == nil {
		sel.Outcome, sel.Note = ModelSelectionUnsupported, ModelSelectionUnsupportedNote
		h.logSelection(sel)
		return nil
	}
	sel.Surface, sel.OptionID, sel.Current, sel.Offered = surface.kind, surface.optionID, surface.current, surface.offered
	model := r.model
	if model == "" {
		base, ok := effortOnlyModel(sel.Current, sel.Offered)
		if !ok {
			sel.Outcome = ModelEffortNotApplicable
			h.logSelection(sel)
			return nil
		}
		model = base
	}
	choice, ok := ChooseModel(model, r.effort, sel.Offered, sel.Current)
	if !ok {
		sel.Outcome = ModelNotOffered
		h.setCondition(&ConditionError{Kind: ConditionModelNotEntitled, Instruction: ModelNotEntitledInstruction})
		h.logSelection(sel)
		return nil
	}
	sel.Chosen, sel.AppliedEffort = choice.Value, choice.Effort
	if choice.Value == sel.Current {
		sel.Outcome = ModelAlreadyCurrent
		h.launch.ModelApplied = true
		h.logSelection(sel)
		return nil
	}
	if err := surface.apply(ctx, h.proc, sid, choice.Value); err != nil {
		return err
	}
	sel.Outcome = ModelSelected
	h.launch.ModelApplied = true
	h.logSelection(sel)
	return nil
}

func (h *Handle) logSelection(sel *ModelSelection) {
	h.logger.Info("antigravity: model selection", "requested", sel.RequestedModel, "effort", string(sel.RequestedEffort),
		"chosen", sel.Chosen, "appliedEffort", string(sel.AppliedEffort), "outcome", sel.Outcome, "surface", sel.Surface, "offered", len(sel.Offered), "readError", sel.ReadError)
}

// modelEvents returns the events that follow the launch record: the model
// selection observation and the applied effort, when the session asked for
// a model or an effort. refused is the terminal event of a session whose
// model is not offered.
func (h *Handle) modelEvents() (events []agent.Event, refused *agent.ResultEvent) {
	sel := h.model.selection
	if sel == nil {
		return nil, nil
	}
	if b, err := json.Marshal(sel); err == nil {
		events = append(events, agent.SystemEvent{Subtype: SystemSubtypeModelSelection, Message: string(b)})
	}
	if cond := h.Condition(); sel.Outcome == ModelNotOffered && cond != nil {
		return events, &agent.ResultEvent{
			Success: false, ErrorSubtype: string(cond.Kind),
			Errors: []string{cond.Instruction},
		}
	}
	return append(events, agent.AppliedReasoningEffortEvent(sel.AppliedEffort)), nil
}
