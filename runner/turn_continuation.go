package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
	"github.com/RenseiAI/donmai/stagewire"
)

// Turn continuation — tail recovery for a turn that ended before the work was
// finished.
//
// A harness can end a turn without the agent being done: the model writes a
// one-line progress note and makes no tool call, often right after a model
// gateway returned a 503 or 504. Treating that turn end as the end of the work
// sent the one "open a pull request" nudge, and a second early stop left the
// session with its work unfinished. For work that owes a pull request the
// runner now reads the latest turn's ending and follows up:
//
//   - the turn left a result — a turn-result manifest, a verified pull
//     request, or an anchored verdict — or the runner recorded a failure:
//     nothing to continue. A blocked or failed verdict ends the work; a
//     passed or unknown one without a pull request gets the pull request
//     nudge (steering), once, as before.
//   - the turn ended on a model provider error (agent.SystemSubtypeProviderError
//     with no recovery later in the turn): it is RETRIED — a short wait, then
//     "continue from where you stopped" — never nudged to open a pull request.
//   - otherwise the turn stopped early: it gets a short "continue the task"
//     prompt.
//
// A verified pull request that does not deliver the work — still a draft,
// or, on a rework run, without a commit since the run started (see
// sessionPullRequestVerifier.undelivered) — does not count as the turn's
// result. When it is all the turn left, and no turn of the session gave a
// verdict, the turn stopped early and gets a
// continuation prompt that names the reason, under the same bounds. A
// session still in that state when its continuations run out, or that
// cannot be continued at all, ends not delivered: failed, with the reason
// in Result.Error. A dispatch-declared delivery policy
// (QueuedWork.Delivery) widens what counts as delivered — allowing
// drafts skips the draft check, allowing merges counts a merge carrying
// the run's own resolution — while every other check still applies; and
// without the policy the draft continuation prompt names the remedy
// (gh pr ready).
//
// Continuations are bounded by progress, not by count alone. A turn is
// productive when its event stream carried at least one tool call
// (agent.ToolUseEvent) — deterministic and harness-neutral. Whether a call
// changed the workspace is not judged: tool names and their read or write
// semantics differ per harness (a shell call can do either), so that test
// would be a heuristic. A turn loop that only reads is bounded by the
// ceiling below and by the session's own duration and token budgets, which
// cover every follow-up turn.
//
//   - Options.TurnContinuationLimit (default DefaultTurnContinuationLimit)
//     bounds the CONSECUTIVE continuation prompts whose turn made no tool
//     call. Any productive turn — a continuation, a retry or the pull
//     request nudge — resets that streak, so an agent that ends its turns
//     early but keeps working is not cut off. A turn that stops early again
//     once the streak has reached the bound fails the session as
//     FailureContinuationsUnproductive.
//   - Options.TurnContinuationCeiling (default DefaultTurnContinuationCeiling)
//     bounds the continuation prompts in total, productive or not: a runaway
//     guard. A turn that stops early again once that many were sent fails
//     the session as FailureContinuationsCeiling.
//   - Provider-error retries keep their own total bound,
//     Options.TurnContinuationLimit, with no progress reset: a model provider
//     that keeps failing is not retried longer because the agent made tool
//     calls before each failure. Exhausting it fails the session as
//     FailureProviderError.
//
// No pull request nudge follows an exhausted bound, but the backstop still
// makes its open-PR attempt, so the work is pushed and a real pull request
// the verifier could not confirm is recovered; the session stays failed.
// The counts, the unproductive streak and both bounds ride
// Result.TurnContinuations onto the terminal status.

// DefaultTurnContinuationLimit is the bound applied when
// Options.TurnContinuationLimit is zero: consecutive continuation prompts
// whose turn made no tool call, and, separately, provider-error retries.
const DefaultTurnContinuationLimit = 3

// DefaultTurnContinuationCeiling is the bound on continuation prompts in
// total applied when Options.TurnContinuationCeiling is zero.
const DefaultTurnContinuationCeiling = 50

// DefaultTurnContinuationUndeliveredLimit is the bound on continuation
// prompts sent in a row while the session's pull request does not deliver
// the work (still a draft, or, on a rework run, without a commit of the
// session's own since the run started) and gains no commit of the
// session's own, applied when Options.TurnContinuationUndeliveredLimit is
// zero. A turn that pushes to the pull request starts the count again. It
// is smaller than the overall ceiling: a session that keeps making tool
// calls but neither pushes nor marks its draft ready ends not delivered
// long before the runaway guard.
const DefaultTurnContinuationUndeliveredLimit = 10

