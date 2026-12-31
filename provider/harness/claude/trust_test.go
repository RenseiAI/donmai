package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// TestTrustBoundaryDirs_OnlyTheAuthorizedBoundaryIsSeeded proves the trust
// seed covers exactly the platform-authorized boundary: the session cwd plus
// its declared mutable repository paths, each with its resolved twin — and
// nothing else. An unrelated path, a parent, or a sibling must never gain a
// trust record from this session.
func TestTrustBoundaryDirs_OnlyTheAuthorizedBoundaryIsSeeded(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	sibling := t.TempDir()
	mutable := t.TempDir()

	dirs := trustBoundaryDirs(agent.Spec{
		Cwd: workdir,
		RepositoryAuthority: &agent.RepositoryAuthorityPolicy{
			Protocol:     "session-root-v1",
			MutablePaths: []string{mutable, "", workdir},
		},
	})
	if len(dirs) == 0 {
		t.Fatal("trustBoundaryDirs returned nothing for a spec with a cwd")
	}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			t.Errorf("trust dir %q is not absolute", d)
		}
		if filepath.Clean(d) != d {
			t.Errorf("trust dir %q is not clean", d)
		}
	}
	// The sibling — authorized by nobody — must not appear, in any spelling.
	resolvedSibling, _ := filepath.EvalSymlinks(sibling)
	for _, d := range dirs {
		if d == sibling || (resolvedSibling != "" && d == resolvedSibling) {
			t.Errorf("unauthorized sibling %q is in the trust boundary: %q", sibling, dirs)
		}
	}
	// The cwd and the mutable path must appear (unresolved spelling at
	// minimum; the resolved twin appears when resolution succeeds).
	cleanWorkdir := filepath.Clean(workdir)
	if !slices.Contains(dirs, cleanWorkdir) {
		t.Errorf("session cwd %q missing from the trust boundary: %q", cleanWorkdir, dirs)
	}
	cleanMutable := filepath.Clean(mutable)
	if !slices.Contains(dirs, cleanMutable) {
		t.Errorf("declared mutable path %q missing from the trust boundary: %q", cleanMutable, dirs)
	}
	// No duplicates.
	seen := map[string]int{}
	for _, d := range dirs {
		seen[d]++
		if seen[d] > 1 {
			t.Errorf("duplicate trust dir %q: %q", d, dirs)
		}
	}
}

// TestTrustBoundaryDirs_EmptySpecSeedsNothing proves a spec with no cwd and
// no authority seeds nothing: there is no boundary to authorize.
func TestTrustBoundaryDirs_EmptySpecSeedsNothing(t *testing.T) {
	t.Parallel()
	if dirs := trustBoundaryDirs(agent.Spec{}); len(dirs) != 0 {
		t.Errorf("trustBoundaryDirs(empty) = %q, want nothing", dirs)
	}
	if dirs := trustBoundaryDirs(agent.Spec{
		RepositoryAuthority: &agent.RepositoryAuthorityPolicy{MutablePaths: []string{"", "  "}},
	}); len(dirs) != 0 {
		t.Errorf("trustBoundaryDirs(blank paths) = %q, want nothing", dirs)
	}
}

// TestSeedTrustFile_AddOnlyPreservesUnknownFields proves the seed is
// add-only: existing trust entries survive, unknown record fields survive,
// and the new directory is recorded — all without touching anything else.
func TestSeedTrustFile_AddOnlyPreservesUnknownFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, ".claude.json")
	existing := "/already/trusted"
	before := map[string]any{
		"operatorField": "untouched",
		"projects": map[string]any{
			existing: map[string]any{"hasTrustDialogAccepted": true, "extra": "kept"},
		},
	}
	raw, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	seedTrustForTest(t, path, []string{"/session/worktree"})
	afterRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var after map[string]any
	if err := json.Unmarshal(afterRaw, &after); err != nil {
		t.Fatalf("seed wrote unparseable JSON: %v", err)
	}
	if after["operatorField"] != "untouched" {
		t.Errorf("unknown record field was disturbed: %v", after)
	}
	projects, _ := after["projects"].(map[string]any)
	if projects == nil {
		t.Fatalf("projects missing after seed: %v", after)
	}
	kept, _ := projects[existing].(map[string]any)
	if kept["hasTrustDialogAccepted"] != true || kept["extra"] != "kept" {
		t.Errorf("existing trust entry was disturbed: %v", kept)
	}
	added, _ := projects["/session/worktree"].(map[string]any)
	if added["hasTrustDialogAccepted"] != true {
		t.Errorf("new trust entry missing: %v", projects)
	}
}

