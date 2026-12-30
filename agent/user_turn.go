package agent

import (
	"errors"
	"fmt"
	"strings"
)

// UserTurnKind names where a user turn after a session's launch comes from.
// The set is closed: a kind that is not listed here is refused.
type UserTurnKind string

// UserTurnSessionMessage is a message for the session, taken from the answer to
// the session's own authenticated heartbeat.
const UserTurnSessionMessage UserTurnKind = "session_message"

// UserTurn is one user turn after the launch. A prepared plan approves the
// launch, not the turns after it, so the text is not part of the plan.
type UserTurn struct {
	Kind UserTurnKind
	Text string
}

// UserTurnNoticeCode is the Code of the notice that records a user turn after
// the launch.
const UserTurnNoticeCode = "user_turn"

// withUserTurn returns spec with its later user turn in the place of its
// prompt. Nothing else changes. It belongs after the check of spec's plan.
func withUserTurn(spec Spec) (Spec, error) {
	turn := spec.UserTurn
	switch {
	case turn.Kind != UserTurnSessionMessage:
		return spec, fmt.Errorf("agent: unknown kind of user turn %q", turn.Kind)
	case strings.TrimSpace(turn.Text) == "":
		return spec, errors.New("agent: a user turn needs a text")
	case spec.NativeResume != nil:
		return spec, errors.New("agent: a user turn continues the session's own conversation, not an earlier one")
	}
	return WithUserPrompt(spec, turn.Text), nil
}
