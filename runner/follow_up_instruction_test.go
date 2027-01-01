package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/provider/harness/stub"
)

// followUpProvider is a preparedLaunchProvider whose first turn says firstTurn
// and ends. Its live handle takes no message, as Codex's does, so whatever comes
// next has to arrive in a resumed turn.
type followUpProvider struct {
	*preparedLaunchProvider
	firstTurn string
	asked     agent.Spec // What the runner asked Spawn to launch.
	// resumeErrs are what the next resumes fail with, once they got their turn.
	resumeErrs []error
	// firstCost and nextCost are what the first and every resumed turn report.
	firstCost, nextCost *agent.CostData
	// beforeEnd, when set, runs before the first turn ends.
	beforeEnd func()
	// endless, when set, runs once the first turn does. That turn never ends.
	endless func()
	// onStop, when set, runs while the endless first turn is stopped.
	onStop func()
	// onResume, when set, sees every resume. When it returns true the turn
	// starts and never ends.
	onResume      func() (endless bool)
	resumeFailure func(context.Context) error
	// firstEnd and nextEnds, when set, are how the first and the next resumed
	// turns end instead.
	firstEnd agent.Event
	nextEnds [][]agent.Event
}

func (p *followUpProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	if _, err := p.launch(ctx, spec, &p.spawned); err != nil {
		return nil, err
	}
	p.asked = spec
	if p.beforeEnd != nil {
		p.beforeEnd()
	}
	if p.endless != nil {
		p.endless()
		h := endlessTurn()
		h.onStop = p.onStop
		return h, nil
	}
	if p.firstEnd != nil {
		return turnEndingWith(p.firstEnd), nil
	}
	return p.endedTurnAt(p.firstCost), nil
}

func turnEndingWith(end ...agent.Event) *idleHandle {
	h := newIdleHandle()
	h.err = agent.ErrUnsupported
	h.events = make(chan agent.Event, 1+len(end))
	h.events <- agent.InitEvent{SessionID: h.sid}
	for _, event := range end {
		h.events <- event
	}
	close(h.events)
	return h
}

func endlessTurn() *idleHandle {
	h := newIdleHandle()
	h.events = make(chan agent.Event)
	return h
}

func (p *followUpProvider) endedTurn() *idleHandle { return p.endedTurnAt(nil) }

func (p *followUpProvider) endedTurnAt(cost *agent.CostData) *idleHandle {
	h := newIdleHandle()
	h.err = agent.ErrUnsupported
	h.events = make(chan agent.Event, 3)
	h.events <- agent.InitEvent{SessionID: h.sid}
	h.events <- agent.AssistantTextEvent{Text: p.firstTurn}
	h.events <- agent.ResultEvent{Success: true, Message: p.firstTurn, Cost: cost}
	close(h.events)
	return h
}

func (p *followUpProvider) Resume(ctx context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	if _, err := p.launch(ctx, spec, &p.resumed); err != nil {
		return nil, err
	}
	if p.resumeFailure != nil {
		return nil, p.resumeFailure(ctx)
	}
	if p.onResume != nil && p.onResume() {
		return endlessTurn(), nil
	}
	if len(p.resumeErrs) > 0 {
		err := p.resumeErrs[0]
		p.resumeErrs = p.resumeErrs[1:]
		return nil, err
	}
	if len(p.nextEnds) > 0 {
		end := p.nextEnds[0]
		p.nextEnds = p.nextEnds[1:]
		return turnEndingWith(end...), nil
	}
	if p.nextCost != nil {
		return p.endedTurnAt(p.nextCost), nil
	}
	return p.inner.Resume(ctx, id, agent.Spec{ProviderConfig: map[string]any{"stub.behavior": string(stub.BehaviorResumeSteer)}})
}

func newFollowUpProvider(t *testing.T, harness agent.HarnessProvider, firstTurn string) *followUpProvider {
	t.Helper()
	inner, err := stub.New(stub.WithCapabilities(harness.Capabilities()))
	if err != nil {
		t.Fatal(err)
	}
	return &followUpProvider{firstTurn: firstTurn, preparedLaunchProvider: &preparedLaunchProvider{
		name: harness.Name(), manifest: harness.Manifest(), caps: harness.Capabilities(), inner: inner,
	}}
}

// newFollowUpLaunch is a Codex session that owes a pull request.
func newFollowUpLaunch(t *testing.T, firstTurn string) (*preparedLaunch, *followUpProvider) {
	t.Helper()
	l := newPreparedLaunch(t, agent.HarnessCodex, false)
	p := newFollowUpProvider(t, &codex.Provider{}, firstTurn)
	l.provider = p.preparedLaunchProvider
	registry := NewRegistry()
	if err := registry.Register(p); err != nil {
		t.Fatal(err)
	}
	l.h.runner.registry, l.h.runner.skipSteering = registry, false
	return l, p
}

// followUpEndings are first turns after which the runner asks for more, on both
// of its ways to do so.
var followUpEndings = map[string]string{
	"unfinished":      "I have read the code.",
	"no pull request": "All done.\nWORK_RESULT:passed",
}

