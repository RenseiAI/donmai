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
	// ConditionVerificationRequired: the program reported that the account
	// must be verified with the provider before it can be used.
	ConditionVerificationRequired ConditionKind = "verification_required"
	// ConditionSubscriptionRequired: the program reported that the account
	// holds no subscription that includes the service.
	ConditionSubscriptionRequired ConditionKind = "subscription_required"
)

// Fixed instruction texts. They carry no link, no code and nothing the
// program sent.
const (
	SignInInstruction = "Not signed in. Sign in by running `agy` in your own terminal on this machine, then start the session again."
	QuotaInstruction  = "The program reported that its usage limit is reached. The session was not retried."
	SuspendedNotice   = "The program reported that this account's access is suspended. The session was not retried and no other sign-in was tried. Use the provider's appeal process."
	// VerificationNotice and SubscriptionNotice are the instructions for
	// the two other account refusals.
	VerificationNotice = "The program reported that this account must be verified with the provider before it can be used. The session was not retried and no other sign-in was tried. Verify the account with the provider, then start the session again."
	SubscriptionNotice = "The program reported that this account has no subscription that includes this service. The session was not retried and no other sign-in was tried."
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
	// ResetAt is when a quota condition ends, as an RFC 3339 instant in
	// UTC, when the program's report carried one. Empty otherwise: an
	// unknown reset is never guessed.
	ResetAt string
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
	{"VALIDATION_REQUIRED", ConditionVerificationRequired},
	{"SUBSCRIPTION_REQUIRED", ConditionSubscriptionRequired},
	{"RESOURCE_EXHAUSTED", ConditionQuotaExhausted},
	{"QUOTA_EXHAUSTED", ConditionQuotaExhausted},
}

// rateLimitStatus is the numeric status of a rate signal. It counts only
// as a number in a protocol error or its data, never in text and never in
// a session's reply, and only when no provider code is present.
const rateLimitStatus = 429

// severity orders the kinds when one report carries several signals: an
// account refusal outranks a quota condition, and a suspension outranks
// every other.
func severity(k ConditionKind) int {
	switch k {
	case ConditionAccessSuspended:
		return 3
	case ConditionVerificationRequired:
		return 2
	case ConditionSubscriptionRequired:
		return 1
	default:
		return 0
	}
}

// codeOrder breaks a tie within one kind: the earlier row of refusalCodes
// wins, and the numeric 429 comes last.
func codeOrder(code string) int {
	for i, rc := range refusalCodes {
		if rc.code == code {
			return i
		}
	}
	return len(refusalCodes)
}

// outranks reports whether c replaces the condition found so far.
func outranks(c, found *ConditionError) bool {
	if found == nil {
		return true
	}
	if a, b := severity(c.Kind), severity(found.Kind); a != b {
		return a > b
	}
	return codeOrder(c.Code) < codeOrder(found.Code)
}

// refusalSignals collects every refusal signal one report carries, from
// every source the caller reads, and keeps the highest ranked one. The
// ranking is the same whichever source a signal came from.
type refusalSignals struct {
	found *ConditionError
	rate  bool
}

func (s *refusalSignals) add(kind ConditionKind, code string) {
	if c := newCondition(kind, code); outranks(c, s.found) {
		s.found = c
	}
}

// text reads one error message, the program's own or one inside its
// data. It counts only what the message reports, not what it quotes: the
// suspension sentence, or a provider code followed by the end of the
// message or by a character that cannot be part of a code, counts when it
// opens the trimmed message or is the first thing after a chain of at
// most maxLabels short labels (statusLabel), as in
// "request failed: 403 PERMISSION_DENIED: TOS_VIOLATION". A code or the
// sentence anywhere else (a command line, tool output, prose quoting it)
// is ordinary text.
func (s *refusalSignals) text(t string) {
	rest := strings.TrimSpace(t)
	for i := 0; ; i++ {
		if strings.HasPrefix(rest, suspensionSentence) {
			s.add(ConditionAccessSuspended, "TOS_VIOLATION")
		}
		for _, rc := range refusalCodes {
			if leadsWith(rest, rc.code) {
				s.add(rc.kind, rc.code)
			}
		}
		n := statusLabel(rest)
		if i == maxLabels || n < 0 {
			return
		}
		rest = strings.TrimLeft(rest[n:], " \t")
	}
}

// maxLabels bounds the chain of labels a reported code may follow.
const maxLabels = 3

