package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// idleHandle is a handle whose one turn has ended: every Inject reports no
// running turn, as a protocol harness's handle does.
type idleHandle struct {
	mu      sync.Mutex
	injects int
	stops   int
	events  chan agent.Event
}

func newIdleHandle() *idleHandle {
	ch := make(chan agent.Event)
	close(ch)
	return &idleHandle{events: ch}
}

func (h *idleHandle) SessionID() string          { return "program-session-1" }
func (h *idleHandle) Events() <-chan agent.Event { return h.events }
func (h *idleHandle) Inject(context.Context, string) error {
	h.mu.Lock()
	h.injects++
	h.mu.Unlock()
	return fmt.Errorf("fake: %w: %w", agent.ErrNoTurnRunning, agent.ErrUnsupported)
}

func (h *idleHandle) Stop(context.Context) error {
	h.mu.Lock()
	h.stops++
	h.mu.Unlock()
	return nil
}

// wakeProvider records each Resume; a resumed session answers its prompt
// and ends. refuse makes Resume unsupported.
type wakeProvider struct {
	mu      sync.Mutex
	refuse  bool
	resumed []string
	ids     []string
}

func (*wakeProvider) Name() agent.ProviderName { return "fake-protocol" }
func (*wakeProvider) Capabilities() agent.Capabilities {
	return agent.Capabilities{SupportsMessageInjection: true, SupportsSessionResume: true}
}

func (*wakeProvider) Spawn(context.Context, agent.Spec) (agent.Handle, error) {
	return nil, errors.New("not used")
}
func (*wakeProvider) Shutdown(context.Context) error { return nil }

func (p *wakeProvider) Resume(_ context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids = append(p.ids, id)
	if p.refuse {
		return nil, fmt.Errorf("fake: %w", agent.ErrUnsupported)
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

func drainWithWaker(t *testing.T, r *Runner, qw QueuedWork, p *wakeProvider, handle *agent.Handle, msgs ...string) streamObservation {
	t.Helper()
	ch := make(chan heartbeat.InjectPayload, len(msgs))
	for i, m := range msgs {
		ch <- heartbeat.InjectPayload{DeliveryID: fmt.Sprintf("d%d", i), Text: m}
	}
	res := &Result{SessionID: qw.SessionID}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.drainMemoryInjects(ctx, *handle, t.TempDir(), qw, res, NewBudgetEnforcer(nil, time.Now()),
		&recordingSink{}, nil, ch, nil, r.newIdleWaker(p, handle, agent.Spec{Prompt: "first"}, qw))
}

// TestIdleWake_ChatMessageWakesAnIdleSession: a message for a session whose
// handle has no running turn is delivered by resuming the same program
// session with the message as the resumed turn's prompt, and the caller's
// handle becomes the resumed one.
func TestIdleWake_ChatMessageWakesAnIdleSession(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	p := &wakeProvider{}
	idle := newIdleHandle()
	var handle agent.Handle = idle
	obs := drainWithWaker(t, r, QueuedWork{QueuedWork: queuedWorkBase("WAKE")}, p, &handle, "hello from chat")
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
	drainWithWaker(t, r, qw, p, &handle, "hello from chat")
	if ids, _ := p.calls(); len(ids) != 0 || idle.injects != 0 {
		t.Fatalf("resumes=%v injects=%d with wake_inject off", ids, idle.injects)
	}
	wantRefusalNotice(t, sink, "wake_inject")
}

// TestIdleWake_UndeliveredIsReported: a message an idle session cannot take
// and cannot be woken for is reported (errNotWoken), never treated as
// delivered, and the drain goes on to the next message.
func TestIdleWake_UndeliveredIsReported(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	qw := QueuedWork{QueuedWork: queuedWorkBase("NOWAKE")}
	if _, err := r.injectOrWake(context.Background(), qw, newIdleHandle(), "m", nil); !errors.Is(err, errNotWoken) {
		t.Fatalf("no wake rail: %v, want errNotWoken", err)
	}
	p := &wakeProvider{refuse: true}
	var handle agent.Handle = newIdleHandle()
	obs := drainWithWaker(t, r, qw, p, &handle, "one", "two")
	if obs.terminalEvent != nil {
		t.Fatalf("an undelivered message produced a turn: %+v", obs)
	}
	if ids, _ := p.calls(); len(ids) != 2 {
		t.Fatalf("resume attempts = %d, want one per message", len(ids))
	}
}
