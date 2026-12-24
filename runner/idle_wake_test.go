package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// idleHandle is a handle whose one turn has ended. Inject answers err (by
// default ErrNoTurnRunning, as a protocol harness's handle does once its
// turn is over).
type idleHandle struct {
	mu      sync.Mutex
	sid     string
	err     error
	injects int
	events  chan agent.Event
}

func newIdleHandle() *idleHandle {
	ch := make(chan agent.Event)
	close(ch)
	return &idleHandle{
		sid:    "program-session-1",
		err:    fmt.Errorf("fake: %w: %w", agent.ErrNoTurnRunning, agent.ErrUnsupported),
		events: ch,
	}
}

func (h *idleHandle) SessionID() string          { return h.sid }
func (h *idleHandle) Events() <-chan agent.Event { return h.events }
func (h *idleHandle) Inject(context.Context, string) error {
	h.mu.Lock()
	h.injects++
	h.mu.Unlock()
	return h.err
}
func (h *idleHandle) Stop(context.Context) error { return nil }

func (h *idleHandle) injectCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.injects
}

// wakeProvider records each Resume; a resumed session answers its prompt
// and ends. resumeErr, when set, is what Resume returns instead.
type wakeProvider struct {
	mu        sync.Mutex
	resumeErr error
	noResume  bool
	resumed   []string
	ids       []string
}

func (*wakeProvider) Name() agent.ProviderName { return "fake-protocol" }
func (p *wakeProvider) Capabilities() agent.Capabilities {
	return agent.Capabilities{SupportsMessageInjection: true, SupportsSessionResume: !p.noResume}
}

func (*wakeProvider) Spawn(context.Context, agent.Spec) (agent.Handle, error) {
	return nil, errors.New("not used")
}
func (*wakeProvider) Shutdown(context.Context) error { return nil }

func (p *wakeProvider) Resume(_ context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids = append(p.ids, id)
	if p.resumeErr != nil {
		return nil, p.resumeErr
	}
	p.resumed = append(p.resumed, spec.Prompt)
	ch := make(chan agent.Event, 3)
	ch <- agent.InitEvent{SessionID: id}
	ch <- agent.AssistantTextEvent{Text: "woken: " + spec.Prompt}
	ch <- agent.ResultEvent{Success: true, Message: "woken"}
	close(ch)
	return &fakeHandle{events: ch}, nil
}

func (p *wakeProvider) calls() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.ids...), append([]string(nil), p.resumed...)
}

func drainWithWaker(t *testing.T, r *Runner, qw QueuedWork, p *wakeProvider, handle *agent.Handle, sink *recordingSink, msgs ...string) streamObservation {
	t.Helper()
	ch := make(chan heartbeat.InjectPayload, len(msgs))
	for i, m := range msgs {
		ch <- heartbeat.InjectPayload{DeliveryID: fmt.Sprintf("d%d", i), Text: m, Kind: injectKindUser}
	}
	res := &Result{SessionID: qw.SessionID}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.drainMemoryInjects(ctx, *handle, t.TempDir(), qw, res, NewBudgetEnforcer(nil, time.Now()),
		sink, nil, ch, nil, r.newIdleWaker(p, handle, agent.Spec{Prompt: "first"}, qw))
}

// deliveryNotices returns the message-delivery notices sent to sink.
func deliveryNotices(sink *recordingSink) []map[string]string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []map[string]string
	for _, ev := range sink.events {
		if n, ok := ev.(agent.NoticeEvent); ok && n.Code == agent.MessageDeliveryNoticeCode {
			raw, _ := n.Raw.(map[string]string)
			out = append(out, raw)
		}
	}
	return out
}

// TestIdleWake_ChatMessageWakesAnIdleSession: a message that an idle
// session's handle never sent is delivered by resuming the same program
// session with the message as the resumed turn's prompt, the caller's handle
// becomes the resumed one, and no notice is sent.
func TestIdleWake_ChatMessageWakesAnIdleSession(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	p := &wakeProvider{}
	idle := newIdleHandle()
	var handle agent.Handle = idle
	sink := &recordingSink{}
	obs := drainWithWaker(t, r, QueuedWork{QueuedWork: queuedWorkBase("WAKE")}, p, &handle, sink, "hello from chat")
	ids, prompts := p.calls()
	if len(prompts) != 1 || prompts[0] != "hello from chat" || ids[0] != "program-session-1" {
		t.Fatalf("resumes = %v %v, want the same session with the message", ids, prompts)
	}
	if obs.terminalEvent == nil || !obs.terminalSuccess {
		t.Fatalf("the woken turn was not consumed: %+v", obs)
	}
	if handle == agent.Handle(idle) {
		t.Fatal("the caller still holds the idle handle")
	}
	if n := deliveryNotices(sink); len(n) != 0 {
		t.Fatalf("a delivered message sent notices %v", n)
	}
	// The turn is recorded as one that a message started.
	started := 0
	for _, ev := range sink.events {
		if n, ok := ev.(agent.NoticeEvent); ok && n.Code == agent.UserTurnNoticeCode && n.Raw.(map[string]string)["messageTurn"] == "1" {
			started++
		}
	}
	if started != 1 {
		t.Fatalf("recorded message turns = %d, want 1", started)
	}
}