// defaultProviderRetryBackoff spaces the retries after a provider error. The
// harness has usually retried the model call itself before giving up, so the
// runner waits a little longer each time before asking again.
func defaultProviderRetryBackoff(attempt int) time.Duration {
	return time.Duration(attempt) * 10 * time.Second
}

// turnEnding is how the latest turn of work that owes a pull request ended.
type turnEnding int

const (
	// turnFinished: the turn left a result, the runner recorded a failure,
	// or the turn did not end cleanly — there is nothing to continue.
	turnFinished turnEnding = iota
	// turnStoppedEarly: a clean end with no turn-result manifest, no
	// verified pull request and no verdict.
	turnStoppedEarly
	// turnProviderError: the turn ended on a retryable model provider
	// error — the runner retries it with bounded backoff.
	turnProviderError
	// turnProviderErrorFatal: the turn ended, without a verdict of its
	// own, on a provider error a new attempt cannot fix (marked not
	// retryable, or a 4xx other than 408, 409 and 429; see
	// internal/providerretry). Where the runner would retry the turn, it
	// ends it at once with the error recorded in the receipt instead; where
	// it would not, the turn ends as it did before.
	turnProviderErrorFatal
)

// classifyTurnEnding reads the latest turn's ending. session is the running
// observation (its blocked flag carries a decline from any turn); turn is the
// latest turn's own observation; res carries the manifest, the verified pull
// request and the verdict resolved so far. reportedPR is set when the turn
// carried a pull request URL on the session's own repository that did not
// verify: the agent reported a pull request, so the turn did not stop early,
// and the nudge and the backstop settle it instead. reviewWork marks review
// turns (QA/acceptance): a review turn that ends with no turn-result
// manifest, no work-result marker and no review verdict stopped early and
// gets the continuation prompt, bounded the same way as implement work.
//
// A turn that gave its own verdict and then ended on a provider error a new
// attempt cannot fix is classified by that verdict: the agent reported the
// work, and the failure after it is not a reason to fail the session.
func classifyTurnEnding(res *Result, session, turn streamObservation, reportedPR bool, reviewWork bool) turnEnding {
	turnVerdict := turn.verdict() != "" || (reviewWork && turn.reviewVerdict != "")
	switch {
	case res.FailureMode != "" || res.Status == "failed":
		return turnFinished
	case res.Manifest != nil, res.PullRequestURL != "", reportedPR, session.blocked, res.WorkResult == "failed":
		return turnFinished
	case reviewWork && res.ReviewVerdict != "":
		return turnFinished
	case turn.errorEvent != nil || turn.terminalEvent == nil:
		return turnFinished
	case turn.providerError != "" && !turn.providerErrorNotRetryable:
		return turnProviderError
	case turn.providerError != "" && !turnVerdict:
		return turnProviderErrorFatal
	case !turn.terminalSuccess:
		return turnFinished
	case turnVerdict:
		return turnFinished
	default:
		return turnStoppedEarly
	}
}

