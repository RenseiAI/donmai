package sessionshim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

// Options configure a Shim.
type Options struct {
	// Identity is the session's sole lifecycle identity. Required.
	Identity Identity

	// Registry is where the discovery record and terminal tombstone are
	// published. Required.
	Registry *Registry

	// Workload selects the profile this shim serves. Zero means the PTY
	// (interactive) profile, which is the released behaviour. A headless
	// shim owns the runner's process group with no PTY, no output stream,
	// and no ring.
	Workload Workload

	// Spec is the PTY spec for the harness this shim will own. It is used
	// only by the interactive profile; a headless start ignores it.
	Spec ptyhost.Spec

	// WorkareaPath is the workarea the harness runs against. It is recorded and
	// verified at adoption, so a shim cannot be adopted into a workarea other
	// than the one it is actually running in.
	WorkareaPath string
	// WorkareaRoot is the optional session-owned lifecycle root. Empty preserves
	// the released discovery-record bytes for legacy flat workareas.
	WorkareaRoot string

	// Orphan bounds the controller-loss rule. A zero policy uses
	// DefaultOrphanPolicy.
	Orphan OrphanPolicy

	// FinalScreenWindow retains post-Exit snapshot service for an attached
	// controller. Non-positive values use the same 60s default as attachclient.
	FinalScreenWindow time.Duration

	// ProcessEpoch is the monotonic per-session value for this shim incarnation.
	ProcessEpoch uint64

	// ProtocolMin/ProtocolMax optionally narrow this shim's supported range.
	// Zero/zero uses the build range; immutable overlap fixtures use max 2.
	// The headless profile has no range to narrow: it advertises exactly
	// [shimwire.HeadlessMin, shimwire.HeadlessMax] (see shimProtocolRange).
	ProtocolMin uint32
	ProtocolMax uint32

	Logger *slog.Logger

	// Now lets tests drive deterministic timestamps.
	Now func() time.Time

	// AfterFunc replaces time.AfterFunc for the orphan deadline. Nil uses the
	// real clock; tests pair it with Now to drive the §D8 deadline, successor
	// holds and their expiry on one fake clock.
	AfterFunc func(time.Duration, func()) OrphanTimer

	// onTerminalCourtesy is the unexported test seam described on Shim's field
	// of the same name. It is set HERE rather than on the returned Shim because
	// Start launches watchHarness before it returns: a harness that exits on
	// its own reads the field from that goroutine, so assigning it afterwards
	// is an unsynchronized cross-goroutine write with no happens-before edge —
	// a data race whether or not a given run happens to lose it.
	onTerminalCourtesy func()
	// courtesyAfter is the same-package test seam on Shim of the same name.
	courtesyAfter func(time.Duration) <-chan time.Time
	// postInstallFailure is a nil-default same-package test seam. It is called
	// only after controller installation and before loop ownership transfers.
	postInstallFailure func(string) error
	// refuseHolds is the same-package test seam on Shim of the same name.
	refuseHolds bool
}

func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// OrphanTimer is the subset of *time.Timer the orphan deadline uses.
type OrphanTimer interface {
	Stop() bool
	Reset(time.Duration) bool
}

func (o Options) afterFunc() func(time.Duration, func()) OrphanTimer {
	if o.AfterFunc != nil {
		return o.AfterFunc
	}
	return func(d time.Duration, f func()) OrphanTimer { return time.AfterFunc(d, f) }
}

func (o Options) now() func() time.Time {
	if o.Now != nil {
		return o.Now
	}
	return time.Now
}

// Shim is the durable owner of one session, interactive or headless.
//
// An interactive shim owns the harness process group, the PTY master, the
// VT/snapshot state, the output sequence, the bounded replay ring, and the
// final exit observation. A headless shim owns the runner's process group
// with no PTY, no output stream, and no ring; its terminal observation is the
// runner's own exit. In both profiles, whichever daemon happens to be running
// is only its CONTROLLER, attached over a socket and replaceable at any
// moment. That inversion is the entire point: a daemon upgrade closes a
// socket, not a terminal — and not a run.
type Shim struct {
	id                Identity
	registry          *Registry
	workload          Workload
	sess              *ptyhost.Session
	runner            RunnerProcess
	ln                *net.UnixListener
	logger            *slog.Logger
	now               func() time.Time
	afterFunc         func(time.Duration, func()) OrphanTimer
	orphan            OrphanPolicy
	finalScreenWindow time.Duration

	shimID       string
	epoch        uint64
	self         ProcessIdentity
	harness      ProcessIdentity
	workarea     string
	workareaRoot string
	protocolMin  uint32
	protocolMax  uint32

	socketPath string
	socketDev  uint64
	socketIno  uint64

	// flowMu serializes publication of the back-pressure sidecar. It is
	// deliberately NOT recordMu: the sidecar is a different file with a
	// different lifetime, and a flow transition must never queue behind a
	// discovery-record write (or the other way round) on a session whose
	// consumer is already stalled.
	flowMu   sync.Mutex
	flowLast ptyhost.OutputFlowState

	// recordMu serializes every write to this session's registry entry against
	// every other one. s.mu alone is not enough: it guards the fields, while the
	// hazard is two DISK writes interleaving — a controller-loss republish and
	// the terminal withdrawal racing each other can otherwise resurrect a
	// liveness record for a harness that is provably gone.
	recordMu sync.Mutex
	// handshakeMu serializes Hello-time output barriers. Two same-UID controller
	// dials cannot each freeze a different LastSeq and then race Welcome commits.
	handshakeMu sync.Mutex
	// resumeKey is the harness's native resume locator as this shim last saw it
	// on disk. It is protected by recordMu because it is read and written only
	// while composing a record. The shim never produces it — the Codex harness
	// publishes it into the registry from its own goroutine — so this field is a
	// cache whose only job is to keep a republish from being the write that
	// erases it.
	resumeKey *ResumeKey
	// headlessOutbox is the outbox pointer the headless tombstone names. It
	// is protected by recordMu because it is read while composing the
	// tombstone. Set once at StartHeadless; never touched on the interactive
	// profile.
	headlessOutbox headlessOutbox
	// ackedSeq is protected by recordMu because advancing it and publishing its
	// sidecar are one durability transition. On a headless shim it is the
	// terminal acknowledgement cursor (§4): 0 until the controller durably
	// records the HeadlessExit, 1 after. The interactive profile uses it as
	// the host output sequence cursor instead.
	ackedSeq          uint64
	terminalPublished bool
	// terminalSeq is the host sequence the terminal proof froze — the Exit
	// frame's own sequence, the same value the tombstone carries as LastSeq. It
	// is the ceiling every post-terminal acknowledgement is measured against.
	terminalSeq uint64
	ackNotify   chan struct{}

	mu    sync.Mutex
	gen   shimwire.Generation
	phase shimwire.Phase
	// ctrl is the CURRENT controller connection. Exactly one may hold authority;
	// adopting a new one closes this.
	ctrl        *controllerConn
	orphanTimer OrphanTimer
	// hold is the successor hold honoured in the current orphan episode, or
	// nil. It is cleared by controller installation and by a new episode. See
	// successor_hold.go.
	hold            *orphanHold
	holdFlushQueued bool
	// holdGeneration is the last holder generation this shim assigned; it
	// only grows, so the newest successor wins without a wall clock.
	holdGeneration uint64
	// orphanedAt is when the shim last lost its controller (or started
	// without one). Renewals never move it; it is what a successor's hold
	// ceiling is measured from.
	orphanedAt time.Time
	// refuseHolds is a same-package test seam that answers holds exactly as
	// a shim that predates them.
	refuseHolds bool
	// orphanEpisode fences callbacks from timers that were cancelled by a later
	// adoption or replaced by a later controller-loss episode. orphanExpiring
	// records that a matching deadline already won the lifecycle race, before
	// its bounded terminalization starts.
	orphanEpisode      uint64
	orphanExpiring     bool
	tombstoned         bool
	closed             bool
	stopped            bool
	finalScreenTimer   *time.Timer
	ptyMoveHooks       *PTYMoveHooks
	headlessMovePrep   *HeadlessMovePrepareResult
	movePrepared       bool
	movePreparedGen    uint64
	movePrepareTimer   *time.Timer
	movePrepareTimeout time.Duration
	moveOwner          *moveAttempt
	teardowns          int // ordinary teardowns that run or wait, see besideNoMove

	closeOnce                sync.Once
	stopOnce                 sync.Once
	done                     chan struct{}
	acceptDone               chan struct{}
	terminalDone             chan struct{}
	terminalDoneOnce         sync.Once
	doneOnce                 sync.Once
	finalScreenWindowOnce    sync.Once
	finalScreenWindowStarted chan struct{}
	// onTerminalCourtesy runs at the boundary between the durable terminal
	// proof and the best-effort delivery that follows it. It is nil in every
	// production build; it exists so a test can observe WHICH side of that
	// boundary the tombstone is written on, which no timing assertion can do
	// reliably when a controller happens to drain quickly.
	//
	// It is set ONCE, from Options, before Start launches watchHarness — the
	// goroutine that reads it. Assigning it on a returned Shim would be an
	// unsynchronized cross-goroutine write.
	onTerminalCourtesy func()
	// courtesyAfter times the courtesy windows after the terminal proof. It is
	// time.After in every production build; a test that must tell an answered
	// window from an expired one decides itself when they expire.
	courtesyAfter      func(time.Duration) <-chan time.Time
	postInstallFailure func(string) error
}

// controllerConn is one attached controller.
type controllerConn struct {
	// moveGroupExit is the controller’s opt-in to the extra commit reply field.
	moveGroupExit bool

	conn        *net.UnixConn
	w           *shimwire.Writer
	lifecycleMu sync.Mutex
	sub         agent.InteractiveSubscription
	closed      bool
	selected    uint32
	// profile is the workload shape this connection carries, from the
	// Hello workload advertisement (interactive unless the shim declared
	// headless). The control read consults it so a headless connection
	// refuses PTY-shaped frames at the reader, never in dispatch.
	profile           shimwire.Profile
	checkpointRequest shimwire.CheckpointRequest
	checkpointResult  []shimwire.Message
	snapshotLedger    map[uint64]*snapshotLedgerEntry
	emissionMu        sync.Mutex
	emissionBySeq     map[uint64]*snapshotLedgerEntry
	// credentialLedger keys first-seen CredentialUpdate bodies by request id so
	// an exact retry replays its first result and a reused id with changed
	// content is duplicate_changed. It is per connection, like the snapshot
	// retry ledger, and bounded by credentialRetryLedgerLimit.
	credentialLedger map[uint64]*credentialLedgerEntry
	pumpDone         chan struct{}
	barrierMu        sync.Mutex
	outputBarrier    *ptyhost.OutputBarrier
	barrierTimer     *time.Timer
	barrierState     uint8
	closeOnce        sync.Once
}

const (
	outputBarrierNone uint8 = iota
	outputBarrierPending
	outputBarrierConsumed
	outputBarrierFailed
)

const adoptionOutputBarrierTimeout = 30 * time.Second

const snapshotRetryLedgerLimit = 1024

// credentialRetryLedgerLimit bounds the per-connection credential-update
// ledger the same way the snapshot retry ledger is bounded: an unbounded map
// of request ids is a memory commitment to a peer that names them.
const credentialRetryLedgerLimit = 1024

// credentialLedgerEntry is one first-seen CredentialUpdate with the result
// its exact retry must replay byte-for-byte.
type credentialLedgerEntry struct {
	request shimwire.CredentialUpdate
	result  shimwire.CredentialResult
}

// Matches attachclient's post-Exit service window (§12.2).
const defaultFinalScreenWindow = 60 * time.Second

type snapshotLedgerEntry struct {
	request   shimwire.SnapshotRequest
	result    shimwire.SnapshotResult
	delivered chan struct{}
	writeErr  error
}

func (c *controllerConn) close() {
	c.closeOnce.Do(func() {
		c.failOutputBarrier()
		c.lifecycleMu.Lock()
		c.closed = true
		sub := c.sub
		c.lifecycleMu.Unlock()
		if sub != nil {
			_ = sub.Close()
		}
		_ = c.conn.Close()
	})
}

// installSubscription transfers one handshake-owned subscription to this
// controller, or closes it when controller teardown already won the race.
func (c *controllerConn) installSubscription(sub agent.InteractiveSubscription) bool {
	c.lifecycleMu.Lock()
	if c.closed {
		c.lifecycleMu.Unlock()
		if sub != nil {
			_ = sub.Close()
		}
		return false
	}
	c.sub = sub
	c.lifecycleMu.Unlock()
	return true
}

// startControllerLoops linearizes the two known live loops against controller
// close without invoking an arbitrary callback while lifecycleMu is held.
func (s *Shim) startControllerLoops(ctrl *controllerConn, r *shimwire.Reader) bool {
	ctrl.lifecycleMu.Lock()
	defer ctrl.lifecycleMu.Unlock()
	if ctrl.closed {
		return false
	}
	go s.pumpOutput(ctrl)
	go s.readControl(ctrl, r)
	return true
}

func (c *controllerConn) installOutputBarrier(barrier *ptyhost.OutputBarrier) {
	if barrier == nil {
		return
	}
	c.barrierMu.Lock()
	c.outputBarrier = barrier
	c.barrierState = outputBarrierPending
	c.barrierTimer = time.AfterFunc(adoptionOutputBarrierTimeout, func() {
		c.barrierMu.Lock()
		if c.barrierState != outputBarrierPending || c.outputBarrier == nil {
			c.barrierMu.Unlock()
			return
		}
		pending := c.outputBarrier
		c.outputBarrier = nil
		c.barrierState = outputBarrierFailed
		c.barrierTimer = nil
		c.barrierMu.Unlock()
		pending.Release()
		_ = c.conn.Close()
	})
	c.barrierMu.Unlock()
}

