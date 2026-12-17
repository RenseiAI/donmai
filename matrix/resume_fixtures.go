package matrix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// ResumeFixtureExecution is what a native resume fixture observed: the
// conversation id the adapter's launch named, and the history bytes found
// where the harness reads that conversation from. There is no pass bit; the
// matrix compares both against the fixture's own structured data.
type ResumeFixtureExecution struct {
	LaunchedConversationID string
	LoadedHistory          []byte
}

// ResumeFixtureSource binds an executable native resume fixture to one exact
// (harness, adapter version, mode) tuple. A profile bump needs a newly
// registered fixture; until then the bumped row is unqualified.
type ResumeFixtureSource struct {
	Harness        agent.HarnessName
	AdapterVersion string
	Mode           agent.PromptSessionMode
	ConversationID string
	History        []byte
	Execute        func(ctx context.Context, dir string) (ResumeFixtureExecution, error)
}

// Fixture conversation data. The ids follow each harness's own id shape.
const (
	resumeFixtureClaudeID = "0b1f6a52-3c1e-4f0e-9d39-7a4c2f1d8e60"
	resumeFixtureCodexID  = "019a7d3c-5b2e-7f10-8c4d-2e9b6a1f0c37"
	// resumeFixtureStart is when the fixture's interactive thread started;
	// the capture looks for threads started at or after the session did.
	resumeFixtureStart = "2026-12-17T00:00:00.000Z"
	// resumeFixtureInteractiveCwd is the predecessor's worktree. It need
	// not exist: the capture matches the recorded cwd, not the disk.
	resumeFixtureInteractiveCwd = "/fixture/predecessor-worktree"
)

// NativeResumeFixtures registers the shipped native resume fixtures. Each
// runs the full host path — capture, end-of-session retention with
// credential deletion, staging for a successor — and then the adapter's own
// resume launch preparation into a fresh home, and observes what that launch
// would load.
func NativeResumeFixtures() []ResumeFixtureSource {
	claudeHistory := []byte(`{"type":"user","sessionId":"` + resumeFixtureClaudeID + `","message":{"role":"user","content":"fixture turn"}}` + "\n")
	codexHistory := []byte(`{"type":"session_meta","payload":{"id":"` + resumeFixtureCodexID + `"}}` + "\n")
	// The interactive TUI's rollout opens with the session_meta the host
	// capture matches on: thread id, cwd and start time.
	codexInteractiveHistory := []byte(`{"type":"session_meta","payload":{"id":"` + resumeFixtureCodexID + `","timestamp":"` + resumeFixtureStart + `","cwd":"` + resumeFixtureInteractiveCwd + `","source":"cli"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fixture turn"}]}}` + "\n")
	sources := []ResumeFixtureSource{
		{
			Harness: agent.HarnessClaudeCode, AdapterVersion: "claude-code/headless/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
			ConversationID: resumeFixtureClaudeID, History: claudeHistory,
			Execute: func(ctx context.Context, dir string) (ResumeFixtureExecution, error) {
				return claudeResumeFixture(ctx, dir, claudeHistory, false)
			},
		},
		{
			Harness: agent.HarnessClaudeCode, AdapterVersion: "claude-code/interactive/tool-lifecycle-v2", Mode: agent.PromptModeHumanControlled,
			ConversationID: resumeFixtureClaudeID, History: claudeHistory,
			Execute: func(ctx context.Context, dir string) (ResumeFixtureExecution, error) {
				return claudeResumeFixture(ctx, dir, claudeHistory, true)
			},
		},
		{
			Harness: agent.HarnessCodex, AdapterVersion: "codex/headless/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
			ConversationID: resumeFixtureCodexID, History: codexHistory,
			Execute: func(ctx context.Context, dir string) (ResumeFixtureExecution, error) {
				return codexResumeFixture(ctx, dir, codexHistory)
			},
		},
	}
	// Interactive codex: both human-controlled profiles share the TUI
	// launch, so each runs the same fixture under its own version.
	for _, version := range []string{"codex/interactive/tool-lifecycle-v1", codex.InteractiveRefreshableToolLifecycleProfileID} {
		sources = append(sources, ResumeFixtureSource{
			Harness: agent.HarnessCodex, AdapterVersion: version, Mode: agent.PromptModeHumanControlled,
			ConversationID: resumeFixtureCodexID, History: codexInteractiveHistory,
			Execute: func(ctx context.Context, dir string) (ResumeFixtureExecution, error) {
				return codexInteractiveResumeFixture(ctx, dir, codexInteractiveHistory)
			},
		})
	}
	return sources
}