// statusLabel returns the length of the label s starts with, colon
// included, or -1. A label is an optional "[", an optional three-digit
// status, and up to three words of letters or underscores (at least one
// status or word), separated by spaces, then ":".
func statusLabel(s string) int {
	colon := strings.IndexByte(s, ':')
	if colon < 0 {
		return -1
	}
	fields := strings.Fields(strings.TrimPrefix(s[:colon], "["))
	status := len(fields) > 0 && len(fields[0]) == 3 && allBytes(fields[0], func(b byte) bool { return b >= '0' && b <= '9' })
	if status {
		fields = fields[1:]
	}
	if len(fields) > 3 || (len(fields) == 0 && !status) {
		return -1
	}
	for _, w := range fields {
		if !allBytes(w, func(b byte) bool { return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') }) {
			return -1
		}
	}
	return colon + 1
}

func allBytes(s string, ok func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

// structured reads a JSON value at any depth: a provider code as the whole
// value of a reason, status or code field. For a protocol error and its
// data (protocol true) it also reads every message field as error text and
// notes a numeric code field of 429; a session's reply (protocol false)
// counts named codes only.
func (s *refusalSignals) structured(raw json.RawMessage, protocol bool) {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				switch val := val.(type) {
				case string:
					if k == "reason" || k == "status" || k == "code" {
						for _, rc := range refusalCodes {
							if val == rc.code {
								s.add(rc.kind, rc.code)
							}
						}
					}
					if protocol && k == "message" {
						s.text(val)
					}
				case float64:
					if protocol && k == "code" && val == rateLimitStatus {
						s.rate = true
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
}

// result is the highest ranked signal. A numeric 429 counts only when no
// provider code was found anywhere.
func (s *refusalSignals) result() *ConditionError {
	if s.found == nil && s.rate {
		return newCondition(ConditionQuotaExhausted, "429")
	}
	return s.found
}

// suspensionSentence is the start of the provider's suspension notice.
const suspensionSentence = "This service has been disabled in this account for violation of Terms of Service"

// maxNoticeBytes bounds a message that can be a notice: a provider notice
// is a sentence or two, never a long answer.
const maxNoticeBytes = 600

func newCondition(kind ConditionKind, code string) *ConditionError {
	c := &ConditionError{Kind: kind, Code: code, Instruction: QuotaInstruction}
	switch kind {
	case ConditionAccessSuspended:
		c.Instruction = SuspendedNotice
	case ConditionVerificationRequired:
		c.Instruction = VerificationNotice
	case ConditionSubscriptionRequired:
		c.Instruction = SubscriptionNotice
	}
	return c
}

// classifyNotice reads a turn's message as a provider notice. It matches
// only when the whole trimmed message is the notice: it starts with the
// provider's suspension sentence or with a provider code followed by a colon
// or by nothing, or it is a JSON error object whose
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
			if rest == "" || rest[0] == ':' {
				return newCondition(rc.kind, rc.code).withReset(t, nil)
			}
		}
	}
	if strings.HasPrefix(t, "{") {
		var sig refusalSignals
		sig.structured(json.RawMessage(t), false)
		return sig.result().withReset("", json.RawMessage(t))
	}
	return nil
}

// classifyErrorText reads an error answer's message: a provider code or
// the suspension sentence that the message reports (refusalSignals.text). An error answer
// is the program's own report, not the session's content.
func classifyErrorText(text string) *ConditionError {
	var sig refusalSignals
	sig.text(text)
	return sig.result().withReset(text, nil)
}

// classifyProtocolError applies the refusal table to every part of one
// error the program reported: its structured data (codes, and the text of
// every message field inside it), its message, and its own numeric code
// when that is 429 (code429). The highest ranked signal wins, whichever
// part it came from.
func classifyProtocolError(message string, data json.RawMessage, code429 bool) *ConditionError {
	var sig refusalSignals
	sig.structured(data, true)
	sig.text(message)
	sig.rate = sig.rate || code429
	return sig.result().withReset(message, data)
}

// accountRefusal reports whether c refuses the account itself
// (suspension, verification, subscription). Such a refusal outranks the
// sign-in error when one report carries both.
func accountRefusal(c *ConditionError) bool { return c != nil && severity(c.Kind) > 0 }

// leadsWith reports whether s starts with word and word is not the start
// of a longer code (letters, digits, underscore).
func leadsWith(s, word string) bool {
	return strings.HasPrefix(s, word) && (len(s) == len(word) || !codeChar(s[len(word)]))
}

func codeChar(b byte) bool {
	return b == '_' || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// classifyRPCError maps an error answer to a condition: an account
// refusal anywhere in it first, then the auth-required code as a sign-in
// condition, then any other row of the refusal table.
func classifyRPCError(err error, methods []acp.AuthMethod) *ConditionError {
	var r *acp.RPCError
	if !errors.As(err, &r) {
		return nil
	}
	c := classifyProtocolError(r.Message, r.Data, r.Code == rateLimitStatus)
	if !accountRefusal(c) && acp.IsAuthRequired(err) {
		return signInRequired(methods)
	}
	return c
}