func (c *controllerConn) failOutputBarrier() {
	c.barrierMu.Lock()
	if c.barrierTimer != nil {
		c.barrierTimer.Stop()
		c.barrierTimer = nil
	}
	pending := c.outputBarrier
	c.outputBarrier = nil
	if c.barrierState == outputBarrierPending {
		c.barrierState = outputBarrierFailed
	}
	c.barrierMu.Unlock()
	if pending != nil {
		pending.Release()
	}
}

func (c *controllerConn) releaseOutputBarrierAfterDurableAdvance() {
	c.barrierMu.Lock()
	if c.barrierTimer != nil {
		c.barrierTimer.Stop()
		c.barrierTimer = nil
	}
	pending := c.outputBarrier
	c.outputBarrier = nil
	if c.barrierState == outputBarrierPending {
		c.barrierState = outputBarrierConsumed
	}
	c.barrierMu.Unlock()
	if pending != nil {
		pending.Release()
	}
}

func (c *controllerConn) emitSnapshot(sess *ptyhost.Session) (attachwire.Frame, bool, error) {
	c.barrierMu.Lock()
	switch c.barrierState {
	case outputBarrierPending:
		barrier := c.outputBarrier
		c.outputBarrier = nil
		c.barrierState = outputBarrierConsumed
		if c.barrierTimer != nil {
			c.barrierTimer.Stop()
			c.barrierTimer = nil
		}
		c.barrierMu.Unlock()
		return barrier.EmitSnapshot()
	case outputBarrierFailed:
		c.barrierMu.Unlock()
		return attachwire.Frame{}, false, errors.New("sessionshim: adoption output barrier expired")
	default:
		c.barrierMu.Unlock()
		return sess.EmitSnapshot()
	}
}

// ErrShimUnsupported reports a platform on which shim adoption cannot be safely
// enabled. §D3: without a trustworthy peer-credential primitive, adoption stays
// off rather than running unauthenticated.
var ErrShimUnsupported = errors.New("sessionshim: session shim adoption is unsupported on this platform")

// Start spawns the harness under a PTY, begins listening on the session's local
// adoption socket, and publishes the discovery record.
//
// The ORDER here is deliberate and is the same order §D6 implies: the socket
// exists before the record names it, so a daemon that reads the record can
// always dial it. Publishing the record first would create a window in which
// discovery points at nothing, which classifies as socket_unreachable and
// quarantines a perfectly healthy session.
//
// Start always serves the interactive (PTY) profile. A zero workload selects
// it; an explicit headless workload is refused here — the headless entry is
// StartHeadless, which takes ownership of an already-running runner instead
// of spawning a harness. Failing closed keeps a caller that meant to start a
// headless shim from silently getting a PTY session.
func Start(opts Options) (*Shim, error) {
	workload := opts.Workload
	if workload == "" {
		workload = WorkloadInteractive
	}
	if workload != WorkloadInteractive {
		return nil, fmt.Errorf("sessionshim: Start serves the interactive profile; use StartHeadless for workload %q", string(workload))
	}
	opts.Workload = WorkloadInteractive
	core, opened, err := serve(opts)
	if err != nil {
		return nil, err
	}
	ln, socketPath := opened.ln, opened.path

	// Back-pressure is installed HERE rather than left to the caller: a shim is
	// the one ptyhost owner whose consumer is a replaceable controller that may
	// stall for minutes, and an unbounded queue behind that consumer is how a
	// slow durable path turns into an evicted ring, a Gap, and a viewer replay.
	// A caller that has its own marks keeps them; only the hook is ours.
	//
	// The configuration is COPIED before the hook is installed. Writing through
	// the caller's pointer would make two shims started from one shared
	// *OutputFlowControl silently share a callback, so the second would steal
	// the first's and the first would stop publishing its degradations — a
	// bug whose only symptom is a shim that has stopped reading and says
	// nothing about it, which is the exact silence this state exists to break.
	flow := &shimFlowPublisher{}
	configured := DefaultOutputFlowControl()
	if opts.Spec.OutputFlowControl != nil {
		configured = *opts.Spec.OutputFlowControl
	}
	configured.OnChange = flow.publish
	opts.Spec.OutputFlowControl = &configured

	sess, err := ptyhost.Spawn(opts.Spec)
	if err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return nil, fmt.Errorf("sessionshim: spawn harness: %w", err)
	}

	harnessPID := sess.PID()
	harnessID, startErr := ProcessIdentityFor(harnessPID)
	if startErr != nil {
		// The harness is running but we cannot pin its identity. Continuing would
		// leave a tombstone that cannot distinguish "reaped" from "pid reused",
		// so fail closed and tear the child down now.
		stopCtx, cancel := context.WithTimeout(context.Background(), core.orphan.TerminationGrace+2*time.Second)
		_ = sess.Stop(stopCtx)
		cancel()
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return nil, fmt.Errorf("sessionshim: pin harness process identity: %w", startErr)
	}

	s := core.finishInteractive(
		sess,
		ln,
		harnessID,
	)

	flow.bind(s)

	if err := s.publishRecord(); err != nil {
		s.abortUnserved(ln, socketPath)
		return nil, err
	}

	// No controller is attached yet, so the orphan clock starts immediately. A
	// shim whose creating daemon dies before it ever adopts must still be bounded.
	s.armOrphan()

	go s.acceptLoop()
	go s.watchHarness()
	return s, nil
}

// serve is the transport-neutral core every profile shares: validate the
// options, resolve the protocol range and orphan policy, pin the shim's own
// process identity, mint the shim id, and listen on the session's adoption
// socket. The caller owns the workload: it spawns or adopts the supervised
// process, finishes the Shim, publishes the record, arms the orphan clock,
// and starts the serve loops.
func serve(opts Options) (core *Shim, opened servedSocket, err error) {
	fail := func(err error) (*Shim, servedSocket, error) {
		return nil, servedSocket{}, err
	}
	if !peerCredSupported() {
		return fail(ErrShimUnsupported)
	}
	if err := opts.Identity.Validate(); err != nil {
		return fail(err)
	}
	if opts.Registry == nil {
		return fail(errors.New("sessionshim: Start requires a Registry"))
	}
	workload := opts.Workload
	if workload == "" {
		workload = WorkloadInteractive
	}
	protocolMin, protocolMax, err := shimProtocolRange(workload, opts.ProtocolMin, opts.ProtocolMax)
	if err != nil {
		return fail(err)
	}
	orphan := opts.Orphan
	if orphan.Deadline == 0 {
		orphan = DefaultOrphanPolicy()
	}
	if err := orphan.Validate(); err != nil {
		return fail(err)
	}
	finalScreenWindow := opts.FinalScreenWindow
	if finalScreenWindow <= 0 {
		finalScreenWindow = defaultFinalScreenWindow
	}
	self, err := Self()
	if err != nil {
		return fail(err)
	}
	shimID, err := newShimID()
	if err != nil {
		return fail(err)
	}

	socketPath := opts.Registry.SocketPath(opts.Identity)
	// A leftover socket from a dead shim would make Listen fail with EADDRINUSE.
	// Removing it is safe: the path is derived from the identity inside a 0700
	// directory this process owns, and a LIVE shim for the same identity is the
	// duplicate-identity case the classifier quarantines rather than something
	// this path should be racing.
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("sessionshim: clear stale socket: %w", err))
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return fail(fmt.Errorf("sessionshim: listen on adoption socket: %w", err))
	}
	// The socket carries no secret, but its 0600 mode keeps the daemon user's
	// local trust boundary explicit rather than relying on the parent
	// directory's mode alone.
	if err := os.Chmod(socketPath, RecordFileMode); err != nil {
		_ = ln.Close()
		return fail(fmt.Errorf("sessionshim: tighten adoption socket: %w", err))
	}
	dev, ino, err := statSocket(socketPath)
	if err != nil {
		_ = ln.Close()
		return fail(err)
	}

	core = &Shim{
		id:                       opts.Identity,
		registry:                 opts.Registry,
		workload:                 workload,
		logger:                   opts.logger(),
		now:                      opts.now(),
		afterFunc:                opts.afterFunc(),
		finalScreenWindow:        finalScreenWindow,
		terminalDone:             make(chan struct{}),
		finalScreenWindowStarted: make(chan struct{}),
		orphan:                   orphan,
		shimID:                   shimID,
		epoch:                    opts.ProcessEpoch,
		self:                     self,
		workarea:                 opts.WorkareaPath,
		workareaRoot:             opts.WorkareaRoot,
		protocolMin:              protocolMin,
		protocolMax:              protocolMax,
		socketPath:               socketPath,
		socketDev:                dev,
		socketIno:                ino,
		phase:                    shimwire.PhaseRunning,
		done:                     make(chan struct{}),
		acceptDone:               make(chan struct{}),
		ackNotify:                make(chan struct{}),

		onTerminalCourtesy: opts.onTerminalCourtesy,
		courtesyAfter:      opts.courtesyAfter,
		postInstallFailure: opts.postInstallFailure,
		refuseHolds:        opts.refuseHolds,
	}
	if core.courtesyAfter == nil {
		core.courtesyAfter = time.After
	}
	opened = servedSocket{ln: ln, path: socketPath}
	return core, opened, nil
}

// shimProtocolRange resolves the wire range a shim of the given workload
// advertises in its record and Hello.
//
// An interactive shim advertises the build range, or a narrowing of it, so its
// range and every byte it sends are exactly what a released shim's are.
//
// A headless shim advertises exactly [shimwire.HeadlessMin, shimwire.HeadlessMax]
// (the contract's [6,6]) and nothing else. That range is the whole protection a
// controller that predates the headless profile has: with no overlap it
// quarantines the shim as protocol_mismatch, never treats it as a terminal
// session and never ends it. A headless range that included a version below 6
// would let exactly that controller select it, so any other requested range is
// refused rather than narrowed.
func shimProtocolRange(workload Workload, requestedMin, requestedMax uint32) (uint32, uint32, error) {
	if workload == WorkloadHeadless {
		if (requestedMin != 0 || requestedMax != 0) &&
			(requestedMin != shimwire.HeadlessMin || requestedMax != shimwire.HeadlessMax) {
			return 0, 0, fmt.Errorf("sessionshim: a headless shim advertises exactly [%d,%d], not [%d,%d]",
				shimwire.HeadlessMin, shimwire.HeadlessMax, requestedMin, requestedMax)
		}
		return shimwire.HeadlessMin, shimwire.HeadlessMax, nil
	}
	protocolMin, protocolMax := requestedMin, requestedMax
	if protocolMin == 0 && protocolMax == 0 {
		protocolMin, protocolMax = shimwire.ProtocolMin, shimwire.ProtocolMax
	}
	if protocolMin == 0 || protocolMax < protocolMin || protocolMax > shimwire.ProtocolMax {
		return 0, 0, fmt.Errorf("sessionshim: invalid shim protocol range [%d,%d]", protocolMin, protocolMax)
	}
	return protocolMin, protocolMax, nil
}

// servedSocket is the listening adoption socket serve opened: the listener
// Close owns, and the path the discovery record names.
type servedSocket struct {
	ln   *net.UnixListener
	path string
}

// finishInteractive attaches the spawned PTY session and its pinned harness
// identity to a core built by serve. The listener travels with it because
// Close owns the listener lifetime.
func (s *Shim) finishInteractive(sess *ptyhost.Session, ln *net.UnixListener, harness ProcessIdentity) *Shim {
	s.sess = sess
	s.ln = ln
	s.harness = harness
	return s
}

// abortUnserved releases a Shim whose serve loops never started — the
// publish-record failure path in Start and StartHeadless. Close cannot be
// used there: it joins the accept loop, which is only started after the
// record is durable, so calling it here would wait forever for a goroutine
// that does not exist. The listener was never served, so closing it and
// removing the socket path is the complete teardown.
func (s *Shim) abortUnserved(ln *net.UnixListener, socketPath string) {
	if ln != nil {
		_ = ln.Close()
	}
	if socketPath != "" {
		_ = os.Remove(socketPath)
	}
}

// Identity returns the shim's lifecycle identity.
func (s *Shim) Identity() Identity { return s.id }

// ShimID returns the shim's correlation id.
func (s *Shim) ShimID() string { return s.shimID }

// SocketPath returns the local adoption socket path.
func (s *Shim) SocketPath() string { return s.socketPath }

// HarnessIdentity returns the owned harness's process identity. This is the
// value a restart must leave UNCHANGED — it is the concrete meaning of "the
// session survived".
func (s *Shim) HarnessIdentity() ProcessIdentity { return s.harness }

// Generation returns the controller generation currently in force.
func (s *Shim) Generation() shimwire.Generation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// Phase returns the shim's current lifecycle phase.
func (s *Shim) Phase() shimwire.Phase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase
}

// Session exposes the owned PTY session. It exists for the in-process
// composition path (the shim's own runner side) and for tests; a CONTROLLER
// never gets this — it gets a shimwire connection, which is what keeps the
// daemon from holding a second direct reference to PTY state (§D1). It is
// nil on a headless shim, which owns a RunnerProcess instead of a PTY.
func (s *Shim) Session() *ptyhost.Session { return s.sess }

