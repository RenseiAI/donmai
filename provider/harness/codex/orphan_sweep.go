package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// codexAppSocketPrefix names the Unix-socket directory
// startNamedInteractiveAppServer creates for one bootstrap app-server (see
// interactive_name.go). Shared here so the sweep's donmai-owned fence and
// the directory's own creation use the exact same literal.
const codexAppSocketPrefix = "donmai-codex-app-"

// sweepKindCodexHome / sweepKindAppSocket name the two artifact shapes this
// package creates under os.TempDir(). Each has its OWN set of entries donmai
// declares it created — see declaredDeletableEntries.
const (
	sweepKindCodexHome = "codex-home"
	sweepKindAppSocket = "codex-app-socket"
)

// codexAppSocketFileName is the single file startNamedInteractiveAppServer
// creates inside a codexAppSocketPrefix directory. Shared here for the same
// reason as the prefix above: the sweep's declared-deletable set and the
// file's own creation must use the exact same literal.
const codexAppSocketFileName = "app.sock"

// donmaiOwnerManifestName is the one file this package ever writes inside a
// donmai-owned artifact directory purely for the sweep's benefit. It is
// metadata only (a PID, an OS-reported start time, and a timestamp) — never
// a credential, never session content — and its removal happens for free
// whenever the directory it lives in is reclaimed or normally cleaned up.
const donmaiOwnerManifestName = ".donmai-owner.json"

// donmaiOwnerManifest records who is responsible for a donmai-owned
// artifact directory, so a LATER process (a sweep running in a fresh daemon
// after a restart) can tell a live session apart from an orphan without
// guessing from age alone.
//
//   - OwnerIdentity pins the donmai process that created the directory (the
//     one whose in-memory Handle/*codexConfigBoundary owns cleaning it up).
//     If that process is gone, nothing will EVER call remove()/close() for
//     this directory again — it is now the sweep's sole responsibility.
//     Pairing the PID with its OS-reported start time (sessionshim's own
//     anti-reuse primitive — see sessionshim/procid.go) is what lets the
//     sweep tell "the owner is still running" apart from "a PID it reused
//     belongs to something else now"; a bare PID cannot make that
//     distinction. OwnerPID is a same-information fallback for a platform
//     where identity pinning is unavailable (see sessionshim's
//     procid_other.go) — liveness read from a bare PID can still be WRONG
//     in the reused-PID direction, but the consequence here is only ever a
//     missed reclaim, never a wrongful kill (see ownerAlive).
//   - ChildIdentity pins the codex subprocess this directory's owner
//     started under it, when one is knowable at write time (the headless
//     app-server in startLocked, the named bootstrap app-server in
//     startNamedInteractiveAppServer) — pinned via pinDonmaiChildIdentity
//     immediately after the child's own cmd.Start(), the only moment its
//     start time is still readable. Zero (PID<=0) when no child was ever
//     tracked for this directory shape (ptycli's PTY driver exposes no
//     child PID at all — see its Spawn doc comment) or identity pinning
//     failed/is unavailable on this platform. There is deliberately NO
//     bare-PID fallback for a child: unlike the owner, a wrong answer here
//     gates an actual SIGTERM/SIGKILL, so SweepOrphans never signals a
//     process it cannot prove, via a verified identity match, that donmai
//     itself started under this exact directory.
//
// There is deliberately no "kind" field: which artifact shape a directory is
// follows from its name prefix, which the sweep must read anyway to decide
// whether the directory is in scope at all. A second, writable copy of that
// fact could only ever disagree with the first.
type donmaiOwnerManifest struct {
	OwnerIdentity sessionshim.ProcessIdentity `json:"ownerIdentity,omitzero"`
	OwnerPID      int                         `json:"ownerPid,omitempty"`
	ChildIdentity sessionshim.ProcessIdentity `json:"childIdentity,omitzero"`
	StartedAt     time.Time                   `json:"startedAt"`
}

// writeDonmaiOwnerManifest records this process as dir's owner. Best-effort:
// a write failure just means a later sweep falls back to the pure age
// heuristic for this one directory (see sweepOne) — it never fails
// construction of the directory it describes.
func writeDonmaiOwnerManifest(dir string) {
	manifest := donmaiOwnerManifest{StartedAt: time.Now().UTC()}
	if identity, err := sessionshim.Self(); err == nil {
		manifest.OwnerIdentity = identity
	} else {
		manifest.OwnerPID = os.Getpid()
	}
	persistDonmaiOwnerManifest(dir, manifest)
}

// pinDonmaiChildIdentity is the single call site codex.go's startLocked and
// interactive_name.go's startNamedInteractiveAppServer use immediately
// after their own cmd.Start() succeeds — the only moment a child's OS-
// reported start time is still readable (see sessionshim.ProcessIdentityFor's
// doc comment). Best-effort: a pinning failure (identity unavailable on this
// platform, or the vanishingly unlikely race where the child has already
// exited by the time this runs) just means SweepOrphans can never verify —
// and therefore never terminates — this directory's child. That is the safe
// direction: see donmaiOwnerManifest's doc comment on why ChildIdentity has
// no bare-PID fallback the way OwnerIdentity does.
func pinDonmaiChildIdentity(dir string, pid int) {
	identity, err := sessionshim.ProcessIdentityFor(pid)
	if err != nil {
		return
	}
	manifest, ok := readDonmaiOwnerManifestUnchecked(dir)
	if !ok {
		manifest = donmaiOwnerManifest{StartedAt: time.Now().UTC()}
		if self, selfErr := sessionshim.Self(); selfErr == nil {
			manifest.OwnerIdentity = self
		} else {
			manifest.OwnerPID = os.Getpid()
		}
	}
	manifest.ChildIdentity = identity
	persistDonmaiOwnerManifest(dir, manifest)
}

func persistDonmaiOwnerManifest(dir string, manifest donmaiOwnerManifest) {
	body, err := json.Marshal(manifest)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, donmaiOwnerManifestName), body, 0o600)
}

// readDonmaiOwnerManifestUnchecked reads dir's manifest WITHOUT the
// ownership proof readVerifiedDonmaiOwnerManifest requires — safe here ONLY
// because pinDonmaiChildIdentity's caller is reading back a manifest it just
// wrote, under a directory donmai itself created moments ago in the same
// process, never an artifact discovered by a sweep. SweepOrphans itself must
// NEVER call this directly; see readVerifiedDonmaiOwnerManifest.
func readDonmaiOwnerManifestUnchecked(dir string) (donmaiOwnerManifest, bool) {
	body, err := os.ReadFile(filepath.Join(dir, donmaiOwnerManifestName)) //nolint:gosec // G304: dir is always a donmai-owned artifact directory this package itself just created.
	if err != nil {
		return donmaiOwnerManifest{}, false
	}
	return decodeDonmaiOwnerManifest(body)
}

// donmaiOwnerManifestMaxBytes bounds how much of a manifest file the sweep
// will read. A real manifest is a few hundred bytes; the cap only exists so
// a corrupted or adversarial file cannot make the read itself unbounded.
const donmaiOwnerManifestMaxBytes = 64 << 10

// decodeDonmaiOwnerManifest parses manifest bytes, rejecting one that names
// no owner at all — such a manifest can neither prove a directory is still
// in use nor authorize reclaiming it, so it is worth exactly as much as no
// manifest.
func decodeDonmaiOwnerManifest(body []byte) (donmaiOwnerManifest, bool) {
	var manifest donmaiOwnerManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return donmaiOwnerManifest{}, false
	}
	if manifest.OwnerIdentity.PID <= 0 && manifest.OwnerPID <= 0 {
		return donmaiOwnerManifest{}, false
	}
	return manifest, true
}

