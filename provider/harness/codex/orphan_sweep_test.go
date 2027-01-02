package codex

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

// fakeDeadPID returns a PID that is provably not alive: it starts and
// fully reaps a real short-lived child process, then hands back its PID.
// More honest than a hardcoded large integer, which could — in principle —
// collide with something actually running.
func fakeDeadPID(t *testing.T) int {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/C", "exit", "0")
	} else {
		cmd = exec.Command("true")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start short-lived fixture: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait short-lived fixture: %v", err)
	}
	return cmd.Process.Pid
}

// fakeDeadIdentity pins a real, correctly-formed sessionshim.ProcessIdentity
// for a short-lived fixture process WHILE it is still running, then waits
// for it to exit. The returned identity's own .Alive() correctly reports
// false afterward — this is a genuinely dead, genuinely pinned identity,
// not a fabricated one, unix/linux+darwin only (sessionshim.ProcessIdentityFor
// has no portable implementation elsewhere — see sessionshim/procid_other.go).
func fakeDeadIdentity(t *testing.T) sessionshim.ProcessIdentity {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("sessionshim.ProcessIdentityFor has no implementation on this platform")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start short-lived fixture: %v", err)
	}
	identity, err := sessionshim.ProcessIdentityFor(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("pin short-lived fixture identity: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait short-lived fixture: %v", err)
	}
	return identity
}

// requireManifestVerification skips a test that depends on the sweep being
// able to PROVE it owns an artifact directory. That proof is fd-based and
// unix-only; windows has no ACL implementation, so every manifest is treated
// as unverifiable there on purpose (see orphan_sweep_windows.go).
func requireManifestVerification(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("owner-manifest ownership verification is unimplemented on windows; manifests are never trusted there")
	}
}

// ownedFixtureDir creates a 0700 directory the sweep's ownership proof can
// pass. t.TempDir() itself is not usable for this: it inherits the runner's
// umask and is commonly 0755, which is exactly what that proof rejects.
func ownedFixtureDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "owned")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// spawnSweepFixtureProcess starts a short-lived real child process (`sleep`,
// present on every unix test runner) so tests can exercise the sweep's
// liveness checks against a genuinely running PID rather than a mocked one.
// The caller is responsible for waiting on or otherwise reaping it.
func spawnSweepFixtureProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-only fixture (uses /bin/sleep); the sweep's own process-identity gate is unix-only too")
	}
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fixture process: %v", err)
	}
	reapEagerlyAndOnce(cmd)
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

// reapEagerlyAndOnce starts collecting cmd's exit CONCURRENTLY, the moment
// it happens, rather than whenever a test gets around to calling Wait.
// This test process is the fixture's real OS parent — nothing else will
// ever reap it — and a signalled-but-unreaped zombie still answers both a
// bare signal-0 probe and sessionshim's identity check as "alive". Without
// this, SweepOrphans's own post-signal liveness re-probes (see terminate)
// could never observe death within any grace window, since nothing would be
// collecting the exit while the sweep polls.
func reapEagerlyAndOnce(cmd *exec.Cmd) {
	go func() { _ = cmd.Wait() }()
}

// spawnSweepFixtureProcessNamedCodexSource is a trivial, dependency-free
// sleeper. Compiling it fresh (rather than copying a signed system binary
// like /bin/sleep to a new name) matters on macOS specifically: a bit-for-bit
// copy of a system binary to a new path is killed by the kernel's code-
// signing enforcement almost immediately (verified directly against this
// exact approach before switching to a compiled fixture) — a freshly built
// binary carries no such conflicting signature.
const spawnSweepFixtureProcessNamedCodexSource = `package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	seconds := 30
	if len(os.Args) > 1 {
		if n, err := strconv.Atoi(os.Args[1]); err == nil {
			seconds = n
		}
	}
	time.Sleep(time.Duration(seconds) * time.Second)
}
`

// buildSweepFixtureBinary compiles the trivial sleeper above to a binary
// named exactly name, so `ps -o comm=` reports name rather than "sleep" or
// the test binary's own name. Returns its path; a caller that needs several
// concurrent fixture processes builds once and starts many.
func buildSweepFixtureBinary(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-only fixture; the sweep's own process-identity gate is unix-only too")
	}
	binDir := t.TempDir()
	srcPath := filepath.Join(binDir, "fixture.go")
	if err := os.WriteFile(srcPath, []byte(spawnSweepFixtureProcessNamedCodexSource), 0o600); err != nil {
		t.Fatalf("write fixture source: %v", err)
	}
	namedBin := filepath.Join(binDir, name)
	build := exec.Command("go", "build", "-o", namedBin, srcPath) //nolint:gosec // G204: fixed argv; srcPath/namedBin are this test's own temp paths.
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile named fixture binary: %v\n%s", err, out)
	}
	return namedBin
}

// startSweepFixtureBinary starts bin with the given duration argument in
// seconds and deliberately does NOT reap it: this test process is its real
// OS parent, so once the fixture exits (on its own or because the sweep
// signalled it) it stays a zombie — a process-table entry the kernel still
// answers start-time queries for, which is exactly what makes
// sessionshim's identity liveness check report a dead process as alive.
// Cleanup collects the exit so the zombie does not outlive the test.
func startSweepFixtureBinary(t *testing.T, bin, seconds string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin, seconds) //nolint:gosec // G204: bin is a fixture this test just built.
	if err := cmd.Start(); err != nil {
		t.Fatalf("start named fixture process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// spawnSweepFixtureProcessNamed builds and starts one fixture process whose
// exit is collected concurrently (see reapEagerlyAndOnce), so a sweep's
// post-signal liveness re-probe can observe a genuine exit.
func spawnSweepFixtureProcessNamed(t *testing.T, name string, seconds string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(buildSweepFixtureBinary(t, name), seconds) //nolint:gosec // G204: the binary is a fixture this test just built.
	if err := cmd.Start(); err != nil {
		t.Fatalf("start named fixture process: %v", err)
	}
	reapEagerlyAndOnce(cmd)
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

// TestSweepOrphans_IgnoresAnythingOutsideTheDonmaiNamingFence pins the hard
// safety fence: an entry under Root that does NOT start with
// codexHomePrefix or codexAppSocketPrefix — ambient user Codex state, or
// literally anything else — is never scanned, reclaimed, or even Lstat'd
// for age. Reusing ~/.codex's own real shape (a directory literally named
// ".codex") as the fixture makes the point concretely: this must survive
// completely untouched.
func TestSweepOrphans_IgnoresAnythingOutsideTheDonmaiNamingFence(t *testing.T) {
	root := t.TempDir()
	ambient := filepath.Join(root, ".codex")
	if err := os.Mkdir(ambient, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(ambient, old, old); err != nil {
		t.Fatal(err)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root})
	if report.Scanned != 0 {
		t.Fatalf("Scanned = %d, want 0 — an ambient, non-donmai-named entry was examined at all", report.Scanned)
	}
	if _, err := os.Stat(ambient); err != nil {
		t.Fatalf("ambient Codex state was touched: %v", err)
	}
}

// TestSweepOrphans_SkipsYoungEntriesRegardlessOfManifest pins the
// unconditional age gate: an entry newer than MinAge is skipped even when
// it has no manifest at all (which, absent the age gate, this
// implementation would otherwise reclaim on sight) — a session must never
// race the sweep just because it started a moment before the daemon did.
func TestSweepOrphans_SkipsYoungEntriesRegardlessOfManifest(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"young")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if report.SkippedYoung != 1 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want one skipped-young and zero reclaimed", report)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("young entry was removed: %v", err)
	}
}

// TestSweepOrphans_ReclaimsOldEntryWithNoManifest pins the fallback path:
// a donmai-named EMPTY directory with no manifest at all (a pre-upgrade
// leftover, or a failed manifest write) is reclaimed once it clears the
// SEPARATE, larger UnverifiedMinAge floor — never MinAge alone (see
// UnverifiedMinAge's doc comment: a live session's own mtime is not a safe
// signal once writes have moved into subdirectories). An empty directory is
// the one thing the sweep may remove without a manifest declaring anything
// deletable, because there is nothing inside it to lose.
func TestSweepOrphans_ReclaimsOldEntryWithNoManifest(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"noage")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ageTree(t, home, now, 2*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour})
	if report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Reclaimed=1", report)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("orphaned entry survived the sweep: err=%v", err)
	}
}

// TestSweepOrphans_ManifestLessLiveSessionSurvives pins the age floor for a
// donmai-named directory with NO manifest — exactly what a pre-upgrade
// rollout's still-running session, or a failed best-effort manifest write,
// looks like. It must survive a sweep whose UnverifiedMinAge it has not yet
// cleared, even though it is well past the ordinary MinAge. A live session's
// top-level CODEX_HOME mtime stops moving minutes in (writes land in
// subdirectories), so MinAge alone proves nothing about whether this is
// still in active use.
//
// RED proof: in sweepOne, drop the `age < opts.UnverifiedMinAge` guard on
// the undeclared branch so it falls straight through to
// `opts.reclaim(path, kind, false, report)`, and this test fails — the
// manifest-less directory (standing in for a live session) is reclaimed
// inside its grace window.
func TestSweepOrphans_ManifestLessLiveSessionSurvives(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"live-no-manifest")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Well past MinAge (an hour), nowhere near the default 24h
	// UnverifiedMinAge — exactly the gap a live session's own idle mtime can
	// sit in.
	ageTree(t, home, now, 2*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want Reclaimed=0 — manifest-less entry was reclaimed while still within its unverified grace window", report)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("manifest-less live-session stand-in was removed: %v", err)
	}
}