// Runner exposes the owned runner process. It is nil on an interactive shim,
// which owns a ptyhost.Session instead.
func (s *Shim) Runner() RunnerProcess { return s.runner }

// Done is closed once the shim has fully stopped: harness reaped, terminal
// observation persisted, listener closed.
func (s *Shim) Done() <-chan struct{} { return s.done }

// TerminalDone closes after the immutable terminal observation is durable.
// It is a durable observation, not permission to exit the owning process:
// the final-screen service may remain active until Done closes.
func (s *Shim) TerminalDone() <-chan struct{} { return s.terminalDone }

// Close stops serving and releases the listener WITHOUT terminating the harness.
//
// The asymmetry is intentional. Close is the "this shim process is going away"
// path; killing the harness is the bounded-orphan path and belongs to the
// deadline, not to teardown. Conflating them would make an ordinary shutdown
// destructive in exactly the way this design exists to prevent.
func (s *Shim) Close() error {
	s.closeOnce.Do(func() {
		_ = s.ln.Close()
		s.mu.Lock()
		// The runner may close us as soon as the tombstone is durable.
		// Let a terminal move finish sending its reply within its deadline.
		if owner := s.moveOwner; s.tombstoned && owner != nil && owner.committing {
			s.mu.Unlock()
			select {
			case <-owner.ctx.Done():
			case <-time.After(time.Until(owner.leaseEnd)):
			}
			s.mu.Lock()
		}
		s.closed = true
		abortPrepared := s.takePreparedMoveAbortLocked(true)
		ctrl := s.ctrl
		s.ctrl = nil
		if s.finalScreenTimer != nil {
			s.finalScreenTimer.Stop()
			s.finalScreenTimer = nil
		}
		if s.orphanTimer != nil {
			s.orphanTimer.Stop()
			s.orphanTimer = nil
		}
		s.orphanEpisode++
		s.mu.Unlock()
		if abortPrepared != nil {
			abortPrepared()
		}
		if ctrl != nil {
			ctrl.close()
		}
		// Join the accept loop. AcceptUnix returns as soon as the listener above
		// is closed, so this is a handshake rather than a wait — but making it
		// explicit means a test that closes a shim and inspects the registry
		// cannot observe a half-torn-down one.
		<-s.acceptDone
		_ = os.Remove(s.socketPath)
		s.withdrawStreamFlow()
		s.mu.Lock()
		s.stopped = true
		s.mu.Unlock()
		s.closeDoneWhenStopped()
	})
	return nil
}

// closeDoneWhenStopped requires both durable proof and completed listener
// cleanup. Close may run before finalization, including a failed tombstone write.
func (s *Shim) closeDoneWhenStopped() {
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	s.recordMu.Lock()
	published := s.terminalPublished
	s.recordMu.Unlock()
	if stopped && published {
		s.doneOnce.Do(func() { close(s.done) })
	}
}

func (s *Shim) beginFinalScreenWindow() {
	s.finalScreenWindowOnce.Do(func() {
		s.mu.Lock()
		if !s.closed {
			s.finalScreenTimer = time.AfterFunc(s.finalScreenWindow, func() { _ = s.Close() })
		}
		s.mu.Unlock()
		close(s.finalScreenWindowStarted)
	})
}

// Terminate runs the bounded teardown: SIGTERM→grace→SIGKILL on the owned
// process group, drain to EOF, persist the terminal observation, and replace
// the discovery record with a tombstone.
//
// This is what the orphan deadline fires, and what a generation-fenced Stop
// reaches. It is idempotent. On a headless shim it stops the runner's group
// and persists the headless terminal observation; on an interactive shim it
// stops the PTY harness and persists the Exit observation.
func (s *Shim) Terminate(ctx context.Context) error {
	var err error
	s.stopOnce.Do(func() { err = s.terminate(ctx) })
	return err
}

func (s *Shim) terminate(ctx context.Context) error {
	if s.WorkloadOf() == WorkloadHeadless {
		return s.terminateHeadlessOrphan(ctx)
	}
	stopCtx, cancel := context.WithTimeout(ctx, s.orphan.TerminationGrace+2*time.Second)
	defer cancel()
	_ = s.sess.Stop(stopCtx)
	<-s.sess.Done()
	return s.finalizeTerminal()
}

// finalizeTerminal persists the immutable terminal observation exactly once.
func (s *Shim) finalizeTerminal() error {
	exit, _ := s.sess.Exit()
	_, lastSeq, _ := s.sess.Snapshot()

	// Proof, not assumption: ask the OS whether the recorded harness incarnation
	// is really gone. A tombstone that claims a reap it did not verify is worse
	// than no tombstone, because §D10 lets a proven tombstone release a claim.
	alive, aliveErr := s.harness.Alive()
	reaped := aliveErr == nil && !alive

	s.mu.Lock()
	if s.tombstoned {
		s.mu.Unlock()
		return nil
	}
	s.tombstoned = true
	s.phase = shimwire.PhaseExited
	ctrl := s.ctrl
	s.mu.Unlock()

	t := Tombstone{
		SchemaVersion:      RecordSchemaVersion,
		OrgID:              s.id.OrgID,
		SessionID:          s.id.SessionID,
		ShimID:             s.shimID,
		ProcessEpoch:       s.epoch,
		HarnessPID:         s.harness.PID,
		HarnessStartedAt:   s.harness.StartedAt,
		ExitCode:           exit.ExitCode,
		Signal:             exit.Signal,
		LastSeq:            uint64(lastSeq),
		GroupReaped:        reaped,
		ObservedAtUnixNano: s.now().UnixNano(),
	}
	// Under recordMu for the same reason publishRecordWithDeadline takes it: this
	// is the write that withdraws the liveness claim, and a republish landing
	// between its two halves would undo it. s.tombstoned is already set above, so
	// any republish that queues behind this lock is refused rather than reordered.
	s.recordMu.Lock()
	// The key this shim last saw published is the fallback for PutTombstone's
	// own read of the live record: if that record has become unreadable, the
	// cached locator is still better evidence than withdrawing the session with
	// none. A nil cache leaves the registry read as the sole source.
	t.ResumeKey = s.resumeKey
	err := s.registry.PutTombstone(t)
	if err == nil {
		s.terminalPublished = true
		s.terminalSeq = uint64(lastSeq)
	}
	s.recordMu.Unlock()
	if err != nil {
		return fmt.Errorf("sessionshim: persist tombstone: %w", err)
	}

	s.terminalDoneOnce.Do(func() { close(s.terminalDone) })
	s.closeDoneWhenStopped()
	if s.onTerminalCourtesy != nil {
		s.onTerminalCourtesy()
	}
	// PROOF FIRST, COURTESY SECOND. Everything below is best-effort delivery to
	// a controller that may already be gone; none of it changes a single field
	// of the observation above, and all of it can block for the full finalize
	// bound. Publishing the tombstone first is what makes the proof independent
	// of controller latency and of this process's own teardown: a host that
	// stops waiting mid-courtesy now leaves a lineage that is provably ended
	// rather than one that is merely unobservable (§D10).
	if ctrl != nil && ctrl.selected < shimwire.V3 {
		// The controller may already be gone, which is exactly the case the
		// tombstone exists for.
		_ = writeTyped(ctrl.w, shimwire.TypeExit, func() ([]byte, error) {
			return shimwire.EncodeExit(shimwire.ExitMsg{Seq: uint64(lastSeq), ExitCode: exit.ExitCode, Signal: exit.Signal})
		})
	}
	if ctrl != nil && ctrl.selected >= shimwire.V3 && ctrl.pumpDone != nil {
		// In v3 the one raw Exit HostFrame is the terminal observation. Session
		// Done closes the subscription after publishing Exit. Give the pump a
		// bounded flush opportunity, then close a stalled controller so the
		// courtesy cannot deadlock behind socket backpressure.
		flushBound := s.finalizeWaitBound()
		select {
		case <-ctrl.pumpDone:
		case <-s.courtesyAfter(flushBound):
			ctrl.close()
			s.logger.Warn("sessionshim: selected-v3 controller stalled before terminal frame flush",
				"session", s.id.String())
		}
		// Socket write completion is not the acknowledgement boundary: the pump
		// having handed the Exit frame to the kernel says nothing about the
		// controller having read it. Give the controller the same bounded
		// opportunity to acknowledge that exact sequence back.
		//
		// AFTER THE TOMBSTONE THIS IS DELIVERY CONFIRMATION, NOT PERSISTENCE.
		// PutTombstone already removed the live incarnation's durable-ack
		// sidecar, and the heartbeat path deliberately does not write one back
		// — an entry whose discovery record no longer exists is unreachable and
		// uncollectable. The resume cursor an adopting controller reads is the
		// tombstone's own fsync-backed LastSeq, which equals the frozen
		// terminalSeq this waits for. So what is being waited on is the
		// controller's receipt of the terminal frame; the durable half is
		// already on disk before the wait begins.
		s.waitForDurableAck(uint64(lastSeq), flushBound)
	}
	return nil
}

// FinalizeBoundFor is FinalizeBound for a policy, for a host that must size its
// own grace before a shim exists.
func FinalizeBoundFor(policy OrphanPolicy) time.Duration {
	return 2 * finalizeWaitBoundFor(policy.TerminationGrace)
}

func finalizeWaitBoundFor(grace time.Duration) time.Duration {
	if grace <= 0 || grace > maxFinalizeWaitBound {
		return maxFinalizeWaitBound
	}
	return grace
}

// finalizeWaitBound is one of the two equal courtesy windows finalizeTerminal
// spends after the tombstone is durable: the selected-v3 pump flush and the
// durable-ack wait.
func (s *Shim) finalizeWaitBound() time.Duration {
	return finalizeWaitBoundFor(s.orphan.TerminationGrace)
}

// FinalizeBound is the longest finalizeTerminal can run after the harness is
// reaped: the two equal courtesy windows above. A host that waits for
// Done() must derive its grace from THIS, never from a second number picked
// beside it — the two silently drifting apart is how a process exits in the
// same instant its own proof was about to be written.
func (s *Shim) FinalizeBound() time.Duration { return 2 * s.finalizeWaitBound() }

// maxFinalizeWaitBound caps each courtesy window regardless of the configured
// termination grace.
const maxFinalizeWaitBound = 5 * time.Second

// watchHarness turns an ordinary harness exit into the terminal observation.
func (s *Shim) watchHarness() {
	<-s.sess.Done()
	// Take stopOnce here too: a harness that exits on its own and a Terminate
	// racing it must produce ONE tombstone, not two.
	s.stopOnce.Do(func() {
		if err := s.finalizeTerminal(); err != nil {
			s.logger.Error("sessionshim: finalize terminal observation", "session", s.id.String(), "error", err)
		}
	})
	if s.currentController() == nil {
		_ = s.Close()
		return
	}
	s.beginFinalScreenWindow()
}

// ---- orphan rule -----------------------------------------------------------

// armOrphan starts the bounded controller-loss deadline (§D8).
func (s *Shim) armOrphan() {
	s.mu.Lock()
	deadline, episode, armed := s.armOrphanLocked()
	s.mu.Unlock()
	if !armed {
		return
	}
	if err := s.publishOrphanRecord(episode, deadline); err != nil {
		s.logger.Warn("sessionshim: republish record on orphan", "session", s.id.String(), "error", err)
	}
}

// armOrphanLocked moves a live controllerless shim into one fresh orphan
// episode. s.mu must be held by the caller.
func (s *Shim) armOrphanLocked() (time.Time, uint64, bool) {
	if s.phase == shimwire.PhaseExited || s.orphanExpiring {
		return time.Time{}, 0, false
	}
	if s.orphanTimer != nil {
		s.orphanTimer.Stop()
	}
	s.orphanEpisode++
	episode := s.orphanEpisode
	s.orphanedAt = s.now()
	deadline := s.orphanedAt.Add(s.orphan.Deadline)
	s.phase = shimwire.PhaseOrphaned
	s.hold = nil
	s.orphanTimer = s.afterFunc(s.orphan.Deadline, func() { s.onOrphanDeadline(episode) })
	return deadline, episode, true
}

// disarmOrphan cancels the deadline because a controller adopted in time.
func (s *Shim) disarmOrphan() {
	s.mu.Lock()
	s.disarmOrphanLocked()
	s.mu.Unlock()
	if err := s.publishRecord(); err != nil {
		s.logger.Warn("sessionshim: republish record on adoption", "session", s.id.String(), "error", err)
	}
}

// disarmOrphanLocked revokes the currently armed timer before a controller is
// exposed. s.mu must be held by the caller.
func (s *Shim) disarmOrphanLocked() {
	if s.hold != nil {
		s.clearPendingHoldLocked()
	}
	s.orphanEpisode++
	s.hold = nil
	if s.orphanTimer != nil {
		s.orphanTimer.Stop()
		s.orphanTimer = nil
	}
	if s.phase == shimwire.PhaseOrphaned {
		s.phase = shimwire.PhaseRunning
	}
}

// installControllerLocked makes one controller current only after revoking the
// prior orphan episode. s.mu must be held by the caller.
func (s *Shim) installControllerLocked(ctrl *controllerConn) (*controllerConn, func()) {
	prev := s.ctrl
	abortPrepared := s.takePreparedMoveAbortLocked(true)
	s.ctrl = ctrl
	s.disarmOrphanLocked()
	return prev, abortPrepared
}

