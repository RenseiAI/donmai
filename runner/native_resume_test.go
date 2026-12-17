package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// resumeFakeProvider is a stub that names itself a codex harness, can
// resume, locates its conversation, and records Spawn and Resume calls.
type resumeFakeProvider struct {
	agent.Provider
	cannotResume bool
	resumeErr    error

	spawns  atomic.Int64
	mu      sync.Mutex
	resumed string
	spec    agent.Spec
}

func (p *resumeFakeProvider) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{Name: agent.HarnessCodex}
}

func (p *resumeFakeProvider) Capabilities() agent.Capabilities {
	caps := p.Provider.Capabilities()
	caps.SupportsSessionResume = !p.cannotResume
	return caps
}

func (p *resumeFakeProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	p.spawns.Add(1)
	return p.Provider.Spawn(ctx, spec)
}

func (p *resumeFakeProvider) Resume(ctx context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	p.mu.Lock()
	p.resumed, p.spec = id, spec
	p.mu.Unlock()
	if p.resumeErr != nil {
		return nil, p.resumeErr
	}
	h, err := p.Provider.Spawn(ctx, spec)
	if err != nil {
		return nil, err
	}
	return resumedHandle{Handle: h, id: id}, nil
}

// resumedHandle answers the resumed conversation's id, as a real resumed
// harness handle does.
type resumedHandle struct {
	agent.Handle
	id string
}

func (h resumedHandle) SessionID() string { return h.id }

func (p *resumeFakeProvider) ConversationState(_ agent.Spec, _ string) (agent.ConversationState, bool) {
	return agent.ConversationState{Kind: conversation.StateKindCodexHome, Path: "/tmp/donmai-codex-home-fake", CredentialFiles: []string{"/tmp/donmai-codex-home-fake/auth.json"}}, true
}