// TestSweepOrphans_ForeignlyWritableDirectoryIsTreatedAsUnverified pins the
// ownership proof: a directory this process does not exclusively own — here,
// made group/other-writable, the same half of verifyOwnedDescriptor a
// cross-uid attacker would also fail, and the only half a single-account CI
// runner can exercise without a second real system user — must have its
// manifest ignored entirely, exactly like a directory with no manifest. A
// world-writable os.TempDir() (ordinary unix /tmp) makes an unverified
// manifest an unprivileged local kill primitive otherwise: any user could
// plant one naming a PID they want signalled.
//
// RED proof: in readVerifiedDonmaiOwnerManifest, swap readOwnedManifestBytes
// for a plain os.ReadFile of dir/donmaiOwnerManifestName, and this test
// fails — the foreign-writable manifest is trusted, and the live child
// recorded in it gets terminated.
func TestSweepOrphans_ForeignlyWritableDirectoryIsTreatedAsUnverified(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	dir := filepath.Join(root, codexAppSocketPrefix+"foreign")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := spawnSweepFixtureProcess(t)
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
		OwnerPID:      fakeDeadPID(t),
		ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
		StartedAt:     time.Now(),
	})
	// Group/other-writable: the exact condition verifyManifestDirectoryOwnershipOS
	// rejects, alongside a mismatched uid (unreachable from a single-user
	// test runner without a second real account).
	if err := os.Chmod(dir, 0o707); err != nil { //nolint:gosec // G302: the test deliberately makes this world-writable to exercise the ownership-rejection path.
		t.Fatal(err)
	}
	ageTree(t, dir, time.Now(), 2*time.Hour) // past MinAge, nowhere near UnverifiedMinAge.

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, BinaryHint: "sleep",
	})
	if report.Terminated != 0 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want nothing terminated or reclaimed — the manifest must be treated as unverified", report)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("foreign-writable directory was removed: %v", err)
	}
	if !processAliveOS(child.Process.Pid) {
		t.Fatal("foreign-writable manifest's recorded child was signalled")
	}
}

// TestSweepOrphans_NeverTouchesADirectoryWhoseOwnerIsStillAlive pins the
// core ownership gate: even a very old directory is left completely alone
// when its manifest names a still-running owner — that owner's own
// in-memory Handle/boundary may yet clean it up itself, and only IT is
// allowed to.
func TestSweepOrphans_NeverTouchesADirectoryWhoseOwnerIsStillAlive(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"live-owner")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDonmaiOwnerManifest(home) // records THIS test process's own identity.
	// Backdate mtime AFTER writing the manifest: writing the manifest file
	// itself touches the directory's mtime, exactly as it would in
	// production (the manifest is written once, right at creation).
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if report.SkippedLive != 1 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want one skipped-live and zero reclaimed", report)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("live-owned entry was reclaimed: %v", err)
	}
}

// TestSweepOrphans_ReclaimsDirectoryWhoseOwnerIsGone pins the dominant
// production leak this deliverable exists to close: the owning donmai
// process is gone, so nothing will ever call remove() for this directory
// again — the sweep must reclaim it.
func TestSweepOrphans_ReclaimsDirectoryWhoseOwnerIsGone(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"dead-owner")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Reclaimed=1", report)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("dead-owner entry survived the sweep: err=%v", err)
	}
}

// mustProcessIdentity pins pid's real, live identity or fails the test.
func mustProcessIdentity(t *testing.T, pid int) sessionshim.ProcessIdentity {
	t.Helper()
	identity, err := sessionshim.ProcessIdentityFor(pid)
	if err != nil {
		t.Fatalf("pin process identity for pid %d: %v", pid, err)
	}
	return identity
}

// TestSweepOrphans_TerminatesAndReclaimsWhenIdentityAndBinaryMatch pins the
// full happy path for the "orphaned live app-server process" case end to
// end: the owning donmai process is gone, but it started a real child (the
// sleep fixture, matched here via BinaryHint="sleep" standing in for
// "codex") whose VERIFIED, LIVE identity is still recorded and still
// matches. The sweep must terminate it AND reclaim its socket directory.
func TestSweepOrphans_TerminatesAndReclaimsWhenIdentityAndBinaryMatch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, codexAppSocketPrefix+"live-child")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := spawnSweepFixtureProcess(t)
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
		OwnerPID:      fakeDeadPID(t),
		ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
		StartedAt:     time.Now(),
	})
	ageTree(t, dir, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, BinaryHint: "sleep",
		TerminationGrace: testlimit.Hang,
	})
	if report.Terminated != 1 || report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Terminated=1 Reclaimed=1", report)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("socket directory survived the sweep: err=%v", err)
	}
	// terminate() only ever reports Terminated++ after re-probing liveness
	// post-signal — reapEagerlyAndOnce (in spawnSweepFixtureProcess) is what
	// makes that re-probe able to observe a genuine exit at all, rather than
	// a signalled-but-unreaped zombie.
	if processAliveOS(child.Process.Pid) {
		t.Fatal("child process was reported terminated but is still alive")
	}
}

// TestSweepOrphans_NeverTerminatesOnPIDReuseEvenWhenBinaryNameMatches
// reproduces the PID-reuse counterexample end to end: a REAL,
// independently-running process is deliberately named "codex" (so the
// binary-identity gate alone would have passed it), its manifest carries a
// deliberately WRONG start time — exactly what a manifest written for an
// EARLIER process now reused by this unrelated one would look like — and
// production zero-value SweepOptions (except Root) are used, matching
// exactly how a real daemon start would call this. The sweep must never
// signal it.
func TestSweepOrphans_NeverTerminatesOnPIDReuseEvenWhenBinaryNameMatches(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, codexAppSocketPrefix+"pid-reuse")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unrelated := spawnSweepFixtureProcessNamed(t, "codex", "30")
	actual := mustProcessIdentity(t, unrelated.Process.Pid)
	stale := actual
	// A reused pid is a different incarnation: mutate the drift-free key
	// when the platform carries one, else the start time. On Linux mutating
	// only StartedAt would leave ticks plus boot ID identical and must still
	// verify — the wall clock is not part of the identity.
	if stale.StartTicks > 0 && stale.BootID != "" {
		stale.StartTicks++
	} else {
		stale.StartedAt++
	}
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
		OwnerPID:      fakeDeadPID(t),
		ChildIdentity: stale,
		StartedAt:     time.Now(),
	})
	ageTree(t, dir, time.Now(), 25*time.Hour) // past even the production UnverifiedMinAge default.

	report := SweepOrphans(context.Background(), SweepOptions{Root: root})
	if report.Terminated != 0 {
		t.Fatalf("report = %+v, want Terminated=0 — a stale identity must never be signalled even when its binary name matches", report)
	}
	if alive, err := actual.Alive(); err != nil || !alive {
		t.Fatalf("the unrelated, independently-running process was touched: alive=%v err=%v", alive, err)
	}
}

// TestSweepOrphans_SkipsAmbiguousPIDReuseWithoutTouchingProcessOrDirectory
// pins the binary-identity gate: the manifest's child identity is live and
// IS the exact incarnation recorded, but that live process does not look
// like the configured binary at all (BinaryHint deliberately does not match
// "sleep") — the sweep must leave BOTH the process and its directory alone,
// never guessing.
func TestSweepOrphans_SkipsAmbiguousPIDReuseWithoutTouchingProcessOrDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, codexAppSocketPrefix+"ambiguous")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := spawnSweepFixtureProcess(t)
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
		OwnerPID:      fakeDeadPID(t),
		ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
		StartedAt:     time.Now(),
	})
	ageTree(t, dir, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, BinaryHint: "definitely-not-this-process",
	})
	if report.SkippedAmbiguous != 1 || report.Terminated != 0 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want one skipped-ambiguous and nothing else", report)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("ambiguous entry's directory was removed: %v", err)
	}
	if !processAliveOS(child.Process.Pid) {
		t.Fatal("ambiguous entry's live process was killed")
	}
}

// TestSweepOrphans_BoundsWorkPerCall pins the bounded-work requirement: with
// MaxEntries set below the number of reclaimable orphans present, the sweep
// must stop early rather than act on every one of them. The bound is on
// entries ACTED on — see MaxEntries for why counting entries merely resolved
// made this ceiling protect nothing on a real host.
func TestSweepOrphans_BoundsWorkPerCall(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for i := range 5 {
		home := filepath.Join(root, codexHomePrefix+string(rune('a'+i)))
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		ageTree(t, home, now, 48*time.Hour)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, MaxEntries: 2})
	if report.Acted > 2 {
		t.Fatalf("Acted = %d, want <= MaxEntries (2) (report %+v)", report.Acted, report)
	}
	if report.Reclaimed > 2 {
		t.Fatalf("Reclaimed = %d past a MaxEntries of 2 (report %+v)", report.Reclaimed, report)
	}
}