// abnormalContinueTurnEndCause reports whether a continue-mode run's latest
// turn ended abnormally — the harness exited without a terminal result,
// the harness reported a failed terminal, or a provider or harness error
// ended the turn — instead of completing normally. Its cause is recorded
// as the terminal reason with a stable reason code, so the run cannot fall
// through to the "still a draft" contract-check message that is meant
// only for a turn that completed normally and delivered no code. A turn
// that ended after an oversized tool result names that too, from the
// truncation the ingress bound recorded on any turn of the session.
// Returns false when the turn completed normally, or when the run already
// carries a failure the delivery gate must not relabel.
//
// The terminal state is read from lastTurn, the latest turn's own
// observation: streamRes is the first turn's, and tail recovery never
// updates its terminal fields, so a continuation turn that died would
// otherwise read as the first turn's clean ending. With no follow-up turn
// lastTurn is streamRes. A provider error an earlier turn recovered from
// (a retry that then ended cleanly) is not the latest turn's cause.
func abnormalContinueTurnEndCause(res *Result, streamRes, lastTurn streamObservation, prNumber, toolOutputLimit int) (mode, message string, abnormal bool) {
	if res == nil || res.FailureMode != "" || res.Status == "failed" {
		return "", "", false
	}
	if providerErr := strings.TrimSpace(lastTurn.providerError); providerErr != "" {
		return FailureProviderError,
			fmt.Sprintf("harness turn ended on a model provider error while continuing pull request #%d: %s", prNumber, providerErr),
			true
	}
	if lastTurn.errorEvent != nil && strings.TrimSpace(lastTurn.errorEvent.Message) != "" {
		return FailureProviderError,
			fmt.Sprintf("harness turn ended on a harness error while continuing pull request #%d: %s", prNumber, strings.TrimSpace(lastTurn.errorEvent.Message)),
			true
	}
	oversizeNote := ""
	if n := max(streamRes.toolOutputBytes, lastTurn.toolOutputBytes); n > 0 && (streamRes.toolOutputTruncated || lastTurn.toolOutputTruncated) {
		oversizeNote = fmt.Sprintf("; tool output exceeded the %d-byte limit and was truncated with a marker during the turn (largest result %d bytes)", toolOutputLimit, n)
	}
	if lastTurn.terminalEvent == nil {
		return FailureSilentExit,
			fmt.Sprintf("harness turn ended without a terminal result (the harness exited before reporting) while continuing pull request #%d%s", prNumber, oversizeNote),
			true
	}
	if !lastTurn.terminalSuccess {
		detail := ""
		if errs := lastTurn.terminalEvent.Errors; len(errs) > 0 {
			detail = ": " + boundedFailureTail(strings.Join(errs, "; "))
		}
		return FailureSilentExit,
			fmt.Sprintf("harness turn reported failure while continuing pull request #%d%s%s", prNumber, detail, oversizeNote),
			true
	}
	return "", "", false
}

// settleAbnormalContinuationTurn applies a turn's abnormal end after the
// continue-mode delivery check ran: a continuation turn's death, or a
// first turn whose successful terminal still carried a provider or
// harness error. A check that failed (still a draft, no new commit, no
// code change, …) is replaced by the turn's own cause: the contract
// message would hide why the turn ended. A check that passed means the
// continued pull request already carries the session's delivered code —
// pushed, and not a draft unless the delivery policy allows one — so the
// run keeps its completed outcome and the cause rides as a post-session
// warning: failing delivered work would send it back for a redo the pull
// request does not need.
func settleAbnormalContinuationTurn(res *Result, mode, message string) {
	if res.Status == "failed" {
		res.FailureMode = mode
		res.Error = message
		return
	}
	res.PostSessionWarnings = append(res.PostSessionWarnings,
		message+"; the continued pull request already carried the session's delivered code, so the run completed")
}

// pullRequestIsTheOnlyResult reports whether the session's verified pull
// request is all that finished the latest turn: without it the turn would
// have stopped early. Only then is the pull request re-read to see whether
// it delivers the work. A verdict the session recorded in any turn (a
// WORK_RESULT marker or a turn-result manifest, on res.WorkResult) is the
// agent's explicit word on the work, so a later turn without one — a memory
// inject or the pull request nudge — never makes the pull request the only
// result: an intentional draft, or a rework that needed no change, is not
// second-guessed.
func pullRequestIsTheOnlyResult(res *Result, session, turn streamObservation, reportedPR, reviewWork bool) bool {
	if res.PullRequestURL == "" || res.WorkResult != "" {
		return false
	}
	withoutPR := *res
	withoutPR.PullRequestURL = ""
	return classifyTurnEnding(&withoutPR, session, turn, reportedPR, reviewWork) == turnStoppedEarly
}

// tailStep is the next tail-recovery action.
type tailStep int

const (
	tailDone tailStep = iota
	tailContinue
	tailRetry
	tailSteer
	tailExhausted
)

// followUpBound names the bound a session ran out of; zero while none has.
type followUpBound int

const (
	// boundUnproductive: too many consecutive continuation turns made no
	// tool call.
	boundUnproductive followUpBound = iota + 1
	// boundCeiling: the continuation prompts in total reached the ceiling.
	boundCeiling
	// boundRetries: the provider-error retries reached their bound.
	boundRetries
	// boundProviderErrorFatal: the turn ended on a provider error the
	// provider marks as not retryable — no retry was sent.
	boundProviderErrorFatal
	// boundUncontinuable: the turn stopped early with a pull request that
	// does not deliver the work, and the session takes no continuation
	// prompt (continuations are disabled, or the harness takes no
	// follow-up prompt).
	boundUncontinuable
	// boundUndelivered: the turn stopped early with a pull request that
	// does not deliver the work, and the undelivered continuations reached
	// their own bound.
	boundUndelivered
)

