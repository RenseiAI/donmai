package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/internal/statepath"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/statehome"
	"github.com/RenseiAI/donmai/sessionshim"
)

// EvidenceLiveOwner indicates a discovered private Codex home still has a
// live owner or child process recorded in its owner manifest.
const EvidenceLiveOwner = "live_owner"

// orphanReapedEndReason is written when an orphaned conversation is retained
// at claim time on the strength of a reaped session-shim tombstone.
const orphanReapedEndReason = "adopted orphaned conversation after session shim reaped the harness"

// orphanDiscoveryQuery is the shared, harness-neutral query passed to each
// registered orphanDiscoverer. Slice (a) implements Codex discovery; Slice
// (c) plugs Claude discovery into the same interface.
type orphanDiscoveryQuery struct {
	PredecessorID          string
	OrganizationID         string
	Harness                string
	WorktreeRoot           string
	WorktreePaths          []string
	ExplicitCwd            string
	ExpectedConversationID string
}

// orphanDiscoveryResult is the harness-neutral result returned by an
// orphanDiscoverer.
type orphanDiscoveryResult struct {
	Status          conversation.CodexDiscoveryStatus
	Source          string
	Harness         string
	Capture         conversation.Capture
	CandidatePath   string
	Binding         string
	ThreadStartedAt time.Time
	OriginalEndedAt time.Time
	AccountProof    conversation.AccountProof
	TopLevelMatches int
	SubagentMatches int
	Reason          string
}

// orphanDiscoverer discovers surviving on-disk conversation state for a
// provably-dead predecessor when neither a retained record nor an exact
// org-scoped shim locator exists.
type orphanDiscoverer interface {
	Harness() string
	Discover(query orphanDiscoveryQuery) orphanDiscoveryResult
}

type codexOrphanDiscoverer struct {
	daemon *Daemon
}

func (c codexOrphanDiscoverer) Harness() string { return conversation.HarnessCodex }

func (c codexOrphanDiscoverer) Discover(query orphanDiscoveryQuery) orphanDiscoveryResult {
	res := conversation.DiscoverCodexOrphan(conversation.CodexOrphanQuery{
		SessionID:              query.PredecessorID,
		Roots:                  c.daemon.codexDiscoveryRoots(),
		WorktreeRoot:           query.WorktreeRoot,
		WorktreePaths:          query.WorktreePaths,
		ExplicitCwd:            query.ExplicitCwd,
		ExpectedConversationID: query.ExpectedConversationID,
		MaxHomes:               c.daemon.opts.conversationMaxOrphanHomes,
		MaxRolloutsPerHome:     c.daemon.opts.conversationMaxRolloutsPerHome,
		OwnerAlive:             c.daemon.ownerProcessAlive,
	})
	out := orphanDiscoveryResult{
		Status:          res.Status,
		Source:          "codex_orphan",
		Harness:         conversation.HarnessCodex,
		TopLevelMatches: res.TopLevelMatches,
		SubagentMatches: res.SubagentMatches,
		Reason:          res.Reason,
	}
	if res.Candidate == nil {
		return out
	}
	cand := res.Candidate
	capture := conversation.Capture{
		Harness:        conversation.HarnessCodex,
		ConversationID: cand.ConversationID,
		StateKind:      conversation.StateKindCodexHome,
		StatePath:      cand.CodexHome,
		Cwd:            cand.Cwd,
		OrganizationID: query.OrganizationID,
		Credential:     cand.AccountProof.Credential,
	}
	if cand.PrivateHome {
		capture.CredentialFiles = []string{
			filepath.Join(cand.CodexHome, conversation.CodexLoginFile),
			filepath.Join(cand.CodexHome, "mcp-gateway-fallback-bearer"),
		}
	}
	out.Capture = capture
	out.CandidatePath = cand.CodexHome
	out.Binding = cand.Binding
	out.ThreadStartedAt = cand.StartedAt
	out.OriginalEndedAt = cand.ModTime
	if out.OriginalEndedAt.IsZero() {
		out.OriginalEndedAt = cand.StartedAt
	}
	out.AccountProof = cand.AccountProof
	return out
}

// orphanDiscoverers returns the ordered set of pluggable orphan discoverers.
// Slice (a) registers Codex discovery; Slice (c) appends Claude discovery.
func (d *Daemon) orphanDiscoverers() []orphanDiscoverer {
	return []orphanDiscoverer{
		codexOrphanDiscoverer{daemon: d},
	}
}

type predecessorLock struct {
	sync.Mutex
	users int // holders and waiters, protected by conversationLocksMu
}

// lockPredecessor acquires the per-predecessor mutex used to serialize
// claim-time rediscovery, retention, and successor admission.
func (d *Daemon) lockPredecessor(predecessorID string) func() {
	d.conversationLocksMu.Lock()
	if d.conversationLocks == nil {
		d.conversationLocks = make(map[string]*predecessorLock)
	}
	lock := d.conversationLocks[predecessorID]
	if lock == nil {
		lock = &predecessorLock{}
		d.conversationLocks[predecessorID] = lock
	}
	lock.users++
	d.conversationLocksMu.Unlock()

	lock.Lock()
	return func() {
		lock.Unlock()
		d.conversationLocksMu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(d.conversationLocks, predecessorID)
		}
		d.conversationLocksMu.Unlock()
	}
}

// lockPredecessors acquires two per-predecessor mutexes in deterministic
// lexicographical order so inherited resume admission never deadlocks.
func (d *Daemon) lockPredecessors(a, b string) func() {
	if a == b {
		return d.lockPredecessor(a)
	}
	first, second := a, b
	if first > second {
		first, second = second, first
	}
	u1 := d.lockPredecessor(first)
	u2 := d.lockPredecessor(second)
	return func() {
		u2()
		u1()
	}
}

// conversationNow returns the daemon's current time (test-injectable).
func (d *Daemon) conversationNow() time.Time {
	if d.opts.conversationNow != nil {
		return d.opts.conversationNow()
	}
	return time.Now()
}

// conversationWorktreeRoot returns the root directory holding per-session
// worktrees (<state home>/worktrees).
func (d *Daemon) conversationWorktreeRoot() string {
	if strings.TrimSpace(d.opts.conversationWorktreeRoot) != "" {
		return filepath.Clean(d.opts.conversationWorktreeRoot)
	}
	return statepath.Resolve("worktrees", "/tmp/.donmai/worktrees")
}

