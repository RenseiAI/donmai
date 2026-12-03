package antigravity

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// Model surfaces: the two ways the protocol lets the program list its
// models at session/new.
const (
	// ModelSurfaceConfigOption is the session's model configuration option
	// (a select option in the "model" category), set with
	// session/set_config_option.
	ModelSurfaceConfigOption = "config_option"
	// ModelSurfaceModelList is the protocol's older model listing (the
	// session's models), set with session/set_model.
	ModelSurfaceModelList = "model_list"
)

// modelSurface is the surface a session's model is chosen through and the
// values it offers.
type modelSurface struct {
	kind     string
	optionID string
	offered  []string
	current  string
}

// offeredModels reads the surfaces session/new offered and picks the one
// to choose through: the first, in this order, that is readable and offers
// at least one model.
//
//  1. The configuration option. It wins over the older listing even when
//     the listing offers other values: it is the protocol's current
//     surface, and the listing was withdrawn from it.
//  2. The older listing.
//
// A surface that cannot be read, or that is readable but empty, offers
// nothing and is skipped: it teaches nothing about the entitlement, so
// model_not_entitled rests only on a non-empty set the program offered.
// The read failure of each unreadable surface is returned. A nil surface
// means no surface offers any model.
func offeredModels(state acp.SessionState) (chosen *modelSurface, offered, readFailures []string) {
	if opt, found := modelOption(state.ConfigOptions); found {
		offered = append(offered, ModelSurfaceConfigOption)
		values, err := opt.Values()
		switch {
		case err != nil:
			readFailures = append(readFailures, readFailure(ModelSurfaceConfigOption, err))
		case len(values) > 0:
			s := &modelSurface{kind: ModelSurfaceConfigOption, optionID: opt.ID}
			s.current, _ = opt.CurrentString()
			for _, v := range values {
				s.offered = append(s.offered, v.Value)
			}
			chosen = s
		}
	}
	listed, err := state.Models()
	if listed != nil || err != nil {
		offered = append(offered, ModelSurfaceModelList)
	}
	switch {
	case err != nil:
		readFailures = append(readFailures, readFailure(ModelSurfaceModelList, err))
	case listed != nil && len(listed.AvailableModels) > 0 && chosen == nil:
		s := &modelSurface{kind: ModelSurfaceModelList, current: listed.CurrentModelID}
		for _, m := range listed.AvailableModels {
			s.offered = append(s.offered, m.ModelID)
		}
		chosen = s
	}
	return chosen, offered, readFailures
}

// readFailure names a surface's read failure by its innermost cause (the
// decoder's own message, which names types and field paths, not values),
// so that no identifier the program chose is repeated.
func readFailure(surface string, err error) string {
	for u := errors.Unwrap(err); u != nil; u = errors.Unwrap(err) {
		err = u
	}
	return surface + ": " + err.Error()
}

// MaxReadErrorBytes bounds the read failure a model selection records.
// Longer text is cut on a rune boundary and ends with ReadErrorCutMarker.
const (
	MaxReadErrorBytes  = 300
	ReadErrorCutMarker = " [cut]"
)

// boundReadError cuts s to MaxReadErrorBytes, marker included.
func boundReadError(s string) string {
	if len(s) <= MaxReadErrorBytes {
		return s
	}
	n := MaxReadErrorBytes - len(ReadErrorCutMarker)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ReadErrorCutMarker
}

// apply sets value through the surface. The configuration option's answer
// must name value as current; the older listing's answer carries no state,
// so only its error is checked.
func (s *modelSurface) apply(ctx context.Context, proc *acp.Process, sid, value string) error {
	if s.kind == ModelSurfaceModelList {
		if err := proc.SetModel(ctx, sid, value); err != nil {
			return fmt.Errorf("%w: antigravity: session/set_model: %w", agent.ErrSpawnFailed, safeError(err))
		}
		return nil
	}
	answer, err := proc.SetConfigOption(ctx, sid, s.optionID, value)
	if err != nil {
		return fmt.Errorf("%w: antigravity: session/set_config_option: %w", agent.ErrSpawnFailed, safeError(err))
	}
	if o, ok := modelOption(answer); ok {
		if cur, _ := o.CurrentString(); cur != value {
			return fmt.Errorf("%w: antigravity: the program answered the model selection with another current value", agent.ErrSpawnFailed)
		}
	}
	return nil
}