// loseController closes ctrl and applies controller loss only when that exact
// connection is still current. The compare, clear, and orphan transition share
// s.mu so an old failed handshake cannot orphan a newer controller.
func (s *Shim) loseController(ctrl *controllerConn) {
	ctrl.close()
	s.mu.Lock()
	if s.ctrl != ctrl {
		s.mu.Unlock()
		return
	}
	s.ctrl = nil
	exited := s.phase == shimwire.PhaseExited
	deadline, episode, armed := s.armOrphanLocked()
	abortPrepared := s.takePreparedMoveAbortLocked(true)
	s.mu.Unlock()
	if abortPrepared != nil {
		abortPrepared()
	}
	if exited {
		_ = s.Close()
		return
	}
	if !armed {
		return
	}
	if err := s.publishOrphanRecord(episode, deadline); err != nil {
		s.logger.Warn("sessionshim: republish record on controller loss", "session", s.id.String(), "error", err)
	}
}

// onOrphanDeadline fires when no controller returned in time.
//
// It terminates and reaps, then leaves a tombstone. It does NOT — and cannot —
// authorize a claim release: that decision lives in ReleaseDecision and requires
// this tombstone as evidence, which is the asymmetry §D8 insists on.
func (s *Shim) onOrphanDeadline(episode uint64) {
	if !s.beginOrphanTermination(episode) {
		return
	}
	s.logger.Warn("sessionshim: orphan deadline reached; reaping harness process group",
		"session", s.id.String(), "shim", s.shimID, "deadline", s.orphan.Deadline)
	s.besideNoMove(func() {
		ctx, cancel := context.WithTimeout(context.Background(), s.orphan.TerminationGrace+5*time.Second)
		defer cancel()
		if err := s.Terminate(ctx); err != nil {
			s.logger.Error("sessionshim: orphan termination", "session", s.id.String(), "error", err)
		}
	})()
}

// beginOrphanTermination linearizes one timer callback against adoption. Once
// it returns true, a later handshake must wait for the terminal observation;
// it cannot install another live controller into this incarnation.
func (s *Shim) beginOrphanTermination(episode uint64) bool {
	s.mu.Lock()
	if episode != s.orphanEpisode || s.orphanTimer == nil || s.phase != shimwire.PhaseOrphaned {
		s.mu.Unlock()
		return false
	}
	if s.deferExpiryForHoldLocked() {
		// A renewed successor hold outlives this firing: the deadline re-armed
		// to the hold's own expiry instead of reaping. Decided under s.mu, so
		// a renewal and an expiry can never both win.
		s.mu.Unlock()
		return false
	}
	// A deadline that obtains this lock wins over a later adoption. Mark that
	// decision before releasing the lock so a handshake cannot install a new
	// controller while terminalization is underway.
	s.orphanTimer = nil
	s.orphanExpiring = true
	s.mu.Unlock()
	return true
}

// ---- discovery record ------------------------------------------------------

func (s *Shim) publishRecord() error { return s.publishRecordWithDeadline(time.Time{}) }

func (s *Shim) publishRecordWithDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		s.mu.Lock()
		episode := s.orphanEpisode
		s.mu.Unlock()
		return s.publishOrphanRecord(episode, deadline)
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	return s.publishRecordWithDeadlineLocked(deadline)
}

// publishOrphanRecord writes a deadline only while its exact orphan episode is
// still current and controllerless. recordMu serializes that check against an
// adoption's running publication, so a delayed old writer cannot attach its
// deadline to a newer controller or orphan episode.
func (s *Shim) publishOrphanRecord(episode uint64, deadline time.Time) error {
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	s.mu.Lock()
	current := s.orphanEpisode == episode && s.ctrl == nil && s.orphanTimer != nil &&
		s.phase == shimwire.PhaseOrphaned && !s.orphanExpiring
	s.mu.Unlock()
	if !current {
		return nil
	}
	return s.publishRecordWithDeadlineLocked(deadline)
}

// recordSchemaVersion reports the discovery-record schema for this shim's
// profile: schema 2 for headless, schema 1 for interactive. Interactive
// records stay byte-identical to what released readers decode.
func (s *Shim) recordSchemaVersion() int {
	if s.WorkloadOf() == WorkloadHeadless {
		return HeadlessRecordSchemaVersion
	}
	return RecordSchemaVersion
}

// recordWorkload reports the workload member for this shim's discovery
// record: "headless" on the headless profile, empty (absent, meaning the
// PTY profile) on interactive records so they stay byte-identical.
func (s *Shim) recordWorkload() Workload {
	if s.WorkloadOf() == WorkloadHeadless {
		return WorkloadHeadless
	}
	return ""
}

// publishRecordWithDeadlineLocked composes and writes a record while recordMu
// is already held.
func (s *Shim) publishRecordWithDeadlineLocked(deadline time.Time) error {
	s.mu.Lock()
	phase := s.phase
	tombstoned := s.tombstoned
	s.mu.Unlock()
	// Once the terminal observation has withdrawn this session's liveness claim,
	// nothing may put one back. The reachable path is ordinary: a Stop reaps the
	// harness while the controller connection is dropping, and that connection's
	// teardown arms the orphan clock, which republishes. Without this check the
	// record returns AFTER the tombstone removed it, and the session reads as
	// live and terminal at once.
	if tombstoned {
		return nil
	}
	rec := Record{
		SchemaVersion:     s.recordSchemaVersion(),
		Workload:          s.recordWorkload(),
		OrgID:             s.id.OrgID,
		SessionID:         s.id.SessionID,
		ShimID:            s.shimID,
		ProcessEpoch:      s.epoch,
		PID:               s.self.PID,
		ProcessStartedAt:  s.self.StartedAt,
		ProcessStartTicks: s.self.StartTicks,
		BootID:            s.self.BootID,
		SocketPath:        s.socketPath,
		SocketDevice:      s.socketDev,
		SocketInode:       s.socketIno,
		ProtocolMin:       s.protocolMin,
		ProtocolMax:       s.protocolMax,
		Phase:             phase,
		WorkareaPath:      s.workarea,
		WorkareaRoot:      s.workareaRoot,
		ResumeKey:         s.resumeKey,
		CreatedAtUnixNano: s.now().UnixNano(),
	}
	if !deadline.IsZero() {
		rec.OrphanDeadlineUnixNano = deadline.UnixNano()
	}
	// The record is rebuilt from this shim's own state, and the harness's resume
	// key was never part of that state: the Codex harness publishes it into the
	// registry directly, from another goroutine, at whatever moment its native
	// rollout lands. PutRetainingResumeKey carries the recorded key across this
	// write inside one critical section, and returns it so the next republish
	// re-emits it even if the record is unreadable by then. Held under recordMu,
	// which is the only reader and writer of s.resumeKey.
	key, err := s.registry.PutRetainingResumeKey(rec)
	if err != nil {
		return err
	}
	s.resumeKey = key
	return nil
}

// ---- serving ---------------------------------------------------------------

func (s *Shim) acceptLoop() {
	defer close(s.acceptDone)
	for {
		conn, err := s.ln.AcceptUnix()
		if err != nil {
			return // listener closed
		}
		go s.serveController(conn)
	}
}

// serveController runs one controller connection through authentication,
// handshake, and (on success) the live controller session.
func (s *Shim) serveController(conn *net.UnixConn) {
	w := shimwire.NewWriter(conn)
	r := shimwire.NewReader(conn)

	uid, err := peerUID(conn)
	if err != nil || uid != os.Getuid() {
		detail := "peer credentials unavailable"
		if err == nil {
			detail = fmt.Sprintf("peer uid %d is not the owning uid %d", uid, os.Getuid())
		}
		_ = sendError(w, shimwire.CodeUnauthenticated, detail)
		_ = conn.Close()
		return
	}

	if err := s.handshake(conn, w, r); err != nil {
		// A keepalive is a served exchange, not a refused handshake: it
		// deliberately ends the connection without adopting, so logging it as a
		// refusal would fill an orphaned shim's log with its own liveness.
		if !errors.Is(err, errOrphanKeepaliveServed) {
			s.logger.Warn("sessionshim: controller handshake refused",
				"session", s.id.String(), "error", err)
		}
		_ = conn.Close()
	}
}

// handshake performs Hello → Welcome → Adopted and, on success, hands the
// connection to the live loops. A headless shim answers the same Hello with
// no output stream and, once Welcome commits a generation, serves the
// headless controller loop instead of the PTY replay path.
func (s *Shim) handshake(conn *net.UnixConn, w *shimwire.Writer, r *shimwire.Reader) error {
	s.handshakeMu.Lock()
	defer s.handshakeMu.Unlock()

	if s.WorkloadOf() == WorkloadHeadless {
		return s.handshakeHeadless(conn, w, r)
	}

	var (
		outputBarrier *ptyhost.OutputBarrier
		frozenLast    attachwire.HostSeq
	)
	if s.protocolMax >= shimwire.V3 {
		outputBarrier, frozenLast = s.sess.BeginOutputBarrier()
		_ = conn.SetDeadline(time.Now().Add(adoptionOutputBarrierTimeout))
		defer func() {
			if outputBarrier != nil {
				outputBarrier.Release()
			}
		}()
	}
	hello, err := s.buildHello()
	if err != nil {
		_ = sendError(w, shimwire.CodeInternal, "shim state unavailable")
		return err
	}
	if outputBarrier != nil && hello.LastSeq != uint64(frozenLast) {
		_ = sendError(w, shimwire.CodeInternal, "adoption output boundary changed")
		return errors.New("sessionshim: adoption output boundary changed while building Hello")
	}
	if err := writeTyped(w, shimwire.TypeHello, func() ([]byte, error) { return shimwire.EncodeHello(hello) }); err != nil {
		return err
	}

	msg, err := r.Read()
	if err != nil {
		return fmt.Errorf("sessionshim: read welcome: %w", err)
	}
	if msg.Type == shimwire.TypeHeartbeat {
		// A Heartbeat where a Welcome belongs is the §D8 orphan keepalive: the
		// daemon is telling this shim it is still observed while its own
		// re-adoption keeps failing. It proposes no generation and takes no
		// authority, so it is answered and the connection ends here.
		//
		// The output barrier goes FIRST, before the registry write and the
		// answer. Nothing about the frozen boundary is used on this path, and
		// holding it would stop the harness's output sequence for a record
		// write and a round trip — once per keepalive interval, twenty times
		// across a ten-minute window, on a harness that is still producing.
		// The connection deadline comes down with it: the adoption barrier's
		// bound is sized for a whole handshake, not for one frame each way.
		if outputBarrier != nil {
			outputBarrier.Release()
			outputBarrier = nil
		}
		_ = conn.SetDeadline(time.Now().Add(orphanKeepaliveAnswerTimeout))
		return s.serveOrphanKeepalive(w, msg)
	}
	if msg.Type != shimwire.TypeWelcome {
		_ = sendError(w, shimwire.CodeMalformed, "expected Welcome")
		return fmt.Errorf("sessionshim: %w: expected Welcome, got %s", shimwire.ErrMalformed, msg.Type)
	}
	welcome, err := shimwire.DecodeWelcome(msg.Body)
	if err != nil {
		_ = sendError(w, shimwire.CodeMalformed, "welcome did not decode")
		return err
	}
	if welcome.Protocol != shimwire.ProtocolName {
		_ = sendError(w, shimwire.CodeVersionMismatch, "protocol name mismatch")
		return fmt.Errorf("sessionshim: %w: welcome names protocol %q", shimwire.ErrVersionMismatch, welcome.Protocol)
	}
	if welcome.Selected < s.protocolMin || welcome.Selected > s.protocolMax {
		_ = sendError(w, shimwire.CodeVersionMismatch, "selected version outside this shim's range")
		return fmt.Errorf("sessionshim: %w: selected %d outside [%d,%d]",
			shimwire.ErrVersionMismatch, welcome.Selected, s.protocolMin, s.protocolMax)
	}
	if err := welcome.Extensions.CheckRequired(); err != nil {
		_ = sendError(w, shimwire.CodeExtensionRequired, "required extension unsupported")
		return err
	}
	_, proofBoundCarrier := welcome.Extensions.Values[shimwire.ExtCarrierEpoch]
	if welcome.Selected < shimwire.V3 || !proofBoundCarrier {
		if outputBarrier != nil {
			outputBarrier.Release()
			outputBarrier = nil
		}
	}

	// The SHIM is authoritative for the generation: the daemon proposes and this
	// is where the proposal is accepted or refused. Refusing a non-advancing
	// proposal is what makes "single controller" a property rather than a hope.
	// An EXITED session is still adoptable, deliberately. §D8 keeps the tombstone
	// until a daemon adopts it and durably reports the terminal outcome, so
	// refusing here would strand the one artifact that can close the lifecycle
	// loop. The retained Exit frame rides the ordinary replay path below.
	s.recordMu.Lock()
	s.mu.Lock()
	// Close and controller installation linearize under the same lock. A
	// previously accepted Hello cannot reopen serving after teardown won.
	if s.closed {
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodePhaseUnknown, "session shim is no longer serving")
		return net.ErrClosed
	}
	if s.orphanExpiring && s.phase != shimwire.PhaseExited {
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodePhaseUnknown, "orphan deadline is terminating this shim")
		return net.ErrClosed
	}
	if welcome.ProposedGeneration <= s.gen {
		current := s.gen
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodeStaleGeneration,
			fmt.Sprintf("proposed generation %d does not advance current %d", welcome.ProposedGeneration, current))
		return fmt.Errorf("sessionshim: %w: proposed %d, current %d",
			shimwire.ErrStaleGeneration, welcome.ProposedGeneration, current)
	}
	s.gen = welcome.ProposedGeneration
	ctrl := &controllerConn{
		moveGroupExit: welcome.Extensions.Values[shimwire.ExtMoveGroupExit] == "1",
		conn:          conn, w: w, selected: welcome.Selected, profile: hello.Workload,
		snapshotLedger:   make(map[uint64]*snapshotLedgerEntry),
		emissionBySeq:    make(map[uint64]*snapshotLedgerEntry),
		credentialLedger: make(map[uint64]*credentialLedgerEntry),
		pumpDone:         make(chan struct{}),
	}
	if outputBarrier != nil {
		ctrl.installOutputBarrier(outputBarrier)
		outputBarrier = nil
	}
	prev, abortPrepared := s.installControllerLocked(ctrl)
	s.mu.Unlock()
	if err := s.publishRecordWithDeadlineLocked(time.Time{}); err != nil {
		s.logger.Warn("sessionshim: republish record on adoption", "session", s.id.String(), "error", err)
	}
	s.recordMu.Unlock()
	if abortPrepared != nil {
		abortPrepared()
	}
	loopOwned := false
	defer func() {
		if !loopOwned {
			s.loseController(ctrl)
		}
	}()

	// §D4: the old controller's socket is closed the moment a new generation
	// commits. A file lock would not be enough — an old daemon can hold an open
	// fd after losing a lock — so the fd itself is taken away.
	if prev != nil {
		prev.close()
	}
	if err := s.failPostInstall("resume"); err != nil {
		return err
	}
	adopted, sub, gap, snap, rawSnapshot, err := s.resume(welcome.ResumeFrom, ctrl.selected)
	if err != nil {
		_ = sendError(w, shimwire.CodeInternal, "resume failed")
		return err
	}
	adopted.Extensions = welcome.Extensions
	if err := s.failPostInstall("subscription"); err != nil {
		_ = sub.Close()
		return err
	}
	if !ctrl.installSubscription(sub) {
		return net.ErrClosed
	}

	if err := writeTyped(w, shimwire.TypeAdopted, func() ([]byte, error) { return shimwire.EncodeAdopted(adopted) }); err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Time{})
	// Gap BEFORE Snapshot, always in that order: the daemon learns what it lost
	// before it is handed the state that replaces it. Reversing them would let a
	// carrier render the snapshot as if it were continuous.
	if gap != nil {
		if err := writeTyped(w, shimwire.TypeGap, func() ([]byte, error) { return shimwire.EncodeGap(*gap) }); err != nil {
			return err
		}
	}
	if snap != nil {
		if err := s.writeSnapshotMsg(ctrl, *snap); err != nil {
			return err
		}
	}
	if rawSnapshot != nil {
		if err := s.writeHostFrame(ctrl, 0, *rawSnapshot); err != nil {
			return err
		}
	}

	if err := s.failPostInstall("loopstart"); err != nil {
		return err
	}
	if !s.startControllerLoops(ctrl, r) {
		return net.ErrClosed
	}
	loopOwned = true
	return nil
}