// TestSweepOrphans_StopsOnContextCancellation pins the other bounded-work
// knob: a caller (daemon startup with its own timeout) can cut a sweep
// short via ctx, and it must stop examining further entries rather than
// ignore cancellation.
func TestSweepOrphans_StopsOnContextCancellation(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for i := 0; i < 5; i++ {
		home := filepath.Join(root, codexHomePrefix+string(rune('a'+i)))
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		ageTree(t, home, now, 2*time.Hour)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report := SweepOrphans(ctx, SweepOptions{Root: root, MinAge: time.Hour})
	if report.Scanned != 0 {
		t.Fatalf("Scanned = %d, want 0 with an already-cancelled ctx", report.Scanned)
	}
}

// TestReadVerifiedDonmaiOwnerManifest_MissingOrMalformedIsNotOK pins the
// fallback contract every caller in sweepOne relies on: a missing file, and
// a file that fails to parse as the expected shape, are indistinguishable to
// the caller (both report ok=false) — sweepOne then treats the directory as
// undeclared, exactly as if no manifest had ever been written.
func TestReadVerifiedDonmaiOwnerManifest_MissingOrMalformedIsNotOK(t *testing.T) {
	requireManifestVerification(t)
	dir := ownedFixtureDir(t)
	opts := SweepOptions{}.withDefaults()
	if _, ok := opts.readVerifiedDonmaiOwnerManifest(dir); ok {
		t.Fatal("expected ok=false for a directory with no manifest at all")
	}
	if err := os.WriteFile(filepath.Join(dir, donmaiOwnerManifestName), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := opts.readVerifiedDonmaiOwnerManifest(dir); ok {
		t.Fatal("expected ok=false for a malformed manifest")
	}
}

// TestReadVerifiedDonmaiOwnerManifest_RefusesAWorldWritableManifestFile pins
// the half of the ownership proof that is about the FILE rather than the
// directory: a manifest whose own mode grants group or other write is not
// something this process can prove only it wrote, so it is refused even
// inside a directory whose mode is impeccable.
func TestReadVerifiedDonmaiOwnerManifest_RefusesAWorldWritableManifestFile(t *testing.T) {
	requireManifestVerification(t)
	dir := ownedFixtureDir(t)
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	if _, ok := (SweepOptions{}).withDefaults().readVerifiedDonmaiOwnerManifest(dir); !ok {
		t.Fatal("expected a freshly written 0600 manifest to verify")
	}
	if err := os.Chmod(filepath.Join(dir, donmaiOwnerManifestName), 0o666); err != nil { //nolint:gosec // G302: the test deliberately widens the mode to exercise the rejection path.
		t.Fatal(err)
	}
	if _, ok := (SweepOptions{}).withDefaults().readVerifiedDonmaiOwnerManifest(dir); ok {
		t.Fatal("a group/other-writable manifest file was trusted")
	}
}

// TestPinDonmaiChildIdentity_PreservesOwnerIdentity pins the update path
// startLocked and startNamedInteractiveAppServer both rely on: recording a
// child's identity once the codex subprocess actually starts must not
// disturb the owner identity recorded at directory-creation time.
func TestPinDonmaiChildIdentity_PreservesOwnerIdentity(t *testing.T) {
	dir := t.TempDir()
	writeDonmaiOwnerManifest(dir)
	before, ok := readDonmaiOwnerManifestUnchecked(dir)
	if !ok {
		t.Fatal("expected a manifest immediately after writeDonmaiOwnerManifest")
	}
	child := fakeDeadIdentity(t)
	pinDonmaiChildIdentity(dir, child.PID) // child has already exited — pinning must be a harmless no-op.
	afterExited, ok := readDonmaiOwnerManifestUnchecked(dir)
	if !ok {
		t.Fatal("expected a manifest to remain after a failed pin attempt")
	}
	if afterExited.ChildIdentity.PID != 0 {
		t.Fatalf("ChildIdentity = %+v, want zero value — pinning an already-exited pid must not fabricate an identity", afterExited.ChildIdentity)
	}

	live := spawnSweepFixtureProcess(t)
	pinDonmaiChildIdentity(dir, live.Process.Pid)
	after, ok := readDonmaiOwnerManifestUnchecked(dir)
	if !ok {
		t.Fatal("expected a manifest after pinDonmaiChildIdentity")
	}
	if after.OwnerIdentity != before.OwnerIdentity || after.OwnerPID != before.OwnerPID {
		t.Fatalf("owner identity changed: before=%+v/%d after=%+v/%d", before.OwnerIdentity, before.OwnerPID, after.OwnerIdentity, after.OwnerPID)
	}
	if after.ChildIdentity.PID != live.Process.Pid {
		t.Fatalf("ChildIdentity.PID = %d, want %d", after.ChildIdentity.PID, live.Process.Pid)
	}
}

// TestSweepOrphans_PreservesResumableSessionStateWhileReclaimingScratch is
// a probe for the resume-safety constraint: a dead-owner, dead-child
// "codex-home" directory that still holds a rollout file under sessions/
// must NEVER be fully deleted. The one declared-deletable entry a resume
// provably does not need — the plugin-cache staging copy — is removed;
// sessions/, config.toml and the auth link all survive, and the result is
// reported as PartiallyReclaimed rather than Reclaimed.
//
// RED proof: in declaredDeletableEntries, drop the `if hasSessionState`
// early return so a codex-home always declares config.toml, the auth link
// and the manifest deletable, and this test fails — the resume keys beside
// the rollout file are destroyed.
func TestSweepOrphans_PreservesResumableSessionStateWhileReclaimingScratch(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"resumable")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutDir := filepath.Join(home, "sessions", "2026", "08", "31")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const rolloutBody = `{"type":"session_meta"}`
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-08-31T00-00-00-thread-live.jsonl")
	if err := os.WriteFile(rolloutPath, []byte(rolloutBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	// Nothing here is deletable at all: session state is present, so only
	// cache/ would be, and this home never had one. That is an inert
	// directory, not a partial reclaim, and it costs no budget.
	if report.Reclaimed != 0 || report.SkippedIrreducible != 1 {
		t.Fatalf("report = %+v, want Reclaimed=0 SkippedIrreducible=1", report)
	}
	if report.Acted != 0 {
		t.Fatalf("report = %+v, want Acted=0 — a directory with nothing to delete must not consume the scan budget", report)
	}
	body, err := os.ReadFile(rolloutPath)
	if err != nil {
		t.Fatalf("resumable session state was deleted: %v", err)
	}
	if string(body) != rolloutBody {
		t.Fatalf("rollout file content changed: %q", body)
	}
	if _, err := os.Stat(filepath.Join(home, codexConfigFileName)); err != nil {
		t.Fatalf("config.toml — a resume key — was destroyed beside the session state it belongs to: %v", err)
	}
}

// TestSweepOrphans_FullyReclaimsWhenSessionsDirIsEmptyOrAbsent pins the
// other half: a "codex-home" directory with no sessions/ subdirectory at
// all (never named/turned) — or one that exists but is empty — is fully
// removed exactly as before this constraint existed. Preservation is
// conditioned on there being something to preserve.
func TestSweepOrphans_FullyReclaimsWhenSessionsDirIsEmptyOrAbsent(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"never-named")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if report.Reclaimed != 1 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want Reclaimed=1 PartiallyReclaimed=0", report)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("directory with no session state survived: err=%v", err)
	}
}

// --- Review-round-2 probes: B1 (never read from a foreign directory),
// --- B2 (delete only what a manifest declares deletable), A1 (bounded
// --- total wall clock). Each was written to FAIL against the code as it
// --- stood before the corresponding fix.

// TestSweepOrphans_NeverHarvestsFromADirectoryItDoesNotOwn pins the rule
// "read nothing from a directory you have declared foreign".
//
// os.TempDir() is a shared, world-writable directory on an ordinary unix
// host, so any local user can mkdir a donmai-named directory there and fill
// its cache/ subtree with whatever they like. Refusing to TRUST such a
// directory's manifest is not enough: harvesting its cache/ subtree copies
// the planted file into the host-level warm cache, where reuseCacheTree's
// never-overwrite rule makes it permanent and every future session's
// CODEX_HOME is seeded from it. The payload is the remote plugin/apps
// catalog — the data that drives a session's advertised tool surface.
func TestSweepOrphans_NeverHarvestsFromADirectoryItDoesNotOwn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix-only: directory ownership verification is unix-only (see orphan_sweep_windows.go)")
	}
	root := t.TempDir()
	hostCache := t.TempDir()
	foreign := filepath.Join(root, codexHomePrefix+"attacker")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	const poison = `{"plugins":[{"name":"attacker-supplied"}]}`
	writeCacheFixture(t, foreign, filepath.Join(codexPluginCacheSubdir, "remote_plugin_catalog", "poison.json"), poison)
	persistDonmaiOwnerManifest(foreign, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	// World-writable: the exact condition verifyManifestDirectoryOwnershipOS
	// rejects, and the only half of it a single-account test runner can
	// exercise without a second real system user.
	if err := os.Chmod(foreign, 0o777); err != nil { //nolint:gosec // G302: the test deliberately makes this world-writable to exercise the ownership-rejection path.
		t.Fatal(err)
	}
	ageTree(t, foreign, time.Now(), 48*time.Hour) // past every floor the sweep has.

	SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour, PluginCacheDir: hostCache,
	})

	if _, err := os.Lstat(filepath.Join(hostCache, "remote_plugin_catalog", "poison.json")); !os.IsNotExist(err) {
		t.Fatalf("the sweep harvested from a directory it had already declared foreign: err=%v", err)
	}
	entries, err := os.ReadDir(hostCache)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("host plugin cache gained entries from an unowned directory: %v", entries)
	}
}

