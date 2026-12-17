package conversation

import "sync"

// StatusOutcome is a successor's resume outcome as the session's status
// posts carry it (`resumeOutcome`): the mode actually used, why it differs
// from the one asked for, and the conversation resumed.
type StatusOutcome struct {
	Mode           Mode     `json:"mode"`
	Reasons        []Reason `json:"reasons"`
	ConversationID string   `json:"conversationId,omitempty"`
}

// Status projects a resume outcome onto the status-post shape.
func (o ResumeOutcome) Status() *StatusOutcome {
	out := &StatusOutcome{Mode: o.Mode, Reasons: append([]Reason{}, o.Reasons...)}
	if o.Mode == ModeNative {
		out.ConversationID = o.ConversationID
	}
	return out
}

// statusOutcomes holds, per session, the resume outcome every status post
// of that session carries. A control plane may drop a report that arrives
// before it recorded the successor, so the outcome rides every later post
// until the session ends, not just the first.
var statusOutcomes sync.Map // session id -> *StatusOutcome

// SetStatusOutcome records the resume outcome the session's status posts
// carry. A nil outcome clears it.
func SetStatusOutcome(sessionID string, out *StatusOutcome) {
	if sessionID == "" {
		return
	}
	if out == nil {
		statusOutcomes.Delete(sessionID)
		return
	}
	cp := *out
	cp.Reasons = append([]Reason{}, out.Reasons...)
	statusOutcomes.Store(sessionID, &cp)
}

// StatusOutcomeFor returns a copy of the session's resume outcome, or nil
// when the session was not started as a successor.
func StatusOutcomeFor(sessionID string) *StatusOutcome {
	v, ok := statusOutcomes.Load(sessionID)
	if !ok {
		return nil
	}
	got := v.(*StatusOutcome) //nolint:forcetypeassert // the map holds only *StatusOutcome.
	cp := *got
	cp.Reasons = append([]Reason{}, got.Reasons...)
	return &cp
}

// DowngradeStatusOutcome records that the harness did not confirm a native
// resume after start: the session runs lossy, and reason says why.
func DowngradeStatusOutcome(sessionID string, reason Reason) {
	out := StatusOutcomeFor(sessionID)
	if out == nil {
		out = &StatusOutcome{}
	}
	out.Mode = ModeLossy
	out.ConversationID = ""
	out.Reasons = append(out.Reasons, reason)
	SetStatusOutcome(sessionID, out)
}