// buildHeadlessHello composes the headless profile's opening frame: the
// same identity, fencing, and phase as the interactive Hello, with no
// output-stream bounds and the workload declared in the extension map.
func (s *Shim) buildHeadlessHello() shimwire.Hello {
	s.mu.Lock()
	gen, phase := s.gen, s.phase
	s.mu.Unlock()
	return shimwire.Hello{
		Extensions:        shimwire.Extensions{Values: map[string]string{shimwire.ExtMoveGroupExit: "1", shimwire.ExtMoveExitGrace: "1"}},
		Protocol:          shimwire.ProtocolName,
		Min:               s.protocolMin,
		Max:               s.protocolMax,
		OrgID:             s.id.OrgID,
		SessionID:         s.id.SessionID,
		ShimID:            s.shimID,
		ProcessEpoch:      s.epoch,
		PID:               s.self.PID,
		ProcessStartedAt:  s.self.StartedAt,
		ProcessStartTicks: s.self.StartTicks,
		ProcessBootID:     s.self.BootID,
		HarnessPID:        s.harness.PID,
		HarnessStartedAt:  s.harness.StartedAt,
		HarnessStartTicks: s.harness.StartTicks,
		HarnessBootID:     s.harness.BootID,
		WorkareaPath:      s.workarea,
		Phase:             phase,
		Generation:        gen,
		FirstSeq:          0,
		LastSeq:           0,
		// The codec writes the workload into the optional extension map
		// (shimwire.EncodeHello), and refuses it on a range that includes a
		// version below 6, so the advertisement and the range cannot drift.
		Workload: shimwire.ProfileHeadless,
	}
}

// handshakeHeadless performs the headless Hello → Welcome → Adopted: the
// same generation fence as the interactive path, with no replay disposition
// — there is no output stream to resume — and the headless serve loop after
// commit. An EXITED headless session stays adoptable so the tombstone can
// close the lifecycle loop, exactly as the interactive path does.
func (s *Shim) handshakeHeadless(conn *net.UnixConn, w *shimwire.Writer, r *shimwire.Reader) error {
	_ = conn.SetDeadline(time.Now().Add(adoptionOutputBarrierTimeout))
	hello := s.buildHeadlessHello()
	if err := writeTyped(w, shimwire.TypeHello, func() ([]byte, error) { return shimwire.EncodeHello(hello) }); err != nil {
		return err
	}

	msg, err := r.Read()
	if err != nil {
		return fmt.Errorf("sessionshim: read welcome: %w", err)
	}
	if msg.Type == shimwire.TypeHeartbeat {
		_ = conn.SetDeadline(time.Now().Add(orphanKeepaliveAnswerTimeout))
		return s.serveOrphanKeepalive(w, msg)
	}
	if msg.Type != shimwire.TypeWelcome {
		_ = sendError(w, shimwire.CodeMalformed, "expected Welcome")
		return fmt.Errorf("sessionshim: %w: expected Welcome, got %s", shimwire.ErrMalformed, msg.Type)
	}
	welcome, err := shimwire.DecodeWelcome(msg.Body)
	if err != nil {
		_ = sendError(w, shimwire.CodeMalformed, "welcome did not decode")
		return err
	}
	if welcome.Protocol != shimwire.ProtocolName {
		_ = sendError(w, shimwire.CodeVersionMismatch, "protocol name mismatch")
		return fmt.Errorf("sessionshim: %w: welcome names protocol %q", shimwire.ErrVersionMismatch, welcome.Protocol)
	}
	// The headless range is exactly [6,6] (shimProtocolRange), so this is the
	// refusal of every lower selection: a controller that selects 5 or below
	// is asking to speak a terminal vocabulary this shim does not carry, and
	// it is refused before any generation commits.
	if welcome.Selected < s.protocolMin || welcome.Selected > s.protocolMax {
		_ = sendError(w, shimwire.CodeVersionMismatch, "selected version outside this shim's range")
		return fmt.Errorf("sessionshim: %w: selected %d outside [%d,%d]",
			shimwire.ErrVersionMismatch, welcome.Selected, s.protocolMin, s.protocolMax)
	}
	if err := welcome.Extensions.CheckRequired(); err != nil {
		_ = sendError(w, shimwire.CodeExtensionRequired, "required extension unsupported")
		return err
	}

	s.recordMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodePhaseUnknown, "session shim is no longer serving")
		return net.ErrClosed
	}
	if s.orphanExpiring && s.phase != shimwire.PhaseExited {
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodePhaseUnknown, "orphan deadline is terminating this shim")
		return net.ErrClosed
	}
	if welcome.ProposedGeneration <= s.gen {
		current := s.gen
		s.mu.Unlock()
		s.recordMu.Unlock()
		_ = sendError(w, shimwire.CodeStaleGeneration,
			fmt.Sprintf("proposed generation %d does not advance current %d", welcome.ProposedGeneration, current))
		return fmt.Errorf("sessionshim: %w: proposed %d, current %d",
			shimwire.ErrStaleGeneration, welcome.ProposedGeneration, current)
	}
	s.gen = welcome.ProposedGeneration
	ctrl := &controllerConn{
		moveGroupExit: welcome.Extensions.Values[shimwire.ExtMoveGroupExit] == "1",
		conn:          conn, w: w, selected: welcome.Selected, profile: shimwire.ProfileHeadless,
		snapshotLedger:   make(map[uint64]*snapshotLedgerEntry),
		emissionBySeq:    make(map[uint64]*snapshotLedgerEntry),
		credentialLedger: make(map[uint64]*credentialLedgerEntry),
		pumpDone:         make(chan struct{}),
	}
	prev, abortPrepared := s.installControllerLocked(ctrl)
	s.mu.Unlock()
	if err := s.publishRecordWithDeadlineLocked(time.Time{}); err != nil {
		s.logger.Warn("sessionshim: republish record on adoption", "session", s.id.String(), "error", err)
	}
	s.recordMu.Unlock()
	if abortPrepared != nil {
		abortPrepared()
	}
	loopOwned := false
	defer func() {
		if !loopOwned {
			s.loseController(ctrl)
		}
	}()

	// The old controller's socket closes the moment a new generation commits,
	// exactly as the interactive path does: an old daemon can hold an open fd
	// after losing authority, so the fd itself is taken away.
	if prev != nil {
		prev.close()
	}
	if err := s.failPostInstall("resume"); err != nil {
		return err
	}
	adopted := shimwire.Adopted{
		Generation: s.Generation(),
		Contiguous: true,
		ReplayFrom: headlessTerminalSeq,
		ReplayTo:   0,
		Phase:      s.Phase(),
		Extensions: welcome.Extensions,
	}
	if err := s.failPostInstall("loopstart"); err != nil {
		return err
	}
	if err := writeTyped(w, shimwire.TypeAdopted, func() ([]byte, error) { return shimwire.EncodeAdopted(adopted) }); err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Time{})
	// The headless serve loop owns this connection from here: it applies the
	// generation fence to Stop and Heartbeat and refuses every PTY-shaped
	// type. It runs on its own goroutine, exactly as the interactive loops do,
	// so handshake returns and releases handshakeMu: serving inline would hold
	// that lock for the life of the connection, and a newer controller could
	// then never receive a Hello while an old one still holds its socket —
	// the supersession §D4 depends on.
	if !s.startHeadlessControllerLoop(ctrl, r) {
		return net.ErrClosed
	}
	loopOwned = true
	return nil
}

// startHeadlessControllerLoop linearizes the headless serve loop against
// controller close, as startControllerLoops does for the interactive loops.
func (s *Shim) startHeadlessControllerLoop(ctrl *controllerConn, r *shimwire.Reader) bool {
	ctrl.lifecycleMu.Lock()
	defer ctrl.lifecycleMu.Unlock()
	if ctrl.closed {
		return false
	}
	go s.serveHeadlessController(ctrl, r)
	return true
}

func (s *Shim) failPostInstall(stage string) error {
	if s.postInstallFailure == nil {
		return nil
	}
	return s.postInstallFailure(stage)
}

func (s *Shim) buildHello() (shimwire.Hello, error) {
	if s.WorkloadOf() == WorkloadHeadless {
		return s.buildHeadlessHello(), nil
	}
	screen, lastSeq, err := s.sess.Snapshot()
	if err != nil {
		return shimwire.Hello{}, fmt.Errorf("sessionshim: hello snapshot: %w", err)
	}
	s.mu.Lock()
	gen, phase := s.gen, s.phase
	s.mu.Unlock()
	var continuation *shimwire.CheckpointCapability
	if s.protocolMax >= shimwire.V5 {
		continuation = &shimwire.CheckpointCapability{Schema: attachwire.ContinuationSchema, HostEpoch: screen.Epoch}
	}
	return shimwire.Hello{
		Extensions:        shimwire.Extensions{Values: map[string]string{shimwire.ExtMoveGroupExit: "1", shimwire.ExtMoveExitGrace: "1"}},
		Continuation:      continuation,
		Protocol:          shimwire.ProtocolName,
		Min:               s.protocolMin,
		Max:               s.protocolMax,
		OrgID:             s.id.OrgID,
		SessionID:         s.id.SessionID,
		ShimID:            s.shimID,
		ProcessEpoch:      s.epoch,
		PID:               s.self.PID,
		ProcessStartedAt:  s.self.StartedAt,
		ProcessStartTicks: s.self.StartTicks,
		ProcessBootID:     s.self.BootID,
		HarnessPID:        s.harness.PID,
		HarnessStartedAt:  s.harness.StartedAt,
		HarnessStartTicks: s.harness.StartTicks,
		HarnessBootID:     s.harness.BootID,
		WorkareaPath:      s.workarea,
		Phase:             phase,
		Generation:        gen,
		FirstSeq:          uint64(s.sess.FirstBufferedSeq()),
		LastSeq:           uint64(lastSeq),
	}, nil
}