// readVerifiedDonmaiOwnerManifest is the ONLY entry point SweepOrphans
// itself may use to read a manifest. It returns ok=true only for a manifest
// read through readOwnedManifestBytes, which proves — on inodes it holds
// open, not on names — that both the directory and the manifest inside it
// are owned by this process's own user and grant no group or other access,
// the same rigor config_boundary.go already applies to a live session home
// (rejectSymlink + a pinned parent + 0700 — see
// newCodexConfigBoundaryWithAuthMode).
//
// Without that proof, os.TempDir() being a shared, world-writable directory
// on a typical unix host (ordinary /tmp) would make a manifest an
// unprivileged local kill primitive: any user could mkdir a
// donmai-codex-app-*/donmai-codex-home-* directory, drop a manifest naming
// any PID they want signalled, backdate it, and wait for the next sweep.
//
// ok is false for a directory this process cannot prove it owns, a missing
// manifest, an unreadable/malformed one, or one whose PID fields are all
// non-positive. sweepOne treats every one of those identically — the
// directory is "undeclared": nothing inside it may be read, and nothing
// inside it may be deleted — so callers never need to distinguish the
// reasons.
func (opts SweepOptions) readVerifiedDonmaiOwnerManifest(dir string) (donmaiOwnerManifest, bool) {
	body, err := readOwnedManifestBytes(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			opts.Logger.Warn("codex: orphan sweep will not trust an artifact directory it cannot prove it owns; treating it as having no manifest at all",
				"path", dir, "err", err)
		}
		return donmaiOwnerManifest{}, false
	}
	return decodeDonmaiOwnerManifest(body)
}

// SweepOptions configures SweepOrphans. The zero value is a usable, fully
// production-shaped configuration.
//
// A note on the per-call budgets for callers that sweep more than one root
// (the daemon fans out over DefaultCodexHomeRoots, and re-runs the pass
// hourly): MaxEntries, MaxScan
// and MaxDuration bound ONE SweepOrphans call — one root — not the whole
// multi-root pass. Each root carries its own backlog, so sharing one action
// budget across roots would let the first root's unreclaimable population
// starve the second root's scan the same way one sorted prefix once
// starved a single root (see MaxEntries). One call per root keeps every
// root independently reachable.
type SweepOptions struct {
	// Root is the directory to scan for donmai-owned artifacts. Empty means
	// os.TempDir() — the same parent newCodexConfigBoundaryWithAuthMode and
	// startNamedInteractiveAppServer use by default.
	Root string
	// MinAge is how old (by directory mtime) an entry must be before the
	// sweep will act on the STRONGEST evidence it can have: a verified
	// manifest whose owner is dead and whose pinned child identity it can
	// check directly. It is deliberately the only floor short enough to
	// matter within one daemon's uptime. It also governs one other path: a
	// codex home no codex process was ever handed (owner identity confirmed
	// dead, only pre-spawn entries present; see holdsOnlyPreSpawnEntries),
	// measured across the whole tree. Every weaker verdict goes through
	// UnverifiedMinAge instead. Empty means 1 hour.
	MinAge time.Duration
	// UnverifiedMinAge is the SEPARATE, much larger age floor required
	// before the sweep will act at all on a directory it cannot fully
	// verify: no manifest at all (every pre-upgrade rollout's still-running
	// sessions look like this the moment a new daemon starts, and a
	// manifest write is best-effort and can fail), a manifest this process
	// cannot prove it owns (see readVerifiedDonmaiOwnerManifest), or a dead
	// owner with no tracked child identity (the PTY session shape — a live
	// orphaned codex process could still be using it, and there is no PID
	// to check at all). A live session's top-level CODEX_HOME mtime stops
	// moving minutes in (writes land in subdirectories), so MinAge alone is
	// not a safe bar for any of these; only reclaiming the directory (never
	// a process) and only past this much longer floor is. Empty means 24
	// hours.
	UnverifiedMinAge time.Duration
	// MaxEntries bounds how many entries one sweep call will ACT on — read
	// from, delete inside, or signal a process for. It deliberately does not
	// count an entry the sweep resolves and then leaves alone.
	//
	// Counting every entry looked at is what made this bound
	// counter-productive in the field. os.ReadDir returns names in sorted
	// order, so on a host carrying thousands of directories the sweep can
	// never change — legacy homes, or ones reduced to state it may not touch
	// — the same lexically-first MaxEntries of them consumed the whole
	// budget on every daemon start, forever, and a reclaimable orphan
	// behind them was never reached. A ceiling that the unreclaimable
	// population monopolises protects nothing. Empty means 500.
	MaxEntries int
	// MaxScan bounds how many in-scope entries one call will look at at all,
	// including the ones it leaves alone. Resolving an entry costs a handful
	// of syscalls, so this can be far larger than MaxEntries and still bound
	// the walk; MaxDuration backstops it. Empty means 20000.
	//
	// Which entries those are is randomised — see startAt. A ceiling plus a
	// sorted listing would otherwise examine the same arbitrary prefix on
	// every daemon start forever, and the population that fills that prefix
	// grows by design: every crash-leftover home that took a turn keeps its
	// session state permanently, so the count of entries the sweep can never
	// reduce only ever rises.
	MaxScan int
	// MaxDuration bounds the TOTAL wall clock one sweep call may spend.
	// MaxEntries bounds how MANY entries are examined and says nothing about
	// how LONG each takes: an entry that reaches terminate costs up to
	// 2 x TerminationGrace, so the entry ceiling alone still admits well over
	// an hour of work on a path documented as "run once, early, on daemon
	// start". Both bounds are required; neither implies the other. Empty
	// means 30s.
	MaxDuration time.Duration
	// TerminationGrace bounds how long the sweep waits after SIGTERM (and
	// again after SIGKILL) before giving up on confirming a live orphaned
	// app-server process actually died. Empty means 5s, matching
	// namedInteractiveAppServer.close's own escalation window.
	TerminationGrace time.Duration
	// BinaryHint names the codex binary the sweep expects a live orphaned
	// process to be running — an extra, independent check (on top of the
	// verified process identity) before it will ever terminate anything.
	// Empty means "codex".
	BinaryHint string
	// Logger receives one structured line per entry examined plus one
	// summary line. Empty means slog.Default().
	Logger *slog.Logger
	// PluginCacheDir is the host-level warm cache reclaim/harvestOrphanedPluginCache harvests
	// an orphaned session's own cache/ subtree into (see plugin_cache.go)
	// before its scratch is removed — the fetch that session paid for is
	// otherwise simply discarded, for exactly the sessions most likely to
	// need the cache-reuse mechanism (ones that crashed before they could
	// call remove()/harvestPluginCache() themselves). Empty means the same
	// default resolveCodexPluginCacheDir("") gives every boundary.
	PluginCacheDir string
	// RetainedHomeTTL bounds how long a codex-home holding resumable
	// session state (codexSessionStateSubdir) is preserved once it is
	// otherwise an orphan — owner dead, child dead or untracked, idle past
	// the applicable age floor. Without it the rollout-retention rule keeps
	// every turned session's home forever and per-crash growth becomes
	// per-session growth. Past this whole-tree idle age the home is fully
	// removed (an audit line names it) and reported as ExpiredRetained.
	// Empty means DefaultRetainedHomeTTL.
	RetainedHomeTTL time.Duration
	// ProtectedHomes names absolute codex-home paths the sweep must never
	// touch: homes still referenced by a live adopted session's resume key, and
	// the state paths of conversations that are still open.
	// A restarted daemon's owner manifest names a dead process for those
	// homes, so the ordinary owner-liveness gate cannot protect them — yet
	// their app-server may have been re-adopted and be serving. Entries are
	// compared after filepath.Clean, against both the Root-joined and the
	// symlink-resolved spelling of each candidate, and then by the identity of
	// the folder (see isProtectedHome); an empty set protects nothing.
	ProtectedHomes map[string]struct{}
	// NeverUsedOnly restricts the call to codex homes no codex process was
	// ever handed and whose owner identity is confirmed dead (see
	// neverUsedHome). Such a home holds no resume key and no process uses
	// it, so it is safe to reclaim from a process that cannot compute
	// ProtectedHomes (an operator CLI). The call never signals a process and
	// never touches any other entry; those count as SkippedOutOfScope and
	// stay with the daemon's full sweep.
	NeverUsedOnly bool

	// protected holds what ProtectedHomes names, read once per call.
	protected []protectedHome

	// processAlive / processLooksLikeCodex / identityAlive / now / startAt
	// are test seams; production leaves them nil and gets the real
	// implementations.
	processAlive          func(pid int) bool
	processLooksLikeCodex func(pid int, binaryHint string) bool
	identityAlive         func(identity sessionshim.ProcessIdentity) (bool, error)
	now                   func() time.Time
	// startAt picks which candidate a sweep begins at, given how many there
	// are. Production draws uniformly at random; see MaxScan for why a fixed
	// starting point is the problem it solves.
	startAt func(candidates int) int
}