// retainAndStage runs the host half of a native resume for a predecessor
// whose conversation lives under statePath: capture, end the session
// (retention + credential deletion), and stage a copy for the successor. It
// fails when a declared credential survives the end.
func retainAndStage(dir string, capture conversation.Capture) (string, error) {
	store := conversation.NewStore(filepath.Join(dir, "conversations"))
	now := time.Now()
	if _, err := store.Capture("fixture-predecessor", capture, now); err != nil {
		return "", fmt.Errorf("capture: %w", err)
	}
	if _, _, err := store.Finalize("fixture-predecessor", conversation.EndStatusEnded, "fixture", now, conversation.DefaultRetention); err != nil {
		return "", fmt.Errorf("finalize: %w", err)
	}
	for _, f := range capture.CredentialFiles {
		if _, err := os.Lstat(f); !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("credential %s survived the session end", filepath.Base(f))
		}
	}
	staged, err := store.Stage("fixture-predecessor", "fixture-successor")
	if err != nil {
		return "", fmt.Errorf("stage: %w", err)
	}
	return staged, nil
}

func writeFixtureFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func claudeResumeFixture(ctx context.Context, dir string, history []byte, interactive bool) (ResumeFixtureExecution, error) {
	if err := ctx.Err(); err != nil {
		return ResumeFixtureExecution{}, err
	}
	cwd := filepath.Join(dir, "worktree")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return ResumeFixtureExecution{}, err
	}
	oldConfig := filepath.Join(dir, "predecessor-config")
	project := filepath.Join(oldConfig, "projects", conversation.ClaudeProjectDirName(filepath.Join(dir, "old-worktree")))
	if err := writeFixtureFile(filepath.Join(project, resumeFixtureClaudeID+".jsonl"), history); err != nil {
		return ResumeFixtureExecution{}, err
	}
	staged, err := retainAndStage(dir, conversation.Capture{
		Harness: conversation.HarnessClaude, ConversationID: resumeFixtureClaudeID,
		StateKind: conversation.StateKindClaudeConfig, StatePath: oldConfig,
	})
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	newConfig := filepath.Join(dir, "successor-config")
	spec := agent.Spec{
		Cwd: cwd,
		Env: map[string]string{"CLAUDE_CONFIG_DIR": newConfig},
		NativeResume: &agent.NativeResume{
			Harness: conversation.HarnessClaude, ConversationID: resumeFixtureClaudeID, StagedPath: staged,
		},
	}
	if interactive {
		spec.Interactive = &agent.InteractiveSpec{}
	}
	argv, err := claude.NativeResumeFixtureLaunch(spec)
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	id := argAfter(argv, "--resume")
	loaded, err := os.ReadFile(filepath.Join(newConfig, "projects", conversation.ClaudeProjectDirName(cwd), id+".jsonl")) //nolint:gosec // G304: fixture path under the build's own temp dir.
	if err != nil {
		return ResumeFixtureExecution{LaunchedConversationID: id}, nil
	}
	return ResumeFixtureExecution{LaunchedConversationID: id, LoadedHistory: loaded}, nil
}