// resume computes the replay disposition for a controller resuming at resumeFrom.
//
// The three outcomes are the §D5 contract in code:
//
//   - Ring hit  -> exact frames replay, then live. Contiguous.
//   - Ring miss -> an EXPLICIT Gap for the lost inclusive range, then a snapshot
//     whose AtSeq is after the gap, then live.
//   - Ahead of stream -> also an explicit gap, with its own reason. The shim
//     does NOT rewind its sequence to match a controller's disagreeing durable
//     state; the sequence is the shim's, and renumbering it would be the exact
//     fabricated continuity the ADR forbids.
func (s *Shim) resume(resumeFrom uint64, selected uint32) (shimwire.Adopted, agent.InteractiveSubscription, *shimwire.GapMsg, *shimwire.SnapshotMsg, *attachwire.Frame, error) {
	if resumeFrom == 0 {
		resumeFrom = uint64(attachwire.HostSeqStart)
	}
	afterSeq := attachwire.HostSeq(resumeFrom - 1)

	sub, err := s.sess.Subscribe(afterSeq)
	if err == nil {
		_, lastSeq, _ := s.sess.Snapshot()
		s.mu.Lock()
		phase := s.phase
		s.mu.Unlock()
		return shimwire.Adopted{
			Generation: s.Generation(),
			Contiguous: true,
			ReplayFrom: resumeFrom,
			ReplayTo:   uint64(lastSeq),
			Phase:      phase,
		}, sub, nil, nil, nil, nil
	}
	if !errors.Is(err, agent.ErrRingMiss) {
		return shimwire.Adopted{}, nil, nil, nil, nil, fmt.Errorf("sessionshim: subscribe: %w", err)
	}
	_, beforeRecoverySeq, _ := s.sess.Snapshot()
	if selected >= shimwire.V3 && resumeFrom > uint64(beforeRecoverySeq)+1 {
		// A durable cursor ahead of this shim's real sequence is a disagreement,
		// not a missing range. In v3 the recovery Snapshot itself carries the exact
		// host sequence, so pretending it followed the ahead cursor would create an
		// impossible Gap -> HostFrame ordering. Selected v1/v2 retain their released
		// semantic recovery behavior.
		return shimwire.Adopted{}, nil, nil, nil, nil,
			fmt.Errorf("sessionshim: selected-v3 resume %d is ahead of host sequence %d", resumeFrom, beforeRecoverySeq)
	}

	// Ring miss. EmitSnapshot allocates the next sequence atomically under the
	// session lock, so its AtSeq is exactly the last frame produced before it —
	// which makes the gap range exact rather than approximate.
	frame, inStream, err := s.sess.EmitSnapshot()
	if err != nil {
		return shimwire.Adopted{}, nil, nil, nil, nil, fmt.Errorf("sessionshim: emit snapshot: %w", err)
	}
	env, err := attachwire.DecodeSnapshotEnvelope(frame.Payload)
	if err != nil {
		return shimwire.Adopted{}, nil, nil, nil, nil, fmt.Errorf("sessionshim: decode snapshot envelope: %w", err)
	}

	reason := shimwire.GapRingEvicted
	_, lastSeq, _ := s.sess.Snapshot()
	if resumeFrom > uint64(lastSeq)+1 {
		reason = shimwire.GapAheadOfStream
	}
	gapTo := env.AtSeq
	if gapTo < resumeFrom {
		// Nothing was actually lost (the controller is at or past the head); a
		// zero-width gap would be a lie in the other direction, so report the
		// single-sequence range the snapshot covers.
		gapTo = resumeFrom
	}
	gap := &shimwire.GapMsg{FromSeq: resumeFrom, ToSeq: gapTo, Reason: reason}
	snap := &shimwire.SnapshotMsg{AtSeq: env.AtSeq, Screen: env.Snap}
	var rawSnapshot *attachwire.Frame
	if selected >= shimwire.V3 {
		copyFrame := frame
		copyFrame.Payload = append([]byte(nil), frame.Payload...)
		rawSnapshot = &copyFrame
		snap = nil
	}

	// Continue live AFTER the snapshot frame. When the snapshot rode the stream
	// (inStream), subscribing at its own seq skips redelivering it.
	from := attachwire.HostSeq(env.AtSeq)
	if inStream {
		from = attachwire.HostSeq(frame.Seq)
	}
	sub, err = s.sess.Subscribe(from)
	if err != nil && !errors.Is(err, agent.ErrRingMiss) {
		return shimwire.Adopted{}, nil, nil, nil, nil, fmt.Errorf("sessionshim: subscribe after gap: %w", err)
	}

	s.mu.Lock()
	phase := s.phase
	s.mu.Unlock()
	return shimwire.Adopted{
		Generation: s.Generation(),
		Contiguous: false,
		ReplayFrom: env.AtSeq + 1,
		ReplayTo:   uint64(lastSeq),
		Phase:      phase,
	}, sub, gap, snap, rawSnapshot, nil
}

// pumpOutput forwards host-produced frames to one controller.
//
// The sequence on the wire is the SHIM's, verbatim. No renumbering happens here
// or anywhere downstream: the shim is the sole allocator (§D5), so a daemon that
// restarts resumes into the same namespace rather than starting a new one.
func (s *Shim) pumpOutput(ctrl *controllerConn) {
	defer close(ctrl.pumpDone)
	if ctrl.sub == nil {
		return
	}
	for frame := range ctrl.sub.Frames() {
		if s.currentController() != ctrl {
			return // superseded by a newer generation
		}
		var err error
		if ctrl.selected >= shimwire.V3 {
			requestID := uint64(0)
			var entry *snapshotLedgerEntry
			if frame.Type == attachwire.TypeSnapshot {
				ctrl.emissionMu.Lock()
				entry = ctrl.emissionBySeq[frame.Seq]
				if entry != nil {
					delete(ctrl.emissionBySeq, frame.Seq)
					requestID = entry.request.RequestID
				}
				ctrl.emissionMu.Unlock()
			}
			if entry != nil {
				entry.writeErr = s.writeHostFrameSnapshotPair(ctrl, requestID, frame, entry.result)
				close(entry.delivered)
				err = entry.writeErr
			} else {
				err = s.writeHostFrame(ctrl, requestID, frame)
			}
			if err != nil {
				ctrl.close()
				return
			}
			continue
		}
		switch frame.Type {
		case attachwire.TypeOutput:
			out := attachwire.DecodeOutput(frame.Payload)
			err = ctrl.w.Write(shimwire.TypeOutput, shimwire.EncodeOutput(frame.Seq, frame.RelTime, out.Data))
		case attachwire.TypeExit:
			exit, decErr := attachwire.DecodeExit(frame.Payload)
			if decErr != nil {
				s.logger.Warn("sessionshim: decode exit frame", "session", s.id.String(), "error", decErr)
				continue
			}
			err = writeTyped(ctrl.w, shimwire.TypeExit, func() ([]byte, error) {
				return shimwire.EncodeExit(shimwire.ExitMsg{Seq: frame.Seq, ExitCode: exit.ExitCode, Signal: exit.Signal})
			})
		case attachwire.TypeSnapshot:
			if ctrl.selected >= shimwire.V2 {
				ctrl.emissionMu.Lock()
				entry := ctrl.emissionBySeq[frame.Seq]
				if entry != nil {
					delete(ctrl.emissionBySeq, frame.Seq)
				}
				ctrl.emissionMu.Unlock()
				if entry != nil {
					entry.writeErr = writeSnapshotResult(ctrl, entry.result)
					close(entry.delivered)
					if entry.writeErr != nil {
						return
					}
					continue
				}
			}
			env, decErr := attachwire.DecodeSnapshotEnvelope(frame.Payload)
			if decErr != nil {
				s.logger.Warn("sessionshim: decode snapshot frame", "session", s.id.String(), "error", decErr)
				continue
			}
			err = s.writeSnapshotMsg(ctrl, shimwire.SnapshotMsg{AtSeq: env.AtSeq, Screen: env.Snap})
		default:
			// Marker and applied-Resize echoes are host frames the controller does
			// not need to reconstruct terminal state; they are intentionally not
			// part of the closed v1 vocabulary.
			continue
		}
		if err != nil {
			ctrl.close()
			return // controller gone; readControl arms the orphan clock
		}
	}
	// Exit closes the host subscription but the selected-v2 controller remains a
	// valid direct-transmission path for the final sequence-zero snapshot. Keep
	// the socket until readControl observes the controller dropping it. An
	// unexpected subscription loss cannot grant authority or terminalize the
	// session; the generation-fenced control loop remains the safer owner.
}

func (s *Shim) writeHostFrame(ctrl *controllerConn, requestID uint64, frame attachwire.Frame) error {
	body, err := s.hostFrameBody(requestID, frame)
	if err != nil {
		return err
	}
	return ctrl.w.WriteVersion(ctrl.selected, shimwire.TypeHostFrame, body)
}

// hostFrameBody encodes one HostFrame body, bounding an oversized Snapshot to
// the wire ceiling rather than letting it end the connection carrying it.
func (s *Shim) hostFrameBody(requestID uint64, frame attachwire.Frame) ([]byte, error) {
	encode := func(f attachwire.Frame) ([]byte, error) {
		return shimwire.EncodeHostFrame(shimwire.HostFrame{RequestID: requestID, FrameBytes: f.Encode()})
	}
	body, err := encode(frame)
	if err == nil {
		return body, nil
	}
	if !errors.Is(err, shimwire.ErrMessageTooLarge) {
		return nil, err
	}
	bounded, result, boundErr := boundSnapshotFrame(frame, shimwire.MaxHostFrameBytes,
		func(f attachwire.Frame) (int, error) { return len(f.Encode()), nil })
	if boundErr != nil {
		return nil, boundErr
	}
	s.logSnapshotTrim("host frame", frame.Seq, result)
	return encode(bounded)
}

// logSnapshotTrim is the only place a bounded Snapshot is announced. The trim is
// deliberately not a wire field (see snapshotbound.go), so this log line is the
// audit trail for a shortened history.
//
// It keys on Rewritten, not on the dropped COUNT: a screen can be brought inside
// the ceiling by the re-encode alone with every line retained, and bytes that
// changed must not go unreported just because no line was dropped.
func (s *Shim) logSnapshotTrim(carrier string, seq uint64, bound snapshotBound) {
	if !bound.Rewritten {
		return
	}
	s.logger.Warn("sessionshim: snapshot history truncated to fit the local wire",
		"session", s.id.String(), "carrier", carrier, "seq", seq,
		"droppedScrollbackLines", bound.Dropped)
}

func (s *Shim) writeHostFrameSnapshotPair(
	ctrl *controllerConn,
	requestID uint64,
	frame attachwire.Frame,
	result shimwire.SnapshotResult,
) error {
	hostBody, err := s.hostFrameBody(requestID, frame)
	if err != nil {
		return err
	}
	resultBody, err := shimwire.EncodeSnapshotResult(result)
	if err != nil {
		return err
	}
	return ctrl.w.WriteVersionBatch(ctrl.selected,
		shimwire.Message{Type: shimwire.TypeHostFrame, Body: hostBody},
		shimwire.Message{Type: shimwire.TypeSnapshotResult, Body: resultBody},
	)
}

// readControl consumes controller-originated frames, enforcing the generation
// fence on every mutating one. On a headless-profile connection it reads
// through the profile reader, so every PTY-shaped frame is refused with
// Error{code:"malformed"} and never reaches dispatch: the corpus "every
// refused PTY type" column is enforced at this read, not asserted by a
// predicate alone.
func (s *Shim) readControl(ctrl *controllerConn, r *shimwire.Reader) {
	defer func() {
		s.loseController(ctrl)
	}()

	for {
		msg, err := s.readControllerFrame(ctrl, r)
		if err != nil {
			return
		}
		if msg.Handled {
			continue
		}
		if err := s.dispatch(ctrl, msg.Message); err != nil {
			return
		}
	}
}

// controllerFrame is one read off a controller connection: either a frame for
// dispatch, or a profile refusal already answered on the wire.
type controllerFrame struct {
	shimwire.Message
	// Handled reports that the frame was a refused headless-profile type that
	// the profile reader already answered with Error{code:"malformed"}. The
	// read loop continues to the next frame; dispatch never sees the refused
	// type.
	Handled bool
}

// readControllerFrame reads one controller frame. A headless-profile
// connection reads through the profile reader so refused PTY-shaped types are
// answered and skipped; every other connection reads the version vocabulary
// directly.
func (s *Shim) readControllerFrame(ctrl *controllerConn, r *shimwire.Reader) (controllerFrame, error) {
	if ctrl.profile != shimwire.ProfileHeadless {
		msg, err := r.ReadVersion(ctrl.selected)
		if err != nil {
			return controllerFrame{}, err
		}
		return controllerFrame{Message: msg}, nil
	}
	msg, err := r.ReadProfileVersion(ctrl.w, ctrl.profile, ctrl.selected)
	if err != nil {
		if errors.Is(err, shimwire.ErrProfileRefused) {
			// A refused PTY-shaped frame: the reader already answered it.
			// A readVersion-level refusal (zero length or unknown type) is
			// plain ErrMalformed with no answer, and ends the connection
			// exactly as it does on the interactive profile.
			return controllerFrame{Handled: true}, nil
		}
		return controllerFrame{}, err
	}
	return controllerFrame{Message: msg}, nil
}

