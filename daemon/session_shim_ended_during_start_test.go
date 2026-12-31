package daemon

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/sessionshim"
)

// TestASessionThatEndsWhileTheDaemonStarts adopts a session that a previous
// daemon left, and ends it before Start has made the spawner and the heartbeat.
// The end is handled on goroutines of its own, which look for both: run it with
// the race detector. Nothing of the session may be left once Start is done.
func TestASessionThatEndsWhileTheDaemonStarts(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, readoptionGuard)
	id := h.ids[0]
	h.release()

	// The previous daemon recorded this directory for the session.
	records := t.TempDir()
	scratch, err := os.MkdirTemp("/tmp", "ended-during-start-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if err := saveSessionTmpRecord(records, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{
		id.SessionID: {Path: scratch},
	}}); err != nil {
		t.Fatal(err)
	}

	s := h.successor("successor")
	opts := s.daemon.opts
	opts.SessionShimStandDown, opts.SessionShimPendingSetup = false, nil
	opts.ConversationDir = t.TempDir()
	opts.SpawnerOptions.SessionTmpRecordDir = records
	opts.SessionShim = s.setup(func(cfg *SessionShimConfig) { cfg.Readoption.Disabled = true })
	var (
		d       *Daemon
		once    sync.Once
		readers sync.WaitGroup
		started = make(chan struct{})
		stop    = sync.OnceFunc(func() { close(started) })
	)
	t.Cleanup(stop)
	// The sweep runs between the adoption and the spawner.
	opts.CodexOrphanSweeper = func(context.Context, providercodex.SweepOptions) providercodex.SweepReport {
		once.Do(func() {
			if d.Spawner() != nil || d.heartbeatService() != nil {
				t.Error("the session ends too late for this test")
			}
			// Whatever else looks for them meanwhile, such as the publication of a
			// session that is adopted again.
			readers.Go(func() {
				for {
					_ = d.checkpointSessionShimPublication(id.OrgID)
					_ = d.heartbeatService()
					select {
					case <-started:
						return
					case <-time.After(time.Millisecond):
					}
				}
			})
			endAdoptedSession(t, h, d, id)
		})
		return providercodex.SweepReport{}
	}
	d = New(opts)
	d.shimScope = hermeticShimScope()
	d.sessionDetails.Set(&SessionDetail{SessionID: id.SessionID, OrganizationID: id.OrgID, AuthToken: "runtime-token"})
	s.daemon = d
	s.run()
	stop()
	readers.Wait()

	if got := d.Spawner(); got == nil || got != d.spawner {
		t.Errorf("Spawner() = %p after Start, want the daemon's", got)
	}
	waitFor(t, readoptionGuard, "the ended session's detail to go", func() bool {
		_, held := d.SessionDetail(id.SessionID)
		return !held
	})
	waitFor(t, readoptionGuard, "the ended session's scratch to go", func() bool {
		_, err := os.Lstat(scratch)
		return os.IsNotExist(err)
	})
	if left := d.SessionShimOccupancy(); left != 0 {
		t.Errorf("%d session(s) still count as running", left)
	}
}

// endAdoptedSession breaks the connection to an adopted session and then has its
// shim end it, which leaves the proof. It returns once d has handled that.
func endAdoptedSession(t *testing.T, h *setupHost, d *Daemon, id sessionshim.Identity) {
	t.Helper()
	entry, err := d.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	record, err := registry.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	_ = entry.controller.Close()
	waitFor(t, readoptionGuard, "the session to be quarantined", func() bool {
		return len(d.QuarantinedSessions()) == 1
	})
	hold := d.currentSessionShimHold()
	waitFor(t, readoptionGuard, "the shim to end its session", func() bool {
		held, err := sessionshim.HoldOrphan(t.Context(), record, hold.options(record))
		return err == nil && hold.cancelHeld(record, held.Generation, "This session was ended for a test.") == nil
	})
	waitFor(t, readoptionGuard, "the end of the session to be handled", func() bool {
		return len(d.QuarantinedSessions()) == 0
	})
}

// TestLanesAreReadThroughTheirAccessors keeps a new reader from bringing the race
// back: apart from Start's two writes and the two accessors, nothing in this
// package may use the fields.
func TestLanesAreReadThroughTheirAccessors(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	field := regexp.MustCompile(`\b(d|daemon)\.(spawner|heartbeat)\b`)
	allowed := []string{"d.spawner = spawner", "return d.spawner", "d.heartbeat = heartbeat", "return d.heartbeat"}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(file) //nolint:gosec // G304: a file of this package
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(raw)) {
			code, _, _ := strings.Cut(line, "//")
			if code = strings.TrimSpace(code); field.MatchString(code) && !slices.Contains(allowed, code) {
				t.Errorf("%s: %q: use Spawner() or heartbeatService()", file, code)
			}
		}
	}
}