func codexResumeFixture(ctx context.Context, dir string, history []byte) (ResumeFixtureExecution, error) {
	if err := ctx.Err(); err != nil {
		return ResumeFixtureExecution{}, err
	}
	oldHome := filepath.Join(dir, "predecessor-home")
	rollout := filepath.Join(oldHome, "sessions", "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+resumeFixtureCodexID+".jsonl")
	if err := writeFixtureFile(rollout, history); err != nil {
		return ResumeFixtureExecution{}, err
	}
	auth := filepath.Join(oldHome, "auth.json")
	if err := writeFixtureFile(auth, []byte(`{}`)); err != nil {
		return ResumeFixtureExecution{}, err
	}
	staged, err := retainAndStage(dir, conversation.Capture{
		Harness: conversation.HarnessCodex, ConversationID: resumeFixtureCodexID,
		StateKind: conversation.StateKindCodexHome, StatePath: oldHome, CredentialFiles: []string{auth},
	})
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	newHome := filepath.Join(dir, "successor-home")
	if err := os.MkdirAll(newHome, 0o700); err != nil {
		return ResumeFixtureExecution{}, err
	}
	params, err := codex.NativeResumeFixtureLaunch(newHome, &agent.NativeResume{
		Harness: conversation.HarnessCodex, ConversationID: resumeFixtureCodexID, StagedPath: staged,
	})
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	id, _ := params["threadId"].(string)
	// The app-server finds a thread by its id in a rollout file name under
	// <CODEX_HOME>/sessions/.
	var loaded []byte
	_ = filepath.WalkDir(filepath.Join(newHome, "sessions"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || id == "" || !strings.HasSuffix(d.Name(), "-"+id+".jsonl") {
			return nil //nolint:nilerr // a missing tree is an empty observation, judged by the caller.
		}
		loaded, _ = os.ReadFile(p) //nolint:gosec // G304: fixture path under the build's own temp dir.
		return fs.SkipAll
	})
	return ResumeFixtureExecution{LaunchedConversationID: id, LoadedHistory: loaded}, nil
}

// codexInteractiveResumeFixture runs an interactive codex session's native
// resume end to end without a TUI: the predecessor's private CODEX_HOME
// holds the TUI's rollout and a login link; the host captures the thread
// the way the session's handle does (newest top-level thread of the
// session's cwd started after the session), retains it, deletes the login
// at the end, stages a copy, and the successor's launch preparation copies
// it into the successor's own fresh CODEX_HOME and builds the
// `codex resume <thread-id>` argv. It fails when the login reaches either
// the retained copy or the successor's home.
func codexInteractiveResumeFixture(ctx context.Context, dir string, history []byte) (ResumeFixtureExecution, error) {
	if err := ctx.Err(); err != nil {
		return ResumeFixtureExecution{}, err
	}
	// A private per-session home, named the way the harness names one, so
	// the capture declares its login and gateway bearer as credentials.
	oldHome := filepath.Join(dir, "donmai-codex-home-predecessor")
	rollout := filepath.Join(oldHome, "sessions", "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+resumeFixtureCodexID+".jsonl")
	if err := writeFixtureFile(rollout, history); err != nil {
		return ResumeFixtureExecution{}, err
	}
	auth := filepath.Join(oldHome, "auth.json")
	if err := writeFixtureFile(auth, []byte(`{}`)); err != nil {
		return ResumeFixtureExecution{}, err
	}
	since, err := time.Parse(time.RFC3339Nano, resumeFixtureStart)
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	id, where, ok := codex.NativeResumeInteractiveFixtureCapture(oldHome, resumeFixtureInteractiveCwd, since)
	if !ok {
		return ResumeFixtureExecution{}, errors.New("the interactive capture resolved no thread")
	}
	staged, err := retainAndStage(dir, conversation.Capture{
		Harness: conversation.HarnessCodex, ConversationID: id,
		StateKind: where.Kind, StatePath: where.Path, CredentialFiles: where.CredentialFiles,
		Cwd: resumeFixtureInteractiveCwd,
	})
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	if _, err := os.Lstat(filepath.Join(staged, "auth.json")); !errors.Is(err, fs.ErrNotExist) {
		return ResumeFixtureExecution{}, errors.New("the login reached the staged copy")
	}
	newHome := filepath.Join(dir, "successor-home")
	if err := os.MkdirAll(newHome, 0o700); err != nil {
		return ResumeFixtureExecution{}, err
	}
	argv, err := codex.NativeResumeInteractiveFixtureLaunch(newHome, agent.Spec{
		Cwd:         filepath.Join(dir, "successor-worktree"),
		Interactive: &agent.InteractiveSpec{},
		NativeResume: &agent.NativeResume{
			Harness: conversation.HarnessCodex, ConversationID: id, StagedPath: staged,
		},
	})
	if err != nil {
		return ResumeFixtureExecution{}, err
	}
	if _, err := os.Lstat(filepath.Join(newHome, "auth.json")); !errors.Is(err, fs.ErrNotExist) {
		return ResumeFixtureExecution{}, errors.New("the predecessor's login reached the successor's home")
	}
	// `codex resume [options] <thread-id>`: the subcommand first, the
	// thread id last.
	if len(argv) < 2 || argv[0] != "resume" {
		return ResumeFixtureExecution{}, fmt.Errorf("the launch is not a resume: %q", argv)
	}
	launched := argv[len(argv)-1]
	var loaded []byte
	_ = filepath.WalkDir(filepath.Join(newHome, "sessions"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), "-"+launched+".jsonl") {
			return nil //nolint:nilerr // a missing tree is an empty observation, judged by the caller.
		}
		loaded, _ = os.ReadFile(p) //nolint:gosec // G304: fixture path under the build's own temp dir.
		return fs.SkipAll
	})
	return ResumeFixtureExecution{LaunchedConversationID: launched, LoadedHistory: loaded}, nil
}

// argAfter returns the argument following flag in argv, or "".
func argAfter(argv []string, flag string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag {
			return argv[i+1]
		}
	}
	return ""
}

// qualifiedResumeTuples runs every source in its own temp dir and returns
// the tuples whose run loaded exactly the fixture's own history under the
// fixture's own conversation id. A failing or erroring fixture qualifies
// nothing.
func qualifiedResumeTuples(ctx context.Context, sources []ResumeFixtureSource) (map[string]bool, error) {
	qualified := map[string]bool{}
	for _, source := range sources {
		if source.Execute == nil {
			continue
		}
		dir, err := os.MkdirTemp("", "donmai-resume-fixture-")
		if err != nil {
			return nil, fmt.Errorf("resume fixture temp dir: %w", err)
		}
		got, runErr := source.Execute(ctx, dir)
		_ = os.RemoveAll(dir)
		if runErr != nil {
			continue
		}
		if got.LaunchedConversationID == source.ConversationID && len(source.History) > 0 && bytes.Equal(got.LoadedHistory, source.History) {
			qualified[resumeTupleKey(source.Harness, source.AdapterVersion, source.Mode)] = true
		}
	}
	return qualified, nil
}

func resumeTupleKey(h agent.HarnessName, version string, mode agent.PromptSessionMode) string {
	return string(h) + "\x00" + version + "\x00" + string(mode)
}