// codexDiscoveryRoots returns the approved roots bounded Codex orphan
// discovery scans for donmai-codex-home-* directories. When
// conversationAdoptRoots is configured (tests), only those roots are used.
func (d *Daemon) codexDiscoveryRoots() []string {
	if len(d.opts.conversationAdoptRoots) > 0 {
		return dedupePaths(d.opts.conversationAdoptRoots)
	}
	var roots []string
	if envHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); envHome != "" && filepath.IsAbs(envHome) {
		roots = append(roots, envHome)
	}
	if userHome, err := os.UserHomeDir(); err == nil && userHome != "" {
		roots = append(roots, filepath.Join(userHome, ".codex"))
	}
	if stateRoot := statehome.StateDir(""); stateRoot != "" {
		roots = append(roots, stateRoot)
	}
	if tmp := os.TempDir(); tmp != "" {
		roots = append(roots, tmp)
	}
	return dedupePaths(roots)
}

func dedupePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// ownerProcessAlive checks whether a process pinned in .donmai-owner.json is
// still alive.
func (d *Daemon) ownerProcessAlive(pid int, startedAt, startTicks int64, bootID string) bool {
	if pid <= 0 {
		return false
	}
	if d.opts.conversationProcessGone != nil {
		return !d.opts.conversationProcessGone(pid)
	}
	if startedAt != 0 || startTicks != 0 {
		alive, err := sessionshim.ProcessIdentity{
			PID:        pid,
			StartedAt:  startedAt,
			StartTicks: startTicks,
			BootID:     bootID,
		}.Alive()
		if err != nil {
			// Unknown liveness must be treated conservatively as live.
			return !conversation.ProcessGone(pid)
		}
		return alive
	}
	return !conversation.ProcessGone(pid)
}

func (d *Daemon) runRetention(id string, rec *conversation.Record) (time.Duration, error) {
	if rec != nil && rec.SessionID != "" {
		if rec.RunRetention != nil {
			return *rec.RunRetention, nil
		}
		if rec.RunRetentionLost {
			return 0, errors.New("the session's setting belongs to a later run")
		}
		id = runSessionID(rec)
	}
	return d.conversationRetentionFor(id)
}

// conversationRetentionFor returns the effective retention period for id,
// honoring per-session overrides when recorded.
func (d *Daemon) conversationRetentionFor(id string) (time.Duration, error) {
	if store := d.conversationStore(); store != nil && id != "" {
		days, err := store.RetentionOverride(id)
		if err != nil {
			return 0, fmt.Errorf("conversation retention unavailable: %w", err)
		}
		if days != nil {
			return SessionConversationConfig{RetentionDays: days}.RetentionPeriod(), nil
		}
	}
	return d.conversationRetention(), nil
}

// effectiveShimOrgID resolves the exact organization id used for shim
// registry lookups. When organizationID is non-empty, only that exact org
// is queried — never falling back to default or scanning other orgs.
func (d *Daemon) effectiveShimOrgID(organizationID string) string {
	if trimmed := strings.TrimSpace(organizationID); trimmed != "" {
		return trimmed
	}
	return d.sessionShimConfig().orgID()
}

// cleanupRegistries never installs a registry or repairs its permissions.
// A directory lost after launch or adoption is not evidence of absence. A
// refused startup or a later setup changes the configured directory; the ones
// used before are read too, because their sessions may still live.
func (d *Daemon) cleanupRegistries() ([]*sessionshim.Registry, error) {
	paths := []string{d.sessionShimConfig().RegistryDir}
	require := func(path string) {
		paths = append(paths, path)
		d.seenShimRegistries.Store(filepath.Clean(path), struct{}{})
	}
	if d.opts.SessionShim.RegistryDir != "" {
		paths = append(paths, d.opts.SessionShim.RegistryDir)
	}
	if declared := d.opts.SessionShimPendingSetup; declared != nil {
		paths = append(paths, resolveSessionShimConfig(SessionShimConfig{RegistryDir: declared.RegistryDir}).RegistryDir)
	}
	if d.shims != nil {
		if setup := d.announcedSessionShimSetup(); setup != nil {
			paths = append(paths, setup.cfg.RegistryDir)
		}
		if hold := d.currentSessionShimHold(); hold != nil && hold.registry != nil {
			require(hold.registry.Dir())
		}
		for _, dir := range d.openedShimRegistryDirs() {
			require(dir)
		}
	}
	var out []*sessionshim.Registry
	var read []os.FileInfo
	for _, path := range dedupePaths(paths) {
		// Setup can announce an unused directory. Once observed, its
		// disappearance makes absence of live sessions unprovable.
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			if _, seen := d.seenShimRegistries.Load(path); !seen {
				if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
					continue
				}
			}
		}
		if err != nil {
			return nil, err
		}
		d.seenShimRegistries.Store(path, struct{}{})
		if slices.ContainsFunc(read, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		read = append(read, info)
		reg, err := sessionshim.OpenExistingRegistry(path)
		if err != nil {
			return nil, err
		}
		out = append(out, reg)
	}
	return out, nil
}

type cleanupInventory struct {
	entries []sessionshim.ScanEntry
	tombs   map[sessionshim.Identity][]sessionshim.Tombstone
	// unusable holds the live records that are no evidence, by file name.
	unusable map[string]error
	// live has one value for each session with a usable record: false means
	// that its process is gone.
	live map[string]bool
}

// A nil inventory means that a registry could not be listed, so no absence
// or terminal proof can be trusted.
func (d *Daemon) cleanupRecords(ctx context.Context) *cleanupInventory {
	regs, err := d.cleanupRegistries()
	if err != nil {
		return nil
	}
	inv := &cleanupInventory{tombs: make(map[sessionshim.Identity][]sessionshim.Tombstone), unusable: make(map[string]error)}
	for _, reg := range regs {
		entries, tombs, err := reg.ScanCleanup(ctx)
		if err != nil {
			return nil
		}
		inv.entries = append(inv.entries, entries...)
		for _, e := range entries {
			if e.Err != nil {
				inv.unusable[e.Name] = e.Err
			}
		}
		for _, tomb := range tombs {
			inv.tombs[tomb.Identity()] = append(inv.tombs[tomb.Identity()], tomb)
		}
	}
	return inv
}

