package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// stagedCodexRollout retains and stages thread's rollout the way the host
// does for a successor, and returns the staged root.
func stagedCodexRollout(t *testing.T, thread, body string) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "donmai-codex-home-pred")
	rollout := filepath.Join(home, codexSessionStateSubdir, "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store := conversation.NewStore(filepath.Join(t.TempDir(), "conversations"))
	capture := conversation.Capture{Harness: conversation.HarnessCodex, ConversationID: thread, StateKind: conversation.StateKindCodexHome, StatePath: home}
	if _, err := store.Capture("pred", capture, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "", time.Now(), conversation.DefaultRetention); err != nil {
		t.Fatal(err)
	}
	staged, err := store.Stage("pred", "succ")
	if err != nil {
		t.Fatal(err)
	}
	return staged
}

// TestNativeResumeFixtureLaunchStagesRolloutAndResumesThread pins the
// headless native resume: the predecessor's rollout lands under the new
// private home's sessions/, and thread/resume names the thread.
func TestNativeResumeFixtureLaunchStagesRolloutAndResumesThread(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	params, err := NativeResumeFixtureLaunch(home, &agent.NativeResume{
		Harness: conversation.HarnessCodex, ConversationID: "thread-1", StagedPath: stagedCodexRollout(t, "thread-1", "turns\n"),
	})
	if err != nil {
		t.Fatalf("NativeResumeFixtureLaunch: %v", err)
	}
	if params["threadId"] != "thread-1" {
		t.Errorf("thread/resume params = %v, want threadId thread-1", params)
	}
	got, err := os.ReadFile(filepath.Join(home, codexSessionStateSubdir, "2026", "12", "17", "rollout-2026-12-17T00-00-00-thread-1.jsonl"))
	if err != nil || string(got) != "turns\n" {
		t.Fatalf("staged rollout = %q, %v; want the predecessor's", got, err)
	}
}

// TestStageNativeResumeRefusals pins the adapter's own checks.
func TestStageNativeResumeRefusals(t *testing.T) {
	t.Parallel()
	staged := stagedCodexRollout(t, "thread-1", "x\n")
	tests := []struct {
		name   string
		home   string
		resume agent.NativeResume
	}{
		{"other harness", t.TempDir(), agent.NativeResume{Harness: conversation.HarnessClaude, ConversationID: "thread-1", StagedPath: staged}},
		{"other thread", t.TempDir(), agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "thread-2", StagedPath: staged}},
		{"no private home", "", agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "thread-1", StagedPath: staged}},
		{"nothing staged", t.TempDir(), agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "thread-1", StagedPath: t.TempDir()}},
	}
	for _, tc := range tests {
		resume := tc.resume
		if err := stageNativeResume(tc.home, &resume, "thread-1"); err == nil {
			t.Errorf("%s: stageNativeResume accepted it", tc.name)
		}
	}
}

// TestConversationStateLocatesPrivateHome pins the locator: a headless
// session's conversation lives in the private home with its two declared
// credential files; an interactive one is not located here.
func TestConversationStateLocatesPrivateHome(t *testing.T) {
	t.Parallel()
	p := &Provider{config: &codexConfigBoundary{home: "/tmp/donmai-codex-home-x"}}
	got, ok := p.ConversationState(agent.Spec{}, "thread-1")
	if !ok || got.Kind != conversation.StateKindCodexHome || got.Path != "/tmp/donmai-codex-home-x" || len(got.CredentialFiles) != 2 {
		t.Fatalf("ConversationState = %+v %v, want the private home with auth.json and the gateway bearer", got, ok)
	}
	capture := conversation.Capture{Harness: "codex", ConversationID: "thread-1", StateKind: got.Kind, StatePath: got.Path, CredentialFiles: got.CredentialFiles}
	if err := capture.Validate(); err != nil {
		t.Errorf("the declared credential files do not validate as deletable: %v", err)
	}
	if _, ok := p.ConversationState(agent.Spec{Interactive: &agent.InteractiveSpec{}}, "thread-1"); ok {
		t.Error("an interactive session was located in the headless home")
	}
	if _, ok := (&Provider{}).ConversationState(agent.Spec{}, "thread-1"); ok {
		t.Error("a provider with no private home located a conversation")
	}
}