// SweepReport summarizes one SweepOrphans call for the caller's own
// logging/metrics; every field is also emitted as a structured field on the
// summary log line SweepOrphans itself writes.
type SweepReport struct {
	Scanned   int `json:"scanned"`
	Reclaimed int `json:"reclaimed"`
	// PartiallyReclaimed counts a directory whose declared-deletable entries
	// were removed but which still holds something donmai never declared it
	// created — resumable session state, or any codex artifact this package
	// has not been taught about. Not a failure: an operator watching this
	// climb over time is the intended signal that retained state is
	// accumulating and its own lifecycle policy (not this sweep) needs to
	// exist. See declaredDeletableEntries.
	PartiallyReclaimed int `json:"partiallyReclaimed"`
	// Acted counts entries that consumed the MaxEntries budget — ones the
	// sweep read from, deleted inside, or signalled a process for. Every
	// other outcome resolves an entry and leaves it alone, and is free.
	Acted int `json:"acted"`
	// SkippedUnowned counts a non-empty directory this process could not
	// prove it exclusively owns, so NOTHING inside it was read or deleted.
	// On a shared os.TempDir() this is the expected count for another user's
	// donmai-named directory.
	SkippedUnowned int `json:"skippedUnowned"`
	// SkippedIrreducible counts a directory of ours holding nothing this
	// sweep may delete — either state donmai never created, or resume keys
	// it is deliberately preserving. Nothing is left to do for it, now or on
	// any future sweep while it stays in that shape: it is free, and it is
	// the count an operator watches to see retained state accumulating.
	SkippedIrreducible int `json:"skippedIrreducible"`
	// ExpiredRetained counts retained homes (resumable session state present)
	// reclaimed in full because their whole-tree idle age passed
	// RetainedHomeTTL. The operator watches this climb to confirm the
	// retention budget is actually reaping instead of accumulating.
	ExpiredRetained int `json:"expiredRetained"`
	// SkippedProtected counts entries left alone because their absolute path
	// appears in ProtectedHomes — a live adopted session still references
	// the home via its resume key.
	SkippedProtected int `json:"skippedProtected"`
	// NeverUsed counts homes reclaimed (a subset of Reclaimed) because no
	// codex process was ever handed them and their owner is confirmed dead.
	NeverUsed int `json:"neverUsed"`
	// SkippedOutOfScope counts entries a NeverUsedOnly call left alone.
	SkippedOutOfScope int `json:"skippedOutOfScope"`
	Terminated        int `json:"terminated"`
	SkippedYoung      int `json:"skippedYoung"`     // MinAge or UnverifiedMinAge gate — "too young to judge yet", never a liveness signal.
	SkippedLive       int `json:"skippedLive"`      // a verified-or-fallback-live owner (or, historically, child) — "still owned", not age.
	SkippedAmbiguous  int `json:"skippedAmbiguous"` // a live PID that failed identity or binary-identity verification — never touched.
	Errors            int `json:"errors"`
}