// turnFollowUps is one session's runner-driven follow-up state.
type turnFollowUps struct {
	// limit bounds the unproductive streak.
	limit int
	// retryLimit bounds the provider-error retries: limit by default, or
	// the dispatched stage retry policy's retries when one is present.
	retryLimit int
	// ceiling bounds the continuation prompts in total; zero is no ceiling.
	ceiling int
	// undeliveredLimit bounds undeliveredSent; zero is no separate bound.
	undeliveredLimit int
	continued        int
	// undeliveredSent counts the continuation prompts sent while the
	// session's pull request did not deliver the work (still a draft or,
	// on a rework run, without a commit of the session's own since the run
	// started), since its head last moved to a commit of the session's own.
	// Continuations for any other reason never count.
	undeliveredSent int
	// unproductive is the streak of consecutive continuation prompts whose
	// turn made no tool call and ended unfinished; a productive turn of any
	// kind resets it.
	unproductive int
	retried      int
	steered      bool
	// last is the follow-up that produced the latest turn; tailDone while
	// the latest turn is the session's own first turn.
	last tailStep
	// exhausted records that a bound ran out; bound says which.
	exhausted     bool
	bound         followUpBound
	providerError string
	// undelivered is why the session's pull request did not deliver the
	// latest turn's work (sessionPullRequestVerifier.undelivered); "" when
	// it did, or when the turn did not end on one.
	undelivered string
	// notDelivered is why the last follow-up prompt did not reach the agent.
	notDelivered string
}

// noteNotDelivered records that a follow-up prompt started no turn; err is why,
// or nil when the harness took no prompt.
func (f *turnFollowUps) noteNotDelivered(err error) {
	f.notDelivered = "the session takes no further prompt"
	if err != nil {
		f.notDelivered = truncateUTF8(boundedFailureTail(err.Error()), maxNotDeliveredBytes)
	}
}

// maxNotDeliveredBytes bounds the reason noteNotDelivered puts on the result.
const maxNotDeliveredBytes = 500

// newTurnFollowUps resolves the configured bounds. For each, zero is the
// default; a negative limit disables continuations and retries, a negative
// ceiling leaves continuations bounded only by the unproductive streak and
// the session's own budgets, and a negative undelivered limit leaves
// undelivered continuations bounded only by those same bounds.
func (r *Runner) newTurnFollowUps() *turnFollowUps {
	limit := r.turnContinuationLimit
	switch {
	case limit == 0:
		limit = DefaultTurnContinuationLimit
	case limit < 0:
		limit = 0
	}
	ceiling := r.turnContinuationCeiling
	switch {
	case ceiling == 0:
		ceiling = DefaultTurnContinuationCeiling
	case ceiling < 0:
		ceiling = 0
	}
	undeliveredLimit := r.turnContinuationUndeliveredLimit
	switch {
	case undeliveredLimit == 0:
		undeliveredLimit = DefaultTurnContinuationUndeliveredLimit
	case undeliveredLimit < 0:
		undeliveredLimit = 0
	}
	return &turnFollowUps{limit: limit, retryLimit: limit, ceiling: ceiling, undeliveredLimit: undeliveredLimit}
}

// applyRetryPolicy lets a dispatched stage retry policy govern the
// provider-error retries; nil keeps the configured bound.
func (f *turnFollowUps) applyRetryPolicy(policy *stagewire.Retry) {
	if policy != nil {
		f.retryLimit = policy.Retries
	}
}

// noteUndelivered records that the session's pull request did not deliver
// the latest turn's work, and why. moved reports that the turn pushed a
// commit of the session's own to it: progress, so the undelivered
// continuations count again from zero.
func (f *turnFollowUps) noteUndelivered(reason string, moved bool) {
	f.undelivered = reason
	if moved {
		f.undeliveredSent = 0
	}
}

// sentContinuation records a continuation prompt delivered for the latest
// turn; only one sent for an undelivered pull request counts toward
// undeliveredSent.
func (f *turnFollowUps) sentContinuation() {
	f.continued++
	if f.undelivered != "" {
		f.undeliveredSent++
	}
}

