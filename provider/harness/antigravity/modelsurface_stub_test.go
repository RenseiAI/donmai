package antigravity

import (
	"encoding/json"
	"strings"
)

// The stub's older model listing under the modellist flag. It differs from
// the model option's values on purpose: with both flags the two surfaces
// disagree.
var stubListValues = []string{"gemini-4-neon-high", "gemini-4-neon-low", "gemini-4-flash"}

const stubListCurrent = "gemini-4-neon-low"

// stubModelSurfaces is the stub's session/new result when a flag of the
// older model listing or an unreadable model option is set.
func stubModelSurfaces(flags map[string]bool) (map[string]any, bool) {
	if res, ok := stubGrid(flags); ok {
		return res, true
	}
	if !flags["modellist"] && !flags["modellist-bad"] && !flags["models-bad"] && !flags["models-longid"] && !flags["modellist-huge"] {
		return nil, false
	}
	res := map[string]any{"sessionId": "stub-session-1"}
	switch {
	case flags["models-longid"]:
		res["configOptions"] = []any{map[string]any{
			"id": strings.Repeat("m", 5000), "name": "Model", "category": "model", "type": "select",
			"currentValue": stubModelCurrent, "options": "unreadable",
		}}
	case flags["models-bad"]:
		res["configOptions"] = []any{map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select",
			"currentValue": stubModelCurrent, "options": "unreadable",
		}}
	case flags["models"]:
		res["configOptions"] = stubConfigOptions(stubModelCurrent)
	}
	switch {
	case flags["modellist-huge"]:
		res["models"] = map[string]any{"currentModelId": stubListCurrent, "availableModels": strings.Repeat("x", 100<<10)}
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
	case !a.flags["modellist"] && a.gridState("list") != "a" && a.gridState("list") != "other":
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

// The grid's model sets: "a" offers two effort variants of gemini-4-neon,
// "other" offers one model without variants.
var stubGridModels = map[string]struct {
	values  []string
	current string
}{
	"a":     {[]string{"gemini-4-neon-high", "gemini-4-neon-low"}, "gemini-4-neon-low"},
	"other": {[]string{"gemini-4-flash"}, "gemini-4-flash"},
}

// gridState is the state the opt-<s> or list-<s> flag gives a surface;
// empty when no such flag is set.
func (a *stubAgent) gridState(surface string) string { return stubGridState(a.flags, surface) }

func stubGridState(flags map[string]bool, surface string) string {
	for _, s := range []string{"empty", "bad", "a", "other"} {
		if flags[surface+"-"+s] {
			return s
		}
	}
	return ""
}

// stubGrid is the session/new result under the opt-<s> and list-<s>
// flags; a surface without a flag is absent.
func stubGrid(flags map[string]bool) (map[string]any, bool) {
	opt, list := stubGridState(flags, "opt"), stubGridState(flags, "list")
	if opt == "" && list == "" {
		return nil, false
	}
	res := map[string]any{"sessionId": "stub-session-1"}
	switch opt {
	case "empty", "bad", "a", "other":
		var options any = []any{}
		current := ""
		switch opt {
		case "bad":
			options = "unreadable"
		case "a", "other":
			var vs []any
			for _, v := range stubGridModels[opt].values {
				vs = append(vs, map[string]any{"value": v, "name": v})
			}
			options, current = vs, stubGridModels[opt].current
		}
		res["configOptions"] = []any{stubGridOption(current, options)}
	}
	switch list {
	case "empty":
		res["models"] = map[string]any{"currentModelId": "", "availableModels": []any{}}
	case "bad":
		res["models"] = map[string]any{"currentModelId": "", "availableModels": "unreadable"}
	case "a", "other":
		var ms []any
		for _, v := range stubGridModels[list].values {
			ms = append(ms, map[string]any{"modelId": v, "name": v})
		}
		res["models"] = map[string]any{"currentModelId": stubGridModels[list].current, "availableModels": ms}
	}
	return res, true
}

func stubGridOption(current string, options any) map[string]any {
	return map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": current, "options": options}
}

// gridSetConfig answers session/set_config_option under an opt-a or
// opt-other flag, with the value as the new current one.
func (a *stubAgent) gridSetConfig(m stubMsg) bool {
	opt := a.gridState("opt")
	if opt != "a" && opt != "other" {
		return false
	}
	var p struct {
		ConfigID string `json:"configId"`
		Value    string `json:"value"`
	}
	_ = json.Unmarshal(m.Params, &p)
	a.record(func(r *stubReport) { r.ConfigSets = append(r.ConfigSets, p.ConfigID+"="+p.Value) })
	var vs []any
	for _, v := range stubGridModels[opt].values {
		vs = append(vs, map[string]any{"value": v, "name": v})
	}
	a.result(m.ID, map[string]any{"configOptions": []any{stubGridOption(p.Value, vs)}})
	return true
}

// slashedIDs runs children "a" and "a/b" whose raw call ids, joined to
// their session ids by "/", would read the same: "a" + "/" + "b/c" and
// "a/b" + "/" + "c". Child "a/b" also has a call whose id holds a "%".
func (a *stubAgent) slashedIDs(sid string, end func(string)) {
	a.mu.Lock()
	advertised := a.subagents
	a.mu.Unlock()
	if !advertised {
		a.chunk(sid, "m1", "no subagents")
		end("end_turn")
		return
	}
	session := func(id string) []any { return []any{map[string]any{"type": "session", "sessionId": id}} }
	done := func(s string) []any {
		return []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": s}}}
	}
	a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": "a"})
	a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": "a/b"})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "1", "title": "Delegate", "status": "in_progress", "content": session("a")})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "2", "title": "Delegate again", "status": "in_progress", "content": session("a/b")})
	a.update("a", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "b/c", "title": "Read file", "kind": "read", "status": "pending"})
	a.update("a/b", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c", "title": "Write file", "kind": "edit", "status": "pending"})
	a.update("a/b", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "50%", "title": "Run tests", "kind": "execute", "status": "pending"})
	a.update("a/b", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c", "status": "completed", "content": done("written")})
	a.update("a", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "b/c", "status": "completed", "content": done("read")})
	a.update("a/b", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "50%", "status": "completed", "content": done("ran")})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "2", "status": "completed", "content": done("again done")})
	a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "1", "status": "completed", "content": done("done")})
	a.chunk(sid, "m1", "Done.")
	end("end_turn")
}
