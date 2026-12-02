package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// The older model listing. Before the model configuration option, the
// protocol let an agent list its models in the session's state and switch
// them with session/set_model. That surface was marked unstable and was
// removed from the unstable schema in release v0.13.5 of the protocol
// repository (github.com/agentclientprotocol/agent-client-protocol); this
// package types it as published in release v0.13.4 (tag commit
// df3856f60f7cc626276694d8dda6d4a5d808fda1, file schema/schema.unstable.json:
// SessionModelState, ModelInfo, SetSessionModelRequest and
// SetSessionModelResponse). It is read on a best-effort basis from that
// withdrawn draft; an agent may still send it. A listing of any other
// shape reads as unreadable: [SessionState.Models] returns an error.

// MethodSessionSetModel switches the session's model through the older
// model listing; see [Client.SetModel].
const MethodSessionSetModel = "session/set_model"

// ModelInfo is one model of the older model listing.
type ModelInfo struct {
	ModelID     string `json:"modelId"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionModelState is the older model listing: the models the agent can
// use and the one currently active.
type SessionModelState struct {
	CurrentModelID  string      `json:"currentModelId"`
	AvailableModels []ModelInfo `json:"availableModels"`
}

// Models decodes the session's older model listing. It returns nil and no
// error when the agent sent none (absent or null), and an error when the
// listing does not have the published shape: currentModelId and
// availableModels are required, and every model needs a modelId and a
// name.
func (s SessionState) Models() (*SessionModelState, error) {
	if !present(s.ModelsRaw) {
		return nil, nil
	}
	var p struct {
		Current   *string `json:"currentModelId"`
		Available *[]struct {
			ID          *string `json:"modelId"`
			Name        *string `json:"name"`
			Description *string `json:"description"`
		} `json:"availableModels"`
	}
	if err := json.Unmarshal(s.ModelsRaw, &p); err != nil {
		return nil, fmt.Errorf("acp: session model list: %w", err)
	}
	if p.Current == nil || p.Available == nil {
		return nil, errors.New("acp: session model list needs currentModelId and availableModels")
	}
	out := &SessionModelState{AvailableModels: make([]ModelInfo, 0, len(*p.Available))}
	if p.Current != nil {
		out.CurrentModelID = *p.Current
	}
	for i, m := range *p.Available {
		if m.ID == nil || m.Name == nil {
			return nil, fmt.Errorf("acp: session model list entry %d needs modelId and name", i)
		}
		info := ModelInfo{ModelID: *m.ID, Name: *m.Name}
		if m.Description != nil {
			info.Description = *m.Description
		}
		out.AvailableModels = append(out.AvailableModels, info)
	}
	return out, nil
}

// SetModel switches the session's model through the older model listing
// (session/set_model). The agent's answer carries no state.
func (c *Client) SetModel(ctx context.Context, sessionID, modelID string) error {
	if _, err := c.agent(); err != nil {
		return err
	}
	return c.call(ctx, MethodSessionSetModel, map[string]string{"sessionId": sessionID, "modelId": modelID}, nil, nil)
}