// record folds the latest turn into the unproductive streak: a turn that
// made a tool call resets it, and a continuation turn that made none and
// ended unfinished extends it. A retry or nudge turn without a tool call,
// or a turn that left a result, leaves it as is.
func (f *turnFollowUps) record(ending turnEnding, productive bool) {
	switch {
	case productive:
		f.unproductive = 0
	case f.last == tailContinue && ending != turnFinished:
		f.unproductive++
	}
}

// next decides the next step for a turn that ended as ending; productive
// reports whether that turn made a tool call. continuable is false when
// this session cannot be continued at all (work that owes no pull request,
// or a harness that takes no follow-up prompt); canSteer reports whether
// the pull request nudge's own conditions hold.
func (f *turnFollowUps) next(ending turnEnding, productive, continuable, canSteer bool) tailStep {
	f.record(ending, productive)
	step := f.decide(ending, continuable, canSteer)
	f.last = step
	return step
}

func (f *turnFollowUps) decide(ending turnEnding, continuable, canSteer bool) tailStep {
	if continuable && f.limit > 0 {
		switch ending {
		case turnProviderErrorFatal:
			// A retry cannot fix it: end the turn at once with the error
			// recorded, sending neither a retry nor the pull request nudge.
			return f.exhaust(boundProviderErrorFatal)
		case turnProviderError:
			if f.retried >= f.retryLimit {
				return f.exhaust(boundRetries)
			}
			return tailRetry
		case turnStoppedEarly:
			switch {
			case f.undelivered != "" && f.undeliveredLimit > 0 && f.undeliveredSent >= f.undeliveredLimit:
				return f.exhaust(boundUndelivered)
			case f.unproductive >= f.limit:
				return f.exhaust(boundUnproductive)
			case f.ceiling > 0 && f.continued >= f.ceiling:
				return f.exhaust(boundCeiling)
			}
			return tailContinue
		}
	}
	if ending == turnStoppedEarly && f.undelivered != "" {
		// The pull request does not deliver the work and the turn cannot
		// be continued: there is nothing to nudge toward.
		return f.exhaust(boundUncontinuable)
	}
	if canSteer && !f.steered {
		return tailSteer
	}
	return tailDone
}

func (f *turnFollowUps) exhaust(bound followUpBound) tailStep {
	f.exhausted, f.bound = true, bound
	return tailExhausted
}

// fail ends an exhausted session as failed with the failure mode of the
// bound it ran out of, never relabelling a failure the runner already
// recorded.
func (f *turnFollowUps) fail(res *Result) {
	if res.FailureMode != "" {
		return
	}
	res.Status = "failed"
	unfinished := "no turn-result manifest, no pull request and no verdict"
	if f.undelivered != "" {
		unfinished = "no turn-result manifest and no verdict, and the pull request does not deliver the work: " + f.undelivered
	}
	switch f.bound {
	case boundProviderErrorFatal:
		res.FailureMode = FailureProviderError
		res.Error = fmt.Sprintf("the turn ended on a model provider error the provider marks as not retryable: %s", f.providerError)
	case boundRetries:
		res.FailureMode = FailureProviderError
		res.Error = fmt.Sprintf("the turn still ended on a model provider error after %d retries: %s", f.retried, f.providerError)
	case boundUncontinuable:
		res.FailureMode = FailureContinuationsUnproductive
		res.Error = "the turn ended unfinished and this session takes no continuation prompt: " + unfinished
	case boundUndelivered:
		res.FailureMode = FailureContinuationsCeiling
		res.Error = fmt.Sprintf("the turn still ended unfinished after %d continuation prompts in a row in which the pull request gained no commit of the session's own: %s", f.undeliveredSent, unfinished)
	case boundCeiling:
		res.FailureMode = FailureContinuationsCeiling
		res.Error = fmt.Sprintf("the turn still ended unfinished after %d continuation prompts, the ceiling (%d in a row made no tool call): %s", f.continued, f.unproductive, unfinished)
	default:
		res.FailureMode = FailureContinuationsUnproductive
		res.Error = fmt.Sprintf("the turn still ended unfinished after %d consecutive continuation prompts whose turns made no tool call (%d continuation prompts in total): %s", f.unproductive, f.continued, unfinished)
	}
}