// dispatch handles one controller-originated frame.
//
// A non-nil return ends the connection, and only a TRANSPORT failure does that.
// Every protocol-level refusal answers with an Error and keeps the connection —
// see sendError.
func (s *Shim) dispatch(ctrl *controllerConn, msg shimwire.Message) error {
	switch msg.Type {
	case shimwire.TypeInput:
		gen, data, err := shimwire.DecodeInput(msg.Body)
		if err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "input did not decode")
		}
		if !s.authorized(gen) {
			return sendError(ctrl.w, shimwire.CodeStaleGeneration, "input rejected: stale controller generation")
		}
		if _, err := s.sess.WriteInput(data); err != nil {
			return sendError(ctrl.w, shimwire.CodeExited, "input write failed")
		}
	case shimwire.TypeAttributedInput:
		if ctrl.selected < shimwire.V4 {
			return sendError(ctrl.w, shimwire.CodeMalformed, "AttributedInput is not legal in selected v1/v2/v3")
		}
		gen, userID, data, err := shimwire.DecodeAttributedInput(msg.Body)
		if err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "attributed input did not decode")
		}
		if !s.authorized(gen) {
			return sendError(ctrl.w, shimwire.CodeStaleGeneration, "attributed input rejected: stale controller generation")
		}
		// The one call site that can identify SYSTEM-authority input at the
		// PTY write boundary: WriteAttributedInput applies last-hop
		// pacing/paste-guard (ptyhost/systeminput.go) only when userID is the
		// shared attachwire.SystemNudgeUserID sentinel — every other userID
		// (ordinary human input, relay-stamped but not SYSTEM) gets exactly
		// WriteInput's verbatim, never-delayed write.
		if _, err := s.sess.WriteAttributedInput(userID, data); err != nil {
			return sendError(ctrl.w, shimwire.CodeExited, "attributed input write failed")
		}
	case shimwire.TypeResize:
		rz, err := shimwire.DecodeResize(msg.Body)
		if err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "resize did not decode")
		}
		if !s.authorized(rz.Generation) {
			return sendError(ctrl.w, shimwire.CodeStaleGeneration, "resize rejected: stale controller generation")
		}
		if err := s.sess.Resize(rz.Cols, rz.Rows, rz.PxWidth, rz.PxHeight); err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "resize refused")
		}
	case shimwire.TypeStop:
		st, err := shimwire.DecodeStop(msg.Body)
		if err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "stop did not decode")
		}
		if !s.authorized(st.Generation) {
			return sendError(ctrl.w, shimwire.CodeStaleGeneration, "stop rejected: stale controller generation")
		}
		go s.besideNoMove(func() {
			ctx, cancel := context.WithTimeout(context.Background(), s.orphan.TerminationGrace+5*time.Second)
			defer cancel()
			if err := s.Terminate(ctx); err != nil {
				s.logger.Error("sessionshim: stop", "session", s.id.String(), "error", err)
			}
		})()
	case shimwire.TypeHeartbeat:
		heartbeat, err := shimwire.DecodeHeartbeat(msg.Body)
		if err != nil {
			return sendError(ctrl.w, shimwire.CodeMalformed, "heartbeat did not decode")
		}
		if heartbeat.MoveControl != nil {
			return s.dispatchMoveControl(ctrl, heartbeat, s.handlePTYMoveControl)
		}
		return s.persistHeartbeatAck(ctrl, heartbeat)
	case shimwire.TypeError:
		return nil // display-only from the controller; nothing to act on
	case shimwire.TypeCheckpointRequest:
		return s.dispatchContinuationRequest(ctrl, msg.Body)
	case shimwire.TypeCredentialUpdate:
		return s.dispatchCredentialUpdate(ctrl, msg.Body)
	case shimwire.TypeCredentialResult, shimwire.TypeHeadlessExit:
		return sendError(ctrl.w, shimwire.CodeMalformed, "message type is not controller-originated")
	case shimwire.TypeSnapshotRequest:
		if ctrl.selected < shimwire.V2 {
			return sendError(ctrl.w, shimwire.CodeMalformed, "SnapshotRequest is not legal in selected v1")
		}
		return s.dispatchSnapshotRequest(ctrl, msg.Body)
	default:
		return sendError(ctrl.w, shimwire.CodeMalformed, "message type is not controller-originated")
	}
	return nil
}

func (s *Shim) persistHeartbeatAck(ctrl *controllerConn, heartbeat shimwire.HeartbeatMsg) error {
	if ctrl.selected < shimwire.V3 {
		// Selected v1/v2 retain their released behavior byte-for-byte. In
		// particular, they neither inspect nor create the v3-only .ack sidecar.
		if heartbeat.Generation == 0 || !s.authorized(heartbeat.Generation) {
			return sendError(ctrl.w, shimwire.CodeStaleGeneration, "heartbeat rejected: stale controller generation")
		}
		return writeTyped(ctrl.w, shimwire.TypeHeartbeat, func() ([]byte, error) {
			return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Generation: s.Generation(), Phase: s.Phase()})
		})
	}
	s.recordMu.Lock()
	terminal, terminalSeq := s.terminalPublished, s.terminalSeq
	// A published terminal proof does NOT close the acknowledgement rail — it
	// FREEZES it. finalizeTerminal writes the tombstone BEFORE its courtesy
	// waits, and the wait it then spends is for this very acknowledgement of
	// the Exit sequence, so refusing everything the instant the proof lands
	// makes the shim refuse the one receipt it is waiting for: every terminal
	// exit burned the whole flush bound and the controller's ack was rejected
	// as an error it then acted on. An acknowledgement AT OR BELOW the frozen
	// sequence is exactly the cursor an adopting controller resumes from and is
	// honoured normally. Only a claim BEYOND it is refused: no such sequence
	// exists — the harness is reaped and the shim will never allocate another —
	// so it can only be a fabricated or misdirected cursor.
	if terminal && heartbeat.AckedSeq > terminalSeq {
		s.recordMu.Unlock()
		return sendError(ctrl.w, shimwire.CodeExited, "heartbeat rejected: terminal proof is published")
	}
	s.mu.Lock()
	if heartbeat.Generation == 0 || heartbeat.Generation != s.gen || s.ctrl != ctrl {
		s.mu.Unlock()
		s.recordMu.Unlock()
		return sendError(ctrl.w, shimwire.CodeStaleGeneration, "heartbeat rejected: stale controller generation")
	}
	generation, phase := s.gen, s.phase
	currentAck := s.ackedSeq
	s.mu.Unlock()

	hostSeq := terminalSeq
	if !terminal {
		_, lastSeq, snapshotErr := s.sess.Snapshot()
		if snapshotErr != nil {
			s.recordMu.Unlock()
			return sendError(ctrl.w, shimwire.CodeInternal, "heartbeat could not sample host sequence")
		}
		hostSeq = uint64(lastSeq)
	}
	advanced := false
	switch {
	case heartbeat.AckedSeq < currentAck:
		s.recordMu.Unlock()
		return sendError(ctrl.w, shimwire.CodeMalformed, "heartbeat acknowledgement regressed")
	case heartbeat.AckedSeq > hostSeq:
		s.recordMu.Unlock()
		return sendError(ctrl.w, shimwire.CodeMalformed, "heartbeat acknowledgement is ahead of host sequence")
	case heartbeat.AckedSeq > currentAck:
		// The sidecar is the LIVE incarnation's crash-restart cursor, and
		// PutTombstone already removed it: writing one back now would leave an
		// entry in the registry whose discovery record no longer exists and
		// which nothing will ever collect. It would also be redundant — the
		// tombstone is itself fsync-backed and carries LastSeq, so after the
		// terminal proof the durable cursor IS the proof. Advance in memory so
		// the receipt below is still exact, and skip the write.
		if !terminal {
			ack := durableAckCursor{
				SchemaVersion: durableAckSchemaVersion,
				OrgID:         s.id.OrgID, SessionID: s.id.SessionID, ShimID: s.shimID, ProcessEpoch: s.epoch,
				ControllerGeneration: generation, AckedSeq: heartbeat.AckedSeq,
			}
			if err := s.registry.putDurableAck(ack); err != nil {
				s.recordMu.Unlock()
				return sendError(ctrl.w, shimwire.CodeInternal, "heartbeat acknowledgement was not persisted")
			}
		}
		s.ackedSeq = heartbeat.AckedSeq
		currentAck = heartbeat.AckedSeq
		advanced = true
		close(s.ackNotify)
		s.ackNotify = make(chan struct{})
	}
	s.recordMu.Unlock()

	// A strictly advancing, durably stored ACK is adopted recovery's existing-
	// wire release for the Hello output barrier. Release follows the durable
	// state update even if the receipt write is then lost: the activation is
	// already committed locally, while the daemon still cannot advance its own
	// cursor without receiving the synchronous receipt. Equal/no-op ACKs never
	// release; fresh candidates must first allocate their mandatory Snapshot,
	// while retained recovery reaches this edge only after carrier_active(H).
	if advanced {
		ctrl.releaseOutputBarrierAfterDurableAdvance()
	}
	// Selected v3 makes persistence synchronous: the daemon cannot advance its
	// own cursor until this exact fsync-backed receipt arrives.
	reply := shimwire.HeartbeatMsg{Generation: generation, Phase: phase, AckedSeq: currentAck}
	return writeTyped(ctrl.w, shimwire.TypeHeartbeat, func() ([]byte, error) {
		return shimwire.EncodeHeartbeat(reply)
	})
}

func (s *Shim) waitForDurableAck(sequence uint64, bound time.Duration) {
	if sequence == 0 || bound <= 0 {
		return
	}
	expired := s.courtesyAfter(bound)
	for {
		s.recordMu.Lock()
		if s.ackedSeq >= sequence {
			s.recordMu.Unlock()
			return
		}
		notify := s.ackNotify
		s.recordMu.Unlock()
		select {
		case <-notify:
		case <-expired:
			return
		}
	}
}

func (s *Shim) dispatchSnapshotRequest(ctrl *controllerConn, body []byte) error {
	req, err := shimwire.DecodeSnapshotRequest(body)
	if err != nil {
		return sendError(ctrl.w, shimwire.CodeMalformed, "snapshot request did not decode")
	}
	if prior := ctrl.snapshotLedger[req.RequestID]; prior != nil {
		if prior.request != req {
			return writeSnapshotResult(ctrl, refusedSnapshotResult(req, shimwire.CodeDuplicateChanged))
		}
		return writeSnapshotResult(ctrl, prior.result)
	}
	if len(ctrl.snapshotLedger) >= snapshotRetryLedgerLimit {
		return writeSnapshotResult(ctrl, refusedSnapshotResult(req, shimwire.CodeRequestLedgerFull))
	}
	entry := &snapshotLedgerEntry{request: req, delivered: make(chan struct{})}
	ctrl.snapshotLedger[req.RequestID] = entry
	if !s.authorized(req.Generation) {
		entry.result = refusedSnapshotResult(req, shimwire.CodeStaleGeneration)
		return writeSnapshotResult(ctrl, entry.result)
	}

	switch req.Mode {
	case shimwire.SnapshotInspect:
		screen, atSeq, snapErr := s.sess.Snapshot()
		if snapErr != nil {
			entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
			return writeSnapshotResult(ctrl, entry.result)
		}
		encoded, encErr := screen.Encode()
		if encErr != nil {
			entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
			return writeSnapshotResult(ctrl, entry.result)
		}
		bounded, boundErr := s.boundSnapshotResultBytes(shimwire.SnapshotResult{
			RequestID: req.RequestID, Generation: req.Generation, Mode: req.Mode,
			AtSeq: uint64(atSeq), Bytes: encoded,
		})
		if boundErr != nil {
			entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
			return writeSnapshotResult(ctrl, entry.result)
		}
		entry.result = bounded
		return writeSnapshotResult(ctrl, entry.result)
	case shimwire.SnapshotEmit:
		// Hold emissionMu across publication and correlation registration. The PTY
		// host publishes while EmitSnapshot holds its own sequence lock; the pump
		// cannot observe and forward that frame before this request owns its seq.
		ctrl.emissionMu.Lock()
		frame, inStream, emitErr := ctrl.emitSnapshot(s.sess)
		if emitErr != nil {
			ctrl.emissionMu.Unlock()
			entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
			return writeSnapshotResult(ctrl, entry.result)
		}
		env, decErr := attachwire.DecodeSnapshotEnvelope(frame.Payload)
		if decErr != nil {
			ctrl.emissionMu.Unlock()
			entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
			return writeSnapshotResult(ctrl, entry.result)
		}
		entry.result = shimwire.SnapshotResult{
			RequestID: req.RequestID, Generation: req.Generation, Mode: req.Mode,
			AtSeq: env.AtSeq, InStream: inStream,
		}
		if ctrl.selected < shimwire.V3 || !inStream {
			entry.result.Bytes = frame.Encode()
			bounded, boundErr := s.boundSnapshotResultBytes(entry.result)
			if boundErr != nil {
				ctrl.emissionMu.Unlock()
				entry.result = refusedSnapshotResult(req, shimwire.CodeInternal)
				return writeSnapshotResult(ctrl, entry.result)
			}
			entry.result = bounded
		}
		if inStream {
			ctrl.emissionBySeq[frame.Seq] = entry
		}
		ctrl.emissionMu.Unlock()
		if !inStream {
			return writeSnapshotResult(ctrl, entry.result)
		}
		select {
		case <-entry.delivered:
			return entry.writeErr
		case <-s.done:
			return io.EOF
		}
	default:
		entry.result = refusedSnapshotResult(req, shimwire.CodeMalformed)
		return writeSnapshotResult(ctrl, entry.result)
	}
}

func refusedSnapshotResult(req shimwire.SnapshotRequest, code shimwire.ErrorCode) shimwire.SnapshotResult {
	return shimwire.SnapshotResult{RequestID: req.RequestID, Generation: req.Generation, Mode: req.Mode, Code: code}
}

