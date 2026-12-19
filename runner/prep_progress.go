package runner

import (
	"sync"

	"github.com/RenseiAI/donmai/sessionshim"
)

const (
	workspacePrepDetailToolchain = "installing toolchain"
	workspacePrepDetailDeps      = "installing repository dependencies"
)

// WorkspacePrepObserver receives real workspace-preparation progress updates
// from Runner.runLoop (git clone/fetch/worktree add, sibling repos, kit
// toolchain install, repository dependency install) and a completion signal
// immediately before harness spawn.
//
// Nil disables workspace-preparation progress reporting. *sessionshim.WorkspacePrepReporter
// implements this interface directly.
type WorkspacePrepObserver interface {
	Begin(phase, detail string) error
	Progress(phase string, bytesDelta int, detail string) error
	Complete() error
}

// progressCallbackWriter forwards real subprocess output byte counts to a
// progress callback without retaining or exposing any command output text.
// No timer runs behind it: a hung subprocess that writes zero bytes triggers
// zero callbacks.
type progressCallbackWriter struct {
	mu         sync.Mutex
	onProgress func(bytesDelta int)
}

func (w *progressCallbackWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && w.onProgress != nil {
		w.mu.Lock()
		w.onProgress(len(p))
		w.mu.Unlock()
	}
	return len(p), nil
}

// setupProgressCallback returns a byte-counting callback that advances
// workspace-prep progress with a fixed static phase label, never raw setup
// command output text.
func (r *Runner) setupProgressCallback(label string) func(bytesDelta int) {
	if r.prepObserver == nil {
		return nil
	}
	return func(bytesDelta int) {
		_ = r.prepObserver.Progress(sessionshim.WorkspacePrepPhaseSetup, bytesDelta, label)
	}
}

var _ WorkspacePrepObserver = (*sessionshim.WorkspacePrepReporter)(nil)