func (opts SweepOptions) withDefaults() SweepOptions {
	if opts.Root == "" {
		opts.Root = os.TempDir()
	}
	if opts.MinAge <= 0 {
		opts.MinAge = time.Hour
	}
	if opts.UnverifiedMinAge <= 0 {
		opts.UnverifiedMinAge = 24 * time.Hour
	}
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = 500
	}
	if opts.MaxScan <= 0 {
		opts.MaxScan = 20000
	}
	if opts.MaxDuration <= 0 {
		opts.MaxDuration = 30 * time.Second
	}
	if opts.TerminationGrace <= 0 {
		opts.TerminationGrace = 5 * time.Second
	}
	if opts.BinaryHint == "" {
		opts.BinaryHint = "codex"
	}
	if opts.RetainedHomeTTL <= 0 {
		opts.RetainedHomeTTL = DefaultRetainedHomeTTL
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.processAlive == nil {
		opts.processAlive = processAliveOS
	}
	if opts.processLooksLikeCodex == nil {
		opts.processLooksLikeCodex = processLooksLikeCodexOS
	}
	if opts.identityAlive == nil {
		opts.identityAlive = sessionshim.ProcessIdentity.Alive
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.startAt == nil {
		opts.startAt = func(candidates int) int {
			if candidates <= 0 {
				return 0
			}
			// G404: this picks which of its OWN artifact directories the
			// sweep looks at first, purely so a sorted listing plus a
			// ceiling does not exclude the same subset every start. No
			// safety decision reads it — every one of those is a separate,
			// verified gate — so unpredictability is not a requirement and
			// a CSPRNG would buy nothing.
			return rand.IntN(candidates) //nolint:gosec // G404: scan ordering only; see above.
		}
	}
	return opts
}

// SweepOrphans reclaims donmai-created Codex artifacts a prior process left
// behind without cleaning up — a crash, a SIGKILL, a daemon restart mid-
// session. Intended to run once, early, on daemon start.
//
// Safety fence, load-bearing: this function NEVER inspects, removes, or
// signals anything outside opts.Root whose name does not start with
// codexHomePrefix ("donmai-codex-home-") or codexAppSocketPrefix
// ("donmai-codex-app-") — the real ~/.codex (or any other ambient Codex
// state) is never a directory with either prefix, so it is never a
// candidate at all, let alone examined.
//
// Within that fence, every decision funnels through independent gates, and
// any one of them failing leaves the entry (and any process it might name)
// untouched:
//
//  1. Provenance (verifyOwnedDirectory): the directory must be proven — on
//     a descriptor this process holds open — to be a real directory owned by
//     its own user granting no group or other access. Together with the
//     naming fence that means donmai created it and no one else could have
//     written into it. A directory that fails is read from NEVER (its
//     plugin cache included) and deleted inside NEVER; the most that can
//     happen to it is removal if it is already empty.
//     1a. Liveness (readVerifiedDonmaiOwnerManifest): a manifest, read through
//     the same fd-pinned proof extended to the file itself, says who owns
//     the directory NOW. That is a different question from provenance and it
//     gates a different thing: with a manifest the sweep may act on the
//     short MinAge floor and may signal a process; without one it may still
//     act, but only on the far larger idle floor and never on a process.
//  2. Age: MinAge for a verified-dead owner with a pinned child, and for a
//     codex home whose verified-dead owner never handed it to a codex
//     process (only pre-spawn entries present); the much larger
//     UnverifiedMinAge for anything else without a liveness proof (no
//     manifest, or a dead owner with no tracked child). The larger floor is
//     measured across the whole tree, not the top-level mtime — a live
//     session's CODEX_HOME stops moving minutes in, so top-level mtime is
//     the one signal that cannot answer "is this still in use". That measure
//     fails CLOSED: a scan truncated at sweepDeepScanMaxEntries, or blocked
//     by a subtree it cannot read, reports the entry as in use rather than
//     as idle. See idleLongerThan.
//  3. Owner liveness: a manifest naming a still-running owner (by verified
//     identity, or by bare PID where identity pinning was unavailable) is
//     never touched — that owner's own in-memory Handle/boundary may yet
//     clean it up itself.
//  4. Child identity (sessionshim.ProcessIdentity, PID + OS-reported start
//     time): termination requires a LIVE, MATCHING identity — a PID that
//     merely exists is not enough, because PID reuse on a host churning
//     thousands of codex spawns is not a corner case. A manifest whose
//     child was never pinned, or whose pinned identity is no longer alive
//     under that exact PID+start-time pairing, is never signalled.
//  5. Binary identity: even a live, identity-matched child must
//     independently look like the configured codex binary
//     (opts.BinaryHint, via `ps`) before the sweep will ever terminate it.
//  6. Confirmed termination: SIGTERM, then SIGKILL, each followed by a
//     liveness re-probe — reclaiming a directory (or reporting a kill) is
//     never claimed on an unconfirmed signal.
//  7. Declared deletability (declaredDeletableEntries): even once an entry
//     clears every gate above, the sweep removes only the specific
//     top-level entries donmai's own manifest declares donmai created.
//     Anything else stays, and the directory itself is removed only if
//     nothing was left behind. A cleanup path that decided what to delete
//     by walking the filesystem could not know whether it was deleting a
//     resume key.
//  8. Resume keys (codexSessionStateSubdir): a "codex-home" that still
//     holds session state keeps its config.toml and auth link too — see
//     that constant's doc comment. Process death is the PRECONDITION for
//     resume, so it cannot also be the trigger for deleting what resume
//     needs.
//
// Work is bounded on three axes, because no one of them implies the others:
// opts.MaxEntries caps how many entries one call ACTS on, opts.MaxScan caps
// how many it resolves at all, and opts.MaxDuration caps total wall clock —
// an entry that reaches termination costs real time regardless of how few
// entries there are, and an entry the sweep can never change must not
// consume the action budget at all (see MaxEntries).
func SweepOrphans(ctx context.Context, opts SweepOptions) SweepReport {
	opts = opts.withDefaults()
	opts.protected = readProtectedHomes(opts.ProtectedHomes)
	var report SweepReport

	// The wall-clock budget is enforced through ctx so that every blocking
	// step below — the per-entry loop AND the termination waits inside it —
	// observes the same deadline. Bounding only the loop would leave a
	// single entry free to burn 2 x TerminationGrace with nothing watching.
	ctx, cancel := context.WithTimeout(ctx, opts.MaxDuration)
	defer cancel()

	entries, err := os.ReadDir(opts.Root)
	if err != nil {
		opts.Logger.Warn("codex: orphan sweep could not list root", "root", opts.Root, "err", err)
		return report
	}

	// Collect the in-scope names first, then start at a random one and wrap.
	// os.ReadDir returns them sorted, so a ceiling applied to that order
	// examines the same prefix on every start — permanently excluding
	// everything behind a large enough unreclaimable population. Randomising
	// the entry point cannot make one sweep complete, but it does make every
	// candidate reachable across restarts instead of a fixed arbitrary
	// subset being the only thing ever considered.
	type candidate struct{ name, kind string }
	candidates := make([]candidate, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, codexHomePrefix):
			candidates = append(candidates, candidate{name, sweepKindCodexHome})
		case strings.HasPrefix(name, codexAppSocketPrefix):
			candidates = append(candidates, candidate{name, sweepKindAppSocket})
		default:
			// outside the fence: never even looked at further.
		}
	}
	start := 0
	if len(candidates) > 0 {
		start = opts.startAt(len(candidates)) % len(candidates)
	}
	for offset := range candidates {
		if ctx.Err() != nil {
			opts.Logger.Warn("codex: orphan sweep stopped early", "reason", ctx.Err())
			break
		}
		chosen := candidates[(start+offset)%len(candidates)]
		name, kind := chosen.name, chosen.kind
		if report.Scanned >= opts.MaxScan {
			opts.Logger.Warn("codex: orphan sweep hit its scan ceiling",
				"root", opts.Root, "maxScan", opts.MaxScan)
			break
		}
		if report.Acted >= opts.MaxEntries {
			opts.Logger.Warn("codex: orphan sweep hit its bounded-work ceiling",
				"root", opts.Root, "maxEntries", opts.MaxEntries)
			break
		}
		report.Scanned++
		if opts.sweepOne(ctx, filepath.Join(opts.Root, name), kind, &report) {
			report.Acted++
		}
	}

	opts.Logger.Info("codex: orphan sweep complete",
		"root", opts.Root,
		"scanned", report.Scanned,
		"reclaimed", report.Reclaimed,
		"partiallyReclaimed", report.PartiallyReclaimed,
		"acted", report.Acted,
		"skippedUnowned", report.SkippedUnowned,
		"skippedIrreducible", report.SkippedIrreducible,
		"terminated", report.Terminated,
		"expiredRetained", report.ExpiredRetained,
		"skippedProtected", report.SkippedProtected,
		"neverUsed", report.NeverUsed,
		"skippedOutOfScope", report.SkippedOutOfScope,
		"skippedYoung", report.SkippedYoung,
		"skippedLive", report.SkippedLive,
		"skippedAmbiguous", report.SkippedAmbiguous,
		"errors", report.Errors,
	)
	return report
}

// DefaultCodexHomeRoots returns every root where this package creates
// codex-home and app-socket artifacts: the system temp directory (the
// default parent newCodexConfigBoundaryWithAuthMode and
// startNamedInteractiveAppServer use) and the operator's persistent Codex
// home (~/.codex, or CODEX_HOME when set — the parent
// newInteractiveCodexConfigBoundary falls back to when a hard link cannot
// cross filesystems). Either entry may be empty when its location cannot
// be resolved; callers skip empties. Both entries are cleaned (not symlink-
// resolved): two spellings of the same directory would otherwise double-
// sweep it, and each pass is idempotent but not free.
//
// The two entries may name the SAME directory — when CODEX_HOME points at
// system temp, or in a test binary whose isolated HOME sits under TMPDIR
// — so callers that fan out must dedupe before sweeping (see
// DedupeCodexHomeRoots), or one directory is swept twice per pass.
func DefaultCodexHomeRoots() []string {
	return []string{filepath.Clean(os.TempDir()), codexFallbackHomeRoot()}
}

// DedupeCodexHomeRoots drops empty roots and collapses repeats, preserving
// first-seen order. Two spellings of the same directory (exact-string
// equal after Clean) sweep once: each pass is idempotent but not free,
// and the merged report would otherwise double-count one root's entries.
func DedupeCodexHomeRoots(roots []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		clean := filepath.Clean(strings.TrimSpace(root))
		if clean == "" || clean == "." {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// codexFallbackHomeRoot names the persistent Codex home newInteractive-
// CodexConfigBoundary falls back to when a hard link cannot cross
// filesystems: CODEX_HOME when set, else ~/.codex. Empty when neither
// resolves — the caller skips it. Shared with DefaultCodexHomeRoots so
// the sweep's second root and the boundary's fallback parent use the
// exact same resolution.
func codexFallbackHomeRoot() string {
	if home, err := ambientCodexHome(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Clean(home)
	}
	return ""
}

// sweepOne resolves one in-scope entry. It reports whether the entry
// consumed the MaxEntries budget — true only when the sweep actually read
// from it, deleted inside it, or signalled a process for it. Every "resolve
// and leave alone" outcome returns false, because a bound the unreclaimable
// population monopolises is not a bound on anything (see MaxEntries).
func (opts SweepOptions) sweepOne(ctx context.Context, path, kind string, report *SweepReport) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		// Not a plain directory (or already gone) — never our shape.
		return false
	}
	// PROTECTED-HOME gate: a live adopted session may still reference this
	// home via its resume key, while the owner manifest names a previous
	// daemon generation that is definitionally dead. The manifest liveness
	// gate below cannot protect those homes, so the caller's explicit set
	// does — before any signal, delete, or manifest read.
	if opts.isProtectedHome(path) {
		report.SkippedProtected++
		opts.Logger.Debug("codex: orphan sweep left an artifact directory referenced by a live adopted session",
			"path", path, "kind", kind)
		return false
	}
	// PROVENANCE first, and separately from any manifest: a donmai-codex-*
	// name inside a directory this uid exclusively owns at 0700 is proof
	// donmai created it and nothing else could have written into it. Without
	// that proof the sweep reads nothing from it and deletes nothing inside
	// it, no matter what a manifest there might claim.
	if err := verifyOwnedDirectory(path); err != nil {
		opts.Logger.Warn("codex: orphan sweep will not read from or delete inside an artifact directory it cannot prove it exclusively owns",
			"path", path, "kind", kind, "err", err)
		opts.reclaimEmptyDirectoryOnly(path, kind, report)
		return false
	}
	if opts.NeverUsedOnly {
		manifest, ok := opts.readVerifiedDonmaiOwnerManifest(path)
		if !ok || !opts.neverUsedHome(path, kind, manifest) {
			report.SkippedOutOfScope++
			return false
		}
		return opts.reclaimNeverUsed(path, kind, info, report)
	}
	// LIVENESS second, and only from a manifest: who owns this directory
	// NOW. Its presence is what lets the sweep act on the short floor.
	if manifest, ok := opts.readVerifiedDonmaiOwnerManifest(path); ok {
		return opts.sweepManifested(ctx, path, kind, manifest, info, report)
	}
	// No manifest: every session predating it looks like this, and the write
	// is best-effort so it can simply have failed. There is no liveness
	// proof at all, so the much larger idle floor stands in for one — and it
	// is measured across the whole tree, because a live session's top-level
	// mtime stops moving the moment its writes land in subdirectories.
	if !opts.idleLongerThan(path, info, opts.UnverifiedMinAge) {
		report.SkippedYoung++
		return false
	}
	return opts.reclaim(path, kind, info, report)
}