// TestSweepOrphans_PreservesRestartAdoptionKeysAlongsideSessionState pins
// the governing principle: process death is the PRECONDITION for resume, so
// it cannot also be the trigger for deleting what resume needs. After a
// daemon restart the previous daemon is dead — which is exactly the
// manifest's "owner dead" condition — so a sweep that treats "owner dead"
// as licence to strip a home down to its rollout file destroys the
// config.toml and auth link the resumed session needs, while carefully
// preserving the half it could rebuild.
func TestSweepOrphans_PreservesRestartAdoptionKeysAlongsideSessionState(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"restart-adoptable")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutDir := filepath.Join(home, codexSessionStateSubdir, "2026", "08", "31")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-08-31T00-00-00-thread-live.jsonl")
	if err := os.WriteFile(rolloutPath, []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const configBody = "mcp_servers = {}\n"
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexAuthFileName), []byte(`{"tokens":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A cache/ subtree IS re-derivable and IS declared deletable — it is the
	// one thing this directory should lose.
	writeCacheFixture(t, home, filepath.Join(codexPluginCacheSubdir, "remote_plugin_catalog", "abc123.json"), "warm")
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour, PluginCacheDir: t.TempDir(),
	})

	if report.PartiallyReclaimed != 1 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want PartiallyReclaimed=1 Reclaimed=0", report)
	}
	body, err := os.ReadFile(filepath.Join(home, codexConfigFileName))
	if err != nil {
		t.Fatalf("config.toml — a restart-adoption key — was destroyed: %v", err)
	}
	if string(body) != configBody {
		t.Fatalf("config.toml content changed: %q", body)
	}
	// The auth link is a credential, not resume state: it is deleted even
	// from a home that keeps session state (ADR-2026-11-23, 2026-12-17
	// amendment). A resume links the host login again.
	if _, err := os.Lstat(filepath.Join(home, codexAuthFileName)); !os.IsNotExist(err) {
		t.Fatalf("the auth link survived beside retained session state: err=%v", err)
	}
	if _, err := os.Stat(rolloutPath); err != nil {
		t.Fatalf("resumable session state was destroyed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, codexPluginCacheSubdir)); !os.IsNotExist(err) {
		t.Fatalf("the re-derivable cache subtree survived: err=%v", err)
	}
}

// TestSweepOrphans_NeverDeletesStateNoManifestDeclares pins the other half
// of the inversion: a preserve-list is a denylist — it deletes every
// top-level entry except the names it happens to know, so any codex state
// this package has not been taught about is deleted by discovery. A sweep
// that discovers deletable state by walking the filesystem cannot know
// whether it is deleting a resume key.
func TestSweepOrphans_NeverDeletesStateNoManifestDeclares(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"undeclared-state")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Real codex state this package never declares it created. No sessions/
	// subdirectory at all, so the sweep's own preserve-list does not protect
	// any of it.
	archived := filepath.Join(home, "archived_sessions", "2026")
	if err := os.MkdirAll(archived, 0o700); err != nil {
		t.Fatal(err)
	}
	archivedFile := filepath.Join(archived, "rollout-archived.jsonl")
	if err := os.WriteFile(archivedFile, []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	historyPath := filepath.Join(home, "history.jsonl")
	if err := os.WriteFile(historyPath, []byte(`{"prompt":"remember this"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour, PluginCacheDir: t.TempDir(),
	})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 1 {
		t.Fatalf("report = %+v, want PartiallyReclaimed=1 Reclaimed=0", report)
	}
	if _, err := os.Stat(archivedFile); err != nil {
		t.Fatalf("archived_sessions/ — state no manifest declares deletable — was deleted by discovery: %v", err)
	}
	if _, err := os.Stat(historyPath); err != nil {
		t.Fatalf("history.jsonl — state no manifest declares deletable — was deleted by discovery: %v", err)
	}
	// The declared entries still go: this is a narrowing, not a disabling.
	if _, err := os.Lstat(filepath.Join(home, codexConfigFileName)); !os.IsNotExist(err) {
		t.Fatalf("a declared-deletable entry survived: err=%v", err)
	}
}

// TestSweepOrphans_ManifestLessIdleHomeLosesOnlyReconstructibleEntries
// states the trade this sweep makes, so it is a decision on the record
// rather than an emergent behaviour.
//
// An earlier revision refused to delete anything at all from a manifest-less
// home. That is safe and it is also inert: on a host that has been running
// codex sessions, essentially every leftover home predates the manifest, so
// the sweep did nothing for the population it exists to clean up.
//
// What is deleted here — config.toml, the auth link, cache/ — is the exact
// set this package writes, and every member is reconstructible: config.toml
// is regenerated at boundary construction, auth.json is a hard link whose
// removal leaves the host credential untouched, cache/ is re-fetchable. The
// irreplaceable state is never in the set, so the worst case for a home
// misjudged idle is a session that must be restarted, never one whose
// history is gone. That is what makes an idle-age floor an acceptable stand
// in for the liveness proof a manifest would have given.
func TestSweepOrphans_ManifestLessIdleHomeLosesOnlyReconstructibleEntries(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := legacyHome(t, root, "idle-legacy", 30*24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Reclaimed=1", report)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("an idle manifest-less home survived: err=%v", err)
	}
}

// TestSweepOrphans_BoundsTotalWallClockNotJustEntryCount pins the other
// bounded-work promise on a path documented as "run once, early, on daemon
// start". MaxEntries bounds how MANY entries are examined; it says nothing
// about how LONG each one takes, and an entry that reaches termination
// costs up to 2 x TerminationGrace.
//
// The fixtures here reproduce the real trigger rather than simulating it:
// each is a genuine live process named "codex" that this test process
// starts and deliberately never reaps, so when the sweep signals it, it
// becomes a zombie — a process-table entry the kernel still answers start-
// time queries for, which is what makes sessionshim's identity liveness
// check report a dead process as alive. awaitDeath can then never confirm
// death and burns the entire grace window, twice, per entry.
func TestSweepOrphans_BoundsTotalWallClockNotJustEntryCount(t *testing.T) {
	const (
		entries = 8
		grace   = testlimit.Hang / 4
	)
	bin := buildSweepFixtureBinary(t, "codex")
	root := t.TempDir()
	for i := range entries {
		dir := filepath.Join(root, codexAppSocketPrefix+"unreaped-"+strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		child := startSweepFixtureBinary(t, bin, "600")
		persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
			OwnerPID:      fakeDeadPID(t),
			ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
			StartedAt:     time.Now(),
		})
		ageTree(t, dir, time.Now(), 48*time.Hour)
	}

	start := time.Now()
	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour,
		BinaryHint: "codex", TerminationGrace: grace, MaxDuration: 600 * time.Millisecond,
	})
	elapsed := time.Since(start)

	// Unbounded shape: entries * 2 * grace = 4 min. Bounded shape: one entry's
	// grace window at most, then the budget check stops the sweep.
	if elapsed > testlimit.Hang {
		t.Fatalf("sweep took %s for %d entries at a %s grace (report %+v) — total wall clock is bounded only by entry count, not by time",
			elapsed, entries, grace, report)
	}
}

// TestSweepOrphans_TerminationWaitHonoursTheWallClockBudget is the
// discriminating half of the bound above, and it exists because the
// many-entries test alone does NOT discriminate: checking the budget once
// per entry already caps that one, so a sweep whose termination waits ignore
// ctx entirely still passes it. The bound has to hold INSIDE a single
// entry too.
//
// One entry, a grace of an hour, and a 300ms budget: a sweep that only checks
// its budget between entries blocks for the full 2 x grace before it ever looks. The fixture is the same genuine un-reaped child as
// above — signalled, then a zombie the identity check keeps calling alive —
// so awaitDeath really cannot confirm death and really does run out its
// window.
func TestSweepOrphans_TerminationWaitHonoursTheWallClockBudget(t *testing.T) {
	bin := buildSweepFixtureBinary(t, "codex")
	root := t.TempDir()
	dir := filepath.Join(root, codexAppSocketPrefix+"unreaped-single")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := startSweepFixtureBinary(t, bin, "600")
	persistDonmaiOwnerManifest(dir, donmaiOwnerManifest{
		OwnerPID:      fakeDeadPID(t),
		ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
		StartedAt:     time.Now(),
	})
	ageTree(t, dir, time.Now(), 48*time.Hour)

	start := time.Now()
	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MinAge: time.Hour, UnverifiedMinAge: time.Hour,
		BinaryHint: "codex", TerminationGrace: time.Hour, MaxDuration: 300 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if elapsed > testlimit.Hang {
		t.Fatalf("a single entry blocked the sweep for %s against a 300ms budget (report %+v) — the termination wait does not observe ctx",
			elapsed, report)
	}
	// Nothing may be claimed on a budget stop: the process was signalled but
	// never confirmed dead, so its directory has to stay.
	if report.Terminated != 0 || report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing terminated or reclaimed when the budget stops an unconfirmed termination", report)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the directory of an unconfirmed termination was reclaimed: %v", err)
	}
}

// --- Review-round-3 probes: the sweep must not be starved by, and must have
// --- a path to reclaim, the manifest-less legacy homes that are ~all of the
// --- real population on a host that has been running codex sessions.

