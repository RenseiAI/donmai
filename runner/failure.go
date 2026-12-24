package runner

// Failure-mode classification constants for [Result.FailureMode].
//
// The values are stable wire strings so platform-side dashboards and
// Linear comments can dispatch off them without scraping log lines.
// Add new values at the bottom; never repurpose an existing one.
const (
	// FailureWorktreeProvision indicates the worktree manager could
	// not provision a worktree after MaxSpawnRetries attempts. Often
	// preceded by a transient git-conflict error or a lost-ownership
	// short-circuit (see FailureLostOwnership).
	FailureWorktreeProvision = "worktree-provision"

	// FailurePromptRender indicates the prompt builder rejected the
	// QueuedWork (typically because the caller passed empty issue
	// context). Permanent — retrying without changing the input
	// will fail the same way.
	FailurePromptRender = "prompt-render"

	// FailureProviderResolve indicates the runner could not resolve
	// the requested provider name in its registry. Permanent. Often
	// indicates a misconfigured ResolvedProfile.Provider.
	FailureProviderResolve = "provider-resolve"

	// FailureProviderPolicy indicates the provider policy block on the
	// launch input was malformed. The launch fails closed before any side
	// effect. Permanent until the sender corrects the block.
	FailureProviderPolicy = "provider-policy-invalid"

	// FailureSpawn indicates Provider.Spawn returned an error before
	// the events channel opened (e.g. CLI binary missing, app-server
	// unreachable). Wraps agent.ErrSpawnFailed.
	FailureSpawn = "spawn-failed"

	// FailureCodePolicyExtensionSlowStart is the failure code of a FailureSpawn
	// whose policy extension did not report in time in any attempt. No agent ran
	// and no prompt was sent, so the work can be started again, best on another
	// host.
	FailureCodePolicyExtensionSlowStart = "policy-extension-slow-start"

	// FailureProviderError indicates the provider emitted an
	// ErrorEvent before any terminal ResultEvent. The error message
	// surfaces via Result.Error.
	FailureProviderError = "provider-error"

	// FailureSilentExit indicates the provider closed the events
	// channel without emitting either a ResultEvent or an ErrorEvent.
	// The runner synthesizes a failure record for these cases.
	FailureSilentExit = "silent-exit"

	// FailureLostOwnership indicates the per-session heartbeat tripped
	// its 3-strike threshold mid-session (or the worktree manager
	// detected ownership loss between retries). The runner cancels
	// the provider via Handle.Stop and tears down without backstop.
	FailureLostOwnership = "lost-ownership"

	// FailureTimeout indicates ctx was cancelled before the session
	// terminated. Surfaces when the daemon's per-session deadline
	// expires.
	FailureTimeout = "timeout"

	// FailureBackstop indicates the deterministic git backstop ran
	// but failed to push or open a PR; diagnostics live on
	// Result.BackstopReport.Diagnostics.
	FailureBackstop = "backstop-failed"

	// FailureKitProvision indicates a kit toolchain-install command or a
	// post_acquire hook exited non-zero before the agent spawned (Seam 2:
	// "no partial toolchain"). The session aborts; the agent never starts.
	// The failing command + exit code surface via Result.Error.
	FailureKitProvision = "kit-provision"

	// FailureAgentBlocked indicates the agent terminated normally but
	// DELIBERATELY declined to do the work — it judged the spec ambiguous,
	// the preconditions unmet, or the task outside its remit, and said so
	// instead of producing code. This is distinct from a crash
	// (FailureProviderError), a silent exit (FailureSilentExit), or a
	// budget/timeout cut-off: the agent made a reasoned decision to stop.
	//
	// The signal is structural — the agent emits an explicit decline
	// marker ("WORK_RESULT:blocked" or "AGENT_BLOCKED: <reason>") which
	// the runner scans for. A blocked result MUST NOT trigger the empty-
	// branch backstop or steering (there is nothing to recover), and the
	// platform side should surface it as a needs-clarification outcome
	// rather than re-dispatching the identical context — re-dispatch only
	// re-runs the agent into the same wall while re-billing the full
	// context-assembly prefix.
	FailureAgentBlocked = "agent-blocked"

	// FailureOperatorCancelled indicates the platform deterministically
	// asked the session to stop — the lock-refresh response carried
	// {"stop": true}, which the heartbeat pulser surfaces by closing
	// LostOwnership immediately (the fast in-band leg of the cancel wire,
	// Guard 3). It is distinct from FailureLostOwnership (a 3-strike
	// heartbeat fuse or a hand-off) because it is an intentional operator
	// action: the work was cancelled on purpose, so the platform MUST NOT
	// blind-re-dispatch it (re-dispatch would just re-run the cancelled
	// work and re-bill the context prefix). Routing mirrors
	// FailureAgentBlocked — a terminal, non-retryable outcome the platform
	// surfaces as cancelled rather than failed-and-retry.
	FailureOperatorCancelled = "operator-cancelled"

	// FailureInteractiveUnsupported indicates a mode:"interactive" dispatch
	// spawned a handle that is NOT agent.InteractiveCapable (or whose
	// InteractiveSession() is nil) — the resolved harness does not declare
	// PTY transport, so Spec.Interactive was ignored and there is no live PTY
	// surface to attach. This is a configuration/capability failure, not a
	// crash: the fix is to route the session to a PTY-capable harness. The
	// error names the harness so the misconfiguration is actionable.
	FailureInteractiveUnsupported = "interactive-unsupported"

	// FailureInteractiveConfig indicates a mode:"interactive" dispatch was
	// half-configured for relay attach: exactly ONE of the ATTACH_URL /
	// ATTACH_TOKEN env vars was present. A half-configured attach is a
	// deployment misconfiguration (the composing daemon injects both or
	// neither), so the runner fails loud rather than silently running
	// local-only against a partial attach intent. Both-absent is the valid
	// OSS-standalone local-only path; both-present drives the relay.
	FailureInteractiveConfig = "interactive-config"

	// FailureNoProgress indicates the idle/no-progress watchdog fired:
	// the event stream produced no agent.Event for longer than the
	// configured Options.IdleTimeout window. This catches the
	// wedged-but-channel-alive class — a session whose events channel is
	// still open (so it is not a silent exit or a closed channel) but
	// which has stopped making forward progress (no tool calls, no
	// assistant text, no terminal Result). The watchdog cancels the
	// stream context, so the runner observes ctx cancellation; this
	// failure mode disambiguates the watchdog cut-off from a genuine
	// ctx/deadline timeout (FailureTimeout) so the platform can route a
	// stuck session distinctly rather than blind-re-dispatching it.
	FailureNoProgress = "no-progress"

	// FailureInteractiveInput indicates a mode:"interactive" session
	// spawned a live PTY successfully but the runner could not deliver its
	// optional initialPrompt as the first input. This is post-spawn I/O, not
	// FailureSpawn: the handle and event stream already exist. A cancelled
	// delivery remains a stopped session and does not use this failure mode.
	FailureInteractiveInput = "interactive-input"

	// FailureTerminalWorkareaLease indicates the runner completed the agent work
	// but could not durably acquire the requested bounded terminal-workarea hold
	// or record ordinary teardown as deferred. A successful status is never sent.
	FailureTerminalWorkareaLease = "terminal-workarea-lease"

	// FailureExecutionSecurity indicates the runner refused the session
	// before spawn because of its stamped execution-security levels
	// (ADR-2026-09-27-execution-security-levels.md): the exact harness and
	// session mode cannot render a required level
	// (execution_security_unrenderable), or a host-compiled report does not
	// meet the stamp (execution_security_receipt_unmet). Permanent for the
	// same harness: re-dispatching the identical stamp fails the same way.
	// The typed code and dimension are in Result.Error.
	FailureExecutionSecurity = "execution-security"

	// FailureContinuationsUnproductive indicates a turn still ended
	// unfinished — no turn-result manifest, no pull request, no verdict —
	// after Options.TurnContinuationLimit consecutive "continue the task"
	// prompts whose turns made no tool call (runner/turn_continuation.go).
	// The work is incomplete, so no pull request nudge is sent; the
	// backstop still makes its open-PR attempt (pushing the work and
	// recovering a pull request the runner could not confirm) and the
	// session stays failed. Result.TurnContinuations records the counts.
	FailureContinuationsUnproductive = "continuations-unproductive"

	// FailureContinuationsCeiling indicates a turn still ended unfinished
	// after Options.TurnContinuationCeiling continuation prompts in total,
	// productive or not — the runaway guard. Recovery is as for
	// FailureContinuationsUnproductive.
	FailureContinuationsCeiling = "continuations-ceiling"

	// FailureContinuePullRequestDiverged indicates a continue-mode run
	// whose push to the continued pull request's head branch was refused
	// as a non-fast-forward: the head moved after dispatch, so the
	// session's commits were not published (never forced over work the
	// session cannot vouch for). Distinct from FailureBackstop so the
	// platform can tell "diverged, needs a fresh dispatch against the new
	// head" from "did nothing"; Result.Error wraps
	// ErrContinuePullRequestDiverged.
	FailureContinuePullRequestDiverged = "continue-pr-diverged"

	// FailureNoChanges indicates a PR-requiring session finished with zero
	// commits beyond its base branch after staging and auto-committing any
	// eligible uncommitted changes. Neither git push nor forge pull request
	// creation is attempted, and Result.Error carries the agent's final
	// message text (truncated to a bounded length) so control planes and
	// operators can distinguish "nothing to deliver" from a delivery or
	// turn failure (FailureBackstop).
	FailureNoChanges = "no_changes"
)
