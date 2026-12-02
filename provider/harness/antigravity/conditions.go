package antigravity

import (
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

// refusalPattern is one row of the refusal table. Matching is deliberately
// narrow: a provider code as a whole word or the provider's full sentence,
// never a loose word such as "quota" or "limit".
type refusalPattern struct {
	kind  ConditionKind
	code  string
	match func(text string) bool
}

var refusalPatterns = []refusalPattern{
	{kind: ConditionAccessSuspended, code: "TOS_VIOLATION", match: func(s string) bool {
		return containsWord(s, "TOS_VIOLATION") ||
			strings.Contains(s, "This service has been disabled in this account for violation of Terms of Service")
	}},
	{kind: ConditionQuotaExhausted, code: "RESOURCE_EXHAUSTED", match: func(s string) bool { return containsWord(s, "RESOURCE_EXHAUSTED") }},
	{kind: ConditionQuotaExhausted, code: "QUOTA_EXHAUSTED", match: func(s string) bool { return containsWord(s, "QUOTA_EXHAUSTED") }},
}

// classifyRefusal returns the condition the text carries, or nil. A
// suspension wins over a quota signal in the same text.
func classifyRefusal(text string) *ConditionError {
	for _, p := range refusalPatterns {
		if !p.match(text) {
			continue
		}
		c := &ConditionError{Kind: p.kind, Code: p.code}
		switch p.kind {
		case ConditionAccessSuspended:
			c.Instruction = SuspendedNotice
		default:
			c.Instruction = QuotaInstruction
		}
		return c
	}
	return nil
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
	if errors.As(err, &r) {
		return classifyRefusal(r.Message + "\n" + string(r.Data))
	}
	return nil
}