// TestResumeStagesNativeRolloutBeforeThreadResume drives the production
// Resume entry point: a native resume block brings the predecessor's
// rollout into the provider's private home before thread/resume, and a
// block naming another thread fails the launch.
func TestResumeStagesNativeRolloutBeforeThreadResume(t *testing.T) {
	p, _ := codexEnvProbe(t)
	if p.privateHome() == "" {
		t.Fatal("probe provider has no private home")
	}
	staged := stagedCodexRollout(t, "thread-native", "turns\n")
	if _, err := p.Resume(t.Context(), "thread-native", agent.Spec{
		Prompt: "continue", Cwd: t.TempDir(),
		NativeResume: &agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "other-thread", StagedPath: staged},
	}); !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("mismatched block: err = %v, want a spawn failure", err)
	}
	h, err := p.Resume(t.Context(), "thread-native", agent.Spec{
		Prompt: "continue", Cwd: t.TempDir(),
		NativeResume: &agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "thread-native", StagedPath: staged},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	got, err := os.ReadFile(filepath.Join(p.privateHome(), codexSessionStateSubdir, "2026", "12", "17", "rollout-2026-12-17T00-00-00-thread-native.jsonl"))
	if err != nil || string(got) != "turns\n" {
		t.Fatalf("rollout in the private home = %q, %v; want the predecessor's", got, err)
	}
}

