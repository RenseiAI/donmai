package runner

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/stagewire"
)

// contractSource names where a session's completion contract came from.
type contractSource string

const (
	// contractFromCard: the dispatched card's own contract.
	contractFromCard contractSource = "card"
	// contractFromStageRole: the default contract of the stage's run role.
	contractFromStageRole contractSource = "stage-role"
	// contractFromWorkTypeRole: the default contract of the legacy
	// workTypeRole, on a work item that carries a stage or a card but no
	// card contract and no stage role.
	contractFromWorkTypeRole contractSource = "work-type-role"
	// contractFromNone: a stage or card is present and nothing above
	// applies; the run owes nothing and names are never consulted.
	contractFromNone contractSource = "none"
	// contractFromLegacyName: the LEGACY name-keyed tables (contracts.go,
	// sdlc.go). Used only when the work item carries neither a stage nor a
	// card, for older control planes and standalone use.
	contractFromLegacyName contractSource = "legacy-name"
)

// sessionContract is what a run owes, as the runner's behaviour reads it:
// a pull request (with its commits and pushed branch), a review verdict, a
// structured work result.
type sessionContract struct {
	source     contractSource
	pr         bool
	verdict    bool
	workResult bool
}

// answerText is the last message of a turn that answers a new message. Some
// harnesses close a turn with a status word, so the closing text counts only
// when it repeats a message or when there is no other text.
func (turn streamObservation) answerText() string {
	if end := turn.terminalEvent; end != nil && (strings.TrimSpace(turn.lastAssistantText) == "" || slices.Contains(turn.messages, end.Message)) {
		return end.Message
	}
	return turn.lastAssistantText
}

// A successful answer to a new message owes no inherited delivery unless
// the agent left work in a mutable checkout. Unknown state keeps the contract.
func (q QueuedWork) isResumeAnswer(ctx context.Context, res *Result, turn streamObservation) bool {
	if !q.ResumeHasPrompt || q.isInteractive() || !turn.terminalSuccess || turn.errorEvent != nil || turn.providerError != "" || res.FailureMode != "" {
		return false
	}
	return strings.TrimSpace(turn.answerText()) != "" && !q.leavesWork(ctx, res)
}

// leavesWork reports whether the session changed a checkout. Unknown state
// counts as work.
func (q QueuedWork) leavesWork(ctx context.Context, res *Result) bool {
	timeout := 10 * time.Second
	if b := q.StageBudget; b != nil && b.CheckoutInspectionTimeoutSeconds > 0 {
		timeout = time.Duration(b.CheckoutInspectionTimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, target := range res.rescueTargets {
		head, err := captureHeadSHA(ctx, target.path)
		if err != nil || head != target.base {
			return true
		}
		status, warning, err := target.porcelainStatusWarn(ctx)
		if err != nil || warning != "" {
			return true
		}
		// Only untracked runtime files can be ignored. A staged or tracked
		// change (including a rename) is work regardless of its path.
		for entry := range strings.SplitSeq(status, "\x00") {
			if entry != "" && (!strings.HasPrefix(entry, "?? ") || !target.excludesFromBackstop(entry[3:])) {
				return true
			}
		}
	}
	return false
}

// completionContract resolves the session's completion contract. Order:
//
//  1. the card's contract (card.contract);
//  2. the default contract of the stage's run role (stage.runRole, else
//     stage.role);
//  3. on a 1.0 work item (stage or card present), the default contract of
//     the legacy workTypeRole, else nothing owed;
//  4. otherwise the LEGACY name-keyed resolution, byte-for-byte as before
//     the 1.0 wire: the per-name table for built-in names, the legacy
//     workTypeRole for any other name.
func (q QueuedWork) completionContract() sessionContract {
	if q.answerOnly {
		return sessionContract{source: contractFromNone}
	}
	if q.Card != nil && q.Card.Contract != nil {
		return contractOf(contractFromCard, *q.Card.Contract)
	}
	if role, ok := q.StageRunRole(); ok {
		return contractOf(contractFromStageRole, role.DefaultContract())
	}
	if q.HasStageOrCard() {
		if role, ok := stageRoleForWorkTypeRole(q.WorkTypeRole); ok {
			return contractOf(contractFromWorkTypeRole, role.DefaultContract())
		}
		return sessionContract{source: contractFromNone}
	}
	return legacyNameContract(q.WorkType, q.WorkTypeRole)
}

// legacyNameContract is the LEGACY name-keyed contract resolution, kept for
// work items without a stage or a card. It is deleted once every dispatch
// carries a card.
func legacyNameContract(workType, role string) sessionContract {
	return sessionContract{
		source:     contractFromLegacyName,
		pr:         RequiresPRURL(workType, role),
		verdict:    RequiresReviewVerdict(workType, role),
		workResult: RequiresWorkResult(workType, role),
	}
}

func contractOf(source contractSource, c stagewire.Contract) sessionContract {
	return sessionContract{source: source, pr: c.PR, verdict: c.Verdict, workResult: c.WorkResult}
}

// stageRoleForWorkTypeRole maps the four-role legacy vocabulary onto the
// seven stage roles: terminal becomes done (nothing owed); the other three
// keep their name.
func stageRoleForWorkTypeRole(raw string) (stagewire.Role, bool) {
	role, ok := ParseWorkTypeRole(raw)
	if !ok {
		return "", false
	}
	if role == WorkTypeRoleTerminal {
		return stagewire.RoleDone, true
	}
	return stagewire.ParseRole(string(role))
}

// requiresPR reports whether the session owes a pull request. Every
// publication path (steering, backstop, pull request verification,
// checkpoints, nudges) gates on it.
func (q QueuedWork) requiresPR() bool { return q.completionContract().pr }

// requiresReviewVerdict reports whether the session owes a review verdict.
func (q QueuedWork) requiresReviewVerdict() bool { return q.completionContract().verdict }
