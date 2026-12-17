package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