// TestSpawnWithRetryNativeResume pins the runner half of a native resume:
// it resumes the named conversation when it can; it refuses before any
// harness starts on an unsupported provider, another harness, or another
// account or key; a strict (native) resume fails on refusal, an auto one
// starts a fresh conversation instead.
func TestSpawnWithRetryNativeResume(t *testing.T) {
	t.Parallel()
	// The spec's key decides the successor's credential identity.
	keyed := map[string]string{"CODEX_API_KEY": "key-a"}
	keyA := conversation.CredentialFor(conversation.HarnessCodex, keyed, func(string) string { return "" }, "/nonexistent")
	tests := []struct {
		name         string
		strict       bool
		harness      string
		fingerprint  string
		cannotResume bool
		resumeErr    error
		wantErr      bool
		wantResumed  bool
		wantSpawns   int64
	}{
		{name: "resumes natively", harness: "codex", fingerprint: keyA.Fingerprint, wantResumed: true},
		{name: "strict refuses unsupported provider", strict: true, harness: "codex", cannotResume: true, wantErr: true},
		{name: "strict refuses another harness", strict: true, harness: "claude-code", wantErr: true},
		{name: "strict refuses another key", strict: true, harness: "codex", fingerprint: "other", wantErr: true},
		{name: "strict fails when the harness cannot load it", strict: true, harness: "codex", resumeErr: errors.New("thread not found"), wantErr: true, wantResumed: true},
		{name: "auto starts fresh on another key", harness: "codex", fingerprint: "other", wantSpawns: 1},
		{name: "auto starts fresh when the harness cannot load it", harness: "codex", resumeErr: errors.New("thread not found"), wantResumed: true, wantSpawns: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			provider := &resumeFakeProvider{Provider: inner, cannotResume: tc.cannotResume, resumeErr: tc.resumeErr}
			var captured []conversation.Capture
			var mu sync.Mutex
			r := &Runner{
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				conversationReporter: func(_ context.Context, _ string, c conversation.Capture) {
					mu.Lock()
					captured = append(captured, c)
					mu.Unlock()
				},
			}
			qw := QueuedWork{NativeResume: &agent.NativeResume{
				PredecessorSessionID: "pred", Harness: tc.harness, ConversationID: "thread-1", StagedPath: "/staged",
				Strict: tc.strict, ExpectedCredentialKind: keyA.Kind, ExpectedCredentialFingerprint: tc.fingerprint,
			}}
			qw.SessionID = "succ"
			handle, err := r.spawnWithRetry(context.Background(), provider, agent.Spec{Env: keyed}, qw)
			if handle != nil {
				defer func() { _ = handle.Stop(context.Background()) }()
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			provider.mu.Lock()
			resumed, spec := provider.resumed, provider.spec
			provider.mu.Unlock()
			if (resumed == "thread-1") != tc.wantResumed {
				t.Fatalf("resumed %q; want resumed %v", resumed, tc.wantResumed)
			}
			if tc.wantResumed && (spec.NativeResume == nil || spec.NativeResume.StagedPath != "/staged") {
				t.Errorf("resume spec carries %+v, want the staged native resume block", spec.NativeResume)
			}
			if got := provider.spawns.Load(); got != tc.wantSpawns {
				t.Errorf("fresh spawns = %d, want %d", got, tc.wantSpawns)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.wantErr {
				if len(captured) != 0 {
					t.Errorf("a failed launch reported a conversation: %+v", captured)
				}
				return
			}
			if len(captured) != 1 {
				t.Fatalf("captures = %+v, want one", captured)
			}
			c := captured[0]
			if c.Harness != conversation.HarnessCodex || c.Credential != keyA || c.StatePath == "" {
				t.Errorf("capture = %+v, want the codex conversation with the session's key identity", c)
			}
			if tc.wantSpawns == 0 && (c.ConversationID != "thread-1" || c.ResumedFrom != "pred") {
				t.Errorf("native capture = %+v, want thread-1 resumed from pred", c)
			}
			if tc.wantSpawns == 1 && (c.ConversationID == "thread-1" || c.ResumedFrom != "") {
				t.Errorf("fallback capture = %+v, want a fresh conversation not marked resumed", c)
			}
			// An auto resume that fell back says why, on the successor's
			// own capture; a confirmed resume carries no reason.
			wantUnconfirmed := tc.wantSpawns == 1
			gotUnconfirmed := len(c.ResumeReasons) == 1 && c.ResumeReasons[0].Code == conversation.ReasonHarnessResumeUnconfirmed
			if gotUnconfirmed != wantUnconfirmed || (!wantUnconfirmed && len(c.ResumeReasons) != 0) {
				t.Errorf("resume reasons = %+v, want harness_resume_unconfirmed %v", c.ResumeReasons, wantUnconfirmed)
			}
		})
	}
}

// TestSpawnWithRetryReportsFreshConversation pins capture on an ordinary
// launch: no native resume block, and the handle's own conversation id.
func TestSpawnWithRetryReportsFreshConversation(t *testing.T) {
	t.Parallel()
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	provider := &resumeFakeProvider{Provider: inner}
	var captured []conversation.Capture
	r := &Runner{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		conversationReporter: func(_ context.Context, _ string, c conversation.Capture) {
			captured = append(captured, c)
		},
	}
	qw := QueuedWork{}
	qw.SessionID = "fresh"
	qw.Branch = "feature/y"
	handle, err := r.spawnWithRetry(context.Background(), provider, agent.Spec{}, qw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Stop(context.Background()) }()
	if handle.SessionID() == "" {
		t.Skip("stub handle carries no conversation id; nothing to report")
	}
	if len(captured) != 1 || captured[0].ConversationID != handle.SessionID() || captured[0].Branch != "feature/y" || captured[0].ResumedFrom != "" {
		t.Fatalf("captures = %+v, want one fresh capture of %q on feature/y", captured, handle.SessionID())
	}
}

// TestResumeOutcome pins when a native successor counts as resumed: only
// when the harness reports the requested conversation.
func TestResumeOutcome(t *testing.T) {
	t.Parallel()
	nr := agent.NativeResume{PredecessorSessionID: "pred", ConversationID: "thread-1"}
	tests := []struct {
		name           string
		reported       string
		resumeErr      error
		wantFrom       string
		wantUnconfirmd bool
	}{
		{name: "confirmed", reported: "thread-1", wantFrom: "pred"},
		{name: "another conversation", reported: "thread-2", wantUnconfirmd: true},
		{name: "did not start", reported: "fresh", resumeErr: errors.New("thread not found"), wantUnconfirmd: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			from, reasons := resumeOutcome(nr, tc.reported, tc.resumeErr)
			if from != tc.wantFrom {
				t.Errorf("resumedFrom = %q, want %q", from, tc.wantFrom)
			}
			got := len(reasons) == 1 && reasons[0].Code == conversation.ReasonHarnessResumeUnconfirmed
			if got != tc.wantUnconfirmd || (!tc.wantUnconfirmd && len(reasons) != 0) {
				t.Errorf("reasons = %+v, want unconfirmed %v", reasons, tc.wantUnconfirmd)
			}
		})
	}
}