// TestSeedTrustFile_NeverOverwritesARecordItCannotParse proves a record
// that does not parse — or whose projects field has an unexpected shape — is
// left byte-for-byte as found. The record is the CLI's whole config (account
// state, servers, per-project settings), so replacing it with a trust-only
// record would wipe the operator's configuration; the seed reports an error
// instead.
func TestSeedTrustFile_NeverOverwritesARecordItCannotParse(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"malformed":       "{not json",
		"truncated":       `{"oauthAccount":{"id":"x"},"projects":{`,
		"empty":           "",
		"projects-string": `{"oauthAccount":{"id":"x"},"projects":"unexpected"}`,
		"entry-string":    `{"projects":{"/session/worktree":"unexpected"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), ".claude.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := seedTrustFile(t.Context(), path, []string{"/session/worktree"}); err == nil {
				t.Error("seed reported success without recording trust")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != body {
				t.Errorf("seed rewrote an unparseable record: got %q, want it untouched %q", raw, body)
			}
		})
	}
}

// TestAcquireTrustLock_BreaksAnOldUnstampedLock proves a lock left by a
// holder that died between taking it and stamping it is reclaimed once it is
// old, while a fresh unstamped lock still reads as live. Without the
// fallback every later seed on the config home would skip forever.
func TestAcquireTrustLock_BreaksAnOldUnstampedLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".claude.json")
	lockDir := path + trustLockSuffix
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if trustLockIsStale(lockDir) {
		t.Fatal("a fresh unstamped lock reads as stale; a live holder about to stamp would lose it")
	}
	old := time.Now().Add(-2 * trustLockStaleAfter)
	if err := os.Chtimes(lockDir, old, old); err != nil {
		t.Fatal(err)
	}
	release, ok := acquireTrustLock(path)
	if !ok {
		t.Fatal("an old unstamped lock was never reclaimed; every later seed would skip")
	}
	release()
}

// seedTrustForTest seeds dirs and fails the test when that is not possible.
func seedTrustForTest(t *testing.T, path string, dirs []string) *seededTrust {
	t.Helper()
	seed, err := seedTrustFile(t.Context(), path, dirs)
	if err != nil {
		t.Fatalf("seed %q: %v", dirs, err)
	}
	return seed
}

// seedWorkspaceTrustForTest seeds spec's boundary and fails the test when that
// is not possible.
func seedWorkspaceTrustForTest(t *testing.T, spec agent.Spec) *seededTrust {
	t.Helper()
	seed, err := seedWorkspaceTrust(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return seed
}

// stampTrustLockForTest leaves a lock directory taken now by pid on host.
func stampTrustLockForTest(t *testing.T, path string, pid int, host string) {
	t.Helper()
	lockDir := path + trustLockSuffix
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := fmt.Sprintf("%s\n%d\n%s\n", time.Now().UTC().Format(time.RFC3339Nano), pid, host)
	if err := os.WriteFile(filepath.Join(lockDir, "holder"), []byte(stamp), 0o600); err != nil {
		t.Fatal(err)
	}
}

// deadPID is a process ID that no system hands out.
const deadPID = 1<<31 - 1

// TestSeedTrustFile_ConcurrentSeedsKeepEveryEntry drives the PRODUCTION
// merge under fleet-daemon concurrency on a starved machine: N sessions
// sharing one config home each seed one distinct directory at once, every
// write is slow, and all N entries — plus a pre-existing one — must survive.
// With a lock that a dead process left behind, all of them must also agree on
// who takes it over.
func TestSeedTrustFile_ConcurrentSeedsKeepEveryEntry(t *testing.T) {
	const (
		sessions   = 64
		slowWrite  = 200 * time.Millisecond
		preexisted = "/pre/existing"
	)
	renameTrustRecord = func(from, to string) error {
		time.Sleep(slowWrite)
		return os.Rename(from, to)
	}
	t.Cleanup(func() { renameTrustRecord = os.Rename })
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for name, deadHolder := range map[string]bool{"free lock": false, "lock of a dead process": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".claude.json")
			writeTrustRecord(t, path, map[string]any{preexisted: map[string]any{claudeTrustAcceptedKey: true}})
			dirs := make([]string, sessions)
			for i := range dirs {
				dirs[i] = filepath.Join(string(filepath.Separator), "session", fmt.Sprintf("worktree-%d", i))
			}
			synctest.Test(t, func(t *testing.T) {
				if deadHolder {
					stampTrustLockForTest(t, path, deadPID, host)
				}
				ctx, cancel := context.WithTimeout(t.Context(), trustSeedWait)
				defer cancel()
				var wg sync.WaitGroup
				for _, dir := range dirs {
					wg.Go(func() {
						if _, err := seedTrustFile(ctx, path, []string{dir}); err != nil {
							t.Errorf("seed %s: %v", dir, err)
						}
					})
				}
				wg.Wait()
			})
			projects := readTrustProjects(t, path)
			var missing []string
			for _, dir := range append(dirs, preexisted) {
				if !trustedEntry(projects, dir) {
					missing = append(missing, dir)
				}
			}
			if len(missing) > 0 {
				t.Fatalf("concurrent seed lost %d/%d entries: %q", len(missing), sessions+1, missing)
			}
		})
	}
}

// TestLockTrustRecord_TakesOverOnlyADeadHolder: a lock whose process is gone
// does not cost a new session its start; any other fresh lock is respected.
// Only the holder of the kernel lock takes over, or a second session could
// remove the lock that the first one has just taken.
func TestLockTrustRecord_TakesOverOnlyADeadHolder(t *testing.T) {
	t.Parallel()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		pid       int
		host      string
		contended bool
		takeOver  bool
	}{
		"dead":                     {pid: deadPID, host: host, takeOver: true},
		"dead, another takes over": {pid: deadPID, host: host, contended: true},
		"running":                  {pid: os.Getpid(), host: host},
		"unknown on another host":  {pid: deadPID, host: host + "-other"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".claude.json")
			synctest.Test(t, func(t *testing.T) {
				stampTrustLockForTest(t, path, tc.pid, tc.host)
				if tc.contended {
					unlock, err := tryTrustFileLock(path + trustFileLockSuffix)
					if errors.Is(err, errors.ErrUnsupported) {
						t.Skip("no kernel lock on this system")
					}
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
				}
				ctx, cancel := context.WithTimeout(t.Context(), trustSeedWait)
				defer cancel()
				start := time.Now()
				release, err := lockTrustRecord(ctx, path)
				took := time.Since(start)
				if tc.takeOver {
					if err != nil || took != 0 {
						t.Fatalf("lock = %v after %v, want it at once", err, took)
					}
					release()
					return
				}
				if !errors.Is(err, errTrustLockBusy) || took != trustSeedWait {
					t.Fatalf("lock = %v after %v, want busy after %v", err, took, trustSeedWait)
				}
			})
		})
	}
}

// TestSeedWorkspaceTrust_KeepsARecordItCannotChange: a config home that
// cannot be written is no obstacle when it trusts the directory already.
func TestSeedWorkspaceTrust_KeepsARecordItCannotChange(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for name, trusted := range map[string]bool{"trusted": true, "not trusted": false} {
		t.Run(name, func(t *testing.T) {
			home, workdir := t.TempDir(), t.TempDir()
			projects := map[string]any{}
			for _, dir := range trustBoundaryDirs(agent.Spec{Cwd: workdir}) {
				projects[dir] = map[string]any{claudeTrustAcceptedKey: trusted}
			}
			writeTrustRecord(t, filepath.Join(home, claudeTrustFileName), projects)
			if err := os.Chmod(home, 0o500); err != nil { //nolint:gosec // a directory needs its execute bit
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(home, 0o700) }) //nolint:gosec // a directory needs its execute bit
			seed, err := seedWorkspaceTrust(t.Context(), agent.Spec{Cwd: workdir, Env: map[string]string{claudeConfigDirEnv: home}, PromptMode: agent.PromptModeAutonomous})
			if seed != nil || (err == nil) != trusted {
				t.Errorf("seed = %+v, %v, want no seed and success %v", seed, err, trusted)
			}
		})
	}
}

// TestSeedWorkspaceTrust_DoesNotRelyOnABusyRecord: whoever holds the lock may be
// about to remove an entry that is there now, so it does not count.
func TestSeedWorkspaceTrust_DoesNotRelyOnABusyRecord(t *testing.T) {
	t.Parallel()
	home, workdir := t.TempDir(), t.TempDir()
	path := filepath.Join(home, claudeTrustFileName)
	projects := map[string]any{}
	for _, dir := range trustBoundaryDirs(agent.Spec{Cwd: workdir}) {
		projects[dir] = map[string]any{claudeTrustAcceptedKey: true}
	}
	writeTrustRecord(t, path, projects)
	synctest.Test(t, func(t *testing.T) {
		release, err := lockTrustRecord(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		spec := agent.Spec{Cwd: workdir, Env: map[string]string{claudeConfigDirEnv: home}, Interactive: &agent.InteractiveSpec{}, Attendance: agent.AttendanceUnattended}
		if seed, err := seedWorkspaceTrust(t.Context(), spec); seed != nil || !errors.Is(err, agent.ErrWorkspaceTrustNotRecorded) {
			t.Errorf("seed = %+v, %v; want a refusal", seed, err)
		}
	})
}

// breakTrustRecord makes every write of the trust record fail with the
// returned error, and collects what is logged.
func breakTrustRecord(t *testing.T) (*bytes.Buffer, error) {
	t.Helper()
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	broken := errors.New("broken")
	renameTrustRecord = func(string, string) error { return broken }
	t.Cleanup(func() {
		slog.SetDefault(before)
		renameTrustRecord = os.Rename
	})
	return &logged, broken
}

// TestSpawnInteractive_UnansweredNeedsItsTrustEntry: a headless or unattended
// session whose trust entry cannot be written is not started, the error says
// why, a warning is logged and no file stays behind. A cancelled start,
// attended or not, does not wait for the lock.
func TestSpawnInteractive_UnansweredNeedsItsTrustEntry(t *testing.T) {
	logged, broken := breakTrustRecord(t)
	for name, tc := range map[string]struct {
		cancelAfter, wantAfter time.Duration
		freeLock               bool
		mode                   agent.PromptSessionMode
		attendance             agent.Attendance
		wantErr                error
		wantRefused            bool
	}{
		"busy lock":                {cancelAfter: time.Hour, wantAfter: trustSeedWait, mode: agent.PromptModeAutonomous, wantErr: context.DeadlineExceeded, wantRefused: true},
		"failed write":             {cancelAfter: time.Hour, freeLock: true, mode: agent.PromptModeAutonomous, wantErr: broken, wantRefused: true},
		"unattended, busy lock":    {cancelAfter: time.Hour, wantAfter: trustSeedWait, mode: agent.PromptModeHumanControlled, attendance: agent.AttendanceUnattended, wantErr: context.DeadlineExceeded, wantRefused: true},
		"unattended, failed write": {cancelAfter: time.Hour, freeLock: true, attendance: agent.AttendanceUnattended, wantErr: broken, wantRefused: true},
		"cancelled start":          {cancelAfter: 3 * time.Second, wantAfter: 3 * time.Second, mode: agent.PromptModeAutonomous, wantErr: context.Canceled},
		"cancelled attended start": {cancelAfter: 3 * time.Second, wantAfter: 3 * time.Second, mode: agent.PromptModeHumanControlled, wantErr: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			home, workdir, temp := t.TempDir(), t.TempDir(), t.TempDir()
			p := newFakeInteractiveProvider(t, `: > "$PWD/started"`)
			t.Setenv("TMPDIR", temp)
			synctest.Test(t, func(t *testing.T) {
				release, err := lockTrustRecord(t.Context(), filepath.Join(home, claudeTrustFileName))
				if err != nil {
					t.Fatal(err)
				}
				if tc.freeLock {
					release()
				} else {
					defer release()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				defer time.AfterFunc(tc.cancelAfter, cancel).Stop()
				start := time.Now()
				h, err := p.Spawn(ctx, agent.Spec{
					Cwd: workdir, Env: map[string]string{claudeConfigDirEnv: home},
					PromptMode: tc.mode, Attendance: tc.attendance,
					Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
					MCPServers:  []agent.MCPServerConfig{{Name: "test", Command: "/bin/true"}},
				})
				if took := time.Since(start); h != nil || took != tc.wantAfter {
					t.Errorf("Spawn = %v after %v, want no session after %v", h, took, tc.wantAfter)
				}
				for _, want := range []error{agent.ErrSpawnFailed, tc.wantErr} {
					if !errors.Is(err, want) {
						t.Errorf("Spawn error = %v, want it to be %v", err, want)
					}
				}
				if got := errors.Is(err, agent.ErrWorkspaceTrustNotRecorded); got != tc.wantRefused {
					t.Errorf("Spawn error = %v, refused for its trust entry = %v, want %v", err, got, tc.wantRefused)
				}
			})
			if _, err := os.Stat(filepath.Join(workdir, "started")); !os.IsNotExist(err) {
				t.Errorf("the session was started: %v", err)
			}
			if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
				t.Errorf("the refused start left %v, %v", left, err)
			}
			if got := strings.Contains(logged.String(), "the session is not started"); got != tc.wantRefused {
				t.Errorf("warning logged = %v, want %v; log: %s", got, tc.wantRefused, logged.String())
			}
		})
	}
}

// TestSpawnInteractive_AttendedStartsWithoutItsTrustEntry: a session that a
// person can answer starts although its trust entry cannot be written, and a
// warning is logged. Autonomous alone does not make it headless, and neither a
// missing nor an unknown attendance makes it unattended.
func TestSpawnInteractive_AttendedStartsWithoutItsTrustEntry(t *testing.T) {
	logged, _ := breakTrustRecord(t)
	const warning = "the session may wait at the trust question"
	for name, spec := range map[string]agent.Spec{
		"human controlled, no attendance": {PromptMode: agent.PromptModeHumanControlled},
		"no mode, marked as autonomous":   {Autonomous: true},
		"attended":                        {PromptMode: agent.PromptModeHumanControlled, Attendance: agent.AttendanceAttended},
		"unknown attendance":              {PromptMode: agent.PromptModeHumanControlled, Attendance: "sometimes"},
		"attendance in the wrong case":    {PromptMode: agent.PromptModeHumanControlled, Attendance: "Unattended"},
	} {
		spec.Env = map[string]string{claudeConfigDirEnv: t.TempDir()}
		spec.Cwd = t.TempDir()
		spec.Interactive = &agent.InteractiveSpec{Cols: 80, Rows: 24}
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			h, err := newFakeInteractiveProvider(t, `: > "$PWD/started"`).Spawn(t.Context(), spec)
			if err != nil {
				t.Fatalf("Spawn = %v, want a started session", err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })
			for range h.Events() { //nolint:revive // drain until the session ends
			}
			if _, err := os.Stat(filepath.Join(spec.Cwd, "started")); err != nil {
				t.Errorf("the session did not run: %v", err)
			}
			if !strings.Contains(logged.String(), warning) || !strings.Contains(logged.String(), "broken") {
				t.Errorf("log = %s, want the warning with its reason", logged.String())
			}
		})
		t.Run(name+", busy lock", func(t *testing.T) {
			logged.Reset()
			synctest.Test(t, func(t *testing.T) {
				release, err := lockTrustRecord(t.Context(), filepath.Join(spec.Env[claudeConfigDirEnv], claudeTrustFileName))
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				start := time.Now()
				seed, err := seedWorkspaceTrust(t.Context(), spec)
				if took := time.Since(start); seed != nil || err != nil || took != trustSeedWait {
					t.Errorf("seed = %+v, %v after %v, want a start without an entry after %v", seed, err, took, trustSeedWait)
				}
			})
			if !strings.Contains(logged.String(), warning) {
				t.Errorf("log = %s, want the warning", logged.String())
			}
		})
	}
}

// TestClaudeConfigHome_RejectsARelativeOverride proves a relative
// config-home redirect is not resolved against the worker process cwd: the
// CLI resolves its own config home by its own rules, so seeding the
// worker-relative path would silently seed the wrong home and leave the
// session on the modal.
func TestClaudeConfigHome_RejectsARelativeOverride(t *testing.T) {
	t.Setenv(claudeConfigDirEnv, filepath.Join("relative", "config", "home"))
	if home, err := claudeConfigHome(nil); err == nil {
		t.Errorf("claudeConfigHome() = %q, want an error for a relative override — seeding it would miss the CLI's home", home)
	}
	if home, err := claudeConfigHome(map[string]string{claudeConfigDirEnv: "relative"}); err == nil {
		t.Errorf("claudeConfigHome(session relative) = %q, want an error", home)
	}
}

// TestClaudeConfigHome_SessionEnvWins proves the seed targets the config home
// the CHILD reads: the child env is the session's env layer over the parent
// process env, so a session-scoped CLAUDE_CONFIG_DIR must win over the
// parent's. Seeding the parent's home instead would miss the child's record
// and write trust into a config home the session never reads.
func TestClaudeConfigHome_SessionEnvWins(t *testing.T) {
	parent, session := t.TempDir(), t.TempDir()
	t.Setenv(claudeConfigDirEnv, parent)
	if home, err := claudeConfigHome(map[string]string{claudeConfigDirEnv: session}); err != nil || home != session {
		t.Errorf("claudeConfigHome(session) = %q, %v; want %q", home, err, session)
	}
	if home, err := claudeConfigHome(nil); err != nil || home != parent {
		t.Errorf("claudeConfigHome(nil) = %q, %v; want the parent's %q", home, err, parent)
	}
}

// TestTrustBoundaryDirs_NeverSeedsHomeRootOrAncestors proves the seed never
// records the filesystem root, the operator's home, or an ancestor of the
// home — even when the spec names one as its cwd. The CLI honors an
// ancestor's trust entry for directories beneath it and itself never
// persists home trust, so any of these would trust every later session on
// the host, a person's own included. A real worktree under the home stays
// seedable.
func TestTrustBoundaryDirs_NeverSeedsHomeRootOrAncestors(t *testing.T) {
	home := filepath.Join(t.TempDir(), "operator")
	worktree := filepath.Join(home, "worktrees", "session-1")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, broad := range []string{home, filepath.Dir(home), string(filepath.Separator)} {
		dirs := trustBoundaryDirs(agent.Spec{
			Cwd:                 broad,
			RepositoryAuthority: &agent.RepositoryAuthorityPolicy{MutablePaths: []string{broad}},
		})
		if len(dirs) != 0 {
			t.Errorf("trustBoundaryDirs(cwd=%q) = %q; want nothing — a root this broad trusts the whole host", broad, dirs)
		}
	}
	if dirs := trustBoundaryDirs(agent.Spec{Cwd: worktree}); !slices.Contains(dirs, filepath.Clean(worktree)) {
		t.Errorf("trustBoundaryDirs(worktree under home) = %q; want it seeded", dirs)
	}

	cfg := t.TempDir()
	seedWorkspaceTrustForTest(t, agent.Spec{Cwd: home, Env: map[string]string{claudeConfigDirEnv: cfg}})
	if _, err := os.Stat(filepath.Join(cfg, claudeTrustFileName)); !os.IsNotExist(err) {
		t.Errorf("seeding a home-rooted session wrote a trust record (stat err = %v); want none", err)
	}
}

// TestSpawn_Interactive_SeedsWorkspaceTrustFromTheAuthorizedBoundary drives
// the PRODUCTION entry point: an interactive Spawn seeds the trust record
// under an isolated config home for exactly the session's cwd — and for no
// unrelated path. RED proof: remove the seedWorkspaceTrust call from
// spawnInteractive and the record stays absent.
//
// The fake CLI blocks on a gate file until the test has observed the seed,
// so the seed is asserted DURING the session: by the time the child exits,
// the session-end cleanup (see removeSeededTrust) has already removed the
// session's entries again — asserting presence after exit would assert the
// cleanup never ran.
func TestSpawn_Interactive_SeedsWorkspaceTrustFromTheAuthorizedBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir := t.TempDir()
	cfgHome := t.TempDir()
	t.Setenv(claudeConfigDirEnv, cfgHome)
	gate := filepath.Join(t.TempDir(), "gate")

	p := newFakeInteractiveProvider(t, "while [ ! -e "+shellQuote(gate)+" ]; do sleep 0.05; done\n"+captureEnvArgvScript)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	seeded := trustSeededFor(t, cfgHome, workdir)
	if !seeded {
		t.Fatalf("session cwd was not trusted DURING the interactive session (gate closed, seed missing)")
	}
	// Release the child; the session-end cleanup must then remove the
	// session's entries again (asserted below by the cleanup tests — here
	// the gate simply lets the child exit).
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	awaitPTYExit(t, h)
}

// trustSeededFor reports whether the trust record under cfgHome currently
// trusts dir in either of its spellings (unresolved or resolved).
func trustSeededFor(t *testing.T, cfgHome, dir string) bool {
	t.Helper()
	// The seed lands milliseconds after Spawn returns; poll briefly rather
	// than asserting on a single read.
	deadline := time.Now().Add(testlimit.Hang)
	clean := filepath.Clean(dir)
	resolved, _ := filepath.EvalSymlinks(clean)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(cfgHome, claudeTrustFileName))
		if err == nil {
			var record map[string]any
			if json.Unmarshal(raw, &record) == nil {
				projects, _ := record["projects"].(map[string]any)
				if trustedEntry(projects, clean) || (resolved != "" && resolved != clean && trustedEntry(projects, resolved)) {
					return true
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// trustedEntry reports whether projects records dir as trust-accepted.
func trustedEntry(projects map[string]any, dir string) bool {
	entry, _ := projects[dir].(map[string]any)
	accepted, _ := entry["hasTrustDialogAccepted"].(bool)
	return accepted
}

// TestSpawn_Interactive_GatewayBearerRidesTheUnattendedTokenPair drives the
// PRODUCTION entry point for the provider-auth half: an interactive Spawn
// with a translating-gateway binding delivers the session bearer on the
// CLI's unattended token pair (base URL + auth token) while the
// modal-generating key name stays out of the child env entirely — by name
// AND by value. RED proof: revert projectGatewayCredential to merge the
// binding env verbatim and the key name rides the child env.
func TestSpawn_Interactive_GatewayBearerRidesTheUnattendedTokenPair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir := t.TempDir()
	cfgHome := t.TempDir()
	t.Setenv(claudeConfigDirEnv, cfgHome)

	const bearer = "sess-bearer-rides-token-pair"
	p := newFakeInteractiveProvider(t, captureEnvArgvScriptWithToken)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Endpoint: &agent.EndpointBinding{
			Company: agent.CompanyAnthropic,
			Model:   "served-model",
			Host:    agent.HostGateway,
			BaseURL: "http://127.0.0.1:1/v1",
			Env:     map[string]string{gatewayModalKeyName: bearer},
		},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)

	env := readCapturedFile(t, workdir, "env.txt")
	for _, want := range []string{
		"ANTHROPIC_BASE_URL=http://127.0.0.1:1/v1",
		"ANTHROPIC_AUTH_TOKEN=" + bearer,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("captured PTY-child env missing %q; got:\n%s", want, env)
		}
	}
	for _, line := range strings.Split(env, "\n") {
		if value, ok := strings.CutPrefix(line, "ANTHROPIC_API_KEY="); ok && value != "" {
			t.Errorf("modal-generating key name rides the interactive child env with a value: %q", line)
		}
		if strings.Contains(line, bearer) && !strings.HasPrefix(line, "ANTHROPIC_AUTH_TOKEN=") {
			t.Errorf("session bearer rides the child env outside the token pair: %q", line)
		}
	}
	argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
	if got, ok := flagValue(argv, "--model"); !ok || got != "served-model" {
		t.Errorf("--model = %q (present=%v), want the binding model; argv: %q", got, ok, argv)
	}
	// Env-only: the bearer never reaches argv (visible to every local
	// process), the config home the trust seed writes, or any file in the
	// worktree — env.txt is the fake CLI's own capture of its env.
	for _, arg := range argv {
		if strings.Contains(arg, bearer) {
			t.Errorf("session bearer rides argv: %q", arg)
		}
	}
	assertNoFileContains(t, cfgHome, bearer, "")
	assertNoFileContains(t, workdir, bearer, filepath.Join(workdir, "env.txt"))
}

// assertNoFileContains fails when any regular file under root other than
// except carries needle.
func assertNoFileContains(t *testing.T, root, needle, except string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == except {
			return err
		}
		raw, err := os.ReadFile(path) //nolint:gosec // test-owned temp tree
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), needle) {
			t.Errorf("session bearer written to disk at %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

// captureEnvArgvScriptWithToken extends the shared capture script with the
// unattended token pair, so the gateway test can assert the bearer lands on
// the token name and nowhere else.
const captureEnvArgvScriptWithToken = `
printf '%s\n' "$@" > "$PWD/argv.txt"
{
  printf 'ANTHROPIC_BASE_URL=%s\n' "$ANTHROPIC_BASE_URL"
  printf 'ANTHROPIC_AUTH_TOKEN=%s\n' "$ANTHROPIC_AUTH_TOKEN"
  printf 'ANTHROPIC_API_KEY=%s\n' "$ANTHROPIC_API_KEY"
  printf 'CLAUDE_CODE_USE_BEDROCK=%s\n' "$CLAUDE_CODE_USE_BEDROCK"
  printf 'AWS_REGION=%s\n' "$AWS_REGION"
  printf 'CLAUDE_CODE_USE_VERTEX=%s\n' "$CLAUDE_CODE_USE_VERTEX"
  printf 'CLOUD_ML_REGION=%s\n' "$CLOUD_ML_REGION"
} > "$PWD/env.txt"
`

// TestApplyEndpoint_GatewayHostProjectsTokenPairNotKeyName pins the
// projection at the helper level across every bearer spelling a binding may
// carry: the bearer always lands on the unattended token name, the base URL
// always lands beside it, the model always wins, and the modal-generating
// key name never survives — wherever the bearer arrived from.
func TestApplyEndpoint_GatewayHostProjectsTokenPairNotKeyName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		bindingEnv map[string]string
		specEnv    map[string]string
		wantKey    string
	}{
		{name: "token name on the binding", bindingEnv: map[string]string{EnvAuthToken: "tok"}, wantKey: "tok"},
		{name: "key name on the binding is re-homed", bindingEnv: map[string]string{gatewayModalKeyName: "re-homed"}, wantKey: "re-homed"},
		{name: "binding token beats session key", bindingEnv: map[string]string{EnvAuthToken: "binding"}, specEnv: map[string]string{gatewayModalKeyName: "session"}, wantKey: "binding"},
		{name: "session token fills a keyless binding", specEnv: map[string]string{EnvAuthToken: "session"}, wantKey: "session"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := applyEndpoint(agent.Spec{
				Model: "spec-model",
				Env:   tc.specEnv,
				Endpoint: &agent.EndpointBinding{
					Company: agent.CompanyAnthropic,
					Model:   "served-model",
					Host:    agent.HostGateway,
					BaseURL: "http://127.0.0.1:1/v1",
					Env:     tc.bindingEnv,
				},
			})
			if err != nil {
				t.Fatalf("applyEndpoint: %v", err)
			}
			if got.Model != "served-model" {
				t.Errorf("Model = %q, want the binding model", got.Model)
			}
			if got.Env[EnvBaseURL] != "http://127.0.0.1:1/v1" {
				t.Errorf("base URL = %q, want the gateway surface", got.Env[EnvBaseURL])
			}
			if got.Env[EnvAuthToken] != tc.wantKey {
				t.Errorf("token = %q, want %q (env: %v)", got.Env[EnvAuthToken], tc.wantKey, got.Env)
			}
			if _, present := got.Env[gatewayModalKeyName]; present {
				t.Errorf("modal-generating key name survives the projection: %v", got.Env)
			}
		})
	}
}

// TestPickGatewayBearer_IgnoresUnrelatedCredentialNames pins the bearer
// allowlist: only the two bearer spellings are read, so an unrelated
// credential on the layer can never be presented as the session bearer.
// A generic "first non-empty value" fallback would pass every other
// gateway test and silently mis-route the session onto the wrong key.
func TestPickGatewayBearer_IgnoresUnrelatedCredentialNames(t *testing.T) {
	t.Parallel()
	if got := pickGatewayBearer(map[string]string{"SOME_OTHER_KEY": "unrelated"}); got != "" {
		t.Errorf("pickGatewayBearer(unrelated-only) = %q, want empty — unrelated keys must never read as the bearer", got)
	}
	if got := pickGatewayBearer(map[string]string{
		"SOME_OTHER_KEY":    "unrelated",
		gatewayModalKeyName: "re-homed",
	}); got != "re-homed" {
		t.Errorf("pickGatewayBearer(unrelated + key name) = %q, want the bearer spelling to win", got)
	}
}

// TestApplyEndpoint_GatewayHostWithOnlyUnrelatedKeysFailsLoudly proves a
// gateway binding carrying credentials under no bearer spelling fails the
// spawn like the bearer-less case — never by projecting an unrelated key
// onto the token pair.
func TestApplyEndpoint_GatewayHostWithOnlyUnrelatedKeysFailsLoudly(t *testing.T) {
	t.Parallel()
	_, err := applyEndpoint(agent.Spec{
		Endpoint: &agent.EndpointBinding{
			Company: agent.CompanyAnthropic,
			Model:   "served-model",
			Host:    agent.HostGateway,
			BaseURL: "http://127.0.0.1:1/v1",
			Env:     map[string]string{"SOME_OTHER_KEY": "unrelated"},
		},
	})
	if err == nil {
		t.Fatal("applyEndpoint: want error for a gateway binding with no bearer spelling, got nil")
	}
}

// TestApplyEndpoint_GatewayHostWithoutBearerFailsLoudly proves a
// gateway-routed binding with no bearer anywhere fails the spawn instead of
// silently running against the default host — the loud refusal the
// unattended contract requires.
func TestApplyEndpoint_GatewayHostWithoutBearerFailsLoudly(t *testing.T) {
	t.Parallel()
	_, err := applyEndpoint(agent.Spec{
		Endpoint: &agent.EndpointBinding{
			Company: agent.CompanyAnthropic,
			Model:   "served-model",
			Host:    agent.HostGateway,
			BaseURL: "http://127.0.0.1:1/v1",
		},
	})
	if err == nil {
		t.Fatal("applyEndpoint: want error for a bearer-less gateway binding, got nil")
	}
}

// TestApplyEndpoint_GatewayHostRejectsUnroutableSurface proves a gateway
// binding that fails the dispatch-wire shape check (non-loopback over plain
// http here) is refused before it can reach a child — never silently
// stripped.
func TestApplyEndpoint_GatewayHostRejectsUnroutableSurface(t *testing.T) {
	t.Parallel()
	_, err := applyEndpoint(agent.Spec{
		Endpoint: &agent.EndpointBinding{
			Company: agent.CompanyAnthropic,
			Model:   "served-model",
			Host:    agent.HostGateway,
			BaseURL: "http://gateway.example/v1",
			Env:     map[string]string{EnvAuthToken: "tok"},
		},
	})
	if err == nil {
		t.Fatal("applyEndpoint: want error for a non-loopback plain-http gateway surface, got nil")
	}
}