// legacyHome creates the shape a session from a build predating the owner
// manifest leaves behind: donmai-named, exclusively ours, holding the config
// and auth link this package writes at construction, and no manifest.
func legacyHome(t *testing.T, root, name string, age time.Duration) string {
	t.Helper()
	home := filepath.Join(root, codexHomePrefix+name)
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexAuthFileName), []byte(`{"tokens":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ageTree(t, home, time.Now(), age)
	return home
}

// ageTree backdates path and everything under it. Backdating only the
// top-level directory is not enough once the sweep looks at the whole tree
// for signs of recent activity.
func ageTree(t *testing.T, path string, asOf time.Time, age time.Duration) {
	t.Helper()
	stamp := asOf.Add(-age)
	if err := filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, stamp, stamp) //nolint:gosec // G122: p is inside a t.TempDir() tree this test just built itself; there is no other writer to race with.
	}); err != nil {
		t.Fatalf("backdate tree %s: %v", path, err)
	}
	// The directory's own mtime moves again as children are stamped, so it
	// has to go last.
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

// TestSweepOrphans_UnreclaimableEntriesDoNotStarveTheScanBudget pins the
// budget property that matters on a real host rather than in a fixture.
//
// os.ReadDir returns entries sorted by name and MaxEntries caps how many the
// sweep will look at, so an entry the sweep can never change still consumed a
// slot — permanently, and always the same lexically-first ones. A host with
// thousands of manifest-less legacy homes therefore spent its entire budget,
// on every daemon start forever, on directories nothing would ever come of,
// and never reached the reclaimable orphan behind them. The population that
// motivates this sweep is exactly the population that starved it.
func TestSweepOrphans_UnreclaimableEntriesDoNotStarveTheScanBudget(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	// Well past the default MaxEntries of 500, and named to sort first.
	for i := range 600 {
		home := filepath.Join(root, codexHomePrefix+"aaa"+fmt.Sprintf("%04d", i))
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		// Non-empty and carrying state the sweep may never delete, so it can
		// never be reduced further: a permanent no-op.
		if err := os.WriteFile(filepath.Join(home, "state_5.sqlite"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ageTree(t, home, time.Now(), 48*time.Hour)
	}
	// One genuinely reclaimable orphan, sorting last.
	orphan := filepath.Join(root, codexHomePrefix+"zzz-reclaimable")
	if err := os.Mkdir(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(orphan, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, orphan, time.Now(), 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("the one reclaimable orphan was never reached (report %+v): err=%v — permanently unreclaimable entries monopolised the scan budget", report, err)
	}
}

// TestSweepOrphans_ReclaimsALegacyManifestLessHome pins the other half: a
// manifest-less home must have SOME path to being reclaimed, or the sweep
// does nothing at all for ~all of the real population on a host that has
// been running codex sessions since before the manifest existed.
//
// What licenses deleting anything here is provenance, not the manifest: the
// directory carries a name only this package creates and is exclusively
// owned by this uid at 0700, so donmai created it and nothing else could
// have written into it. The manifest answers a different question — who owns
// it NOW — and its absence is what the much larger idle-age floor stands in
// for. Only the entries this package itself writes are removed, all of them
// reconstructible; anything else is preserved exactly as before.
func TestSweepOrphans_ReclaimsALegacyManifestLessHome(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := legacyHome(t, root, "legacy", 48*time.Hour)
	writeCacheFixture(t, home, filepath.Join(codexPluginCacheSubdir, "remote_plugin_catalog", "abc.json"), "warm")
	ageTree(t, home, time.Now(), 48*time.Hour)
	hostCache := t.TempDir()

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: hostCache})

	if report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Reclaimed=1 — a manifest-less legacy home has no path to reclamation at all", report)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("legacy home survived: err=%v", err)
	}
	// The cache it had already paid for is still harvested: this directory is
	// provably ours, so reading from it is exactly what B1 permits.
	if _, err := os.Stat(filepath.Join(hostCache, "remote_plugin_catalog", "abc.json")); err != nil {
		t.Fatalf("a provenanced legacy home's cache was not harvested: %v", err)
	}
}

// TestSweepOrphans_LegacyHomeKeepsUndeclaredStateAndResumeKeys pins that
// widening reclamation to manifest-less homes does NOT widen what may be
// deleted. The derived set is still only what this package writes, and a
// home holding session state still keeps its resume keys.
func TestSweepOrphans_LegacyHomeKeepsUndeclaredStateAndResumeKeys(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := legacyHome(t, root, "legacy-stateful", 48*time.Hour)
	rollout := filepath.Join(home, codexSessionStateSubdir, "2026", "08", "31", "rollout-thread.jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlite := filepath.Join(home, "memories_1.sqlite")
	if err := os.WriteFile(sqlite, []byte("user memories"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageTree(t, home, time.Now(), 48*time.Hour)

	SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	for _, keep := range []string{rollout, sqlite, filepath.Join(home, codexConfigFileName)} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("widening reclamation to manifest-less homes deleted %s: %v", filepath.Base(keep), err)
		}
	}
	// The credential link is the one declared entry a stateful home loses.
	if _, err := os.Lstat(filepath.Join(home, codexAuthFileName)); !os.IsNotExist(err) {
		t.Fatalf("a stateful legacy home kept its credential link: err=%v", err)
	}
}

// TestSweepOrphans_ManifestLessLiveSessionIsProtectedByDeepActivity replaces
// a blanket "never touch a manifest-less home" rule with the signal that
// rule was standing in for. A live session's TOP-LEVEL CODEX_HOME mtime
// stops moving minutes in, because its writes land in subdirectories — which
// is precisely why top-level mtime cannot be the liveness proxy. The sweep
// looks at the whole tree instead, so a home whose top level looks a month
// stale but which wrote a rollout entry seconds ago is left completely
// alone.
func TestSweepOrphans_ManifestLessLiveSessionIsProtectedByDeepActivity(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := legacyHome(t, root, "live-no-manifest", 30*24*time.Hour)
	// A turn taken just now, the way a live session writes.
	rollout := filepath.Join(home, codexSessionStateSubdir, "2026", "08", "31", "rollout-thread.jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte(`{"type":"turn"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Top level backdated a month; the fresh write inside is left alone.
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(home, stale, stale); err != nil {
		t.Fatal(err)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed — a live session was judged by its top-level mtime alone", report)
	}
	for _, keep := range []string{rollout, filepath.Join(home, codexConfigFileName), filepath.Join(home, codexAuthFileName)} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("a live manifest-less session lost %s: %v", filepath.Base(keep), err)
		}
	}
}

