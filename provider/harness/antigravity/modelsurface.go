package antigravity

import (
	"context"
	"fmt"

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
// to choose through. The configuration option wins whenever it is offered
// and readable, even when the older listing offers other values: it is the
// protocol's current surface, and the listing was withdrawn from it. The
// listing is used only when no readable configuration option is offered.
// A surface that is offered but cannot be read teaches nothing about the
// entitlement: it is never chosen through, and its read failure is
// returned. A nil surface means no model selection could be read.
func offeredModels(state acp.SessionState) (chosen *modelSurface, offered, readFailures []string) {
	if opt, found := modelOption(state.ConfigOptions); found {
		offered = append(offered, ModelSurfaceConfigOption)
		values, err := opt.Values()
		if err != nil {
			readFailures = append(readFailures, fmt.Sprintf("%s: %v", ModelSurfaceConfigOption, err))
		} else {
			s := &modelSurface{kind: ModelSurfaceConfigOption, optionID: opt.ID, offered: []string{}}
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
	if err != nil {
		readFailures = append(readFailures, fmt.Sprintf("%s: %v", ModelSurfaceModelList, err))
	} else if listed != nil && chosen == nil {
		s := &modelSurface{kind: ModelSurfaceModelList, current: listed.CurrentModelID, offered: []string{}}
		for _, m := range listed.AvailableModels {
			s.offered = append(s.offered, m.ModelID)
		}
		chosen = s
	}
	return chosen, offered, readFailures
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