// isProtectedHome reports whether path names a home in ProtectedHomes under
// any spelling: as joined from Root, with Root's symlinks resolved, or as
// another name of the same folder. An entry that holds a protected path is
// protected too.
// Both spellings occur in production. A boundary creates its home under the
// symlink-resolved parent (see newCodexConfigBoundaryWithAuthMode), so a
// resume key records that resolved path, while the sweep joins entries onto
// Root as given. On macOS os.TempDir() is /var/folders/..., a symlink into
// /private/var/folders/..., so an exact-string match alone would never
// protect a temp-rooted adopted home there. path itself was already Lstat'd
// as a real directory, so resolving it only rewrites Root's own spelling.
func (opts SweepOptions) isProtectedHome(path string) bool {
	if len(opts.ProtectedHomes) == 0 {
		return false
	}
	if _, ok := opts.ProtectedHomes[filepath.Clean(path)]; ok {
		return true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	if _, ok := opts.ProtectedHomes[filepath.Clean(resolved)]; ok {
		return true
	}
	// A volume may ignore upper and lower case, and resolving keeps the
	// spelling. A protected home that cannot be read speaks for the entry of
	// its own name only.
	info, err := os.Stat(resolved)
	for _, home := range opts.protected {
		if err == nil && home.info != nil && os.SameFile(info, home.info) ||
			home.unreadable && strings.EqualFold(filepath.Base(home.path), filepath.Base(path)) ||
			strings.HasPrefix(home.path, filepath.Clean(path)+string(filepath.Separator)) ||
			strings.HasPrefix(home.path, resolved+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// protectedHome is one entry of ProtectedHomes. info is nil when the path does
// not exist or cannot be read.
type protectedHome struct {
	path       string
	info       os.FileInfo
	unreadable bool
}

func readProtectedHomes(homes map[string]struct{}) []protectedHome {
	out := make([]protectedHome, 0, len(homes))
	for path := range homes {
		info, err := os.Stat(path)
		if err != nil {
			info = nil
		}
		out = append(out, protectedHome{path: filepath.Clean(path), info: info, unreadable: err != nil && !errors.Is(err, fs.ErrNotExist)})
	}
	return out
}

// sweepManifested handles an entry whose owner manifest this process proved
// it owns — the only path that may ever signal a process.
func (opts SweepOptions) sweepManifested(ctx context.Context, path, kind string, manifest donmaiOwnerManifest, info os.FileInfo, report *SweepReport) bool {
	if opts.ownerAlive(manifest) {
		report.SkippedLive++
		return false
	}
	if manifest.ChildIdentity.PID <= 0 {
		// A home no codex process was ever handed: the provider was built
		// (which creates the home) and its owner died or exited without a
		// Shutdown, before any spawn. Every agent-run registry build and every
		// test binary that builds one creates such a home, and they were the
		// bulk of a real host's population — all held for the 24-hour floor
		// below although nothing could be using them. The proof that nothing
		// is: the owner's pinned identity is confirmed dead (not the bare-PID
		// fallback), and the home holds only what donmai writes before a
		// spawn — codex writes its own state at the top level the moment it
		// starts. Such a home is reclaimable on the short floor.
		if opts.neverUsedHome(path, kind, manifest) {
			return opts.reclaimNeverUsed(path, kind, info, report)
		}
		// Owner is gone, but no child was ever tracked for this directory
		// shape (the PTY session case — ptycli exposes no child PID at
		// all). A live orphaned codex process could still be using it;
		// there is no PID to check. Acting on the directory ALONE (never a
		// process) still requires the much larger idle floor.
		if !opts.idleLongerThan(path, info, opts.UnverifiedMinAge) {
			report.SkippedYoung++
			return false
		}
		return opts.reclaim(path, kind, info, report)
	}
	if opts.now().Sub(info.ModTime()) < opts.MinAge {
		// The strongest-evidence path (a verified manifest with a pinned
		// child identity) is the only one MinAge governs — see its doc
		// comment.
		report.SkippedYoung++
		return false
	}
	alive, err := opts.identityAlive(manifest.ChildIdentity)
	if err != nil {
		report.SkippedAmbiguous++
		opts.Logger.Warn("codex: orphan sweep could not verify a recorded child identity; leaving it alone",
			"path", path, "kind", kind, "pid", manifest.ChildIdentity.PID, "err", err)
		return false
	}
	if !alive {
		// Confirmed: the owner is dead AND the exact child incarnation it
		// started is dead too (identity-verified, not just "PID absent").
		return opts.reclaim(path, kind, info, report)
	}
	if !opts.processLooksLikeCodex(manifest.ChildIdentity.PID, opts.BinaryHint) {
		// The recorded identity is alive and IS the same incarnation this
		// directory's owner started — but it no longer looks like the
		// configured binary at all. Ambiguous: touch neither the process
		// nor the directory rather than guess.
		report.SkippedAmbiguous++
		opts.Logger.Warn("codex: orphan sweep found a live, identity-matched child that no longer looks like the configured binary; skipping",
			"path", path, "kind", kind, "pid", manifest.ChildIdentity.PID)
		return false
	}
	if !opts.terminate(ctx, manifest.ChildIdentity, path, report) {
		return true // it did signal a process; the directory stays.
	}
	opts.reclaim(path, kind, info, report)
	return true
}

// sweepDeepScanMaxEntries bounds the per-directory walk idleLongerThan does,
// so one pathological directory cannot make a single sweep entry unbounded.
//
// Hitting it is not a neutral event: the walk has then NOT examined the whole
// tree, so idleLongerThan reports the directory as in use rather than idle
// (see its doc comment). Raising this ceiling trades startup work for fewer
// deferred reclaims; lowering it defers more. Neither direction can make the
// sweep act on a directory it failed to examine.
const sweepDeepScanMaxEntries = 4096

// idleLongerThan reports whether the sweep can PROVE that nothing anywhere
// under path has been written within floor. A false answer means either
// "something is recent" or "this could not be established" — the two are
// deliberately not distinguished, because both must stop the sweep.
//
// The top-level mtime alone cannot answer this. A live session's CODEX_HOME
// stops moving minutes in, because its writes land in sessions/ and other
// subdirectories — which is exactly why a directory that looks a month stale
// at the top can be in active use. Looking at the whole tree is what makes
// it safe to act on a directory with no manifest to prove liveness for it.
//
// FAILING CLOSED IS THE WHOLE POINT — read before changing any exit below.
//
// This function is not an optimisation. Everywhere a manifest cannot supply
// a liveness proof — a legacy home, and the PTY shape, whose ptycli driver
// exposes no child PID at all so a restarted daemon has neither a live owner
// nor a child to check — this measure is the SOLE thing standing between a
// still-running codex session and having its config and auth link deleted.
// A measure that answers "no activity" when what actually happened is "I
// stopped looking" is not that measure: it silently widens the set of live
// sessions the sweep acts on, by an amount nothing bounds.
//
// So every exit that has NOT examined the whole tree reports not-idle:
//
//   - Truncation at sweepDeepScanMaxEntries. Stopping early is evidence of
//     nothing, and a live session's only recent write can sit past the
//     ceiling. This is not hypothetical and it gets likelier over time: the
//     host warm cache this package seeds from is append-only — never pruned,
//     never overwritten — so a home's cache/ entry count grows monotonically
//     toward the very ceiling the walk truncates at, and cache/ sorts before
//     nearly everything else a codex home holds.
//   - A directory that cannot be read, or an entry that cannot be stat'd.
//     An unreadable subtree is the one place a recent write is guaranteed
//     invisible.
//
// The cost of failing closed is one deferred reclaim, re-evaluated on the
// next sweep, and under this file's budget accounting a not-idle verdict is
// free (see MaxEntries). The cost of failing open is a live session broken.
//
// Returns as soon as it finds anything newer than the floor, so the case
// that matters most — a live session — is also the cheapest to resolve.
func (opts SweepOptions) idleLongerThan(path string, info os.FileInfo, floor time.Duration) bool {
	cutoff := opts.now().Add(-floor)
	if info.ModTime().After(cutoff) {
		return false
	}
	proven := true
	seen := 0
	_ = filepath.WalkDir(path, func(walked string, d fs.DirEntry, err error) error {
		if err != nil {
			// Could not read this directory or entry, so a recent write
			// under it would be invisible. Not proof of idleness.
			proven = false
			opts.Logger.Debug("codex: orphan sweep could not examine part of an artifact directory; treating it as in use",
				"path", path, "entry", walked, "err", err)
			return fs.SkipAll
		}
		seen++
		if seen > sweepDeepScanMaxEntries {
			// Stopped before the end of the tree; the rest is unexamined.
			proven = false
			opts.Logger.Debug("codex: orphan sweep hit its per-directory scan ceiling before proving an artifact directory idle; treating it as in use",
				"path", path, "maxEntries", sweepDeepScanMaxEntries)
			return fs.SkipAll
		}
		fi, err := d.Info()
		if err != nil {
			proven = false
			return fs.SkipAll
		}
		if fi.ModTime().After(cutoff) {
			proven = false
			return fs.SkipAll
		}
		return nil
	})
	return proven
}

// neverUsedHome reports whether path is a codex home no codex process was
// ever handed, owned by a process confirmed dead: no child was ever pinned,
// the owner's pinned identity is dead, and the home holds only what donmai
// writes before a spawn. The caller has already proven provenance.
func (opts SweepOptions) neverUsedHome(path, kind string, manifest donmaiOwnerManifest) bool {
	return kind == sweepKindCodexHome &&
		manifest.ChildIdentity.PID <= 0 &&
		opts.ownerIdentityProvenDead(manifest) &&
		holdsOnlyPreSpawnEntries(path)
}

// reclaimNeverUsed reclaims a neverUsedHome once its whole tree has been idle
// past MinAge.
func (opts SweepOptions) reclaimNeverUsed(path, kind string, info os.FileInfo, report *SweepReport) bool {
	if !opts.idleLongerThan(path, info, opts.MinAge) {
		report.SkippedYoung++
		return false
	}
	before := report.Reclaimed
	acted := opts.reclaim(path, kind, info, report)
	if report.Reclaimed > before {
		report.NeverUsed++
	}
	return acted
}

// HomeShape classifies a codex home for operator reports.
type HomeShape string

const (
	// HomeShapeNeverUsed means only pre-spawn entries are present; no codex process ran here.
	HomeShapeNeverUsed HomeShape = "never-used"
	// HomeShapeRetained means the home holds resumable session state the retention rule
	// keeps until DefaultRetainedHomeTTL.
	HomeShapeRetained HomeShape = "retained"
	// HomeShapeUsed means codex ran here, with no session state.
	HomeShapeUsed HomeShape = "used"
	// HomeShapeUnreadable means the home could not be listed.
	HomeShapeUnreadable HomeShape = "unreadable"
)

// ClassifyHome reports the shape of the codex home at path. It reads
// directory listings only, never file contents.
func ClassifyHome(path string) HomeShape {
	if _, err := os.ReadDir(path); err != nil {
		return HomeShapeUnreadable
	}
	if holdsOnlyPreSpawnEntries(path) {
		return HomeShapeNeverUsed
	}
	if has, err := dirHasEntries(filepath.Join(path, codexSessionStateSubdir)); err != nil || has {
		return HomeShapeRetained
	}
	return HomeShapeUsed
}

// IsArtifactName reports whether a base name is in the sweep's naming fence:
// a codex home or a bootstrap app-server socket directory.
func IsArtifactName(name string) bool {
	return strings.HasPrefix(name, codexHomePrefix) || strings.HasPrefix(name, codexAppSocketPrefix)
}

// IsHomeName reports whether a base name is a codex home.
func IsHomeName(name string) bool {
	return strings.HasPrefix(name, codexHomePrefix)
}

// ownerIdentityProvenDead reports whether manifest's pinned owner identity is
// confirmed dead: identity pinning was available when the home was created and
// the check answers "not alive" without error. A bare-PID manifest, or an
// identity check that errors, is never proof.
func (opts SweepOptions) ownerIdentityProvenDead(manifest donmaiOwnerManifest) bool {
	if manifest.OwnerIdentity.PID <= 0 {
		return false
	}
	alive, err := opts.identityAlive(manifest.OwnerIdentity)
	return err == nil && !alive
}

// preSpawnEntries are the only top-level entries a codex home holds before a
// codex process is handed it: the owner manifest, the private config.toml,
// and the plugin cache donmai seeds at construction. The auth link is placed
// only on the spawn path, and codex writes its own state (installation id,
// state databases, sessions/) at the top level as soon as it starts.
var preSpawnEntries = map[string]bool{
	donmaiOwnerManifestName: true,
	codexConfigFileName:     true,
	codexPluginCacheSubdir:  true,
	// The live MCP gateway fallback bearer is written before spawn.
	codexMCPGatewayFallbackFile: true,
}

// holdsOnlyPreSpawnEntries reports whether home holds nothing but
// preSpawnEntries. An unreadable home answers false.
func holdsOnlyPreSpawnEntries(home string) bool {
	entries, err := os.ReadDir(home)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !preSpawnEntries[entry.Name()] {
			return false
		}
	}
	return true
}

// ownerAlive reports whether manifest's owner is still running. A pinned
// identity is checked for an exact live match (PID reuse reported as NOT
// alive — the safe direction for a read that only ever gates a SKIP, never
// a kill); a bare-PID fallback (identity pinning unavailable on this
// platform) accepts the same reuse risk bare-PID checks always have, which
// is acceptable ONLY because the consequence here is a missed reclaim, never
// a wrongful termination.
func (opts SweepOptions) ownerAlive(manifest donmaiOwnerManifest) bool {
	if manifest.OwnerIdentity.PID > 0 {
		if alive, err := opts.identityAlive(manifest.OwnerIdentity); err == nil {
			return alive
		}
		// Identity check errored (not "confirmed dead" — Alive() reports
		// that as false, nil): fall through to the bare-PID probe rather
		// than treat an error as proof of death.
	}
	if manifest.OwnerPID > 0 {
		return opts.processAlive(manifest.OwnerPID)
	}
	return false
}

// codexSessionStateSubdir is the ONE CODEX_HOME subdirectory SweepOrphans
// will NEVER delete as part of directory reclamation, no matter how old the
// surrounding directory is or how confidently its owner and child are
// proven dead.
//
// LOAD-BEARING CONSTRAINT — read before changing this:
//
// A real codex-cli persists a named thread's rollout-*.jsonl file under
// CODEX_HOME/sessions/<date>/ (see interactive_name.go's
// isRolloutFlushRaceError / codexRolloutFlushRaceMessage fixture for the
// exact shape observed against a real codex-cli release, and that file's
// package doc comment on why a thread that never took a turn cannot be
// reattached at all). This is what codex's OWN native `resume` is keyed
// on: once a thread has taken a turn, that file — not the process, not the
// donmai session that spawned it — is what makes the session durable, for
// as long as a user or a future resume feature might want to resume it.
// Deleting it out from under a dead-but-resumable session is not an orphan
// cleanup, it is silently destroying product data, hours after the session
// ended, which is precisely when someone would go looking for it.
//
// This is a deliberately conservative bridge, not a final design: a
// separate, already-planned initiative to move every harness's session
// state out of these ephemeral, process-scoped directories into a
// purpose-built, lifecycle-bound location (owned by session/worktree
// teardown, not by this process-liveness-based sweep) will eventually give
// this content a proper home outside os.TempDir() entirely. Any future
// change to this retention policy must land consistent with wherever that
// work puts session state — check for it before changing this constant.
// Until it lands, the sweep's only safe move for a home directory that
// still holds session state is to strip the one thing a resume provably
// does not need — the plugin-cache staging copy, which is re-derivable
// network data and is harvested into the host cache first — and leave
// everything else in place, indefinitely, rather than guess at a retention
// window no timer could honestly justify (a resume request has no natural
// expiry). Do not "simplify" this back to an unconditional RemoveAll
// without confirming that relocation work has landed and this is where it
// wants the cleanup enforced.
//
// "Everything else" deliberately includes config.toml, and no longer the
// linked auth.json. An earlier shape of this sweep deleted exactly those two
// and kept only the rollout file, which had the causality backwards for
// config.toml: a daemon restart makes the previous daemon dead, and "owner
// dead" is the very condition that admits a directory to reclamation — so
// process death was simultaneously the precondition for a resume and the
// trigger for deleting what the resume needs. The auth link is different: it
// is a credential, and credentials are deleted at session end and never
// retained (ADR-2026-11-23, 2026-12-17 amendment). A resume links the host
// login again into its own home, so nothing a resume needs is lost.
const codexSessionStateSubdir = "sessions"

// DefaultRetainedHomeTTL bounds how long a codex-home holding resumable
// session state is preserved once it is otherwise an orphan. Whole-tree
// idle age past this reaps the home in full (see reclaimRetainedExpired).
// Thirty days keeps a crashed session resumable across restarts and
// holidays while still bounding the retained-home population a host
// accumulates; a home touched more recently than this is never expired.
const DefaultRetainedHomeTTL = 30 * 24 * time.Hour

// declaredDeletableEntries returns the exact top-level entries donmai itself
// creates inside an artifact directory of this kind — the ONLY things a
// sweep may ever delete from it.
//
// This is an allowlist on purpose. Its predecessor was a preserve-list: it
// deleted every top-level entry except one hardcoded name, which means any
// codex state this package has not been taught about (archived_sessions/,
// history.jsonl, whatever a future codex release adds) was deleted by
// discovery. A cleanup path that decides what to delete by walking the
// filesystem cannot know whether it is deleting a resume key; one that
// deletes only what a manifest declares donmai created can. New state is
// therefore preserved by default and only becomes deletable when this
// function is deliberately taught about it.
//
// cache/ is removed recursively. That is not deletion by discovery: the
// whole subtree is donmai's own staging copy, created and populated by
// plugin_cache.go, and it is harvested into the host-level cache before
// anything is removed.
func declaredDeletableEntries(kind string, hasSessionState bool) map[string]bool {
	switch kind {
	case sweepKindCodexHome:
		// The live MCP gateway fallback bearer is never resume state, so it
		// is deletable even from a home that keeps session state.
		// The auth link is a credential, never resume state: it goes from a
		// home that keeps session state too (ADR-2026-11-23, 2026-12-17
		// amendment). A native resume links the host login again into its
		// own fresh home.
		deletable := map[string]bool{codexPluginCacheSubdir: true, codexMCPGatewayFallbackFile: true, codexAuthFileName: true}
		if hasSessionState {
			// A resume key is present: keep config.toml and the manifest
			// that proves who owns this directory. See
			// codexSessionStateSubdir above.
			return deletable
		}
		deletable[codexConfigFileName] = true
		deletable[donmaiOwnerManifestName] = true
		return deletable
	case sweepKindAppSocket:
		// A bootstrap app-server directory holds exactly one socket plus
		// the manifest; it never holds session state.
		return map[string]bool{codexAppSocketFileName: true, donmaiOwnerManifestName: true}
	default:
		return nil
	}
}

// reclaim removes the entries declaredDeletableEntries says donmai created
// inside path, and then path itself only if nothing was left behind. Its
// caller has already established provenance (verifyOwnedDirectory) — reading
// from or deleting inside a directory that failed that proof is what B1
// closed, and this function is unreachable for one.
//
// It reports whether the entry consumed the MaxEntries budget. A directory
// already reduced to entries this package never created has nothing left to
// do and is free; see MaxEntries for why that distinction is load-bearing
// rather than a micro-optimisation.
//
// The plugin-cache harvest runs here, before anything is removed: the fetch
// that session paid for is otherwise simply lost, for exactly the sessions
// most likely to need the cache-reuse mechanism (ones that crashed before
// they could call remove()/harvestPluginCache() themselves).
func (opts SweepOptions) reclaim(path, kind string, info os.FileInfo, report *SweepReport) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		report.Errors++
		opts.Logger.Warn("codex: orphan sweep could not list an artifact directory", "path", path, "kind", kind, "err", err)
		return true
	}
	hasSessionState, err := dirHasEntries(filepath.Join(path, codexSessionStateSubdir))
	if err != nil {
		// Could not even determine whether resumable state exists. The
		// conservative answer is "assume yes" rather than risk deleting the
		// keys a resume needs.
		hasSessionState = true
	}
	// Retention-budget reap: a retained home (resumable session state
	// present) that has sat wholly idle past RetainedHomeTTL is reclaimed
	// in full, with an audit line naming it. This is the ONLY path that
	// removes session state, and it requires both provenance (established
	// by the caller) and whole-tree idleness past a floor far larger than
	// either liveness floor — a live session's writes keep resetting it.
	// Protected homes never reach here: sweepOne returns before any
	// manifest read, signal, or delete for them.
	if hasSessionState && kind == sweepKindCodexHome && info != nil && opts.idleLongerThan(path, info, opts.RetainedHomeTTL) {
		opts.harvestOrphanedPluginCache(path)
		if err := os.RemoveAll(path); err != nil {
			report.Errors++
			opts.Logger.Warn("codex: orphan sweep failed to reap an expired retained home", "path", path, "kind", kind, "err", err)
			return true
		}
		report.ExpiredRetained++
		opts.Logger.Info("codex: orphan sweep reaped an expired retained home holding resumable session state",
			"path", path, "kind", kind, "retainedTTL", opts.RetainedHomeTTL)
		return true
	}
	deletable := declaredDeletableEntries(kind, hasSessionState)
	present := 0
	for _, entry := range entries {
		if deletable[entry.Name()] {
			present++
		}
	}
	if present == 0 && len(entries) > 0 {
		// Already reduced to entries this package never created and may not
		// delete. Nothing is left to do for it — now, or on any future
		// sweep. Charging the budget for re-deciding that every time is how
		// a host's retained state crowds out its reclaimable orphans.
		report.SkippedIrreducible++
		opts.Logger.Debug("codex: orphan sweep left an artifact directory holding only state donmai never created",
			"path", path, "kind", kind, "preserved", entryNames(entries))
		return false
	}
	if hasSessionState && kind == sweepKindCodexHome && deletable[codexAuthFileName] {
		// The login goes, but a later adoption of this home's resumable
		// state must still know the account the session ran as: record it
		// first (only its identity), and keep the login when that fails.
		if _, err := conversation.RecordHomeAccount(path); err != nil {
			report.Errors++
			opts.Logger.Warn("codex: orphan sweep kept a retained home's login: its account could not be recorded first",
				"path", path, "kind", kind, "err", err)
			kept := make(map[string]bool, len(deletable))
			for name, ok := range deletable {
				kept[name] = ok && name != codexAuthFileName
			}
			deletable = kept
		}
	}
	opts.harvestOrphanedPluginCache(path)
	if err := removeDeclaredDeletables(path, deletable); err != nil {
		report.Errors++
		opts.Logger.Warn("codex: orphan sweep failed to remove the entries donmai declares it created",
			"path", path, "kind", kind, "err", err)
		return true
	}
	remaining, err := os.ReadDir(path)
	if err != nil {
		report.Errors++
		opts.Logger.Warn("codex: orphan sweep could not list an artifact directory after removing its declared entries",
			"path", path, "kind", kind, "err", err)
		return true
	}
	if len(remaining) > 0 {
		report.PartiallyReclaimed++
		opts.Logger.Info("codex: orphan sweep removed only the entries donmai declares it created and PRESERVED everything else",
			"path", path, "kind", kind, "preserved", entryNames(remaining))
		return true
	}
	if err := os.Remove(path); err != nil {
		report.Errors++
		opts.Logger.Warn("codex: orphan sweep failed to reclaim", "path", path, "kind", kind, "err", err)
		return true
	}
	report.Reclaimed++
	opts.Logger.Info("codex: orphan sweep reclaimed", "path", path, "kind", kind)
	return true
}

// reclaimEmptyDirectoryOnly is everything the sweep is permitted to do to a
// directory it cannot prove it exclusively owns: a NON-recursive remove,
// which succeeds exactly when the directory is already empty and fails
// harmlessly otherwise. An empty directory is the one case where "delete
// only what donmai can prove donmai created" and "delete the directory"
// cannot conflict — there is nothing inside to lose.
//
// A non-empty one is left completely alone, forever. That is the correct
// answer for a directory belonging to another user (or one this user has
// opened up to others) sitting in a shared os.TempDir(): reclaiming disk is
// never worth deleting contents this process cannot attribute to donmai.
// It is also free — see reclaim on why an outcome nothing will ever come of
// must not consume the scan budget.
func (opts SweepOptions) reclaimEmptyDirectoryOnly(path, kind string, report *SweepReport) {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		report.SkippedUnowned++
		return
	}
	report.Reclaimed++
	opts.Logger.Info("codex: orphan sweep reclaimed an empty artifact directory", "path", path, "kind", kind)
}