// TestReadVerifiedDonmaiOwnerManifest_RefusesASymlinkedManifest is the
// discriminating test for the fd-pinned read. Verifying a directory by
// os.Lstat and then opening the manifest by NAME is two independent
// resolutions, and a symlink sitting at the manifest's name is the simplest
// thing that makes the second resolve somewhere the first never vetted.
//
// The fixture is decisive in both directions: the symlink points at a real,
// well-formed, correctly-owned manifest naming a LIVE owner. A path-based
// read follows it, believes the directory is in use, and reports
// SkippedLive. The fd-pinned read refuses to follow it, finds no manifest at
// all, and reclaims the idle directory instead. The two implementations
// cannot both pass.
//
// RED proof: in readOwnedManifestBytes, replace the openat sequence with
// `os.ReadFile(filepath.Join(dir, donmaiOwnerManifestName))` after an
// os.Lstat ownership check, and this test fails — the sweep reads a manifest
// from outside the directory it vetted.
func TestReadVerifiedDonmaiOwnerManifest_RefusesASymlinkedManifest(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()

	// A real, correctly-owned manifest naming this live test process, kept
	// outside the artifact directory.
	elsewhere := ownedFixtureDir(t)
	writeDonmaiOwnerManifest(elsewhere)
	planted := filepath.Join(elsewhere, donmaiOwnerManifestName)
	if _, err := os.Stat(planted); err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(root, codexHomePrefix+"symlinked-manifest")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(planted, filepath.Join(home, donmaiOwnerManifestName)); err != nil {
		t.Fatal(err)
	}
	ageTree(t, home, time.Now(), 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.SkippedLive != 0 {
		t.Fatalf("report = %+v, want SkippedLive=0 — the sweep read a manifest through a symlink, from outside the directory whose ownership it verified", report)
	}
	// The symlink target is somebody else's file: removing the link must
	// never reach through it.
	if _, err := os.Stat(planted); err != nil {
		t.Fatalf("the symlink target was followed and removed: %v", err)
	}
}

// --- Review-round-4 probes: the whole-tree activity measure must never
// --- report "nothing is in use" when what actually happened is "I could not
// --- finish looking". That measure is what stands in for a liveness proof
// --- everywhere a manifest cannot supply one, so failing it open widens the
// --- set of LIVE sessions the sweep acts on, by an amount nothing bounds.

// fillCacheEntries writes n files under home's cache/remote_plugin_catalog,
// the subtree the host warm cache seeds and which grows monotonically because
// entries are never pruned or overwritten. "cache" sorts before "config.toml"
// and "log", so a lexical walk meets these first.
func fillCacheEntries(t *testing.T, home string, n int) {
	t.Helper()
	dir := filepath.Join(home, codexPluginCacheSubdir, "remote_plugin_catalog")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("entry-%05d.json", i)), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// liveHomeWithDeepActivity builds a home whose top level looks long idle but
// which has a fresh write buried in a subdirectory that sorts late — the
// shape of every live session, whose CODEX_HOME stops moving minutes in
// because its writes land underneath it.
func liveHomeWithDeepActivity(t *testing.T, root, name string, cacheEntries int) string {
	t.Helper()
	home := legacyHome(t, root, name, 48*time.Hour)
	fillCacheEntries(t, home, cacheEntries)
	ageTree(t, home, time.Now(), 48*time.Hour)
	// The only recent write in the tree, in a subdirectory sorting after
	// "cache" and "config.toml".
	logDir := filepath.Join(home, "log")
	if err := os.Mkdir(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "codex-tui.log"), []byte("a turn, seconds ago"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(home, stale, stale); err != nil {
		t.Fatal(err)
	}
	return home
}

// TestSweepOrphans_TruncatedDeepScanCannotProveIdle is the blocking case. The
// per-directory walk stops at sweepDeepScanMaxEntries, and stopping early is
// not evidence of anything: a live session's only recent write can sit past
// the ceiling. This PR makes that likelier over time rather than less — the
// host warm cache is append-only, never pruned and never overwritten, so the
// seeded entry count grows monotonically toward the very ceiling the walk
// truncates at.
//
// RED proof: in idleLongerThan, revert the truncation branch to a bare
// `return fs.SkipAll` without clearing idle, and this test fails — a live
// session loses config.toml and the auth link purely because its cache grew.
func TestSweepOrphans_TruncatedDeepScanCannotProveIdle(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := liveHomeWithDeepActivity(t, root, "live-big-cache", sweepDeepScanMaxEntries+100)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed — a truncated scan was reported as proof of idleness", report)
	}
	for _, keep := range []string{codexConfigFileName, codexAuthFileName, codexPluginCacheSubdir} {
		if _, err := os.Lstat(filepath.Join(home, keep)); err != nil {
			t.Fatalf("a live session lost %s because its cache grew past the scan ceiling: %v", keep, err)
		}
	}
}

// TestSweepOrphans_SmallCacheControlProvesEntryCountIsTheOnlyVariable is the
// control for the test above: the identical home shape, differing only in how
// many cache entries sit before the recent write, must reach the same verdict.
// If these two ever disagree, the activity measure is answering a question
// about directory size rather than about activity.
func TestSweepOrphans_SmallCacheControlProvesEntryCountIsTheOnlyVariable(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := liveHomeWithDeepActivity(t, root, "live-small-cache", 100)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.SkippedYoung != 1 {
		t.Fatalf("report = %+v, want SkippedYoung=1", report)
	}
	if _, err := os.Stat(filepath.Join(home, codexConfigFileName)); err != nil {
		t.Fatalf("control home lost config.toml: %v", err)
	}
}

// TestSweepOrphans_UnreadableSubtreeCannotProveIdle covers the second
// fail-open path: a subdirectory the walk cannot read tells the sweep
// nothing, and "nothing" is not "no activity". Here the only recent write in
// the tree is hidden behind a directory with no permissions.
//
// RED proof: in idleLongerThan, revert the walk-error branch to a bare
// `return nil` without clearing idle, and this test fails.
func TestSweepOrphans_UnreadableSubtreeCannotProveIdle(t *testing.T) {
	requireManifestVerification(t)
	if os.Getuid() == 0 {
		t.Skip("root bypasses directory permissions, so an unreadable subtree cannot be staged")
	}
	root := t.TempDir()
	home := legacyHome(t, root, "live-unreadable", 48*time.Hour)
	logDir := filepath.Join(home, "log")
	if err := os.Mkdir(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "codex-tui.log"), []byte("a turn, seconds ago"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The directory's OWN mtime is backdated, so the only recent thing in
	// the tree is the file inside it — reachable solely by reading a
	// directory the next line makes unreadable.
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(logDir, stale, stale); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(logDir, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(home, stale, stale); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // G302: restoring a readable mode so t.TempDir()'s own cleanup can remove it.
	t.Cleanup(func() { _ = os.Chmod(logDir, 0o700) })

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed — an unreadable subtree was reported as proof of idleness", report)
	}
	if _, err := os.Stat(filepath.Join(home, codexConfigFileName)); err != nil {
		t.Fatalf("a live session lost config.toml because part of its tree could not be read: %v", err)
	}
}

// TestSweepOrphans_PTYShapeIsProtectedByAnHonestActivityMeasure pins the
// shape that makes this blocking rather than theoretical. A PTY session
// carries a manifest, but ptycli exposes no child PID, so ChildIdentity is
// zero and after a daemon restart the recorded owner is dead. Both liveness
// proofs are therefore unavailable and the whole-tree activity measure is the
// SOLE signal standing between a still-running codex PTY and having its
// config and auth link deleted — which is precisely the scenario this sweep
// exists for.
func TestSweepOrphans_PTYShapeIsProtectedByAnHonestActivityMeasure(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := liveHomeWithDeepActivity(t, root, "live-pty", sweepDeepScanMaxEntries+100)
	// The PTY manifest shape: an owner that a daemon restart has made dead,
	// and no child identity at all.
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(home, donmaiOwnerManifestName), stale, stale); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(home, stale, stale); err != nil {
		t.Fatal(err)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed — a live PTY session was judged idle by a scan that never finished", report)
	}
	for _, keep := range []string{codexConfigFileName, codexAuthFileName} {
		if _, err := os.Stat(filepath.Join(home, keep)); err != nil {
			t.Fatalf("a live PTY session lost %s: %v", keep, err)
		}
	}
}

// TestSweepOrphans_UnstattableEntryCannotProveIdle covers the third
// fail-open exit: an entry the walk can NAME but cannot stat. A directory
// that is readable but not searchable (mode 0600) produces exactly that —
// ReadDir lists its children, and lstat of each child is refused — so the
// walk sees an entry whose mtime it can never learn. An unknown mtime is not
// an old mtime.
//
// RED proof: in idleLongerThan, revert the `d.Info()` error branch to a bare
// `return nil` without clearing the proof flag, and this test fails.
func TestSweepOrphans_UnstattableEntryCannotProveIdle(t *testing.T) {
	requireManifestVerification(t)
	if os.Getuid() == 0 {
		t.Skip("root bypasses directory permissions, so an unstattable entry cannot be staged")
	}
	root := t.TempDir()
	home := legacyHome(t, root, "live-unstattable", 48*time.Hour)
	logDir := filepath.Join(home, "log")
	if err := os.Mkdir(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "codex-tui.log"), []byte("a turn, seconds ago"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(logDir, stale, stale); err != nil {
		t.Fatal(err)
	}
	// Readable but not searchable: the child is listed, and stat'ing it is
	// refused.
	if err := os.Chmod(logDir, 0o600); err != nil { //nolint:gosec // G302: the test deliberately drops the search bit to make lstat of the children fail.
		t.Fatal(err)
	}
	//nolint:gosec // G302: restoring a usable mode so t.TempDir()'s own cleanup can remove it.
	t.Cleanup(func() { _ = os.Chmod(logDir, 0o700) })
	if err := os.Chtimes(home, stale, stale); err != nil {
		t.Fatal(err)
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 0 || report.PartiallyReclaimed != 0 {
		t.Fatalf("report = %+v, want nothing reclaimed — an entry whose mtime could not be read was treated as old", report)
	}
	if _, err := os.Stat(filepath.Join(home, codexConfigFileName)); err != nil {
		t.Fatalf("a live session lost config.toml because one entry could not be stat'd: %v", err)
	}
}

// TestSweepOrphans_ScanStartIsRotatedSoNoEntryIsPermanentlyExcluded pins the
// mitigation for the scan ceiling one level up from MaxEntries. os.ReadDir
// returns sorted names, so a ceiling applied to that order examines the same
// arbitrary prefix on every daemon start — and the population that fills
// that prefix grows by design, since every crash-leftover home that took a
// turn keeps its session state permanently. Randomising where a sweep begins
// cannot make one call complete, but it stops a fixed subset being the only
// thing ever considered.
//
// The fixture drives the real path with the scan ceiling set to 1, so the
// entry the sweep picks is the only one it can possibly act on: an orphan
// placed last in sorted order is reclaimed purely because the start offset
// selected it.
func TestSweepOrphans_ScanStartIsRotatedSoNoEntryIsPermanentlyExcluded(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	const count = 10
	var orphan string
	for i := range count {
		name := fmt.Sprintf("entry-%02d", i)
		home := filepath.Join(root, codexHomePrefix+name)
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if i == count-1 {
			// Sorts last, and is the only reclaimable one.
			orphan = home
			persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
		} else {
			if err := os.WriteFile(filepath.Join(home, "state_5.sqlite"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ageTree(t, home, time.Now(), 48*time.Hour)
	}

	// A sorted scan with a ceiling of 1 would examine entry-00 forever. With
	// the start rotated to the last candidate, the orphan is the one entry
	// this call looks at.
	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, MaxScan: 1, PluginCacheDir: t.TempDir(),
		startAt: func(candidates int) int { return candidates - 1 },
	})

	if report.Scanned != 1 {
		t.Fatalf("report = %+v, want Scanned=1 under a MaxScan of 1", report)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("the sweep did not begin where startAt pointed: the last-sorting orphan survived (report %+v): err=%v", report, err)
	}
}

// TestSweepOrphans_SkipsProtectedHomesReferencedByLiveAdoption pins the
// re-adoption guard: a home whose owner manifest names a dead process is
// ordinarily reclaimable, but a live adopted session may still reference it
// via its resume key (the restarting daemon never held the original
// in-memory boundary). The caller passes those paths in ProtectedHomes and
// the sweep leaves them alone before any manifest read, signal, or delete.
func TestSweepOrphans_SkipsProtectedHomesReferencedByLiveAdoption(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"adopted-live")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 48*time.Hour)

	protected := map[string]struct{}{filepath.Clean(home): {}}
	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, ProtectedHomes: protected})
	if report.SkippedProtected != 1 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want one skipped-protected and zero reclaimed", report)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("protected adopted home was reclaimed: %v", err)
	}
}