// TestAFollowUpDeliversItsOwnInstruction: the resumed turn gets what the runner
// asks for now, not the session's original task again.
func TestAFollowUpDeliversItsOwnInstruction(t *testing.T) {
	t.Parallel()
	for name, firstTurn := range followUpEndings {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, p := newFollowUpLaunch(t, firstTurn)
			res, err := l.run(t)
			if err != nil || len(p.resumed) == 0 || len(p.refused) != 0 {
				t.Fatalf("err = %v, resumed %d times, refused %v; want follow-up turns", err, len(p.resumed), p.refused)
			}
			for i, spec := range p.resumed {
				// The runner's own prompts start this way. Some quote the task below.
				if got := deliveredMessage(t, spec); !strings.HasPrefix(got, "You") || got == deliveredMessage(t, p.spawned[0]) {
					t.Fatalf("follow-up %d got %q, want the runner's instruction", i, got)
				}
			}
			if res.TurnContinuations != nil && res.TurnContinuations.NotDelivered != "" {
				t.Fatalf("a delivered instruction is reported as %+v", res.TurnContinuations)
			}
		})
	}
}

// TestARefusedFollowUpIsReported: an approved plan covers the session's prompt,
// so the harness refuses another one. The result says so.
func TestARefusedFollowUpIsReported(t *testing.T) {
	t.Parallel()
	for name, firstTurn := range followUpEndings {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, p := newFollowUpLaunch(t, firstTurn)
			l.approve(t)
			res, err := l.run(t)
			if err != nil || len(p.resumed) != 0 || len(p.refused) != 1 {
				t.Fatalf("err = %v, resumed %d times, refused %v; want one refusal", err, len(p.resumed), p.refused)
			}
			if res.TurnContinuations == nil || !strings.Contains(res.TurnContinuations.NotDelivered, "differs from host adaptation authority") {
				t.Fatalf("the refused instruction is reported as %+v", res.TurnContinuations)
			}
		})
	}
}

// TestAnApprovedTaskIsNotReplaced: every way a new instruction can reach a
// resumed turn is refused in a session with an approved plan, whatever the
// instruction says.
func TestAnApprovedTaskIsNotReplaced(t *testing.T) {
	t.Parallel()
	l, p := newFollowUpLaunch(t, "All done.\nWORK_RESULT:passed")
	l.approve(t)
	l.h.runner.skipSteering = true
	if _, err := l.run(t); err != nil || p.asked.PreparedHarness == nil {
		t.Fatalf("err = %v, approved plan = %v", err, p.asked.PreparedHarness != nil)
	}
	r, qw := l.h.runner, l.work
	for name, send := range map[string]func(agent.Handle) error{
		"pull request nudge": func(h agent.Handle) error {
			_, err := r.attemptSteering(t.Context(), p, h, p.asked, p.caps, qw, streamObservation{terminalSuccess: true}, &Result{})
			return err
		},
		"continuation": func(h agent.Handle) error {
			_, _, err := r.deliverFollowUp(t.Context(), p, h, p.asked, p.caps, qw, continuePrompt)
			return err
		},
		"retry": func(h agent.Handle) error {
			_, _, err := r.resumeWithDirective(t.Context(), p, h, p.asked, qw, retryPrompt, nil)
			return err
		},
		"message to an idle session": func(h agent.Handle) error {
			_, err := r.injectOrWake(t.Context(), qw, h, "hello from chat", r.newIdleWaker(p, &h, p.asked, qw))
			return err
		},
	} {
		var drift *agent.AuthorityDriftError
		if err := send(p.endedTurn()); !errors.As(err, &drift) || strings.Join(drift.Fields, " ") != "prompt promptPlan" {
			t.Errorf("%s: err = %v, want a refusal of the prompt", name, err)
		}
	}
	if len(p.resumed) != 0 {
		t.Fatalf("resumed %d times", len(p.resumed))
	}
}

// TestAFollowUpKeepsTheSessionsOwnConversation: a session that was started from
// an earlier one resumes its own conversation. Staging the earlier one again
// would overwrite the turns since.
func TestAFollowUpKeepsTheSessionsOwnConversation(t *testing.T) {
	t.Parallel()
	for _, harness := range []agent.HarnessProvider{&claude.Provider{}, &codex.Provider{}} {
		p := newFollowUpProvider(t, harness, "")
		spec := agent.WithUserPrompt(agent.Spec{
			Autonomous: true, NativeResume: &agent.NativeResume{ConversationID: "earlier", StagedPath: "/staged"},
			PromptPlan: &agent.PromptPlan{ContractVersion: agent.PromptContractVersion, BaseInstructions: agent.BaseInstructionPlan{Strategy: agent.BaseInstructionsPreserve}},
		}, testOrdinaryTask)
		next, resumed, err := minimalRunner(t).resumeWithDirective(t.Context(), p, p.endedTurn(), spec, QueuedWork{QueuedWork: queuedWorkBase("FOLLOW-UP")}, retryPrompt, nil)
		if err != nil || !resumed {
			t.Fatalf("%s: resumed = %v, %v", harness.Name(), resumed, err)
		}
		t.Cleanup(func() { _ = next.Stop(context.Background()) })
		if got := p.resumed[0]; got.NativeResume != nil || deliveredMessage(t, got) != retryPrompt || strings.Contains(got.Prompt, testOrdinaryTask) {
			t.Fatalf("%s: resumed with %q and conversation %+v", harness.Name(), got.Prompt, got.NativeResume)
		}
	}
}

// TestARefusalIsReportedWithoutSecrets: the reason goes to the control plane, so
// it is redacted and cut.
func TestARefusalIsReportedWithoutSecrets(t *testing.T) {
	t.Parallel()
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	var f turnFollowUps
	f.noteNotDelivered(errors.New("refused: token " + secret + strings.Repeat(" more", 500)))
	if got := f.notDelivered; len(got) > 500 || strings.Contains(got, secret) || !strings.HasPrefix(got, "refused: ") {
		t.Fatalf("reported (%d bytes) %q", len(got), got)
	}
}
