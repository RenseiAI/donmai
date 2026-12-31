package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/internal/gitexec"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
)

// Standard workspace-preparation phases emitted to ProgressObserver.
const (
	ProgressPhaseClone       = "clone"
	ProgressPhaseFetch       = "fetch"
	ProgressPhaseWorktreeAdd = "worktree_add"
	ProgressPhaseCheckout    = "checkout"
)

// ProgressEvent describes real observed progress during worktree provisioning.
// It is emitted on sub-phase start and whenever a git subprocess writes real
// bytes to stdout or stderr (for example via `git clone --progress`,
// `git fetch --progress`, or `git checkout --progress`), never on a blind
// timer.
type ProgressEvent struct {
	Phase      string
	BytesDelta int
	Detail     string
}

// ProgressObserver receives real worktree-provisioning progress updates. Nil
// disables progress reporting and keeps git invocations byte-identical.
type ProgressObserver func(ProgressEvent)

// progressTrackingWriter captures combined command output (matching
// exec.Cmd.CombinedOutput) while forwarding every non-empty Write as real
// observed progress. No timer or heartbeat runs behind it: a hung subprocess
// that emits zero bytes triggers zero callbacks.
type progressTrackingWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	phase    string
	observer ProgressObserver
}

func (w *progressTrackingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 && w.observer != nil {
		w.observer(ProgressEvent{
			Phase:      w.phase,
			BytesDelta: n,
			Detail:     safeGitProgressDetail(w.phase, p[:n]),
		})
	}
	return n, err
}

func (w *progressTrackingWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func staticGitPhaseLabel(phase string) string {
	switch phase {
	case ProgressPhaseClone:
		return "cloning repository"
	case ProgressPhaseFetch:
		return "fetching repository"
	case ProgressPhaseWorktreeAdd:
		return "creating worktree"
	case ProgressPhaseCheckout:
		return "checking out branch"
	default:
		return "preparing workspace"
	}
}

// safeGitProgressDetail extracts a standard git progress counter line when
// present and falls back to a fixed static phase label otherwise so arbitrary
// remote/hook stderr text or local paths never enter ProgressEvent.Detail.
func safeGitProgressDetail(phase string, chunk []byte) string {
	segments := strings.FieldsFunc(string(chunk), func(r rune) bool {
		return r == '\r' || r == '\n' || r == 0
	})
	for i := len(segments) - 1; i >= 0; i-- {
		line := strings.TrimSpace(segments[i])
		if isStandardGitProgressLine(line) {
			return line
		}
	}
	return staticGitPhaseLabel(phase)
}

func isStandardGitProgressLine(line string) bool {
	if line == "" {
		return false
	}
	// Strip git's optional "remote: " prefix on server-side pack progress lines.
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, "remote:"))
	for _, prefix := range []string{
		"Enumerating objects:",
		"Counting objects:",
		"Compressing objects:",
		"Receiving objects:",
		"Resolving deltas:",
		"Updating files:",
		"Filtering content:",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// injectGitProgressFlag inserts `--progress` immediately after a `clone`,
// `fetch`, or `checkout` subcommand so git emits object/file progress even
// when stderr is not a TTY. Other subcommands (such as `worktree add`) are
// returned unchanged.
func injectGitProgressFlag(args []string) []string {
	subIdx := -1
	for i := 0; i < len(args); i++ {
		if args[i] == "-C" && i+1 < len(args) {
			i++
			continue
		}
		if args[i] == "clone" || args[i] == "fetch" || args[i] == "checkout" {
			subIdx = i
		}
		break
	}
	if subIdx < 0 {
		return args
	}
	for i := subIdx + 1; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if args[i] == "--progress" || args[i] == "--quiet" || args[i] == "-q" {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[:subIdx+1]...)
	out = append(out, "--progress")
	out = append(out, args[subIdx+1:]...)
	return out
}

func defaultStreamingRunner(
	ctx context.Context,
	extraEnv []string,
	phase string,
	observer ProgressObserver,
	name string,
	args ...string,
) ([]byte, error) {
	//nolint:gosec // G204: name is a hard-coded "git" binary; args are constructed from validated ProvisionSpec fields.
	cmd := exec.CommandContext(ctx, name, args...)
	env := runtimeenv.FilterRunnerOnly(cmd.Environ())
	if len(extraEnv) > 0 {
		env = append(env, runtimeenv.FilterRunnerOnly(extraEnv)...)
	}
	cmd.Env = env
	writer := &progressTrackingWriter{phase: phase, observer: observer}
	cmd.Stdout = writer
	cmd.Stderr = writer
	err := cmd.Run()
	return writer.Bytes(), err
}

func (m *Manager) progressObserverFor(spec ProvisionSpec) ProgressObserver {
	if spec.OnProgress != nil {
		return spec.OnProgress
	}
	return m.progressObserver
}

// runGitWithProgress runs git like runGit, but when observer is non-nil it
// streams real stdout/stderr progress bytes (and passes `--progress` for clone,
// fetch, and checkout when addProgressFlag is true) directly to observer.
func (m *Manager) runGitWithProgress(
	ctx context.Context,
	repoURL string,
	phase string,
	addProgressFlag bool,
	observer ProgressObserver,
	args ...string,
) ([]byte, error) {
	out, _, err := m.runGitWithProgressHeader(ctx, repoURL, phase, addProgressFlag, observer, args...)
	return out, err
}

func (m *Manager) runGitWithProgressHeader(
	ctx context.Context,
	repoURL string,
	phase string,
	addProgressFlag bool,
	observer ProgressObserver,
	args ...string,
) ([]byte, string, error) {
	if observer == nil {
		return m.runGitWithHeader(ctx, repoURL, args...)
	}
	observer(ProgressEvent{Phase: phase, Detail: staticGitPhaseLabel(phase)})
	if addProgressFlag {
		args = injectGitProgressFlag(args)
	}
	if m.gitAuth == nil {
		if !m.customRunner {
			out, err := defaultStreamingRunner(ctx, nil, phase, observer, "git", args...)
			return out, "", err
		}
		out, err := m.runner(ctx, "git", args...)
		if len(out) > 0 {
			observer(ProgressEvent{Phase: phase, BytesDelta: len(out), Detail: safeGitProgressDetail(phase, out)})
		}
		return out, "", err
	}
	header, suppress, err := m.gitAuth(ctx, repoURL)
	if err != nil {
		return nil, "", fmt.Errorf("runtime/worktree: resolve git auth: %w", err)
	}
	if header != "" && repoURL != "" {
		if _, scoped := gitexec.ExtraHeaderConfigKey(repoURL); !scoped {
			m.logger.Warn("runtime/worktree: git auth header dropped, remote is not an http(s) URL so the header cannot be scoped to it")
		}
	}
	env := gitexec.HardenedEnv(nil, suppress, gitexec.Auth{Header: header, RemoteURL: repoURL})
	if !m.customEnvRunner {
		out, err := defaultStreamingRunner(ctx, env, phase, observer, "git", args...)
		return out, header, err
	}
	out, err := m.envRunner(ctx, env, "git", args...)
	if len(out) > 0 {
		observer(ProgressEvent{Phase: phase, BytesDelta: len(out), Detail: safeGitProgressDetail(phase, out)})
	}
	return out, header, err
}