// dispatchCredentialUpdate serves one generation-fenced bearer rotation on a
// selected-v6 connection. The correlation order mirrors dispatchSnapshotRequest
// exactly: malformed body, then the per-connection request-id ledger (exact
// retry replays the first result byte-for-byte, a reused id with changed
// content is duplicate_changed, a full ledger is request_ledger_full), then
// the generation fence (stale_generation). Slice 1 installs the correlation
// and the fence refusals; slice 3 owns the provider install behind success.
// A dispatch-level refusal answers CredentialResult; the connection stays up.
func (s *Shim) dispatchCredentialUpdate(ctrl *controllerConn, body []byte) error {
	if ctrl.selected != shimwire.V6 {
		// Unreachable through the versioned reader — a v6-only type never
		// arrives below v6 — so this is a defense-in-depth Error answer in
		// the same shape as the checkpoint version guard, not a correlated
		// result (there is no trustworthy request id to correlate).
		return sendError(ctrl.w, shimwire.CodeMalformed, "credential update requires selected v6")
	}
	req, err := shimwire.DecodeCredentialUpdate(body)
	if err != nil {
		// The body did not decode, so there is no trustworthy request id or
		// generation to correlate: the frame is malformed at the dispatch
		// level and the connection answers Error, like every other
		// undecodable controller frame.
		return sendError(ctrl.w, shimwire.CodeMalformed, "credential update did not decode")
	}
	if prior := ctrl.credentialLedger[req.RequestID]; prior != nil {
		if prior.request != req {
			return writeCredentialResult(ctrl, refusedCredentialResult(req, shimwire.CredentialDuplicateChanged))
		}
		return writeCredentialResult(ctrl, prior.result)
	}
	result := refusedCredentialResult(req, shimwire.CredentialSuccess)
	if len(ctrl.credentialLedger) >= credentialRetryLedgerLimit {
		result.Status = shimwire.CredentialRequestLedgerFull
		return writeCredentialResult(ctrl, result)
	}
	if !s.authorized(req.Generation) {
		result.Status = shimwire.CredentialStaleGeneration
		ctrl.credentialLedger[req.RequestID] = &credentialLedgerEntry{request: req, result: result}
		return writeCredentialResult(ctrl, result)
	}
	// A shim that has written its terminal observation has no runner left to
	// hold a credential, so the contract's answer is internal (never exited,
	// and never a success that claims a provider installed the pair).
	s.recordMu.Lock()
	terminal := s.terminalPublished
	s.recordMu.Unlock()
	if terminal {
		result.Status = shimwire.CredentialInternal
		ctrl.credentialLedger[req.RequestID] = &credentialLedgerEntry{request: req, result: result}
		return writeCredentialResult(ctrl, result)
	}
	// The provider install lands in slice 3; slice 1 records the first-seen
	// update and answers success so the correlation contract is already the
	// one the install will keep.
	ctrl.credentialLedger[req.RequestID] = &credentialLedgerEntry{request: req, result: result}
	return writeCredentialResult(ctrl, result)
}

func refusedCredentialResult(req shimwire.CredentialUpdate, status shimwire.CredentialStatus) shimwire.CredentialResult {
	return shimwire.CredentialResult{RequestID: req.RequestID, Generation: req.Generation, Status: status}
}

func writeCredentialResult(ctrl *controllerConn, result shimwire.CredentialResult) error {
	body, err := shimwire.EncodeCredentialResult(result)
	if err != nil {
		return err
	}
	return ctrl.w.WriteVersion(ctrl.selected, shimwire.TypeCredentialResult, body)
}

func writeSnapshotResult(ctrl *controllerConn, result shimwire.SnapshotResult) error {
	body, err := shimwire.EncodeSnapshotResult(result)
	if err != nil {
		return err
	}
	return ctrl.w.WriteVersion(ctrl.selected, shimwire.TypeSnapshotResult, body)
}

// writeSnapshotMsg writes one pre-v3 Snapshot, bounding an oversized screen to
// the wire ceiling. The measurement runs through the real encoder because this
// body is JSON: the screen bytes are base64-inflated on the way out, so any
// arithmetic on the raw length would be measuring the wrong number.
func (s *Shim) writeSnapshotMsg(ctrl *controllerConn, snap shimwire.SnapshotMsg) error {
	encode := func(screen []byte) ([]byte, error) {
		return shimwire.EncodeSnapshot(shimwire.SnapshotMsg{AtSeq: snap.AtSeq, Screen: screen})
	}
	// The ordinary path encodes exactly once and decodes nothing: the body it
	// built is the body it writes.
	body, err := encode(snap.Screen)
	if err != nil {
		return err
	}
	if messageBytes(body) > shimwire.MaxMessageBytes {
		bounded, result, boundErr := boundSnapshotScreen(snap.Screen, shimwire.MaxMessageBytes,
			func(screen []byte) (int, error) {
				encoded, encErr := encode(screen)
				if encErr != nil {
					return 0, encErr
				}
				return messageBytes(encoded), nil
			})
		if boundErr != nil {
			return boundErr
		}
		s.logSnapshotTrim("snapshot message", snap.AtSeq, result)
		if body, err = encode(bounded); err != nil {
			return err
		}
	}
	return ctrl.w.Write(shimwire.TypeSnapshot, body)
}

// boundSnapshotResultBytes bounds the screen or encoded Snapshot frame a
// SnapshotResult carries verbatim, so a long history cannot make the answer to a
// snapshot request unsendable.
//
// It runs where the result is BUILT rather than where it is written, because the
// retry ledger returns the stored result byte-for-byte on an exact retry: a
// result that was bounded on the way out but stored unbounded would answer the
// same request id with two different payloads.
func (s *Shim) boundSnapshotResultBytes(result shimwire.SnapshotResult) (shimwire.SnapshotResult, error) {
	// The header is fixed-width and the payload is copied verbatim, so the framed
	// size is arithmetic — no probe encode anywhere on this path, and none at all
	// in the common case, which then hands writeSnapshotResult the only encode
	// the request pays for.
	sizeOf := func(payload []byte) (int, error) {
		return shimwire.SnapshotResultMessageBytes(len(payload)), nil
	}
	// The overwhelmingly common case answers here, before anything is decoded or
	// re-encoded: a result that already fits is returned with its bytes untouched
	// rather than paying a DecodeFrame plus Encode round trip on every snapshot
	// request.
	if shimwire.SnapshotResultMessageBytes(len(result.Bytes)) <= shimwire.MaxMessageBytes {
		return result, nil
	}
	if result.Mode == shimwire.SnapshotEmit {
		frame, decErr := attachwire.DecodeFrame(result.Bytes)
		if decErr != nil {
			return shimwire.SnapshotResult{}, fmt.Errorf("sessionshim: bound snapshot result: %w", decErr)
		}
		bounded, boundResult, boundErr := boundSnapshotFrame(frame, shimwire.MaxMessageBytes,
			func(f attachwire.Frame) (int, error) { return sizeOf(f.Encode()) })
		if boundErr != nil {
			return shimwire.SnapshotResult{}, boundErr
		}
		s.logSnapshotTrim("snapshot result frame", frame.Seq, boundResult)
		result.Bytes = bounded.Encode()
		return result, nil
	}
	bounded, boundResult, err := boundSnapshotScreen(result.Bytes, shimwire.MaxMessageBytes, sizeOf)
	if err != nil {
		return shimwire.SnapshotResult{}, err
	}
	s.logSnapshotTrim("snapshot result screen", result.AtSeq, boundResult)
	result.Bytes = bounded
	return result, nil
}

// messageBytes is the size the shimwire framer charges for one body: the type
// byte plus the body itself, which is exactly what Writer compares against
// shimwire.MaxMessageBytes.
func messageBytes(body []byte) int { return 1 + len(body) }

// authorized is the single generation fence.
//
// Every mutating frame passes through here — there is deliberately no second
// path. §D4 exists because an old daemon's packet can be DELIVERED after a newer
// daemon adopts; equality against the current generation is what rejects it even
// though the bytes arrived "in time".
func (s *Shim) authorized(gen shimwire.Generation) bool {
	if gen == 0 {
		return false // ErrGenerationRequired: a mutating frame must carry one
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return gen == s.gen
}

func (s *Shim) currentController() *controllerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctrl
}

// ---- helpers ---------------------------------------------------------------

func writeTyped(w *shimwire.Writer, t shimwire.MessageType, enc func() ([]byte, error)) error {
	body, err := enc()
	if err != nil {
		return err
	}
	return w.Write(t, body)
}

// sendError reports a closed error code plus display-only detail to the peer.
//
// It returns only a TRANSPORT failure. Refusing a frame is deliberately not a
// reason to end the connection: a controller that gets disconnected the instant
// it is refused cannot read WHY it was refused, and would retry the same frame
// on a fresh connection forever. The one place a refusal is terminal is the
// handshake, where the caller returns its own error after calling this.
// A headless connection's PTY-shaped frames are refused one step earlier, at
// the read: readControllerFrame reads through shimwire's ReadProfileVersion,
// which answers Error{code:"malformed"} itself and never hands the frame to
// dispatch.
func sendError(w *shimwire.Writer, code shimwire.ErrorCode, detail string) error {
	body, err := shimwire.EncodeError(shimwire.ErrorMsg{Code: code, Detail: detail})
	if err != nil {
		return err
	}
	return w.Write(shimwire.TypeError, body)
}

func newShimID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("sessionshim: generate shim id: %w", err)
	}
	return bindShimBoot(hex.EncodeToString(b[:]), kernelBootUUID()), nil
}

// statSocket returns the socket's device and inode, the pair a discovery record
// binds to so a controller can prove it dialled the SAME socket the record
// described rather than a replacement at the same path.
func statSocket(path string) (dev, ino uint64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, fmt.Errorf("sessionshim: stat socket: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, nil // platform without stat details: identity check degrades to path
	}
	return uint64(st.Dev), uint64(st.Ino), nil //nolint:gosec,unconvert // Dev/Ino widths are platform-dependent; both are non-negative identifiers
}

// ---- back-pressure state ---------------------------------------------------

// shimFlowPublisher bridges the ptyhost gate's callback, which must be supplied
// to Spawn, to the Shim, which does not exist until Spawn has returned.
//
// The window between the two is a few microseconds during which the harness
// cannot possibly have filled a multi-megabyte high-water mark, but "cannot
// possibly" is not a reason to drop an observation: an unbound publisher keeps
// the last state it saw and bind replays it.
type shimFlowPublisher struct {
	mu     sync.Mutex
	shim   *Shim
	buffer *ptyhost.OutputFlowState
}

func (p *shimFlowPublisher) publish(state ptyhost.OutputFlowState) {
	p.mu.Lock()
	shim := p.shim
	if shim == nil {
		buffered := state
		p.buffer = &buffered
	}
	p.mu.Unlock()
	if shim != nil {
		shim.onOutputFlow(state)
	}
}

func (p *shimFlowPublisher) bind(s *Shim) {
	p.mu.Lock()
	p.shim = s
	buffered := p.buffer
	p.buffer = nil
	p.mu.Unlock()
	if buffered != nil {
		s.onOutputFlow(*buffered)
	}
}

// OutputFlowState reports whether this shim has stopped reading its harness's
// terminal because a consumer is not draining it.
func (s *Shim) OutputFlowState() ptyhost.OutputFlowState {
	s.flowMu.Lock()
	defer s.flowMu.Unlock()
	return s.flowLast
}

// onOutputFlow records one back-pressure transition: an operator-visible log
// line, and a published sidecar for as long as the condition lasts.
//
// The line matters as much as the state. A shim that has stopped reading looks
// EXACTLY like an idle terminal from every other surface — no frames, no error,
// no drop — which is how an hour of a wedged consumer can pass without anything
// naming it.
func (s *Shim) onOutputFlow(state ptyhost.OutputFlowState) {
	s.flowMu.Lock()
	defer s.flowMu.Unlock()
	s.flowLast = state
	switch {
	case state.PauseBoundReached:
		s.logger.Warn("sessionshim: output pause bound reached; reading the harness again with a consumer that never drained",
			"session", s.id.String(), "pendingBytes", state.PendingBytes)
	case state.Paused:
		s.logger.Warn("sessionshim: consumer is not draining; paused reading the harness terminal",
			"session", s.id.String(), "pendingBytes", state.PendingBytes,
			"saturatedConsumers", state.SaturatedSubscribers)
	default:
		s.logger.Info("sessionshim: consumer resumed draining; reading the harness terminal again",
			"session", s.id.String(), "pendingBytes", state.PendingBytes)
	}

	if !state.Paused && !state.PauseBoundReached {
		if err := s.registry.RemoveStreamFlow(s.id, s.shimID, s.epoch); err != nil {
			s.logger.Warn("sessionshim: withdraw stream flow state", "session", s.id.String(), "error", err)
		}
		return
	}
	published := StreamFlowControl{
		SchemaVersion:      streamFlowSchemaVersion,
		OrgID:              s.id.OrgID,
		SessionID:          s.id.SessionID,
		ShimID:             s.shimID,
		ProcessEpoch:       s.epoch,
		Paused:             state.Paused,
		PendingBytes:       state.PendingBytes,
		PauseBoundReached:  state.PauseBoundReached,
		ObservedAtUnixNano: s.now().UnixNano(),
	}
	if !state.Since.IsZero() {
		published.PausedSinceUnixNano = state.Since.UnixNano()
	}
	if err := s.registry.PutStreamFlow(published); err != nil {
		s.logger.Warn("sessionshim: publish stream flow state", "session", s.id.String(), "error", err)
	}
}

// withdrawStreamFlow removes the sidecar on teardown. A back-pressure state
// that outlived the shim that published it would be read as a live degradation
// by the next daemon to look.
func (s *Shim) withdrawStreamFlow() {
	s.flowMu.Lock()
	defer s.flowMu.Unlock()
	s.flowLast = ptyhost.OutputFlowState{}
	if err := s.registry.RemoveStreamFlow(s.id, s.shimID, s.epoch); err != nil {
		s.logger.Warn("sessionshim: withdraw stream flow state", "session", s.id.String(), "error", err)
	}
}