// entryNames renders a directory listing for a log line.
func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// harvestOrphanedPluginCache copies back whatever an orphaned directory's
// own cache/ subtree holds into the host-level warm cache (see
// plugin_cache.go's reuseCacheTree) before that directory is reclaimed —
// mirrors codexConfigBoundary.harvestPluginCache, but reachable from a
// SEPARATE sweep process that never held the original in-memory boundary
// object at all. A no-op (via reuseCacheTree's own missing-source handling)
// for a codex-app-socket directory, which never has a cache/ subtree.
func (opts SweepOptions) harvestOrphanedPluginCache(path string) {
	if codexPluginCacheDisabled() {
		return
	}
	src := filepath.Join(path, codexPluginCacheSubdir)
	dst := resolveCodexPluginCacheDir(opts.PluginCacheDir)
	if !hostPluginCacheUsable(dst) {
		return
	}
	if err := reuseCacheTree(src, dst); err != nil {
		opts.Logger.Debug("codex: orphan sweep plugin-cache harvest skipped", "path", path, "err", err)
	}
}

// dirHasEntries reports whether dir exists and contains at least one entry.
// A missing dir is "no entries", not an error — the ordinary case for a
// codex-app-socket directory (which never has a sessions/ subdirectory at
// all) and for a codex-home directory whose session never got as far as a
// named, turned thread.
func dirHasEntries(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(entries) > 0, nil
}

