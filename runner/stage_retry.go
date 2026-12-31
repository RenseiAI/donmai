package runner

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/heartbeat"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
)

// Mechanical retries under a dispatched stage retry policy (the 1.0 wire's
// `retry`). When the work item carries one it governs every retry the runner
// makes for a mechanical error:
//
//   - provider-error retries of a turn (turnFollowUps.retryLimit, with the
//     policy's fixed backoff in waitRetryBackoffFor);
//   - stall retries of a hung model request (the stall bound);
//   - provider spawn failures (spawnWithRetry below).
//
// Without a policy each keeps today's behaviour: the configured
// continuation limit and growing backoff for provider errors, the configured
// stall bound, and a single spawn attempt.

// spawnWhileOwned is spawnWithRetry for as long as the session is this run's. A
// harness can take a minute or more to start, and an operator's stop or a takeover
// by another worker must not wait for that: it ends the start, and the error is
// heartbeat.ErrLostOwnership.
//
// A session lost at the very end of its start can still get its harness. The run
// then ends like any other that loses its session.
func (r *Runner) spawnWhileOwned(ctx context.Context, provider agent.Provider, spec agent.Spec, qw *QueuedWork, pulser *heartbeat.Pulser) (agent.Handle, error) {
	if pulser == nil {
		return r.spawnWithRetry(ctx, provider, spec, qw)
	}
	lost := pulser.LostOwnership()
	// The harness may live as long as this context, so a start that succeeds must
	// not end it.
	startCtx, end := context.WithCancel(ctx)
	started, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-lost:
			end()
		case <-started:
		}
	}()
	handle, err := r.spawnWithRetry(startCtx, provider, spec, qw)
	close(started)
	<-watched
	if err == nil {
		return handle, nil
	}
	defer end()
	if startCtx.Err() != nil && ctx.Err() == nil {
		r.logger.Info("the session was stopped or taken over while its harness started", "sessionId", qw.SessionID, "err", err)
		return nil, heartbeat.ErrLostOwnership
	}
	return nil, err
}

// spawnWithRetry spawns the provider, retrying a failed spawn up to the
// stage retry policy's retries with its backoff between attempts. With no
// policy it is exactly one Spawn call. A cancelled context ends the retries
// with the last spawn error, and a typed delivery refusal
// (deliveryUnsupported) is never retried: the harness cannot deliver what
// the session needs, so another attempt would refuse the same way. A
// failed Spawn returns no handle, so the last attempt's answer is returned
// as it came.
func (r *Runner) spawnWithRetry(ctx context.Context, provider agent.Provider, spec agent.Spec, qw *QueuedWork) (agent.Handle, error) {
	var harnessPID atomic.Int64
	spec = withHarnessPIDCapture(spec, &harnessPID)
	var resumeErr error
	if qw.NativeResume != nil {
		handle, err := r.resumeNatively(ctx, provider, spec, *qw)
		if err == nil {
			r.reportConversation(ctx, provider, spec, *qw, handle, int(harnessPID.Load()), nil)
			return handle, nil
		}
		if ctx.Err() != nil {
			return nil, err // The start was ended. That says nothing about the resume.
		}
		resumeErr = err
		conversation.DowngradeStatusOutcome(qw.SessionID, conversation.Reason{
			Code:    conversation.ReasonHarnessResumeUnconfirmed,
			Message: "the harness did not start the resume; the session runs a fresh conversation",
		})
		if qw.NativeResume.Strict || (qw.Resume != nil && qw.Resume.RequiredCredential != nil && errors.Is(err, ErrNativeResumeRefused)) {
			return nil, err
		}
		// auto: a native resume that cannot start downgrades to a fresh
		// conversation; the caller's briefing in the prompt carries the work.
		r.logger.Warn("native resume did not start; starting a fresh conversation instead (lossy)",
			"sessionId", qw.SessionID, "predecessorSessionId", qw.NativeResume.PredecessorSessionID, "err", err)
		// The fresh conversation starts from its own message, decided before
		// launch (launchPromptsFor). A prepared plan covers that text too, so
		// the plan's own check puts it in place; changing the prompt here
		// would be refused.
		if spec.ResumeFallbackPrompt != "" {
			// Only a fallback that actually repeats the message can answer it.
			qw.ResumeHasPrompt = qw.ResumeHasPrompt && prompt.EndsWithMessage(spec.ResumeFallbackPrompt, qw.NativeResume.Prompt)
			if spec.Interactive != nil {
				r.deliverBriefing(qw.SessionID, spec.Cwd, qw.NativeResume.Briefing, provider)
			}
			if spec.PreparedHarness != nil {
				spec.ResumeFallback = true
			} else {
				spec = agent.WithUserPrompt(spec, spec.ResumeFallbackPrompt)
			}
		}
	}
	// Check each fresh launch, including automatic fallback and retries.
	spawn := func() (agent.Handle, error) {
		if qw.Resume != nil && qw.Resume.RequiredCredential != nil {
			if err := r.checkCredential(provider, spec, *qw.Resume.RequiredCredential); err != nil {
				return nil, err
			}
		}
		return provider.Spawn(ctx, spec)
	}
	handle, err := spawn()
	for attempt := 1; spawnRetryAllowed(*qw, attempt, err); attempt++ {
		r.logger.Warn("provider spawn failed; retrying under the stage retry policy",
			"sessionId", qw.SessionID,
			"attempt", attempt,
			"retries", qw.Retry.Retries,
			"backoffSeconds", qw.Retry.BackoffSeconds,
			"err", err,
		)
		if r.waitRetryBackoffFor(ctx, qw.Retry, attempt) != nil {
			break
		}
		handle, err = spawn()
	}
	if err == nil {
		r.reportConversation(ctx, provider, spec, *qw, handle, int(harnessPID.Load()), resumeErr)
	}
	return handle, err
}

// spawnRetryAllowed reports whether a spawn that answered err may be tried
// again as retry number attempt: it failed, the stage retry policy has
// retries left, and the failure is not a typed delivery refusal.
func spawnRetryAllowed(qw QueuedWork, attempt int, err error) bool {
	return err != nil && !errors.Is(err, ErrNativeResumeRefused) && qw.Retry != nil && attempt <= qw.Retry.Retries && !deliveryUnsupported(err)
}

// deliveryUnsupported reports whether err carries a typed delivery refusal
// with code delivery_unsupported, from prompt or tool/lifecycle adaptation.
func deliveryUnsupported(err error) bool {
	_, _, ok := deliveryDenial(err)
	return ok
}

// deliveryDenial returns the code and channel of the typed delivery
// refusal with code delivery_unsupported that err carries, from prompt or
// tool/lifecycle adaptation, or false when it carries none.
func deliveryDenial(err error) (code, channel string, ok bool) {
	var prompt *agent.PromptAdaptationError
	if errors.As(err, &prompt) && prompt.Code == agent.PromptDenialDeliveryUnsupported {
		return string(prompt.Code), string(prompt.Channel), true
	}
	var tool *agent.ToolAdaptationError
	if errors.As(err, &tool) && tool.Code == agent.ToolDenialDeliveryUnsupported {
		return string(tool.Code), string(tool.Channel), true
	}
	return "", "", false
}
