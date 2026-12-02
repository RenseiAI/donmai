package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// ConditionKind names a typed condition the program reports over the
// protocol. Each is final for the session: the adapter never retries it and
// never moves the work to another sign-in.
type ConditionKind string

// Condition kinds. They are also the terminal event's ErrorSubtype.
const (
	// ConditionSignInRequired: the program has no usable sign-in. The user
	// signs in by running the program in their own terminal.
	ConditionSignInRequired ConditionKind = "host_login_missing"
	// ConditionQuotaExhausted: the program reported its usage limit as
	// reached.
	ConditionQuotaExhausted ConditionKind = "quota"
	// ConditionAccessSuspended: the program reported the account's access
	// as suspended.
	ConditionAccessSuspended ConditionKind = "suspended"
)

// Fixed instruction texts. They carry no link, no code and nothing the
// program sent.
const (
	SignInInstruction = "Not signed in. Sign in by running `agy` in your own terminal on this machine, then start the session again."
	QuotaInstruction  = "The program reported that its usage limit is reached. The session was not retried."
	SuspendedNotice   = "The program reported that this account's access is suspended. The session was not retried and no other sign-in was tried. Use the provider's appeal process."
)

// ConditionError is a typed condition. For ConditionSignInRequired it wraps
// agent.ErrNotAuthenticated.
type ConditionError struct {
	Kind ConditionKind
	// AuthMethods are the sign-in method ids the program advertised at
	// initialize, ids only.
	AuthMethods []string
	// Code is the provider code the condition was recognized by, when it
	// carried one (for example a quota code). Empty otherwise.
	Code string
	// Instruction is the fixed text for the person.
	Instruction string
}

func (e *ConditionError) Error() string {
	return fmt.Sprintf("antigravity: %s: %s", e.Kind, e.Instruction)
}

// Is matches agent.ErrNotAuthenticated for a sign-in condition.
func (e *ConditionError) Is(target error) bool {
	return e.Kind == ConditionSignInRequired && target == agent.ErrNotAuthenticated
}

// IsCondition reports whether err carries a ConditionError of kind.
func IsCondition(err error, kind ConditionKind) bool {
	var c *ConditionError
	return errors.As(err, &c) && c.Kind == kind
}

func signInRequired(methods []acp.AuthMethod) *ConditionError {
	ids := make([]string, 0, len(methods))
	for _, m := range methods {
		ids = append(ids, m.ID)
	}
	return &ConditionError{Kind: ConditionSignInRequired, AuthMethods: ids, Instruction: SignInInstruction}
}

// refusalCodes maps the provider's codes to conditions.
var refusalCodes = []struct {
	code string
	kind ConditionKind
}{
	{"TOS_VIOLATION", ConditionAccessSuspended},
	{"RESOURCE_EXHAUSTED", ConditionQuotaExhausted},
	{"QUOTA_EXHAUSTED", ConditionQuotaExhausted},
}

// suspensionSentence is the start of the provider's suspension notice.
const suspensionSentence = "This service has been disabled in this account for violation of Terms of Service"

// maxNoticeBytes bounds a message that can be a notice: a provider notice
// is a sentence or two, never a long answer.
const maxNoticeBytes = 600

func newCondition(kind ConditionKind, code string) *ConditionError {
	c := &ConditionError{Kind: kind, Code: code, Instruction: QuotaInstruction}
	if kind == ConditionAccessSuspended {
		c.Instruction = SuspendedNotice
	}
	return c
}

// classifyNotice reads a turn's message as a provider notice. It matches
// only when the whole trimmed message is the notice: it starts with the
// provider's suspension sentence or with a provider code (followed by the
// end, a colon, a space or a full stop), or it is a JSON error object whose
// reason or status field is a provider code; and it is short. A message that
// merely mentions a code is ordinary text.
//
// Caught: a notice that is the turn's only content (the caller checks
// that). Not caught: a notice followed by another message in the same turn,
// a notice split across two message ids, or a notice inside a longer reply;
// those turns end as the program reports them.
func classifyNotice(text string) *ConditionError {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > maxNoticeBytes {
		return nil
	}
	if strings.HasPrefix(t, suspensionSentence) {
		return newCondition(ConditionAccessSuspended, "TOS_VIOLATION")
	}
	for _, rc := range refusalCodes {
		if strings.HasPrefix(t, rc.code) {
			rest := t[len(rc.code):]
			if rest == "" || rest[0] == ':' || rest[0] == ' ' || rest[0] == '.' {
				return newCondition(rc.kind, rc.code)
			}
		}
	}
	if strings.HasPrefix(t, "{") {
		return classifyStructured(json.RawMessage(t))
	}
	return nil
}

// classifyStructured looks for a provider code in the reason or status
// fields of a JSON value, at any depth.
func classifyStructured(raw json.RawMessage) *ConditionError {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	var found *ConditionError
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && (k == "reason" || k == "status" || k == "code") {
					for _, rc := range refusalCodes {
						if s == rc.code && (found == nil || rc.kind == ConditionAccessSuspended) {
							found = newCondition(rc.kind, rc.code)
						}
					}
				}
				walk(val)
			}
		case []any:
			for _, val := range x {
				walk(val)
			}
		}
	}
	walk(v)
	return found
}

// classifyErrorText reads an error answer's message: a provider code as a
// whole word. An error answer is the program's own report, not the
// session's content.
func classifyErrorText(text string) *ConditionError {
	var found *ConditionError
	for _, rc := range refusalCodes {
		if containsWord(text, rc.code) && (found == nil || rc.kind == ConditionAccessSuspended) {
			found = newCondition(rc.kind, rc.code)
		}
	}
	if found == nil && strings.Contains(text, suspensionSentence) {
		found = newCondition(ConditionAccessSuspended, "TOS_VIOLATION")
	}
	return found
}

// containsWord reports whether word occurs in s bounded by characters that
// cannot be part of a code (letters, digits, underscore).
func containsWord(s, word string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		start := i + j
		end := start + len(word)
		if (start == 0 || !codeChar(s[start-1])) && (end == len(s) || !codeChar(s[end])) {
			return true
		}
		i = start + 1
	}
}

func codeChar(b byte) bool {
	return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// classifyRPCError maps an error answer to a condition: the auth-required
// code to a sign-in condition, otherwise the refusal table over the
// message and data.
func classifyRPCError(err error, methods []acp.AuthMethod) *ConditionError {
	if acp.IsAuthRequired(err) {
		return signInRequired(methods)
	}
	var r *acp.RPCError
	if !errors.As(err, &r) {
		return nil
	}
	if c := classifyStructured(r.Data); c != nil {
		return c
	}
	return classifyErrorText(r.Message)
}