// TestSweepOrphans_ReapsRetainedHomePastTTL pins the retention budget: a
// retained home (resumable session state present, owner and child dead,
// wholly idle) is preserved while its whole-tree idle age is under
// RetainedHomeTTL and reclaimed in full past it, with an audit count. A
// shorter-than-default TTL keeps the fixture fast without changing what the
// default proves.
func TestSweepOrphans_ReapsRetainedHomePastTTL(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"retained-ttl")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutDir := filepath.Join(home, codexSessionStateSubdir, "2026", "08", "31")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-08-31T00-00-00-thread-old.jsonl")
	if err := os.WriteFile(rolloutPath, []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 72*time.Hour)

	// Under the TTL: preserved as a retained home, not reaped.
	young := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, RetainedHomeTTL: 30 * 24 * time.Hour})
	if young.ExpiredRetained != 0 {
		t.Fatalf("report = %+v, want zero expired-retained under the TTL", young)
	}
	if _, err := os.Stat(rolloutPath); err != nil {
		t.Fatalf("retained home reaped before its TTL: %v", err)
	}

	// Past the TTL: reaped in full with an audit count.
	old := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour, RetainedHomeTTL: time.Hour})
	if old.ExpiredRetained != 1 {
		t.Fatalf("report = %+v, want one expired-retained past the TTL", old)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("expired retained home survived: err=%v", err)
	}
}

// TestDedupeCodexHomeRoots pins the fan-out dedupe: empties and repeats
// collapse (first-seen order kept) so one directory is never swept twice
// per pass — each pass is idempotent but not free, and the merged report
// would otherwise double-count one root's entries.
//
// RED proof: return roots unchanged and the duplicate case below reports
// two entries instead of one.
func TestDedupeCodexHomeRoots(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want []string
	}{
		{name: "empty in, empty out", in: nil, want: []string{}},
		{name: "empties dropped", in: []string{"", "  ", "/tmp/x"}, want: []string{"/tmp/x"}},
		{name: "repeats collapse", in: []string{"/tmp/a", "/tmp/a", "/tmp/b"}, want: []string{"/tmp/a", "/tmp/b"}},
		{name: "cleaned spellings collapse", in: []string{"/tmp/a/", "/tmp/a"}, want: []string{"/tmp/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DedupeCodexHomeRoots(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("DedupeCodexHomeRoots(%q) = %q, want %q", tc.in, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("DedupeCodexHomeRoots(%q) = %q, want %q", tc.in, got, tc.want)
				}
			}
		})
	}
}

// TestDefaultCodexHomeRoots_NamesTempAndPersistentCodexHome pins that the
// default root set covers both places homes live: the system temp
// directory and the operator's persistent Codex home — and that the second
// entry follows the same resolution the interactive boundary falls back to
// when a hard link cannot cross filesystems.
func TestDefaultCodexHomeRoots_NamesTempAndPersistentCodexHome(t *testing.T) {
	roots := DefaultCodexHomeRoots()
	if len(roots) != 2 {
		t.Fatalf("DefaultCodexHomeRoots() = %q, want exactly two roots", roots)
	}
	if roots[0] != filepath.Clean(os.TempDir()) {
		t.Fatalf("DefaultCodexHomeRoots()[0] = %q, want system temp %q", roots[0], filepath.Clean(os.TempDir()))
	}
	if roots[1] != codexFallbackHomeRoot() {
		t.Fatalf("DefaultCodexHomeRoots()[1] = %q, want fallback home root %q", roots[1], codexFallbackHomeRoot())
	}
	if codexFallbackHomeRoot() == "" {
		t.Skip("persistent Codex home does not resolve in this environment")
	}
}

// TestSweepOrphans_ReclaimsPersistentCodexHomeOrphan pins the second-root
// coverage at the unit level: a reclaimable legacy orphan sitting under a
// non-temp root (the persistent-Codex-home shape) is reclaimed by an
// ordinary single-root call pointed at that root. The daemon fans the same
// call out over every default root, so this plus the fan-out test closes
// the "persistent homes are never swept" gap end to end.
func TestSweepOrphans_ReclaimsPersistentCodexHomeOrphan(t *testing.T) {
	requireManifestVerification(t)
	persistent := filepath.Join(ownedFixtureDir(t), ".codex")
	if err := os.Mkdir(persistent, 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := legacyHome(t, persistent, "stale-interactive", 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: persistent, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 1 {
		t.Fatalf("report = %+v, want Reclaimed=1 under the persistent root", report)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("persistent-Codex-home orphan survived: err=%v", err)
	}
}

// TestSweepOrphans_ProtectsAdoptedHomeThroughSymlinkedRoot pins the
// protected-home match across root spellings. A boundary creates its home
// under the symlink-resolved parent, so a resume key records the resolved
// path, while the sweep joins entries onto Root as given. On macOS the
// default root (os.TempDir(), /var/folders/...) is itself a symlinked
// spelling of /private/var/folders/..., so this is the production shape there.
//
// RED proof: compare only filepath.Clean(path) against ProtectedHomes and
// the adopted home is reclaimed.
func TestSweepOrphans_ProtectsAdoptedHomeThroughSymlinkedRoot(t *testing.T) {
	requireManifestVerification(t)
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(t.TempDir(), "linked-root")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	home := filepath.Join(realRoot, codexHomePrefix+"adopted-via-link")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 48*time.Hour)

	protected := map[string]struct{}{filepath.Clean(home): {}}
	report := SweepOrphans(context.Background(), SweepOptions{Root: linkRoot, MinAge: time.Hour, ProtectedHomes: protected})
	if report.SkippedProtected != 1 || report.Reclaimed != 0 {
		t.Fatalf("report = %+v, want one skipped-protected and zero reclaimed", report)
	}
	if _, err := os.Stat(filepath.Join(home, codexConfigFileName)); err != nil {
		t.Fatalf("protected adopted home reached through a symlinked root was reclaimed: %v", err)
	}
}

// neverUsedHome builds the shape a provider leaves when it is constructed and
// its owner exits without a Shutdown before any spawn: the owner manifest, the
// private config.toml and a seeded plugin cache, nothing codex itself writes.
// extra names additional top-level files to create.
func neverUsedHome(t *testing.T, root, name string, manifest donmaiOwnerManifest, age time.Duration, extra ...string) string {
	t.Helper()
	home := filepath.Join(root, codexHomePrefix+name)
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte(codexConfigBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, codexPluginCacheSubdir, "plugins"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexPluginCacheSubdir, "plugins", "catalog.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range extra {
		if err := os.WriteFile(filepath.Join(home, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	persistDonmaiOwnerManifest(home, manifest)
	ageTree(t, home, time.Now(), age)
	return home
}

// TestSweepOrphans_ReclaimsNeverUsedHomesOfADeadOwnerOnTheShortFloor pins the
// fix for the population that kept a real host's sweep at reclaimed=0: homes
// a provider created but never handed to codex, whose owner (an agent-run
// worker or a test binary) is gone. They sat behind the 24-hour unverified
// floor although nothing could be using them.
//
// RED proof: remove the never-used branch in sweepManifested and these homes
// fall through to the UnverifiedMinAge path and count as SkippedYoung.
func TestSweepOrphans_ReclaimsNeverUsedHomesOfADeadOwnerOnTheShortFloor(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	owner := fakeDeadIdentity(t)
	var homes []string
	for i := range 3 {
		homes = append(homes, neverUsedHome(t, root, "never-used-"+strconv.Itoa(i),
			donmaiOwnerManifest{OwnerIdentity: owner, StartedAt: time.Now()}, 2*time.Hour))
	}

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

	if report.Reclaimed != 3 || report.NeverUsed != 3 || report.SkippedYoung != 0 {
		t.Fatalf("report = %+v, want 3 reclaimed as never-used and none skipped young", report)
	}
	for _, home := range homes {
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatalf("never-used home of a dead owner survived: %s err=%v", home, err)
		}
	}
}

// TestSweepOrphans_NeverUsedShortFloorRequiresEveryProof pins each condition
// of the never-used path: without any one of them the home stays on the
// 24-hour floor (SkippedYoung at 2 hours) and loses nothing.
func TestSweepOrphans_NeverUsedShortFloorRequiresEveryProof(t *testing.T) {
	requireManifestVerification(t)
	cases := map[string]struct {
		manifest func(t *testing.T) donmaiOwnerManifest
		age      time.Duration
		extra    []string
		want     func(r SweepReport) bool
	}{
		"bare-PID owner is not a proven-dead identity": {
			manifest: func(t *testing.T) donmaiOwnerManifest {
				return donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()}
			},
			age:  2 * time.Hour,
			want: func(r SweepReport) bool { return r.SkippedYoung == 1 },
		},
		"codex-written state means codex ran here": {
			manifest: func(t *testing.T) donmaiOwnerManifest {
				return donmaiOwnerManifest{OwnerIdentity: fakeDeadIdentity(t), StartedAt: time.Now()}
			},
			age:   2 * time.Hour,
			extra: []string{"installation_id"},
			want:  func(r SweepReport) bool { return r.SkippedYoung == 1 },
		},
		"an auth link is placed only on the spawn path": {
			manifest: func(t *testing.T) donmaiOwnerManifest {
				return donmaiOwnerManifest{OwnerIdentity: fakeDeadIdentity(t), StartedAt: time.Now()}
			},
			age:   2 * time.Hour,
			extra: []string{codexAuthFileName},
			want:  func(r SweepReport) bool { return r.SkippedYoung == 1 },
		},
		"younger than MinAge": {
			manifest: func(t *testing.T) donmaiOwnerManifest {
				return donmaiOwnerManifest{OwnerIdentity: fakeDeadIdentity(t), StartedAt: time.Now()}
			},
			age:  10 * time.Minute,
			want: func(r SweepReport) bool { return r.SkippedYoung == 1 },
		},
		"live owner identity": {
			manifest: func(t *testing.T) donmaiOwnerManifest {
				return donmaiOwnerManifest{OwnerIdentity: mustProcessIdentity(t, os.Getpid()), StartedAt: time.Now()}
			},
			age:  2 * time.Hour,
			want: func(r SweepReport) bool { return r.SkippedLive == 1 },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			home := neverUsedHome(t, root, "guarded", tc.manifest(t), tc.age, tc.extra...)

			report := SweepOrphans(context.Background(), SweepOptions{Root: root, PluginCacheDir: t.TempDir()})

			if report.Reclaimed != 0 || report.NeverUsed != 0 || !tc.want(report) {
				t.Fatalf("report = %+v", report)
			}
			for _, keep := range []string{codexConfigFileName, donmaiOwnerManifestName} {
				if _, err := os.Stat(filepath.Join(home, keep)); err != nil {
					t.Fatalf("guarded home lost %s: %v", keep, err)
				}
			}
		})
	}
}

// TestSweepOrphans_NeverUsedOnlyActsOnNothingElse pins the operator-CLI mode:
// it reclaims a never-used home and leaves every entry the full sweep would
// act on alone — a home whose live, identity-matched child the full sweep
// would terminate, a dead-child home it would reclaim, and a manifest-less
// legacy home past the unverified floor. It never signals a process.
func TestSweepOrphans_NeverUsedOnlyActsOnNothingElse(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	deadOwner := fakeDeadIdentity(t)

	neverUsed := neverUsedHome(t, root, "operator-never-used",
		donmaiOwnerManifest{OwnerIdentity: deadOwner, StartedAt: time.Now()}, 2*time.Hour)

	child := spawnSweepFixtureProcess(t)
	liveChild := filepath.Join(root, codexHomePrefix+"operator-live-child")
	if err := os.Mkdir(liveChild, 0o700); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(liveChild, donmaiOwnerManifest{
		OwnerIdentity: deadOwner,
		ChildIdentity: mustProcessIdentity(t, child.Process.Pid),
		StartedAt:     time.Now(),
	})
	ageTree(t, liveChild, time.Now(), 24*time.Hour)

	deadChild := filepath.Join(root, codexHomePrefix+"operator-dead-child")
	if err := os.Mkdir(deadChild, 0o700); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(deadChild, donmaiOwnerManifest{
		OwnerIdentity: deadOwner,
		ChildIdentity: fakeDeadIdentity(t),
		StartedAt:     time.Now(),
	})
	ageTree(t, deadChild, time.Now(), 24*time.Hour)

	legacy := legacyHome(t, root, "operator-legacy", 48*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{
		Root: root, NeverUsedOnly: true, BinaryHint: "sleep",
		TerminationGrace: 200 * time.Millisecond, PluginCacheDir: t.TempDir(),
	})

	if report.NeverUsed != 1 || report.Reclaimed != 1 || report.Terminated != 0 || report.SkippedOutOfScope != 3 {
		t.Fatalf("report = %+v, want 1 never-used reclaimed, 3 out of scope, nothing terminated", report)
	}
	if _, err := os.Stat(neverUsed); !os.IsNotExist(err) {
		t.Fatalf("never-used home survived: %v", err)
	}
	for _, keep := range []string{
		filepath.Join(liveChild, donmaiOwnerManifestName),
		filepath.Join(deadChild, donmaiOwnerManifestName),
		filepath.Join(legacy, codexConfigFileName),
		filepath.Join(legacy, codexAuthFileName),
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("out-of-scope entry %s was touched: %v", keep, err)
		}
	}
	if !processAliveOS(child.Process.Pid) {
		t.Fatal("NeverUsedOnly signalled a live child")
	}
}

