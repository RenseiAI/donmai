package claude

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// stagedClaudeTranscript writes a staged copy of conversation id the way
// the host stages one for a successor, and returns the staged root.
func stagedClaudeTranscript(t *testing.T, id, body string) string {
	t.Helper()
	predecessor := filepath.Join(t.TempDir(), "predecessor-config")
	project := filepath.Join(predecessor, "projects", "-old-worktree")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store := conversation.NewStore(filepath.Join(t.TempDir(), "conversations"))
	capture := conversation.Capture{Harness: conversation.HarnessClaude, ConversationID: id, StateKind: conversation.StateKindClaudeConfig, StatePath: predecessor}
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

// TestResume_NativeResumeStagesTranscriptThenResumes drives the production
// Resume entry point with a native resume block: the predecessor's
// transcript is copied under the successor cwd's project in the session's
// config dir, and the CLI is launched with --resume on that conversation.
func TestResume_NativeResumeStagesTranscriptThenResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI uses /bin/sh; skip on windows")
	}
	workdir := t.TempDir()
	config := t.TempDir()
	staged := stagedClaudeTranscript(t, "sess-live-1", "history\n")
	cli := writeFakeCLI(t, "fake-claude-native-resume.sh", ownedSessionFakeCLI)
	p, err := New(Options{Binary: cli, LookPath: func(string) (string, error) { return cli, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h, err := p.Resume(context.Background(), "sess-live-1", agent.Spec{
		Prompt: "continue", Cwd: workdir,
		Env: map[string]string{"CLAUDE_CONFIG_DIR": config},
		NativeResume: &agent.NativeResume{
			PredecessorSessionID: "pred", Harness: conversation.HarnessClaude, ConversationID: "sess-live-1", StagedPath: staged,
		},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()
	waitForHeadlessTerminal(t, h)

	argv := readSpawnArgv(t, workdir)
	if idx := slices.Index(argv, "--resume"); idx < 0 || idx+1 >= len(argv) || argv[idx+1] != "sess-live-1" {
		t.Fatalf("argv missing --resume sess-live-1: %v", argv)
	}
	got, err := os.ReadFile(filepath.Join(config, "projects", conversation.ClaudeProjectDirName(workdir), "sess-live-1.jsonl"))
	if err != nil || string(got) != "history\n" {
		t.Fatalf("staged transcript = %q, %v; want the predecessor's history", got, err)
	}
}

// TestNativeResumeRefusals pins the adapter's own checks: a block naming
// another harness or another conversation, or one without a staged path,
// fails before the CLI starts.
func TestNativeResumeRefusals(t *testing.T) {
	t.Parallel()
	staged := stagedClaudeTranscript(t, "conv-1", "x\n")
	tests := []struct {
		name   string
		resume agent.NativeResume
		id     string
	}{
		{"other harness", agent.NativeResume{Harness: conversation.HarnessCodex, ConversationID: "conv-1", StagedPath: staged}, "conv-1"},
		{"other conversation", agent.NativeResume{Harness: conversation.HarnessClaude, ConversationID: "conv-2", StagedPath: staged}, "conv-1"},
		{"relative staged path", agent.NativeResume{Harness: conversation.HarnessClaude, ConversationID: "conv-1", StagedPath: "staged"}, "conv-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resume := tc.resume
			spec := agent.Spec{Cwd: t.TempDir(), Env: map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}, NativeResume: &resume}
			if err := stageNativeResume(spec, tc.id); err == nil {
				t.Fatal("stageNativeResume accepted a mismatched block")
			}
		})
	}
}

// TestInteractiveIDArgs pins the interactive launch id: a fresh session
// pins a minted --session-id; a native successor resumes its predecessor's
// conversation with --resume.
func TestInteractiveIDArgs(t *testing.T) {
	t.Parallel()
	flag, id := interactiveIDArgs(agent.Spec{})
	if flag != "--session-id" || !ownedSessionShape.MatchString(id) {
		t.Errorf("fresh = %s %s, want --session-id <uuid>", flag, id)
	}
	flag, id = interactiveIDArgs(agent.Spec{NativeResume: &agent.NativeResume{ConversationID: "conv-9"}})
	if flag != "--resume" || id != "conv-9" {
		t.Errorf("native successor = %s %s, want --resume conv-9", flag, id)
	}
}

// TestNativeResumeFixtureLaunch pins the matrix fixture hook for both
// modes: staged transcript in place, conversation id in the launch args.
func TestNativeResumeFixtureLaunch(t *testing.T) {
	t.Parallel()
	for _, interactive := range []bool{false, true} {
		cwd, config := t.TempDir(), t.TempDir()
		spec := agent.Spec{
			Cwd: cwd, Env: map[string]string{"CLAUDE_CONFIG_DIR": config},
			NativeResume: &agent.NativeResume{Harness: conversation.HarnessClaude, ConversationID: "conv-1", StagedPath: stagedClaudeTranscript(t, "conv-1", "h\n")},
		}
		if interactive {
			spec.Interactive = &agent.InteractiveSpec{}
		}
		argv, err := NativeResumeFixtureLaunch(spec)
		if err != nil {
			t.Fatalf("interactive=%v: %v", interactive, err)
		}
		if idx := slices.Index(argv, "--resume"); idx < 0 || argv[idx+1] != "conv-1" || slices.Contains(argv, "--session-id") {
			t.Errorf("interactive=%v argv = %v, want --resume conv-1 only", interactive, argv)
		}
		if _, err := os.Stat(filepath.Join(config, "projects", conversation.ClaudeProjectDirName(cwd), "conv-1.jsonl")); err != nil {
			t.Errorf("interactive=%v: transcript not staged: %v", interactive, err)
		}
	}
}

// TestResume_InteractiveNativeResumeLaunchesWithResume drives the
// production interactive path: a native successor's PTY child is launched
// with --resume on the predecessor's conversation (never a minted
// --session-id), its transcript is staged first, and the handle's InitEvent
// carries the conversation id the runner records.
func TestResume_InteractiveNativeResumeLaunchesWithResume(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir, config := t.TempDir(), t.TempDir()
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv.txt"`)
	h, err := p.Resume(context.Background(), "conv-int", agent.Spec{
		Cwd:         workdir,
		Env:         map[string]string{"CLAUDE_CONFIG_DIR": config},
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		NativeResume: &agent.NativeResume{
			Harness: conversation.HarnessClaude, ConversationID: "conv-int", StagedPath: stagedClaudeTranscript(t, "conv-int", "h\n"),
		},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	var first agent.Event
	deadline := time.After(testlimit.Hang)
drain:
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				break drain
			}
			if first == nil {
				first = ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake claude exit")
		}
	}
	if init, ok := first.(agent.InitEvent); !ok || init.SessionID != "conv-int" {
		t.Errorf("first event = %#v, want InitEvent{SessionID: conv-int}", first)
	}
	raw, err := os.ReadFile(filepath.Join(workdir, "argv.txt"))
	if err != nil {
		t.Fatalf("read argv: %v", err)
	}
	argv := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if idx := slices.Index(argv, "--resume"); idx < 0 || argv[idx+1] != "conv-int" || slices.Contains(argv, "--session-id") {
		t.Errorf("interactive argv = %v, want --resume conv-int and no --session-id", argv)
	}
	if _, err := os.Stat(filepath.Join(config, "projects", conversation.ClaudeProjectDirName(workdir), "conv-int.jsonl")); err != nil {
		t.Errorf("transcript not staged: %v", err)
	}
}

func TestDecoratedConversationLocator(t *testing.T) {
	dir := t.TempDir()
	wrapped := agent.DecorateProvider(&Provider{}, func(agent.Spec) []agent.ExtensionDelivery { return nil })
	locator, ok := wrapped.(agent.ConversationLocator)
	if !ok {
		t.Fatal("decorator hid the Claude conversation locator")
	}
	state, ok := locator.ConversationState(agent.Spec{Env: map[string]string{"CLAUDE_CONFIG_DIR": dir}}, "thread")
	if !ok || state.Kind != conversation.StateKindClaudeConfig || state.Path != dir {
		t.Error("wrapped provider did not locate the configured directory")
	}
}
