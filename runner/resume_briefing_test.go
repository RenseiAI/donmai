package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// largeBriefing is a 64 KB briefing of multi-byte text, far past every
// harness's launch-argument seed limit.
func largeBriefing() string {
	b := strings.Repeat("Carry-over ✓ context line for the continued session.\n", 1300)
	return b[:64*1024-len("END")] + "END"
}

// TestBriefingSeed pins delivery of a briefing that does not fit the
// harness's launch input: the seed points to its file within the limit and
// carries its opening, and the file holds it whole; a briefing that fits is
// the seed itself and writes nothing. A file that cannot be written is an
// error the launch survives, so the seed says what to do without it.
func TestBriefingSeed(t *testing.T) {
	t.Parallel()
	briefing := largeBriefing()
	pointer := filepath.ToSlash(filepath.Join(state.AgentDirName, resumeBriefingFile))

	if got := briefingSeed("short", maxInitialPromptBytes); got != "short" {
		t.Fatalf("a fitting briefing seed = %q", got)
	}
	empty := t.TempDir()
	if err := writeBriefing(empty, "short", maxInitialPromptBytes); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(empty); err != nil || len(left) != 0 {
		t.Fatalf("a fitting briefing wrote %v (err %v)", left, err)
	}

	for _, limit := range []int{maxInitialPromptBytes, maxArgvSeedPromptBytes} {
		seed := briefingSeed(briefing, limit)
		if len(seed) > limit || !utf8.ValidString(seed) {
			t.Fatalf("seed is %d bytes (limit %d), valid %v", len(seed), limit, utf8.ValidString(seed))
		}
		for _, want := range []string{pointer, "Carry-over", "If the file is missing"} {
			if !strings.Contains(seed, want) {
				t.Errorf("the %d-byte seed omits %q", limit, want)
			}
		}
	}
	cwd := t.TempDir()
	if err := writeBriefing(cwd, briefing, maxInitialPromptBytes); err != nil {
		t.Fatal(err)
	}
	if written, err := os.ReadFile(filepath.Join(cwd, pointer)); err != nil || string(written) != briefing {
		t.Fatalf("briefing file holds %d bytes (err %v), want the whole %d-byte briefing", len(written), err, len(briefing))
	}

	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeBriefing(blocked, briefing, maxInitialPromptBytes); err == nil { // cwd is a file
		t.Fatal("an unwritable briefing file reported no error")
	}
}

// TestRun_LargeLossyBriefingRunsOnAnInteractiveHarness proves the Run path
// end to end: an interactive successor the host runs lossy, with a 64 KB
// briefing and no initial prompt of its own, reaches Provider.Spawn on an
// argv-seeded harness instead of failing pre-spawn, with a seed within the
// launch limit that points to the whole briefing on disk.
func TestRun_LargeLossyBriefingRunsOnAnInteractiveHarness(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	briefing := largeBriefing()
	provider := &promptCaptureInteractiveProvider{
		name: agent.ProviderClaude, caps: (&claude.Provider{}).Capabilities(), manifest: (&claude.Provider{}).Manifest(),
	}
	registry := NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	server := mockPlatformServer(t)
	defer server.Close()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	poster, err := result.NewPoster(result.Options{PlatformURL: server.URL, WorkerID: "w", AuthToken: "t", HTTPClient: server.Client(), BaseDelay: 1})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := New(Options{Registry: registry, WorktreeManager: manager, Poster: poster, HTTPClient: server.Client(), PreserveWorktreeAlways: true, SkipBackstop: true, SkipSteering: true, SkipPostSession: true})
	if err != nil {
		t.Fatal(err)
	}
	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			SessionID: "lossy-brief", IssueID: "issue", IssueIdentifier: "ISSUE-3", WorkType: "development",
			Mode: prompt.InteractiveRunMode, Repository: makeBareRepo(t),
		},
		ResumeBriefing: briefing,
		WorkerID:       "w", AuthToken: "t", PlatformURL: server.URL, ResolvedProfile: ResolvedProfile{Provider: agent.ProviderClaude},
	}
	got, err := runner.Run(context.Background(), qw)
	if err != nil || got.Status != "completed" {
		t.Fatalf("Run result=%+v err=%v; want a completed session", got, err)
	}
	seed := provider.raw.Prompt
	if seed == "" || len(seed) > interactiveInitialPromptLimitForProvider(provider) {
		t.Fatalf("spawn seed is %d bytes; want a non-empty seed within the launch limit", len(seed))
	}
	path := filepath.Join(provider.raw.Cwd, state.AgentDirName, resumeBriefingFile)
	if pointer := filepath.ToSlash(filepath.Join(state.AgentDirName, resumeBriefingFile)); !strings.Contains(seed, pointer) {
		t.Fatalf("seed %q does not point to %s", seed[:min(len(seed), 200)], pointer)
	}
	if written, err := os.ReadFile(path); err != nil || string(written) != briefing {
		t.Fatalf("briefing file: %d bytes, err %v; want the whole briefing", len(written), err)
	}
}

// TestInteractiveFallbackDeliversALargeBriefingByFile pins the runner's
// post-spawn fallback for an interactive session: a 64 KB briefing becomes
// a seed within the launch limit that points to the whole briefing on disk.
func TestInteractiveFallbackDeliversALargeBriefingByFile(t *testing.T) {
	t.Parallel()
	briefing := largeBriefing()
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	provider := &resumeFakeProvider{Provider: inner, resumeErr: errors.New("thread not found")}
	r := &Runner{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), loginLookup: noHostLogin}
	qw := QueuedWork{NativeResume: &agent.NativeResume{
		PredecessorSessionID: "pred", Harness: "codex", ConversationID: "thread-1", StagedPath: "/staged", Briefing: briefing,
	}}
	qw.SessionID = "succ-large-brief"
	cwd := t.TempDir()
	qw.Mode = prompt.InteractiveRunMode
	spec := withLaunchPrompts(agent.Spec{Cwd: cwd, Interactive: &agent.InteractiveSpec{}}, qw, provider)
	handle, err := r.spawnWithRetry(context.Background(), provider, spec, &qw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Stop(context.Background()) }()
	provider.mu.Lock()
	got := provider.spawnSpec
	provider.mu.Unlock()
	limit := interactiveInitialPromptLimitForProvider(provider)
	path := filepath.Join(cwd, state.AgentDirName, resumeBriefingFile)
	pointer := filepath.ToSlash(filepath.Join(state.AgentDirName, resumeBriefingFile))
	if len(got.Prompt) > limit || !strings.Contains(got.Prompt, pointer) {
		t.Fatalf("fallback seed is %d bytes (limit %d), points to the file %v", len(got.Prompt), limit, strings.Contains(got.Prompt, pointer))
	}
	if written, err := os.ReadFile(path); err != nil || string(written) != briefing {
		t.Fatalf("briefing file: %d bytes, err %v; want the whole briefing", len(written), err)
	}
}
