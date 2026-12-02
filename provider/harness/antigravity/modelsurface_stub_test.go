package antigravity

import "encoding/json"

// The stub's older model listing under the modellist flag. It differs from
// the model option's values on purpose: with both flags the two surfaces
// disagree.
var stubListValues = []string{"gemini-4-neon-high", "gemini-4-neon-low", "gemini-4-flash"}

const stubListCurrent = "gemini-4-neon-low"

// stubModelSurfaces is the stub's session/new result when a flag of the
// older model listing or an unreadable model option is set.
func stubModelSurfaces(flags map[string]bool) (map[string]any, bool) {
	if !flags["modellist"] && !flags["modellist-bad"] && !flags["models-bad"] {
		return nil, false
	}
	res := map[string]any{"sessionId": "stub-session-1"}
	switch {
	case flags["models-bad"]:
		res["configOptions"] = []any{map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select",
			"currentValue": stubModelCurrent, "options": "unreadable",
		}}
	case flags["models"]:
		res["configOptions"] = stubConfigOptions(stubModelCurrent)
	}
	switch {
	case flags["modellist-bad"]:
		res["models"] = map[string]any{"currentModelId": stubListCurrent, "availableModels": "unreadable"}
	case flags["modellist"]:
		available := make([]any, 0, len(stubListValues))
		for _, v := range stubListValues {
			available = append(available, map[string]any{"modelId": v, "name": v})
		}
		res["models"] = map[string]any{"currentModelId": stubListCurrent, "availableModels": available}
	}
	return res, true
}

// setModel answers session/set_model.
func (a *stubAgent) setModel(m stubMsg) {
	var p struct {
		ModelID string `json:"modelId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	a.record(func(r *stubReport) { r.ModelSets = append(r.ModelSets, p.ModelID) })
	switch {
	case !a.flags["modellist"]:
		a.fail(m.ID, -32601, "method not found")
	case a.flags["modellist-seterror"]:
		a.fail(m.ID, -32603, "cannot set the model")
	default:
		a.result(m.ID, map[string]any{})
	}
}

// repeatIDs runs a child and a grandchild whose tool calls repeat their
// parent's ids: the root's call "1" delegates to the child, the child's
// call "1" reads a file and its call "2" delegates to the grandchild, whose
// call "1" runs a command.
func (a *stubAgent) repeatIDs(sid string, end func(string)) {
	a.mu.Lock()
	advertised := a.subagents
	a.mu.Unlock()
	if !advertised {
		a.chunk(sid, "m1", "no subagents")
		end("end_turn")
		return
	}
	const child, grandchild = "stub-child-1", "stub-grandchild-1"
	session := func(id string) []any { return []any{map[string]any{"type": "session", "sessionId": id}} }
	text := func(s string) []any {
		return []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": s}}}
	}
	a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": child})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "1", "title": "Delegate", "kind": "other", "status": "in_progress", "content": session(child)})
	a.update(child, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "1", "title": "Read file", "kind": "read", "status": "pending"})
	a.update(child, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "1", "status": "completed", "content": text("child read")})
	a.update(child, map[string]any{"sessionUpdate": "subagent_update", "sessionId": grandchild})
	a.update(child, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "2", "title": "Delegate deeper", "kind": "other", "status": "in_progress", "content": session(grandchild)})
	a.update(grandchild, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "1", "title": "Run tests", "kind": "execute", "status": "completed", "content": text("grandchild ran")})
	a.update(child, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "2", "status": "completed", "content": text("deeper done")})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "1", "status": "completed", "content": text("delegate done")})
	a.chunk(sid, "m1", "Done.")
	end("end_turn")
}