// lateHandle learns its conversation only after start, as an interactive
// codex TUI does on its first turn.
type lateHandle struct {
	agent.Handle
	mu sync.Mutex
	id string
}

func (h *lateHandle) learn(id string) { h.mu.Lock(); h.id = id; h.mu.Unlock() }

func (h *lateHandle) ResolveConversation() (string, agent.ConversationState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.id == "" {
		return "", agent.ConversationState{}, false
	}
	return h.id, agent.ConversationState{Kind: conversation.StateKindCodexHome, Path: "/tmp/donmai-codex-home-late"}, true
}

// TestReportConversationWaitsForALateConversation pins capture of a
// conversation the harness reveals after start: nothing is reported while
// it is unknown, and the run's end reports it exactly once.
func TestReportConversationWaitsForALateConversation(t *testing.T) {
	t.Parallel()
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var captured []conversation.Capture
	r := &Runner{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		conversationReporter: func(_ context.Context, _ string, c conversation.Capture) {
			mu.Lock()
			captured = append(captured, c)
			mu.Unlock()
		},
	}
	h := &lateHandle{}
	qw := QueuedWork{}
	qw.SessionID = "late"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.reportConversation(ctx, inner, agent.Spec{}, qw, h, 0, nil)
	mu.Lock()
	early := len(captured)
	mu.Unlock()
	if early != 0 {
		t.Fatalf("reported %d captures before the conversation was known", early)
	}
	h.learn("thread-late")
	r.finishConversationCapture("late")
	r.finishConversationCapture("late")
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 || captured[0].ConversationID != "thread-late" || captured[0].StatePath == "" {
		t.Fatalf("captures = %+v, want one capture of thread-late", captured)
	}
}

// TestNativeResumePromptIsTheFirstNewTurn pins the directive's prompt: a
// native resume hands it to the harness as the resumed conversation's first
// new user turn, in place of the session's ordinary prompt; without one the
// ordinary prompt stands.
func TestNativeResumePromptIsTheFirstNewTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, prompt, want string }{
		{name: "directive prompt", prompt: "continue from where you stopped", want: "continue from where you stopped"},
		{name: "no directive prompt", want: "the ordinary briefing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			provider := &resumeFakeProvider{Provider: inner}
			r := &Runner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			qw := QueuedWork{NativeResume: &agent.NativeResume{PredecessorSessionID: "pred", Harness: "codex", ConversationID: "thread-1", StagedPath: "/staged", Prompt: tc.prompt}}
			qw.SessionID = "succ"
			handle, err := r.spawnWithRetry(context.Background(), provider, agent.Spec{Prompt: "the ordinary briefing"}, qw)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = handle.Stop(context.Background()) }()
			provider.mu.Lock()
			defer provider.mu.Unlock()
			if provider.spec.Prompt != tc.want {
				t.Fatalf("resume prompt = %q, want %q", provider.spec.Prompt, tc.want)
			}
		})
	}
}

// TestAutoFallbackDowngradesTheStatusOutcome pins the status posts after an
// auto resume the harness did not start: the session reports lossy with
// harness_resume_unconfirmed from then on.
func TestAutoFallbackDowngradesTheStatusOutcome(t *testing.T) {
	t.Parallel()
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	provider := &resumeFakeProvider{Provider: inner, resumeErr: errors.New("thread not found")}
	r := &Runner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	qw := QueuedWork{NativeResume: &agent.NativeResume{PredecessorSessionID: "pred", Harness: "codex", ConversationID: "thread-1", StagedPath: "/staged"}}
	qw.SessionID = "succ-downgrade"
	conversation.SetStatusOutcome(qw.SessionID, &conversation.StatusOutcome{Mode: conversation.ModeNative, Reasons: []conversation.Reason{}, ConversationID: "thread-1"})
	t.Cleanup(func() { conversation.SetStatusOutcome(qw.SessionID, nil) })
	handle, err := r.spawnWithRetry(context.Background(), provider, agent.Spec{}, qw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Stop(context.Background()) }()
	got := conversation.StatusOutcomeFor(qw.SessionID)
	if got == nil || got.Mode != conversation.ModeLossy || got.ConversationID != "" || len(got.Reasons) != 1 ||
		got.Reasons[0].Code != conversation.ReasonHarnessResumeUnconfirmed {
		t.Fatalf("status outcome = %+v, want lossy with harness_resume_unconfirmed", got)
	}
}