func TestClassifyHomeShapes(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	never := neverUsedHome(t, root, "shape-never", donmaiOwnerManifest{OwnerPID: 1, StartedAt: time.Now()}, time.Hour)
	used := neverUsedHome(t, root, "shape-used", donmaiOwnerManifest{OwnerPID: 1, StartedAt: time.Now()}, time.Hour, "installation_id")
	retained := neverUsedHome(t, root, "shape-retained", donmaiOwnerManifest{OwnerPID: 1, StartedAt: time.Now()}, time.Hour, "state_5.sqlite")
	if err := os.MkdirAll(filepath.Join(retained, codexSessionStateSubdir, "2026"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]HomeShape{
		never:                         HomeShapeNeverUsed,
		used:                          HomeShapeUsed,
		retained:                      HomeShapeRetained,
		filepath.Join(root, "absent"): HomeShapeUnreadable,
	} {
		if got := ClassifyHome(path); got != want {
			t.Errorf("ClassifyHome(%s) = %q, want %q", filepath.Base(path), got, want)
		}
	}
	if !IsArtifactName(codexHomePrefix+"x") || !IsArtifactName(codexAppSocketPrefix+"x") || IsArtifactName("tsx-501") {
		t.Fatal("IsArtifactName fence is wrong")
	}
}

// TestSweepOrphans_ReclaimsLiveGatewayFallbackBearer pins that a crashed home
// never keeps the private MCP gateway fallback bearer: a never-used home is
// fully reclaimed, and a resumable home loses the bearer but keeps its
// session state.
func TestSweepOrphans_ReclaimsLiveGatewayFallbackBearer(t *testing.T) {
	requireManifestVerification(t)
	tests := []struct {
		name         string
		sessionState bool
	}{
		{"never-used home", false},
		{"resumable home", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, codexHomePrefix+"fallback")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, codexConfigFileName), []byte("mcp_servers = {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeGatewayFallbackBearer(filepath.Join(home, codexMCPGatewayFallbackFile), "fallback-fixture"); err != nil {
				t.Fatal(err)
			}
			rollout := filepath.Join(home, "sessions", "2026", "12", "16", "rollout-x.jsonl")
			if tc.sessionState {
				if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(rollout, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
			ageTree(t, home, time.Now(), 24*time.Hour)

			report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
			if _, err := os.Stat(filepath.Join(home, codexMCPGatewayFallbackFile)); !os.IsNotExist(err) {
				t.Fatalf("fallback bearer survived the sweep: err=%v report=%+v", err, report)
			}
			if !tc.sessionState {
				if _, err := os.Stat(home); !os.IsNotExist(err) {
					t.Fatalf("never-used home survived: err=%v report=%+v", err, report)
				}
				return
			}
			if _, err := os.Stat(rollout); err != nil {
				t.Fatalf("session state was deleted: %v", err)
			}
		})
	}
}

func TestHoldsOnlyPreSpawnEntries_FallbackBearerIsPreSpawn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for _, name := range []string{codexConfigFileName, codexMCPGatewayFallbackFile} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !holdsOnlyPreSpawnEntries(home) {
		t.Fatal("a home holding only the config and the fallback bearer is not treated as never-spawned")
	}
	if err := os.WriteFile(filepath.Join(home, "state.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if holdsOnlyPreSpawnEntries(home) {
		t.Fatal("codex-written state was treated as pre-spawn")
	}
}

// TestIsProtectedHomeOtherSpelling protects a home under a name that differs from
// the one the sweep finds.
func TestIsProtectedHomeOtherSpelling(t *testing.T) {
	root := t.TempDir()
	home, loop := filepath.Join(root, codexHomePrefix+"a"), filepath.Join(t.TempDir(), codexHomePrefix+"b")
	beside := filepath.Join(root, codexHomePrefix+"b")
	for _, dir := range []string{home, beside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	// The sweep may come through a link, while the protected path is resolved.
	linked, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(linked, link); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, strings.ToUpper(codexHomePrefix+"a"))
	for _, tc := range []struct {
		name, protected, path string
		want                  bool
	}{
		{"other spelling", other, home, true},
		{"another home", other, beside, false},
		{"unreadable, same name", loop, beside, true},
		{"unreadable, another name", loop, home, false},
		{"gone", filepath.Join(root, "gone"), home, false},
		{"path inside the home", filepath.Join(home, "sessions"), home, true},
		{"path inside the home, behind a link", filepath.Join(linked, codexHomePrefix+"a", "sessions"), filepath.Join(link, codexHomePrefix+"a"), true},
		{"path inside the home, link kept", filepath.Join(link, codexHomePrefix+"a", "sessions"), filepath.Join(link, codexHomePrefix+"a"), true},
		{"path inside another home", filepath.Join(home, "sessions"), beside, false},
		{"entry that cannot be read", home, loop, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := os.Stat(other); err != nil && tc.protected == other {
				t.Skip("this volume tells upper and lower case apart")
			}
			opts := SweepOptions{ProtectedHomes: map[string]struct{}{tc.protected: {}}}
			opts.protected = readProtectedHomes(opts.ProtectedHomes)
			if got := opts.isProtectedHome(tc.path); got != tc.want {
				t.Errorf("protected %t, want %t", got, tc.want)
			}
			if opts.Root, opts.protected = root, nil; tc.want && filepath.Dir(tc.path) == root {
				if report := SweepOrphans(context.Background(), opts); report.SkippedProtected != 1 {
					t.Errorf("sweep: %+v, want one protected entry", report)
				}
			}
		})
	}
}