// TestIdleWake_MessageAHandleCannotTakeWakesTheSession: a harness that takes
// messages only in some states answers ErrUnsupported in the others. The sender
// already holds an acknowledgement, so the message must not be dropped.
func TestIdleWake_MessageAHandleCannotTakeWakesTheSession(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	p := &wakeProvider{}
	ended := newIdleHandle()
	ended.err = fmt.Errorf("fake: no turn running: %w", agent.ErrUnsupported)
	var handle agent.Handle = ended
	sink := &recordingSink{}
	drainWithWaker(t, r, QueuedWork{QueuedWork: queuedWorkBase("ENDED")}, p, &handle, sink, "hello from chat")
	if _, prompts := p.calls(); len(prompts) != 1 || prompts[0] != "hello from chat" {
		t.Fatalf("resumes = %v, want one with the message", prompts)
	}
	if n := deliveryNotices(sink); len(n) != 0 {
		t.Fatalf("a delivered message sent notices %v", n)
	}
}

// TestIdleWake_WakeInjectOffNeverWakes: with wake_inject off the message
// starts no turn: nothing is injected or resumed, and the refusal is
// reported as a notice.
func TestIdleWake_WakeInjectOffNeverWakes(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	sink := &recordingSink{}
	qw := qwWithPolicy(t, r, policyForTest(t, map[string]string{"wake_inject": "off"}), sink)
	p := &wakeProvider{}
	idle := newIdleHandle()
	var handle agent.Handle = idle
	drainWithWaker(t, r, qw, p, &handle, sink, "hello from chat")
	if ids, _ := p.calls(); len(ids) != 0 || idle.injectCount() != 0 {
		t.Fatalf("resumes=%v injects=%d with wake_inject off", ids, idle.injectCount())
	}
	wantRefusalNotice(t, sink, "wake_inject")
}