func writeInteractiveRollout(t *testing.T, home, id, cwd string) {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"type":"session_meta","payload":{"id":"` + id + `","timestamp":"2026-12-17T10:00:05Z","cwd":"` + cwd + `","source":"cli"}}` + "\n"
	if err := os.WriteFile(path, []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestInteractiveResolveConversation pins the interactive capture: the
// app-server's thread when it reported one, otherwise the session's own
// rollout; a private per-session home declares its login and gateway
// bearer as credentials, the operator's own home declares none.
func TestInteractiveResolveConversation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	private := filepath.Join(root, codexHomePrefix+"abc")
	shared := filepath.Join(root, "operator-codex")
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	for _, home := range []string{private, shared} {
		writeInteractiveRollout(t, home, "thread-tui", "/w/a")
		writeInteractiveRollout(t, home, "thread-named", "/w/elsewhere")
	}
	tests := []struct {
		name      string
		home      string
		resolve   func() string
		wantID    string
		wantCreds int
	}{
		{name: "private home, thread from the rollout", home: private, wantID: "thread-tui", wantCreds: 2},
		{name: "operator home declares no credential", home: shared, wantID: "thread-tui"},
		{name: "the app-server's thread wins", home: private, resolve: func() string { return "thread-named" }, wantID: "thread-named", wantCreds: 2},
		{name: "a reported thread with no rollout is not captured", home: private, resolve: func() string { return "thread-missing" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &interactiveConversationHandle{cwd: "/w/a", home: tc.home, resolveThread: tc.resolve, startedAt: start}
			id, state, ok := h.ResolveConversation()
			if id != tc.wantID || ok != (tc.wantID != "") {
				t.Fatalf("ResolveConversation = %q, %v; want %q", id, ok, tc.wantID)
			}
			if !ok {
				return
			}
			if state.Kind != conversation.StateKindCodexHome || state.Path != tc.home || len(state.CredentialFiles) != tc.wantCreds {
				t.Errorf("state = %+v, want codex home %s with %d credential files", state, tc.home, tc.wantCreds)
			}
		})
	}
}

// TestNativeResumeInteractiveFixtureLaunch pins the interactive successor's
// launch: the rollout is staged into its own home and the TUI runs
// `codex resume <thread-id>`; a mismatched or missing thread refuses.
func TestNativeResumeInteractiveFixtureLaunch(t *testing.T) {
	t.Parallel()
	staged := t.TempDir()
	writeInteractiveRollout(t, staged, "thread-1", "/w/a")
	home := t.TempDir()
	spec := agent.Spec{
		Cwd:          t.TempDir(),
		Interactive:  &agent.InteractiveSpec{},
		NativeResume: &agent.NativeResume{Harness: "codex", ConversationID: "thread-1", StagedPath: staged},
	}
	argv, err := NativeResumeInteractiveFixtureLaunch(home, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 2 || argv[0] != "resume" || argv[len(argv)-1] != "thread-1" {
		t.Fatalf("argv = %q, want `resume ... thread-1`", argv)
	}
	if findThreadRollout(home, "thread-1") == "" {
		t.Error("the rollout was not staged into the successor's home")
	}
	if _, err := interactiveNativeResumeSpec(spec, "thread-2"); err == nil {
		t.Error("a resume call naming another thread was accepted")
	}
	missing := spec
	missing.NativeResume = &agent.NativeResume{Harness: "codex", ConversationID: "thread-1", StagedPath: t.TempDir()}
	if _, err := NativeResumeInteractiveFixtureLaunch(t.TempDir(), missing); err == nil {
		t.Error("an empty staged copy launched")
	}
}

// TestResumeInteractiveStagesIntoTheSessionHome pins the interactive
// successor's real launch path: Provider.Resume on an interactive spec
// stages the retained rollout into the session's own private CODEX_HOME
// and launches `codex resume <thread-id>` there, before any PTY starts.
func TestResumeInteractiveStagesIntoTheSessionHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	clearInteractiveCodexAuthEnv(t)
	t.Setenv(codexHooksEnv, codexHooksInherit)
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "absent-codex-home"))
	const thread = "019a7d3c-5b2e-7f10-8c4d-2e9b6a1f0c37"
	staged := t.TempDir()
	writeInteractiveRollout(t, staged, thread, "/w/pred")
	bin := writeFakeCodexScript(t, `exit 0`)
	emptyInventory := func(_ context.Context, _ string, _ string, _ []string, _ []string, queryArgs []string) ([]byte, error) {
		for _, arg := range queryArgs {
			if arg == "list" {
				return []byte(`[]`), nil
			}
		}
		return nil, errors.New("unexpected inventory query")
	}
	var (
		sawRollout bool
		argv       []string
		sawHome    string
	)
	p, err := New(Options{
		CodexBin:                      bin,
		skipProcess:                   true,
		configTempDir:                 t.TempDir(),
		interactiveMCPInventoryRunner: emptyInventory,
		interactiveBeforePTYSpawn: func(_ context.Context, _ string, _ agent.Spec, launch interactiveLaunch, home string) error {
			sawHome, argv = home, launch.argv
			sawRollout = findThreadRollout(home, thread) != ""
			return errors.New("stop before PTY")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := gatewayCellSpec("https://gateway.example/codex/v1", "cell-key", "")
	spec.Prompt = ""
	spec.Cwd = t.TempDir()
	spec.Interactive = &agent.InteractiveSpec{Cols: 80, Rows: 24}
	spec.NativeResume = &agent.NativeResume{Harness: "codex", ConversationID: thread, StagedPath: staged}
	if _, err := p.Resume(context.Background(), thread, spec); !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("Resume error = %v, want the hook's ErrSpawnFailed", err)
	}
	if !sawRollout {
		t.Errorf("the rollout was not staged into the session home %s", sawHome)
	}
	if len(argv) < 2 || argv[0] != "resume" || argv[len(argv)-1] != thread {
		t.Errorf("argv = %q, want `resume ... %s`", argv, thread)
	}
}

func TestDecoratedConversationLocator(t *testing.T) {
	home := t.TempDir()
	p := &Provider{config: &codexConfigBoundary{home: home}}
	wrapped := agent.DecorateProvider(p, func(agent.Spec) []agent.ExtensionDelivery { return nil })
	locator, ok := wrapped.(agent.ConversationLocator)
	if !ok {
		t.Fatal("decorator hid the Codex conversation locator")
	}
	state, ok := locator.ConversationState(agent.Spec{}, "thread")
	if !ok || state.Kind != conversation.StateKindCodexHome || state.Path != home {
		t.Error("wrapped provider did not locate its private home")
	}
}