// shimTombstone reads only unambiguous, exact organization matches.
func (d *Daemon) shimTombstone(sessionID, organizationID string) (sessionshim.Tombstone, bool) {
	regs, err := d.cleanupRegistries()
	if err != nil || sessionID == "" {
		return sessionshim.Tombstone{}, false
	}
	id := sessionshim.Identity{OrgID: d.effectiveShimOrgID(organizationID), SessionID: sessionID}
	var found sessionshim.Tombstone
	for _, reg := range regs {
		tomb, err := reg.GetTombstone(id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || found.SessionID != "" {
			return sessionshim.Tombstone{}, false
		}
		found = tomb
	}
	return found, found.SessionID != ""
}

// shimReapedTombstone returns the exact org-scoped tombstone when it proves
// the harness process group was reaped.
func (d *Daemon) shimReapedTombstone(sessionID, organizationID string) (sessionshim.Tombstone, bool) {
	tomb, ok := d.shimTombstone(sessionID, organizationID)
	if !ok || !tomb.GroupReaped {
		return sessionshim.Tombstone{}, false
	}
	return tomb, true
}

// shimLiveness distinguishes a missing or dead shim from a registry
// that cannot establish whether a session is still running.
func (d *Daemon) shimLiveness(sessionID, organizationID string) conversation.Liveness {
	return d.lookupShimLiveness(sessionID, organizationID, false)
}

func (d *Daemon) lookupShimLiveness(sessionID, organizationID string, hasConversation bool) conversation.Liveness {
	regs, err := d.cleanupRegistries()
	if err != nil {
		return conversation.LivenessUnproven
	}
	id := sessionshim.Identity{OrgID: d.effectiveShimOrgID(organizationID), SessionID: sessionID}
	for _, reg := range regs {
		// Legacy receipts carry no organization. A matching live record
		// in any organization still prevents inheritance.
		if strings.TrimSpace(organizationID) == "" {
			entries, err := reg.Scan()
			if err != nil {
				return conversation.LivenessUnproven
			}
			for _, entry := range entries {
				if entry.Err != nil {
					// A direct follow-up may ignore malformed debris outside
					// the fixed-width record namespace. Inheritance needs a
					// complete scan, including misnamed records.
					if hasConversation && len(entry.Name) != len(id.RecordName()) && errors.Is(entry.Err, sessionshim.ErrRecordInvalid) {
						continue
					}
					return conversation.LivenessUnproven
				}
				r := entry.Record
				if r.SessionID == sessionID && (r.PID <= 0 || d.ownerProcessAlive(r.PID, r.ProcessStartedAt, r.ProcessStartTicks, r.BootID)) {
					return conversation.LivenessRunning
				}
			}
			continue
		}
		rec, err := reg.Get(id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || rec.Identity() != id || rec.PID <= 0 {
			return conversation.LivenessUnproven
		}
		if d.ownerProcessAlive(rec.PID, rec.ProcessStartedAt, rec.ProcessStartTicks, rec.BootID) {
			return conversation.LivenessRunning
		}
	}
	return conversation.LivenessEnded
}

// resolvedCandidate is an unpersisted candidate discovered via explicit
// adopt, org-scoped shim key, or bounded orphan discovery. It is never
// persisted during preview; claim retains it once under the predecessor lock.
type resolvedCandidate struct {
	source          string
	capture         conversation.Capture
	candidatePath   string
	binding         string
	threadStartedAt time.Time
	originalEndedAt time.Time
	retainUntil     time.Time
	endReason       string
	accountProof    conversation.AccountProof
}

// resumeResolution captures every outcome of the shared read-only resolver
// so preview, claim, and diagnostics observe the exact same resolution.
type resumeResolution struct {
	eval               resumeEvaluation
	inheritedFrom      string
	inheritedChain     []string
	recordState        conversation.RecordState
	recordErr          error
	stateReadable      bool
	liveness           conversation.Liveness
	livenessEndedAt    time.Time
	provablyDead       bool
	finalizeRecord     *conversation.Record
	candidate          *resolvedCandidate
	discoveryStatus    string
	discoverySource    string
	discoveryPath      string
	discoveryBinding   string
	discoveryMatches   int
	discoverySubagents int
	discoveryReason    string
	discoveryMessage   string
	historicalSource   string
	historicalProof    conversation.AccountProof
	originalCwd        string
	now                time.Time
}

// Each launch receipt can establish ownership even when a failed spawn
// left no conversation record. Check the successor chain and its source.
func inheritanceReceiptsMatchOrg(store *conversation.Store, orgID, source string, chain []string) bool {
	_, ok := receiptScope(store, orgID, source, chain)
	return ok
}

func receiptScope(store *conversation.Store, orgID, source string, chain []string) (string, bool) {
	for _, id := range append(chain, source) {
		receipt, found, err := store.GetLaunchReceipt(id)
		if orgID == "" {
			orgID = receipt.OrganizationID
		}
		if err != nil || (found && receipt.OrganizationID != "" && receipt.OrganizationID != orgID) {
			return "", false
		}
	}
	return orgID, true
}

// Stop before discovery or login fallback can expose a conflicting identity.
func refusedConversationScope(now time.Time) resumeResolution {
	return resumeResolution{
		now: now, recordState: conversation.RecordStateAbsent, discoveryStatus: "not_found",
		eval: resumeEvaluation{
			refused: true, loginStatus: LoginStatusUnknown,
			reasons: []conversation.Reason{{Code: conversation.ReasonStateMissing, Message: "cannot verify conversation owner"}},
		},
	}
}

// resolveResume runs the single read-only resolution pipeline shared by
// preview (ResumeSession), diagnostics (DiagnoseConversation), and claim
// (admitResume). Resolution order:
//  1. Valid retained record (distinguishing absent/corrupt/unreadable/expired)
//  2. Exact org-scoped shim key/tombstone (or explicit Adopt locator)
//  3. Bounded orphan discovery ONLY for an authorized, provably-dead
//     predecessor with no live owner
//
// resolveResume NEVER writes to disk, finalizes records, deletes credentials,
// claims successors, or launches sessions.
func (d *Daemon) resolveResume(in resumeInput) resumeResolution {
	now := d.conversationNow()
	store := d.conversationStore()
	orgID := strings.TrimSpace(in.orgID)

	res := resumeResolution{
		recordState:     conversation.RecordStateAbsent,
		discoveryStatus: "not_found",
		now:             now,
	}

	effectiveID := in.predecessorID
	// A receipt can constrain a stored record, but cannot authorize
	// discovery in an organization the caller did not specify.
	recordOrg := orgID
	if store != nil {
		srcID, chain, exhausted := d.effectiveConversationSource(store, in.predecessorID, orgID)
		if exhausted {
			res.discoveryStatus = "error"
			res.discoveryReason = reasonInheritanceDepth
			res.discoveryMessage = "native resume inheritance reached the configured depth limit"
			res.eval = resumeEvaluation{refused: true, loginStatus: LoginStatusUnknown, reasons: []conversation.Reason{{Code: res.discoveryReason, Message: res.discoveryMessage}}}
			return res
		}
		var ok bool
		recordOrg, ok = receiptScope(store, orgID, srcID, chain)
		if !ok {
			return refusedConversationScope(now)
		}
		if srcID != in.predecessorID {
			effectiveID = srcID
			res.inheritedFrom = srcID
			res.inheritedChain = chain
		}
	}

	// Step 1: Inspect the durable conversation record without mutating disk.
	var rec *conversation.Record
	if store != nil {
		got, state, err := store.Inspect(effectiveID, now)
		res.recordState = state
		res.recordErr = err
		if state == conversation.RecordStateValid || state == conversation.RecordStateExpired {
			// Enforce strict tenant isolation when the record carries an org id.
			if got.SessionID != effectiveID || (got.OrganizationID != "" && recordOrg != "" && got.OrganizationID != recordOrg) {
				return refusedConversationScope(now)
			}
			if !got.Ended() && state == conversation.RecordStateValid {
				snapshot := got
				res.finalizeRecord = &snapshot
			}
			if !got.Credential.Known() && !got.CredentialUnverified {
				if receipt, hasReceipt, rerr := store.GetLaunchReceipt(effectiveID); rerr == nil && hasReceipt && receipt.Credential.Known() &&
					(receipt.OrganizationID == "" || orgID == "" || receipt.OrganizationID == orgID) {
					got.Credential = receipt.Credential
					res.historicalSource = "launch_receipt"
					res.historicalProof = conversation.AccountProof{
						Credential: receipt.Credential,
						Status:     conversation.AccountProofVerified,
						Source:     "launch_receipt",
					}
				}
			}
			rec = &got
			res.originalCwd = got.Cwd
			res.discoveryStatus = "retained_record"
			res.discoverySource = "store"
			res.discoveryPath = got.StatePath
			if got.Credential.Known() && res.historicalProof.Status == "" {
				res.historicalSource = "record"
				res.historicalProof = conversation.AccountProof{
					Credential: got.Credential,
					Status:     conversation.AccountProofVerified,
					Source:     "record",
				}
			} else if !got.Credential.Known() {
				res.historicalProof = conversation.AccountProof{Status: conversation.AccountProofMissing}
			}
		}
	}

	// Probe liveness strictly read-only (never finalizes here).
	liveness, evidence, endedAt, provablyDead := d.probeLiveness(effectiveID, orgID, rec)
	res.liveness = liveness
	res.livenessEndedAt = endedAt
	res.provablyDead = provablyDead

	var stateReason *conversation.Reason
	var pre []conversation.Reason

	switch res.recordState {
	case conversation.RecordStateCorrupt:
		res.discoveryStatus = "error"
		res.discoveryReason = conversation.ReasonStateCorrupt
		res.discoveryMessage = "retained conversation record is corrupt"
		stateReason = &conversation.Reason{
			Code:    conversation.ReasonStateCorrupt,
			Message: "the conversation record on this host is corrupt: " + res.recordErr.Error(),
		}
	case conversation.RecordStateUnreadable:
		res.discoveryStatus = "error"
		res.discoveryReason = conversation.ReasonStateUnreadable
		res.discoveryMessage = "retained conversation record is unreadable"
		stateReason = &conversation.Reason{
			Code:    conversation.ReasonStateUnreadable,
			Message: "the conversation record on this host is unreadable: " + res.recordErr.Error(),
		}
	case conversation.RecordStateValid:
		if liveness == conversation.LivenessProvenDead {
			retention, err := d.runRetention(effectiveID, rec)
			if err != nil {
				res.finalizeRecord = nil
				res.eval = resumeEvaluation{refused: true, reasons: []conversation.Reason{{Code: conversation.ReasonStateUnreadable, Message: "cannot read retention policy"}}}
				return res
			}
			// The close ignores the receipt, so the store judges the stored record.
			readable, earlier := store.PreviewRetained(*res.finalizeRecord, now)
			res.stateReadable = readable
			// Evaluate preconditions as if closed as failed, without mutating disk.
			endCopy := endedAt
			if endCopy.IsZero() {
				endCopy = now
			}
			until := endCopy.Add(retention)
			if !earlier.IsZero() && earlier.Before(until) {
				until = earlier
			}
			if rec.RetainUntil != nil && rec.RetainUntil.Before(until) {
				until = *rec.RetainUntil
			}
			inMem := *rec
			inMem.EndedAt = &endCopy
			inMem.EndStatus = conversation.EndStatusFailed
			inMem.EndReason = provenGoneEndReasons[evidence]
			inMem.Retained = res.stateReadable
			inMem.RetainUntil = &until
			if !inMem.CredentialUnverified && !inMem.Credential.Known() && len(inMem.CredentialFiles) > 0 {
				if cred := conversation.StateCredential(inMem.StateCapture()); cred.Known() {
					inMem.Credential = cred
					res.historicalSource = "private_login_link"
					res.historicalProof = conversation.AccountProof{
						Credential: cred,
						Status:     conversation.AccountProofVerified,
						Source:     "private_login_link",
					}
				}
			}
			rec = &inMem
			liveness = conversation.LivenessEnded
		} else {
			res.stateReadable = store.RetainedReadable(effectiveID)
		}
	case conversation.RecordStateExpired:
		res.stateReadable = store.RetainedReadable(effectiveID)
	case conversation.RecordStateAbsent:
		if liveness == conversation.LivenessEnded && store != nil {
			// Step 2: Explicit adopt locator OR exact org-scoped shim key/tombstone.
			adopt := in.adopt
			adoptSource := "explicit_adopt"
			adoptEndedAt := endedAt
			if adopt == nil {
				if shimAdopt, shimSource, shimEnd := d.shimResumeKeyAdoptionWithMeta(effectiveID, orgID); shimAdopt != nil {
					adopt = shimAdopt
					adoptSource = shimSource
					if !shimEnd.IsZero() {
						adoptEndedAt = shimEnd
					}
				}
			}
			switch {
			case adopt != nil:
				cand, reason := d.inspectCodexAdopt(effectiveID, orgID, *adopt, adoptSource, adoptEndedAt, now)
				if reason != nil {
					switch reason.Code {
					case conversation.ReasonDiscoveryIncomplete:
						res.discoveryStatus = "incomplete"
					case conversation.ReasonDiscoveryAmbiguous:
						res.discoveryStatus = "ambiguous"
					case conversation.ReasonDiscoverySubagentOnly:
						res.discoveryStatus = "subagent_only"
					default:
						res.discoveryStatus = "error"
					}
					res.discoverySource = adoptSource
					res.discoveryReason = reason.Code
					res.discoveryMessage = reason.Message
					stateReason = reason
				} else if cand != nil {
					if in.candidateBinding != "" && cand.binding != in.candidateBinding {
						stateReason = &conversation.Reason{
							Code:    conversation.ReasonCandidateChanged,
							Message: "the discovered conversation candidate changed since preview",
						}
						res.discoveryStatus = "error"
						res.discoveryReason = conversation.ReasonCandidateChanged
						res.discoveryMessage = stateReason.Message
					} else {
						res.candidate = cand
						res.discoveryStatus = "shim_key"
						if adoptSource == "explicit_adopt" {
							res.discoveryStatus = "explicit_adopt"
						}
						res.discoverySource = adoptSource
						res.discoveryPath = cand.candidatePath
						res.discoveryBinding = cand.binding
						res.discoveryMatches = 1
						res.originalCwd = cand.capture.Cwd
						res.historicalProof = cand.accountProof
						res.historicalSource = cand.accountProof.Source
						rec = candidateRecord(effectiveID, cand, now)
						res.stateReadable = true
					}
				}
			case provablyDead:
				// Step 3: Bounded orphan discovery ONLY for an authorized,
				// provably-dead predecessor (independent reaped evidence, no
				// live owner).
				orphanIn := in
				orphanIn.predecessorID = effectiveID
				d.resolveOrphanDiscovery(orphanIn, orgID, endedAt, now, &res, &rec, &liveness, &evidence, &stateReason)
			default:
				res.discoveryStatus = "skipped"
				res.discoveryMessage = "orphan discovery requires independent terminal or reaped proof that the predecessor is dead"
			}
		} else if liveness == conversation.LivenessRunning || liveness == conversation.LivenessUnproven {
			res.discoveryStatus = "skipped"
			res.discoveryMessage = "predecessor is not proven dead"
		}
	}

	if cand := res.candidate; cand != nil {
		d.reconcileLaunchReceipt(store, effectiveID, cand)
		res.historicalProof = cand.accountProof
		res.historicalSource = cand.accountProof.Source
		rec = candidateRecord(effectiveID, cand, now)
	}
	ev := resumeEvaluation{
		rec:              rec,
		inheritedFrom:    res.inheritedFrom,
		harness:          conversation.NormalizeHarness(in.harness),
		predecessor:      predecessorClass(evidence),
		evidence:         evidence,
		candidateBinding: res.discoveryBinding,
	}
	if rec != nil {
		ev.conversationID, ev.branch = rec.ConversationID, rec.Branch
		ev.conversationCredential = rec.Credential
		ev.savedStateAvailable = rec.Retained && res.stateReadable && !rec.Expired(now)
		if ev.harness == "" {
			ev.harness = conversation.NormalizeHarness(rec.Harness)
		}
		if in.conversationID != "" && in.conversationID != rec.ConversationID {
			pre = append(pre, conversation.Reason{
				Code:    conversation.ReasonStateMissing,
				Message: fmt.Sprintf("the retained conversation is %s, not the expected %s", rec.ConversationID, in.conversationID),
			})
		}
	}
	if rec == nil && store != nil && res.recordState == conversation.RecordStateAbsent {
		// A receipt identifies the launch but cannot make it resumable.
		if receipt, ok, err := store.GetLaunchReceipt(effectiveID); err == nil && ok && (orgID == "" || receipt.OrganizationID == "" || receipt.OrganizationID == orgID) {
			if ev.harness == "" {
				ev.harness = receipt.Harness
			}
			ev.conversationCredential = receipt.Credential
			if receipt.Credential.Known() {
				res.historicalProof = conversation.AccountProof{Credential: receipt.Credential, Status: conversation.AccountProofVerified, Source: "launch_receipt"}
			}
		}
	}
	switch {
	case in.credential != nil && in.credential.Known() && !in.endpointBound:
		ev.credential, ev.credentialSource = *in.credential, "request"
	case in.endpointBound || d.opts.SpawnerOptions.OnPreSpawn != nil:
		ev.credentialSource = "runner"
	case ev.harness != "":
		ev.credential, ev.credentialSource = d.launchCredential(ev.harness, in.authMode, in.env, in.interactive, in.platformGateway), "host"
		ev.launchAssumption = "headless launch without an endpoint binding"
		if in.interactive {
			ev.launchAssumption = "interactive launch without an endpoint binding or platform gateway"
			if in.platformGateway {
				ev.launchAssumption = "interactive launch with a platform gateway and no endpoint binding"
			}
		}
	}
	ev.loginStatus = classifyLoginStatus(ev.conversationCredential, ev.credential)
	if store != nil {
		if holder, ok := store.SuccessorOf(effectiveID); ok {
			if res.inheritedFrom == "" || !containsSessionID(res.inheritedChain, holder) {
				ev.resumedBy = holder
				pre = append(pre, conversation.Reason{
					Code:    conversation.ReasonPredecessorAlreadyResumed,
					Message: "session " + holder + " already resumed this conversation; a predecessor resumes at most once",
				})
			}
		}
	}
	// Only the successor check can wait. A missing predecessor credential
	// still refuses native resume and every same-account continuation.
	pending := ev.credentialSource == "runner" && rec != nil && rec.Credential.Known()
	decision := conversation.DecideWithStateReason(
		rec,
		res.stateReadable,
		stateReason,
		liveness,
		conversation.Request{Mode: in.mode, Harness: in.harness, Credential: ev.credential, CredentialPending: pending},
		now,
	)
	// Attach specific historical account conflict/untrusted detail when applicable.
	if res.historicalProof.Status == conversation.AccountProofConflict || res.historicalProof.Status == conversation.AccountProofUntrusted {
		for i := range decision.Reasons {
			if decision.Reasons[i].Code == conversation.ReasonCredentialUnverified && res.historicalProof.Err != nil {
				decision.Reasons[i].Message = res.historicalProof.Err.Error()
				break
			}
		}
	}
	ev.mode, ev.refused, ev.reasons = decision.Mode, decision.Refused, decision.Reasons
	if len(pre) > 0 && !decision.Refused && in.mode != conversation.ModeLossy {
		ev.reasons = append(pre, ev.reasons...)
		if in.mode == conversation.ModeNative {
			ev.mode, ev.refused = "", true
		} else {
			ev.mode = conversation.ModeLossy
		}
	} else if len(pre) > 0 && decision.Refused {
		ev.reasons = append(pre, ev.reasons...)
	}
	if in.requireSameAccount && !ev.refused && !pending {
		if why, ok := sameAccount(rec, ev.credential); !ok {
			ev.mode, ev.refused = "", true
			ev.reasons = append(ev.reasons, why)
		}
	}
	if liveness == conversation.LivenessEnded {
		repoURL := strings.TrimSpace(in.repository)
		if repoURL == "" && rec != nil {
			repoURL = strings.TrimSpace(rec.Repository)
		}
		ws, wsReason := d.evaluateResumeWorkspace(in.workspacePolicy, repoURL, ev.branch)
		ev.workspace = ws
		if wsReason != nil {
			ev.mode, ev.refused = "", true
			ev.reasons = append(ev.reasons, *wsReason)
		}
	}
	res.eval = ev
	return res
}

func (d *Daemon) resolveOrphanDiscovery(
	in resumeInput,
	orgID string,
	tombEndedAt time.Time,
	now time.Time,
	res *resumeResolution,
	rec **conversation.Record,
	liveness *conversation.Liveness,
	evidence *string,
	stateReason **conversation.Reason,
) {
	wtRoot := d.conversationWorktreeRoot()
	var worktreePaths []string
	if wtRoot != "" && in.predecessorID != "" {
		worktreePaths = append(worktreePaths, filepath.Join(wtRoot, in.predecessorID))
	}
	if strings.TrimSpace(in.cwd) != "" {
		worktreePaths = append(worktreePaths, filepath.Clean(in.cwd))
		res.originalCwd = filepath.Clean(in.cwd)
	} else if len(worktreePaths) > 0 {
		res.originalCwd = worktreePaths[0]
	}

	query := orphanDiscoveryQuery{
		PredecessorID:          in.predecessorID,
		OrganizationID:         orgID,
		Harness:                in.harness,
		WorktreeRoot:           wtRoot,
		WorktreePaths:          worktreePaths,
		ExplicitCwd:            strings.TrimSpace(in.cwd),
		ExpectedConversationID: strings.TrimSpace(in.conversationID),
	}

	var uniqueHits []orphanDiscoveryResult
	var ambiguousHit *orphanDiscoveryResult
	var incompleteHit *orphanDiscoveryResult
	var subagentHit *orphanDiscoveryResult
	var liveOwnerHit *orphanDiscoveryResult

	for _, disc := range d.orphanDiscoverers() {
		if query.Harness != "" && disc.Harness() != query.Harness {
			continue
		}
		got := disc.Discover(query)
		switch got.Status {
		case conversation.CodexDiscoveryLiveOwner:
			cp := got
			liveOwnerHit = &cp
		case conversation.CodexDiscoveryAmbiguous:
			cp := got
			ambiguousHit = &cp
		case conversation.CodexDiscoveryIncomplete:
			cp := got
			incompleteHit = &cp
		case conversation.CodexDiscoverySubagentOnly:
			cp := got
			subagentHit = &cp
		case conversation.CodexDiscoveryUnique:
			uniqueHits = append(uniqueHits, got)
		}
	}

	switch {
	case liveOwnerHit != nil:
		*liveness = conversation.LivenessRunning
		*evidence = EvidenceLiveOwner
		res.liveness = conversation.LivenessRunning
		res.provablyDead = false
		res.discoveryStatus = "live_owner"
		res.discoverySource = liveOwnerHit.Source
		res.discoveryReason = conversation.ReasonPredecessorRunning
		res.discoveryMessage = liveOwnerHit.Reason
		return
	case ambiguousHit != nil:
		res.discoveryStatus = "ambiguous"
		res.discoverySource = ambiguousHit.Source
		res.discoveryMatches = ambiguousHit.TopLevelMatches
		res.discoverySubagents = ambiguousHit.SubagentMatches
		res.discoveryReason = conversation.ReasonDiscoveryAmbiguous
		res.discoveryMessage = ambiguousHit.Reason
		*stateReason = &conversation.Reason{
			Code:    conversation.ReasonDiscoveryAmbiguous,
			Message: ambiguousHit.Reason,
		}
		return
	case len(uniqueHits) > 1:
		res.discoveryStatus = "ambiguous"
		res.discoveryMatches = len(uniqueHits)
		res.discoveryReason = conversation.ReasonDiscoveryAmbiguous
		res.discoveryMessage = fmt.Sprintf("found %d matching orphaned conversations across harnesses", len(uniqueHits))
		*stateReason = &conversation.Reason{
			Code:    conversation.ReasonDiscoveryAmbiguous,
			Message: res.discoveryMessage,
		}
		return
	case incompleteHit != nil:
		res.discoveryStatus = "incomplete"
		res.discoverySource = incompleteHit.Source
		res.discoveryMatches = incompleteHit.TopLevelMatches
		res.discoverySubagents = incompleteHit.SubagentMatches
		res.discoveryReason = conversation.ReasonDiscoveryIncomplete
		res.discoveryMessage = incompleteHit.Reason
		*stateReason = &conversation.Reason{
			Code:    conversation.ReasonDiscoveryIncomplete,
			Message: incompleteHit.Reason,
		}
		return
	case len(uniqueHits) == 0 && subagentHit != nil:
		res.discoveryStatus = "subagent_only"
		res.discoverySource = subagentHit.Source
		res.discoverySubagents = subagentHit.SubagentMatches
		res.discoveryReason = conversation.ReasonDiscoverySubagentOnly
		res.discoveryMessage = subagentHit.Reason
		*stateReason = &conversation.Reason{
			Code:    conversation.ReasonDiscoverySubagentOnly,
			Message: subagentHit.Reason,
		}
		return
	case len(uniqueHits) == 0:
		res.discoveryStatus = "not_found"
		res.discoveryMessage = "no matching orphaned conversation found under approved roots"
		return
	}

	hit := uniqueHits[0]
	if in.candidateBinding != "" && hit.Binding != in.candidateBinding {
		res.discoveryStatus = "error"
		res.discoverySource = hit.Source
		res.discoveryReason = conversation.ReasonCandidateChanged
		res.discoveryMessage = "the discovered orphaned conversation changed since preview"
		*stateReason = &conversation.Reason{
			Code:    conversation.ReasonCandidateChanged,
			Message: res.discoveryMessage,
		}
		return
	}

	origEnd := chooseOriginalEndTime(tombEndedAt, hit.OriginalEndedAt, now)
	retention, err := d.conversationRetentionFor(in.predecessorID)
	if err != nil {
		*stateReason = &conversation.Reason{Code: conversation.ReasonStateUnreadable, Message: "cannot read retention policy"}
		return
	}
	retainUntil := origEnd.Add(retention)

	cand := &resolvedCandidate{
		source:          hit.Source,
		capture:         hit.Capture,
		candidatePath:   hit.CandidatePath,
		binding:         hit.Binding,
		threadStartedAt: hit.ThreadStartedAt,
		originalEndedAt: origEnd,
		retainUntil:     retainUntil,
		endReason:       orphanReapedEndReason,
		accountProof:    hit.AccountProof,
	}
	res.candidate = cand
	res.discoveryStatus = "orphan_codex"
	res.discoverySource = hit.Source
	res.discoveryPath = cand.candidatePath
	res.discoveryBinding = cand.binding
	res.discoveryMatches = 1
	res.discoverySubagents = hit.SubagentMatches
	if cand.capture.Cwd != "" {
		res.originalCwd = cand.capture.Cwd
	}
	res.historicalProof = cand.accountProof
	res.historicalSource = cand.accountProof.Source
	*rec = candidateRecord(in.predecessorID, cand, now)
	res.stateReadable = true
}

// chooseOriginalEndTime picks the original session end time without restarting
// retention clocks forward. A reaped tombstone observation wins when present;
// otherwise the rollout file's mtime is used; neither may exceed now.
func chooseOriginalEndTime(tombEndedAt, artifactTime, now time.Time) time.Time {
	end := tombEndedAt
	if end.IsZero() {
		end = artifactTime
	}
	if end.IsZero() || end.After(now) {
		end = now
	}
	return end
}

func (d *Daemon) reconcileLaunchReceipt(store *conversation.Store, id string, cand *resolvedCandidate) {
	c := &cand.capture
	c.LaunchCredentialVersion = conversation.LaunchCredentialVersion
	receipt, found, err := store.GetLaunchReceipt(id)
	if !found && err == nil {
		// Finalization must not infer a login from a rejected proof.
		if cand.accountProof.Status != conversation.AccountProofVerified {
			c.Credential = conversation.Credential{}
			c.CredentialUnverified = true
		}
		return
	}
	home := receipt.Locator.CodexHome
	if err == nil && home != "" && home != c.StatePath {
		// The system temporary directory may itself be a symlink.
		home, err = adoptableHome(home, d.opts.conversationAdoptRoots)
	}
	proof := conversation.AccountProof{Source: "launch_receipt", Status: conversation.AccountProofUntrusted}
	switch {
	case err != nil || receipt.Harness != c.Harness || receipt.LaunchCredentialVersion != conversation.LaunchCredentialVersion:
	case c.OrganizationID != "" && receipt.OrganizationID != "" && receipt.OrganizationID != c.OrganizationID:
	// A reused session ID can refer to an older thread or another private
	// home even when both launches used the same account.
	case c.Harness != conversation.HarnessCodex || cand.threadStartedAt.Before(receipt.LaunchedAt) || (home != "" && home != c.StatePath):
	// The worker may create its home and resolve its login after admission.
	// An incomplete receipt cannot contradict independent verified evidence,
	// unless the launch ran with a credential that nobody could name.
	case !receipt.OwnCredential && cand.accountProof.Status == conversation.AccountProofVerified && c.Credential.Known() &&
		(!receipt.Credential.Known() || receipt.Credential == c.Credential):
		proof = cand.accountProof
	case home == "":
	case !receipt.Credential.Known():
		proof.Status = conversation.AccountProofMissing
	case cand.accountProof.Status == conversation.AccountProofMissing:
		proof.Status = conversation.AccountProofVerified
		proof.Credential = receipt.Credential
	default:
		proof.Status = conversation.AccountProofConflict
	}
	cand.accountProof = proof
	c.Credential = proof.Credential
	c.CredentialUnverified = !proof.Credential.Known()
}

func candidateRecord(predecessorID string, cand *resolvedCandidate, now time.Time) *conversation.Record {
	end := cand.originalEndedAt
	if end.IsZero() {
		end = now
	}
	until := cand.retainUntil
	return &conversation.Record{
		SessionID:   predecessorID,
		Capture:     cand.capture,
		CapturedAt:  end,
		EndedAt:     &end,
		EndStatus:   conversation.EndStatusEnded,
		EndReason:   cand.endReason,
		Retained:    true,
		RetainUntil: &until,
	}
}

// probeLiveness classifies the predecessor's liveness strictly read-only.
// It never writes to or finalizes the conversation store.
func (d *Daemon) probeLiveness(sessionID, orgID string, rec *conversation.Record) (conversation.Liveness, string, time.Time, bool) {
	if d.sessionRunningHere(sessionID) {
		return conversation.LivenessRunning, EvidenceRunningHere, time.Time{}, false
	}
	if d.lookupShimLiveness(sessionID, orgID, rec != nil) != conversation.LivenessEnded {
		return conversation.LivenessUnproven, EvidenceNoProof, time.Time{}, false
	}
	if rec == nil {
		if tomb, ok := d.shimReapedTombstone(sessionID, orgID); ok {
			return conversation.LivenessEnded, EvidenceShimReaped, tomb.ObservedAt(), true
		}
		return conversation.LivenessEnded, EvidenceNoRecord, time.Time{}, false
	}
	if rec.Ended() {
		ev := endedEvidence(rec.EndReason)
		var endedAt time.Time
		if rec.EndedAt != nil {
			endedAt = *rec.EndedAt
		}
		return conversation.LivenessEnded, ev, endedAt, predecessorClass(ev) == PredecessorEnded
	}
	evidence, tombTime := d.harnessProvenGoneScoped(rec, orgID)
	if evidence == "" {
		return conversation.LivenessUnproven, EvidenceNoProof, time.Time{}, false
	}
	return conversation.LivenessProvenDead, evidence, tombTime, true
}

// inspectCodexAdopt validates an explicit AdoptCodexState or org-scoped shim
// resume locator without writing anything to disk.
func (d *Daemon) inspectCodexAdopt(
	predecessorID, orgID string,
	adopt AdoptCodexState,
	source string,
	tombEndedAt, now time.Time,
) (*resolvedCandidate, *conversation.Reason) {
	home := strings.TrimSpace(adopt.CodexHome)
	if !filepath.IsAbs(home) {
		return nil, &conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: codexHome must be an absolute path"}
	}
	if hasPathTraversalSegment(home) {
		return nil, &conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: codexHome must not contain path traversal"}
	}
	resolvedHome, err := adoptableHome(home, d.opts.conversationAdoptRoots)
	if err != nil {
		return nil, &conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: " + err.Error()}
	}

	privateHome := strings.HasPrefix(filepath.Base(resolvedHome), conversation.PrivateCodexHomePrefix)
	if privateHome && conversation.PrivateCodexHomeHasLiveOwner(resolvedHome, d.ownerProcessAlive) {
		return nil, &conversation.Reason{Code: conversation.ReasonPredecessorRunning, Message: "the named codex home still has a live owner process"}
	}

	disc := conversation.DiscoverCodexOrphanInHome(resolvedHome, conversation.CodexOrphanQuery{
		SessionID:               predecessorID,
		ExplicitCwd:             strings.TrimSpace(adopt.Cwd),
		ExpectedConversationID:  strings.TrimSpace(adopt.ConversationID),
		AllowAnyCwdInSingleHome: strings.TrimSpace(adopt.ConversationID) == "" && strings.TrimSpace(adopt.Cwd) == "",
		MaxRolloutsPerHome:      d.opts.conversationMaxRolloutsPerHome,
		OwnerAlive:              d.ownerProcessAlive,
	})
	switch disc.Status {
	case conversation.CodexDiscoveryAmbiguous:
		return nil, &conversation.Reason{Code: conversation.ReasonDiscoveryAmbiguous, Message: disc.Reason}
	case conversation.CodexDiscoveryIncomplete:
		return nil, &conversation.Reason{Code: conversation.ReasonDiscoveryIncomplete, Message: disc.Reason}
	case conversation.CodexDiscoverySubagentOnly:
		return nil, &conversation.Reason{Code: conversation.ReasonDiscoverySubagentOnly, Message: disc.Reason}
	case conversation.CodexDiscoveryLiveOwner:
		return nil, &conversation.Reason{Code: conversation.ReasonPredecessorRunning, Message: disc.Reason}
	case conversation.CodexDiscoveryNotFound:
		if id := strings.TrimSpace(adopt.ConversationID); id != "" {
			return nil, &conversation.Reason{
				Code:    conversation.ReasonStateMissing,
				Message: fmt.Sprintf("the named codex state cannot be adopted: codexHome holds no readable rollout of thread %s", id),
			}
		}
		return nil, &conversation.Reason{
			Code:    conversation.ReasonStateMissing,
			Message: "the named codex state cannot be adopted: codexHome holds no top-level thread to infer",
		}
	}

	c := disc.Candidate
	capture := conversation.Capture{
		Harness:        conversation.HarnessCodex,
		ConversationID: c.ConversationID,
		StateKind:      conversation.StateKindCodexHome,
		StatePath:      resolvedHome,
		Cwd:            firstNonEmpty(strings.TrimSpace(adopt.Cwd), c.Cwd),
		Branch:         adopt.Branch,
		OrganizationID: orgID,
		Credential:     c.AccountProof.Credential,
	}
	if privateHome {
		capture.CredentialFiles = []string{
			filepath.Join(resolvedHome, conversation.CodexLoginFile),
			filepath.Join(resolvedHome, "mcp-gateway-fallback-bearer"),
		}
	}
	if err := capture.Validate(); err != nil {
		return nil, &conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: " + err.Error()}
	}
	origEnd := chooseOriginalEndTime(tombEndedAt, c.ModTime, now)
	retention, err := d.conversationRetentionFor(predecessorID)
	if err != nil {
		return nil, &conversation.Reason{Code: conversation.ReasonStateUnreadable, Message: "cannot read retention policy"}
	}
	endReason := adoptedEndReason
	if source == "shim_tombstone" && !tombEndedAt.IsZero() {
		endReason = orphanReapedEndReason
	}
	return &resolvedCandidate{
		source:          source,
		capture:         capture,
		candidatePath:   resolvedHome,
		binding:         c.Binding,
		threadStartedAt: c.StartedAt,
		originalEndedAt: origEnd,
		retainUntil:     origEnd.Add(retention),
		endReason:       endReason,
		accountProof:    c.AccountProof,
	}, nil
}

// retainCandidateOnce persists an adopted or orphaned candidate into the
// conversation store exactly once, preserving original end time and stricter
// expiry. Must be called under d.lockPredecessor(predecessorID).
func (d *Daemon) retainCandidateOnce(
	store *conversation.Store,
	predecessorID string,
	cand *resolvedCandidate,
	now time.Time,
) (*conversation.Record, error) {
	// If already persisted by a prior step/retry, reuse it without restarting clocks.
	if existing, state, err := store.Inspect(predecessorID, now); err == nil && state == conversation.RecordStateValid && existing.Ended() && existing.Retained {
		return &existing, nil
	}
	if !now.Before(cand.retainUntil) {
		return nil, errors.New("candidate passed its retention period")
	}
	retention, err := d.conversationRetentionFor(predecessorID)
	if err != nil {
		return nil, err
	}
	captured, err := store.CaptureWithRetention(predecessorID, cand.capture, cand.originalEndedAt, time.Time{}, &retention)
	if err != nil {
		return nil, err
	}
	rec, found, err := store.FinalizeWith(predecessorID, conversation.FinalizeOptions{
		Expected:    &captured,
		Status:      conversation.EndStatusEnded,
		Reason:      cand.endReason,
		EndedAt:     cand.originalEndedAt,
		Retention:   retention,
		RetainUntil: cand.retainUntil,
		Now:         now,
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("conversation changed during adoption")
	}
	return &rec, nil
}

func hasPathTraversalSegment(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