// TestIdleWake_UndeliveredIsReportedToTheSender: a message the sender holds
// an acknowledgement for, and that was not delivered or whose delivery is
// unknown, reaches the sender as a typed notice naming the outcome, not
// only a host log line. A message whose delivery is unknown is never
// delivered again: no wake and no second inject.
func TestIdleWake_UndeliveredIsReportedToTheSender(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		handle      func() *idleHandle
		provider    *wakeProvider
		wantOutcome agent.MessageDeliveryOutcome
		wantReason  string
		wantResumes int
		// wantDenial / wantChannel: a wake refused by a typed capability
		// denial names it; every other failure carries neither.
		wantDenial, wantChannel string
	}{
		{
			name:        "the program advertises no resume method",
			handle:      newIdleHandle,
			provider:    &wakeProvider{resumeErr: fmt.Errorf("fake: %w", agent.ErrUnsupported)},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeNotStarted, wantResumes: 1,
		},
		{
			name: "the session is not ready for a message",
			handle: func() *idleHandle {
				h := newIdleHandle()
				h.err = fmt.Errorf("fake: %w", clijsonl.ErrSessionNotReady)
				return h
			},
			provider:    &wakeProvider{},
			wantOutcome: agent.MessageNotDelivered, wantReason: sessionNotReady,
		},
		{
			name: "an earlier message is still being delivered",
			handle: func() *idleHandle {
				h := newIdleHandle()
				h.err = fmt.Errorf("fake: %w", clijsonl.ErrInjectInFlight)
				return h
			},
			provider:    &wakeProvider{},
			wantOutcome: agent.MessageNotDelivered, wantReason: injectInFlight,
		},
		{
			name:        "the harness resumes no session",
			handle:      newIdleHandle,
			provider:    &wakeProvider{noResume: true},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeNotStarted,
		},
		{
			name:        "resume fails",
			handle:      newIdleHandle,
			provider:    &wakeProvider{resumeErr: errors.New("fake: the program exited")},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeFailed, wantResumes: 1,
		},
		{
			name:   "resume refused: the program lacks a prompt channel",
			handle: newIdleHandle,
			provider: &wakeProvider{resumeErr: fmt.Errorf("fake: %w", &agent.PromptAdaptationError{
				Code: agent.PromptDenialDeliveryUnsupported, Channel: agent.PromptChannelUserPrompt,
			})},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeFailed, wantResumes: 1,
			wantDenial: "delivery_unsupported", wantChannel: "user_prompt",
		},
		{
			name:   "resume refused: the program lacks a tool channel",
			handle: newIdleHandle,
			provider: &wakeProvider{resumeErr: fmt.Errorf("fake: %w", &agent.ToolAdaptationError{
				Code: agent.ToolDenialDeliveryUnsupported, Channel: agent.ToolChannelMCPServer,
			})},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeFailed, wantResumes: 1,
			wantDenial: "delivery_unsupported", wantChannel: "mcp_server",
		},
		{
			name:   "resume refused by a typed denial that is not a missing capability",
			handle: newIdleHandle,
			provider: &wakeProvider{resumeErr: fmt.Errorf("fake: %w", &agent.PromptAdaptationError{
				Code: agent.PromptDenialDowngradeUnauthorized, Channel: agent.PromptChannelUserPrompt,
			})},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeResumeFailed, wantResumes: 1,
		},
		{
			name: "no session id was captured",
			handle: func() *idleHandle {
				h := newIdleHandle()
				h.sid = ""
				return h
			},
			provider:    &wakeProvider{},
			wantOutcome: agent.MessageNotDelivered, wantReason: wakeNoSessionID,
		},
		{
			name: "sent but not confirmed",
			handle: func() *idleHandle {
				h := newIdleHandle()
				h.err = fmt.Errorf("fake: %w", agent.ErrDeliveryUnknown)
				return h
			},
			provider:    &wakeProvider{},
			wantOutcome: agent.MessageDeliveryUnknown, wantReason: deliveryUnconfirmed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := minimalRunner(t)
			sink := &recordingSink{}
			h := tc.handle()
			var handle agent.Handle = h
			obs := drainWithWaker(t, r, QueuedWork{QueuedWork: queuedWorkBase("NOWAKE")}, tc.provider, &handle, sink, "one")
			if obs.terminalEvent != nil {
				t.Fatalf("an undelivered message produced a turn: %+v", obs)
			}
			notices := deliveryNotices(sink)
			if len(notices) != 1 {
				t.Fatalf("delivery notices = %v; want exactly one", notices)
			}
			if n := notices[0]; n["outcome"] != string(tc.wantOutcome) || n["reason"] != tc.wantReason || n["deliveryId"] != "d0" ||
				n["denial"] != tc.wantDenial || n["channel"] != tc.wantChannel {
				t.Fatalf("notice = %v; want outcome %s, reason %s, delivery d0, denial %q, channel %q",
					n, tc.wantOutcome, tc.wantReason, tc.wantDenial, tc.wantChannel)
			}
			if ids, _ := tc.provider.calls(); len(ids) != tc.wantResumes {
				t.Fatalf("resume attempts = %d, want %d", len(ids), tc.wantResumes)
			}
			if h.injectCount() != 1 {
				t.Fatalf("injects = %d; a message is tried once", h.injectCount())
			}
		})
	}
	t.Run("no wake path", func(t *testing.T) {
		t.Parallel()
		r := minimalRunner(t)
		_, err := r.injectOrWake(context.Background(), QueuedWork{QueuedWork: queuedWorkBase("NOPATH")}, newIdleHandle(), "m", nil)
		n, ok := undeliveredNotice(err, "d9")
		raw, _ := n.Raw.(map[string]string)
		if !errors.Is(err, errNotWoken) || !ok || raw["reason"] != wakeNoPath {
			t.Fatalf("injectOrWake without a waker = %v, notice %v", err, raw)
		}
	})
}

// TestIdleWake_DeliveredMessageSendsNoNotice pins every other harness's
// drain: a handle that takes the message gets no wake and no delivery
// notice.
func TestIdleWake_DeliveredMessageSendsNoNotice(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	ch := make(chan agent.Event)
	close(ch)
	taker := &recordInjectHandle{events: ch}
	var handle agent.Handle = taker
	sink := &recordingSink{}
	p := &wakeProvider{}
	drainWithWaker(t, r, QueuedWork{QueuedWork: queuedWorkBase("TAKES")}, p, &handle, sink, "one", "two")
	if taker.injectCount() != 2 {
		t.Fatalf("injects = %d, want 2", taker.injectCount())
	}
	if ids, _ := p.calls(); len(ids) != 0 {
		t.Fatalf("a delivered message woke the session: %v", ids)
	}
	if n := deliveryNotices(sink); len(n) != 0 {
		t.Fatalf("a delivered message sent notices %v", n)
	}
}