// removeDeclaredDeletables removes exactly those top-level entries of dir
// whose names appear in deletable, and nothing else. An entry named in
// deletable but absent from dir is simply not there; an entry present in
// dir but absent from deletable is left completely alone.
func removeDeclaredDeletables(dir string, deletable map[string]bool) error {
	if len(deletable) == 0 {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !deletable[entry.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// terminate sends the escalating SIGTERM→SIGKILL sequence this package uses
// everywhere else (see namedInteractiveAppServer.close) to a proven-orphaned,
// identity-verified codex child, re-probing liveness after EACH signal
// before reporting anything: a bare Kill() call can itself fail silently
// (EPERM, a process the OS will not let this one signal), and reporting a
// kill that was never confirmed would make the summary log lie. Returns
// whether termination was confirmed — sweepOne only reclaims the directory
// when this is true, since an unconfirmed-dead process could still be using
// it.
//
// ctx is the sweep's wall-clock budget and is honoured at every step. It has
// to be: sessionshim's identity check reports a ZOMBIE as alive (the process
// table entry survives until someone reaps it, and its start time still
// answers), so a signalled child whose real parent is gone can never be
// confirmed dead here and burns the entire grace window twice. Multiply that
// by MaxEntries and a "run once, early, on daemon start" path becomes over
// an hour of blocking work. Giving up on the budget is the right answer:
// nothing is reclaimed and nothing is claimed to have been killed.
func (opts SweepOptions) terminate(ctx context.Context, identity sessionshim.ProcessIdentity, path string, report *SweepReport) bool {
	if ctx.Err() != nil {
		return false
	}
	process, err := os.FindProcess(identity.PID)
	if err != nil {
		report.Errors++
		return false
	}
	_ = process.Signal(syscallSIGTERM())
	if opts.awaitDeath(ctx, identity, opts.TerminationGrace) {
		report.Terminated++
		opts.Logger.Info("codex: orphan sweep terminated an orphaned app-server", "pid", identity.PID, "path", path)
		return true
	}
	if ctx.Err() != nil {
		opts.Logger.Warn("codex: orphan sweep ran out of its wall-clock budget while waiting for an orphaned app-server to exit; leaving it and its directory alone",
			"pid", identity.PID, "path", path, "reason", ctx.Err())
		return false
	}
	_ = process.Kill()
	if opts.awaitDeath(ctx, identity, opts.TerminationGrace) {
		report.Terminated++
		opts.Logger.Warn("codex: orphan sweep force-killed an orphaned app-server after its grace window expired",
			"pid", identity.PID, "path", path)
		return true
	}
	if ctx.Err() != nil {
		opts.Logger.Warn("codex: orphan sweep ran out of its wall-clock budget while confirming an orphaned app-server's death; leaving its directory alone",
			"pid", identity.PID, "path", path, "reason", ctx.Err())
		return false
	}
	report.Errors++
	opts.Logger.Warn("codex: orphan sweep could not confirm an orphaned app-server was terminated; leaving its directory in place",
		"pid", identity.PID, "path", path)
	return false
}

// awaitDeath polls identity's liveness until it reports dead, grace elapses,
// or the sweep's wall-clock budget runs out — whichever comes first.
func (opts SweepOptions) awaitDeath(ctx context.Context, identity sessionshim.ProcessIdentity, grace time.Duration) bool {
	deadline := opts.now().Add(grace)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if alive, err := opts.identityAlive(identity); err == nil && !alive {
			return true
		}
		if !opts.now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}