// report is the counts for Result.TurnContinuations; nil when no follow-up
// of either kind was needed.
func (f *turnFollowUps) report() *agent.TurnContinuations {
	if f.continued == 0 && f.retried == 0 && !f.exhausted && f.notDelivered == "" {
		return nil
	}
	return &agent.TurnContinuations{
		Continued:    f.continued,
		Unproductive: f.unproductive,
		Retried:      f.retried,
		Limit:        f.limit,
		Ceiling:      f.ceiling,
		Exhausted:    f.exhausted,
		NotDelivered: f.notDelivered,
	}
}

// continueGoalBlock renders the goal restatement a continuation turn
// carries: the session's own goal as dispatched, never a bare "continue".
// A continuation that arrives without the goal reads as a new task and
// the seat can decline it ("no goal or task specified"), losing the
// verdict the prior turn reached. The block names the work item's
// identifier and title plus the dispatched directive itself — the stage
// prompt when staged, else the issue body, else the issue context —
// trimmed so the prompt stays short while always naming the goal. Empty
// when the dispatch carried nothing goal-like: the caller falls back to
// the bare prompt, which is today's behaviour byte for byte.
func continueGoalBlock(qw QueuedWork) string {
	var b strings.Builder
	if id := strings.TrimSpace(qw.IssueIdentifier); id != "" {
		b.WriteString("The goal is " + id)
		if title := strings.TrimSpace(qw.Title); title != "" {
			b.WriteString(": " + title)
		}
		b.WriteString(". ")
	}
	directive := strings.TrimSpace(qw.StagePrompt)
	if directive == "" {
		directive = strings.TrimSpace(qw.Body)
	}
	if directive == "" {
		directive = strings.TrimSpace(qw.PromptContext)
	}
	if directive == "" {
		return b.String()
	}
	const maxGoalRunes = 500
	runes := []rune(directive)
	if len(runes) > maxGoalRunes {
		directive = string(runes[:maxGoalRunes]) + "\u2026"
	}
	b.WriteString("Goal directive: " + directive)
	return b.String()
}

// continuePrompt is the short prompt sent after a turn that stopped early.
const continuePrompt = "Your previous turn ended before the task was finished: it left no turn result, " +
	"no pull request, and no blocked or failed verdict. Continue the task from where you stopped. " +
	"When the work is done, commit it, push the branch, open the pull request and report the result. " +
	"If you cannot go on, end with an explicit blocked verdict and the reason."

// continueDraftPrompt is the continuation prompt after a turn that stopped
// early while the session's pull request is still a draft. It names the
// remedy: without a dispatch-declared draft allowance the run counts as
// delivered only once the pull request is marked ready for review, so the
// prompt tells the seat to run exactly that step.
const continueDraftPrompt = "Your previous turn ended before the task was finished: your pull request is still a draft, " +
	"and the turn left no turn result and no blocked or failed verdict. Continue the task from where you stopped. " +
	"When the work is done, commit it, push the branch, mark the pull request ready for review (gh pr ready) and report the result. " +
	"If the task deliberately needs the pull request to stay a draft, say so and report your turn result (WORK_RESULT). " +
	"If you cannot go on, end with an explicit blocked verdict and the reason."

// continueNoNewCommitPrompt is the continuation prompt after a turn of a
// rework run that stopped early while the pull request it continues has no
// new commit since the run started.
const continueNoNewCommitPrompt = "Your previous turn ended before the task was finished: the pull request this run continues " +
	"has no new commit since the run started, and the turn left no turn result and no blocked or failed verdict. " +
	"Continue the task from where you stopped. When the work is done, commit it, push it to the pull request's branch " +
	"and report the result. If you cannot go on, end with an explicit blocked verdict and the reason."

// continuationPrompt is the continuation prompt for a turn that stopped
// early: undelivered is why the session's pull request did not deliver the
// work, "" when the turn left none. goal restates the session's goal as
// dispatched; when non-empty it is appended so the continuation never
// arrives as a bare "continue" the seat can decline for lack of a goal.
func continuationPrompt(reviewWork bool, undelivered, goal string) string {
	base := continuePrompt
	switch {
	case undelivered == undeliveredDraft:
		base = continueDraftPrompt
	case undelivered == undeliveredNoNewCommit:
		base = continueNoNewCommitPrompt
	case reviewWork:
		base = continueReviewPrompt
	}
	if strings.TrimSpace(goal) == "" {
		return base
	}
	return base + "\n\n" + strings.TrimSpace(goal)
}

// continueReviewPrompt is the short prompt sent after a review turn that
// stopped early: it left no turn result, no work-result marker and no review
// verdict. It asks for the complete review — findings plus the verdict that
// also appears as the structured field on the turn result — rather than a
// progress note.
const continueReviewPrompt = "Your previous review turn ended before the review was finished: it left no turn result, " +
	"no work-result marker, and no review verdict. Continue the review from where you stopped. " +
	"When the review is done, write the complete review as your final message — findings plus one review verdict " +
	"(APPROVE, APPROVE_WITH_FOLLOWUPS or REQUEST_CHANGES) on its own REVIEW_VERDICT line — and report the same " +
	"verdict as the structured review-verdict field on the turn result. " +
	"If you cannot go on, end with an explicit blocked verdict and the reason."

// wrapUpPrompt asks the agent to finish once the session's token meter has
// passed the wrap-up point (four fifths of its token budget): delivered into
// the running turn where the harness takes that (wrapUpMidTurn), otherwise
// as the next follow-up prompt in place of the continuation or retry prompt.
const wrapUpPrompt = "This session has used most of its token budget, and the runner stops it when the budget runs out. " +
	"Wrap up now and do not start new work: commit your changes, push the branch, open the pull request if the task owes one, " +
	"and write the turn result with your verdict. If you cannot finish, end with an explicit blocked verdict and the reason."

// retryPrompt is sent after a turn that ended on a model provider error.
const retryPrompt = "Your previous turn was cut off by a model provider error before the task was finished. " +
	"Continue the task from where you stopped."

// retryPromptFor is the retry prompt of a run. One that answers a new message
// is also asked for its result again: the retry drops that of the broken turn.
func retryPromptFor(qw QueuedWork) string {
	if !qw.ResumeHasPrompt {
		return retryPrompt
	}
	return retryPrompt + " If that turn already printed or wrote its result, report it again: it did not count."
}

// waitRetryBackoff waits before the attempt-th provider-error retry, or
// returns the context's error when it ends first.
func (r *Runner) waitRetryBackoff(ctx context.Context, attempt int) error {
	return r.waitRetryBackoffFor(ctx, nil, attempt)
}

// waitRetryBackoffFor is waitRetryBackoff under a dispatched stage retry
// policy: when policy is present its backoffSeconds is the wait before
// every attempt; nil keeps the configured backoff.
func (r *Runner) waitRetryBackoffFor(ctx context.Context, policy *stagewire.Retry, attempt int) error {
	backoff := r.providerRetryBackoff
	if backoff == nil {
		backoff = defaultProviderRetryBackoff
	}
	if policy != nil {
		fixed := time.Duration(policy.BackoffSeconds) * time.Second
		backoff = func(int) time.Duration { return fixed }
	}
	delay := backoff(attempt)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// deliverFollowUp sends text as the session's next turn: through
// Handle.Inject, or — when the live handle rejects the inject as unsupported
// and the harness declares session resume — through stop-and-resume. It
// returns the handle to keep draining and whether the prompt was delivered;
// an undelivered prompt ends the follow-ups.
func (r *Runner) deliverFollowUp(
	ctx context.Context,
	provider agent.Provider,
	handle agent.Handle,
	spec agent.Spec,
	caps agent.Capabilities,
	qw QueuedWork,
	text string,
) (agent.Handle, bool, error) {
	// A follow-up starts a turn in an idle session, so it is a wake. A
	// refusal reads as an undelivered prompt: tail recovery ends.
	if !qw.allow(ctx, agent.SwitchWakeInject) {
		return handle, false, nil
	}
	switch err := handle.Inject(ctx, text); {
	case err == nil:
		return handle, true, nil
	case errors.Is(err, agent.ErrUnsupported) && caps.SupportsSessionResume:
		return r.resumeWithDirective(ctx, provider, handle, spec, qw, text, nil)
	case errors.Is(err, agent.ErrUnsupported), errors.Is(err, clijsonl.ErrSessionNotReady), errors.Is(err, clijsonl.ErrInjectInFlight):
		return handle, false, nil
	default:
		return handle, false, fmt.Errorf("inject: %w", err)
	}
}
