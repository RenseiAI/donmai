package ptyhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// stopGrace is the deadline between SIGTERM and SIGKILL on Stop / kill
// (§12.2 "signal choice and escalation are host policy"). Matches the PTY-harness
// precedent.
const stopGrace = 5 * time.Second

// errExited is returned by mutating methods after the session has exited
// (§12.2: no host frames follow Exit).
var errExited = errors.New("ptyhost: session has exited")

// ErrInputFrozen is returned by viewer/notice input writes while viewer input
// is frozen during a cooperative session-move stop.
var ErrInputFrozen = errors.New("ptyhost: input frozen for session move")

// Session is the live interactive surface of one PTY-hosted process. It
// satisfies agent.InteractiveSession (see conformance.go) and is safe for
// concurrent use.
type Session struct {
	cmd     *exec.Cmd
	ptmx    *os.File
	replyW  *replyWriter
	spawnAt time.Time
	epoch   uint64
	logger  *slog.Logger

	// notice is the harness's DECLARED notice-delivery mechanism, copied from
	// Spec at spawn and never mutated. TryWriteNotice refuses structurally
	// unless it is agent.NoticeDeliveryPTYNotice. Immutable, so no lock.
	notice agent.NoticeDelivery

	vt  terminal
	rec *recorder

	// flow is the optional PTY-read gate (OutputFlowControl). Nil disables it,
	// and every gate method tolerates a nil receiver, so the read loop carries
	// no branch for the disabled case.
	flow *outputGate

	// writeMu serializes EVERY author of PTY-master input and guards
	// compose. Deliberately NOT s.mu: mu guards seq/ring/subscription/
	// VT/recorder state fed from run(), and the input path must not contend
	// with the output path (a child that stops reading stdin would otherwise
	// couple input latency to frame emission).
	//
	// Because every input author funnels through WriteInput (the relay leg,
	// the local attach, the harness seed) and notices funnel through
	// TryWriteNotice, this one mutex is the single arbitration point between
	// them: one write is one uninterruptible unit, and a notice is refused
	// outright while the human's line is half-typed.
	writeMu sync.Mutex
	// compose models the child's line editor from the accepted input bytes
	// (§5: the host never asks the child about its state). See compose.go —
	// it is a deliberately coarse model, but one that can report an empty
	// line again after an edit rather than latching shut. Guarded by writeMu.
	compose composeTracker
	// lastInputWriteAt is the completion time of the most recent PTY-master
	// write, from ANY author — WriteInput, WriteAttributedInput, AND
	// TryWriteNotice all update it, because all three share writeMu and all
	// three are a write the harness's next read() can coalesce something
	// else with. WriteAttributedInput reads it to decide whether a
	// SYSTEM-attributed bare CR/LF needs systemInputPacingGap
	// (systeminput.go); WriteInput and TryWriteNotice never consult it, only
	// advance it. Guarded by writeMu.
	lastInputWriteAt time.Time

	// altActive mirrors the VT's alternate-screen flag for the notice gate.
	// An atomic rather than a field under s.mu so TryWriteNotice (which holds
	// writeMu) never has to take s.mu — that would order the input path
	// behind the output path, the exact coupling writeMu exists to avoid.
	// Written only from onOutput, immediately after the VT is fed.
	altActive atomic.Bool

	// inputFrozen blocks viewer and notice writes during a cooperative
	// session-move stop. FreezeInput holds writeMu so the freeze
	// forms a clean barrier with any in-flight WriteInput call.
	inputFrozen     atomic.Bool
	moveHold        movebudget.Hold
	stopClock       movebudget.Clock // a move replaces the wait between TERM and KILL
	stopping        chan struct{}    // see Stopping
	moveExitWritten atomic.Bool

	// lastOutputNano tracks the Unix-nanosecond timestamp of the most recent
	// PTY output bytes (initialized to spawnAt) for terminal-quiet safe-point
	// detection during a cooperative session-move stop.
	lastOutputNano atomic.Int64
	outputNotifyMu sync.Mutex
	outputNotifyCh chan struct{}

	// sequenceBarrier is the selected-v3 adoption output barrier. Every path
	// that allocates a positive host sequence takes the read side. A replacement
	// controller takes the write side before sampling Hello.LastSeq and either
	// releases it or allocates the mandatory recovery Snapshot while still
	// holding it. PTY reads may block in their bounded Go/kernel buffers, but no
	// Output/Resize/Marker/Snapshot/Exit sequence can overtake that boundary.
	sequenceBarrier sync.RWMutex

	// mu guards all sequence/ring/subscription/VT/recorder state below. The VT
	// is fed only from run() and snapshotted only under mu, so feeding and
	// snapshots are consistent (§12 single-feeder discipline).
	mu          sync.Mutex
	nextSeq     attachwire.HostSeq // next host output seq to allocate (starts at 1)
	lastRel     uint64             // last emitted rel_time (monotonic non-decreasing)
	ring        *ring
	subs        map[*subscription]struct{}
	exited      bool
	exitPayload attachwire.ExitPayload
	exitSeq     attachwire.HostSeq
	localDriver bool // a live local attach currently holds the single-driver pen

	barrierActive bool
	afterRefusal  func()

	closedFlag    atomic.Bool
	ptmxCloseOnce sync.Once
	finalizeOnce  sync.Once
	stopOnce      sync.Once
	shutdown      chan struct{}
	done          chan struct{}
}

// PTY setup may leave the master in blocking mode. Hand a nonblocking
// descriptor to os.NewFile so Go polls both directions and a deadline or
// Close can interrupt a full input queue. No session I/O has started yet.
func pollableMaster(master *os.File) (*os.File, error) {
	defer func() { _ = master.Close() }()
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if fd < 0 {
		return nil, errFDOutOfRange
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	file := os.NewFile(uintptr(fd), master.Name())
	if err := file.SetWriteDeadline(time.Time{}); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// Spawn runs spec.Command under a pseudo-terminal and returns the live Session.
// The PTY winsize is applied before the child starts (§8); the process becomes a
// session/process-group leader for group teardown (§12.2). A start the kernel
// refuses transiently (EPERM/EAGAIN under spawn churn) is retried a bounded
// number of times before it fails the spawn — see startPTYWithRetry.
func Spawn(spec Spec) (*Session, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("ptyhost: Spawn requires a non-empty Command")
	}
	cols, rows := spec.cols(), spec.rows()

	// The command factory builds a fresh *exec.Cmd per attempt: os/exec
	// forbids calling Start twice on one Cmd even when the first call
	// failed, so the retry path inside startPTYWithRetry must never reuse
	// a Cmd across attempts.
	parentEnv := spec.parentEnv()
	makeCmd := func() *exec.Cmd {
		cmd := exec.Command(spec.Command[0], spec.Command[1:]...) //nolint:gosec // caller-supplied argv is the session's own command
		if spec.Cwd != "" {
			cmd.Dir = spec.Cwd
		}
		cmd.Env = composeEnv(parentEnv, spec.Env)
		if len(spec.ExtraFiles) > 0 {
			cmd.ExtraFiles = spec.ExtraFiles
		}
		return cmd
	}

	var cmd *exec.Cmd
	ptmx, err := startPTYWithRetry(makeCmd, &pty.Winsize{Rows: rows, Cols: cols}, spec.logger(), func(started *exec.Cmd) {
		cmd = started
	})
	if err != nil {
		return nil, err
	}
	ptmx, err = pollableMaster(ptmx)
	if err != nil {
		signalProcessGroup(cmd, syscall.SIGKILL)
		_ = cmd.Wait()
		return nil, fmt.Errorf("ptyhost: enable terminal deadlines: %w", err)
	}
	spawnAt := time.Now()

	rec, err := newRecorder(spec.RecordPath, int(cols), int(rows), termEnv(cmd.Env), shellName())
	if err != nil {
		signalProcessGroup(cmd, syscall.SIGKILL)
		_ = ptmx.Close()
		return nil, fmt.Errorf("ptyhost: recorder: %w", err)
	}

	// Query replies go through a bounded async writer, never directly to
	// the master: the responders run inside the read loop under s.mu, and a
	// child that emits queries without reading stdin would otherwise wedge
	// the whole session on the kernel's bounded slave input queue (the T10
	// querywedge finding; reproducer in querywedge_test.go).
	replyW := newReplyWriter(ptmx, spec.logger())

	s := &Session{
		cmd:            cmd,
		ptmx:           ptmx,
		replyW:         replyW,
		spawnAt:        spawnAt,
		epoch:          spec.Epoch,
		notice:         spec.NoticeDelivery,
		logger:         spec.logger(),
		vt:             newVTHost(int(cols), int(rows), spec.scrollback(), replyW, spec.logger()),
		rec:            rec,
		nextSeq:        attachwire.HostSeqStart,
		flow:           newOutputGate(spec.OutputFlowControl, spec.logger()),
		ring:           newRing(spec.ringBytes()),
		subs:           make(map[*subscription]struct{}),
		outputNotifyCh: make(chan struct{}),
		shutdown:       make(chan struct{}),
		stopping:       make(chan struct{}),
		done:           make(chan struct{}),
	}
	s.lastOutputNano.Store(spawnAt.UnixNano())
	go s.run()
	return s, nil
}

// ---- read loop & teardown --------------------------------------------------

func (s *Session) run() {
	readerDone := make(chan struct{})
	go func() {
		select {
		case <-s.shutdown:
			s.closePTY() // unblock a blocked read on Stop
		case <-readerDone:
		}
	}()

	buf := make([]byte, readBufSize)
	for {
		// Back-pressure before the read, not after it: once bytes are off the
		// master they are this session's problem, and the only place the
		// harness can be told to slow down is the one where we decline to take
		// them. A paused reader lets the kernel PTY buffer fill and the child
		// block in write(2) — ordinary terminal behaviour, no loss, no reorder.
		s.flow.await(s.shutdown)
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			s.onOutput(buf[:n])
		}
		if err != nil {
			break // EOF / EIO on slave close — normal PTY teardown
		}
	}
	close(readerDone)
	s.closePTY()
	s.finalize()
}

// onOutput feeds one read chunk to the VT (which may synthesize query answers to
// the master) then publishes it as Output frame(s), split to maxOutputFrame.
func (s *Session) onOutput(data []byte) {
	s.notifyOutput()
	s.sequenceBarrier.RLock()
	defer s.sequenceBarrier.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited {
		return
	}
	s.vt.write(data)
	// Publish the alternate-screen flag before the frame that carries the
	// switch, so a subscriber that has seen the frame is guaranteed to see
	// the updated flag (the notice gate reads it, see TryWriteNotice).
	s.altActive.Store(s.vt.altScreen())
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxOutputFrame {
			chunk = data[:maxOutputFrame]
		}
		f := s.allocFrameLocked(attachwire.TypeOutput, attachwire.EncodeOutput(chunk))
		s.publishLocked(f)
		s.rec.output(f.RelTime, chunk)
		data = data[len(chunk):]
	}
}

// finalize drains complete (child reaped), builds the Exit payload, emits the
// final Exit frame after every Output has been published (flush-before-Exit),
// then closes every subscription and Done (§12.2). Runs exactly once.
func (s *Session) finalize() {
	s.finalizeOnce.Do(func() {
		waitErr := s.cmd.Wait()
		exitPayload := exitPayloadFrom(waitErr)

		s.sequenceBarrier.RLock()
		s.mu.Lock()
		s.exited = true
		s.exitPayload = exitPayload
		seq := s.nextSeq
		s.nextSeq++
		s.exitSeq = seq
		rel := s.relTimeLocked()
		f := attachwire.Frame{
			Type:    attachwire.TypeExit,
			Seq:     uint64(seq),
			RelTime: rel,
			Payload: exitPayload.Encode(),
		}
		s.ring.append(f)
		subs := make([]*subscription, 0, len(s.subs))
		for sub := range s.subs {
			sub.enqueue(f)
			subs = append(subs, sub)
		}
		s.mu.Unlock()
		s.sequenceBarrier.RUnlock()

		// Close subscriptions only after the Exit frame has been delivered.
		for _, sub := range subs {
			sub.finish()
		}
		s.rec.close()
		s.flow.close()
		close(s.done)
	})
}

// Stop terminates the session: SIGTERM to the process group, a grace window
// (default stopGrace, capped by ctx), then SIGKILL. The child's death drains the
// master to EOF and drives the normal flush→Exit flow (§12.2). Kill-by-request
// (the relay `kill` control message) maps to this same path. Idempotent.
func (s *Session) Stop(ctx context.Context) error {
	moving := movebudget.IsSignalPhase(ctx)
	s.stopClock.Join(ctx)
	s.stopOnce.Do(func() {
		close(s.stopping)
		if s.stopClock.Term(s.PID()) {
			signalProcessGroup(s.cmd, syscall.SIGTERM)
		}
		movebudget.TermGrace(ctx, 0) // the grace of a move must also end before ctx
		grace := stopGrace
		if moving {
			// Reserve half of the signal phase for SIGKILL and terminal proof.
			grace = movebudget.Remaining(ctx) / 2
		}
		if s.stopClock.Wait(ctx, s.done, grace) {
			return
		}
		s.stopClock.RecordKill()
		signalProcessGroup(s.cmd, syscall.SIGKILL)
		// Backstop: if a wedged read keeps the child from EOF-ing, unblock it.
		if moving {
			select {
			case <-s.done:
			case <-ctx.Done():
				s.triggerShutdown()
			}
			return
		}
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
			s.triggerShutdown()
			<-s.done
		}
	})
	if moving {
		select {
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *Session) triggerShutdown() {
	select {
	case <-s.shutdown:
	default:
		close(s.shutdown)
	}
}

func (s *Session) closePTY() {
	s.ptmxCloseOnce.Do(func() {
		s.closedFlag.Store(true)
		// Exit itself queues behind the adoption barrier. Drop a pending
		// refusal here so its owner need not wait for Exit or a snapshot.
		s.mu.Lock()
		done := s.afterRefusal
		s.afterRefusal = nil
		s.mu.Unlock()
		if done != nil {
			done()
		}
		if s.replyW != nil {
			_ = s.replyW.Close()
		}
		if s.ptmx != nil {
			_ = s.ptmx.Close()
		}
	})
}

// ---- host frame sequencing (all *Locked helpers require s.mu) --------------

func (s *Session) allocFrameLocked(t attachwire.EventType, payload []byte) attachwire.Frame {
	seq := s.nextSeq
	s.nextSeq++
	return attachwire.Frame{
		Type:    t,
		Seq:     uint64(seq),
		RelTime: s.relTimeLocked(),
		Payload: payload,
	}
}

func (s *Session) publishLocked(f attachwire.Frame) {
	s.ring.append(f)
	for sub := range s.subs {
		sub.enqueue(f)
	}
}

func (s *Session) relTimeLocked() uint64 {
	d := time.Since(s.spawnAt).Microseconds()
	rel := uint64(0)
	if d > 0 {
		rel = uint64(d)
	}
	if rel < s.lastRel {
		rel = s.lastRel
	}
	s.lastRel = rel
	return rel
}

// lastSeqLocked is the highest host seq emitted so far (0 before any frame;
// after Exit it is the Exit seq).
func (s *Session) lastSeqLocked() attachwire.HostSeq { return s.nextSeq - 1 }

// ---- agent.InteractiveSession ----------------------------------------------

// WriteInput writes already-encoded terminal input bytes verbatim to the PTY
// master (§5: input is never re-sanitized).
//
// This is the ONLY path human keystrokes take — the standalone local attach
// (local.go) and the harness seed call it directly; the relay leg
// (attachclient/inbound.go, attachclient/degraded.go) calls
// WriteAttributedInput instead, which forwards here verbatim for every
// userID except the SYSTEM sentinel (see WriteAttributedInput,
// systeminput.go) — so it is also where the session observes whether a
// composition is outstanding. The write itself is unchanged and still
// verbatim; only the bookkeeping is new.
func (s *Session) WriteInput(p []byte) (int, error) {
	if s.closedFlag.Load() {
		return 0, errExited
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.inputFrozen.Load() {
		return 0, ErrInputFrozen
	}
	return s.writeInputLocked(p)
}

// WriteAttributedInput is WriteInput plus two last-hop guarantees that apply
// ONLY when userID identifies the write as SYSTEM-authority — relay-stamped
// with attachwire.SystemNudgeUserID, the one constant this host and the relay
// share for that purpose (never a locally hardcoded literal, see
// systeminput.go):
//
//  1. A dangling bracketed-paste region (ptyhost/compose.go: CSI 200~ open,
//     no CSI 201~ yet) is closed first, so the write's own bytes never land
//     inside someone else's abandoned paste.
//  2. A write that is nothing but a bare CR/LF is delayed until at least
//     systemInputPacingGap has elapsed since the previous PTY write, so the
//     harness's next read() cannot coalesce it with whatever came right
//     before it — the exact shape that trips a TUI's paste-detection
//     heuristic and leaves an operator nudge typed but never submitted.
//
// A userID that is not the system sentinel gets exactly WriteInput's
// behavior: verbatim, immediate, never delayed. Human input is never paced —
// only a write this host can affirmatively attribute to SYSTEM authority is
// ever held back.
func (s *Session) WriteAttributedInput(userID, p []byte) (int, error) {
	if s.closedFlag.Load() {
		return 0, errExited
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.inputFrozen.Load() {
		return 0, ErrInputFrozen
	}
	if !isSystemAttributedInput(userID) {
		return s.writeInputLocked(p)
	}

	n, lastWrite, err := writeSystemAttributed(s.ptmx, &s.compose, s.lastInputWriteAt, p)
	s.lastInputWriteAt = lastWrite
	return n, err
}

// writeInputLocked is the verbatim PTY-master write shared by WriteInput and
// WriteAttributedInput's non-system branch. Callers must hold writeMu.
func (s *Session) writeInputLocked(p []byte) (int, error) {
	n, err := s.ptmx.Write(p)
	if n > 0 && n <= len(p) {
		s.compose.feed(p[:n])
		s.lastInputWriteAt = time.Now()
	}
	if err != nil {
		return n, fmt.Errorf("ptyhost: write input: %w", err)
	}
	return n, nil
}

// TryWriteNotice delivers a runner-authored notice as ONE atomic PTY write,
// or refuses it — the agent.InteractiveNotifier half of the input-author
// arbitration described on writeMu.
//
// Refusal (false, nil) is the normal, expected outcome whenever the human has
// unsubmitted bytes in the line editor: appending a notice there would splice
// runner text into whatever they are typing. The caller holds the notice and
// retries after the human submits or discards the line.
//
// The single ptmx.Write is what makes the accepted case safe: os.File's
// internal write lock makes one Write call uninterruptible with respect to a
// concurrent keystroke write, so the notice can never be interleaved
// byte-wise. That guarantee is per-call ONLY, which is why a notice is never
// chunked — a short write is reported as an error rather than resumed.
//
// # What the host CAN and CANNOT know about "is this a safe moment"
//
// Two refusal conditions are host-observable and are enforced here:
//
//  1. An outstanding COMPOSITION (compose.go). Appending to a half-typed line
//     would splice runner text into the human's input.
//  2. The ALTERNATE SCREEN. A child on the alt screen is running a full-screen
//     UI — a pager, an editor, a full-screen dialog — where every byte of a
//     notice is a command keystroke and the submit key is destructive. The
//     terminal genuinely sees this transition (DECSET ?1049/?1047/?47), so it
//     is refused.
//
// What the host CANNOT see is an INLINE modal: an application-level prompt
// ("1. Yes  2. No", Enter selects the highlighted option) rendered as ordinary
// text on the primary screen. Nothing at the terminal layer changes when an
// application starts interpreting keys as menu choices instead of as text —
// modes, screen buffer, cursor and line discipline are all identical to an
// idle prompt. So the host cannot distinguish "Enter submits my line" from
// "Enter picks the default", and equally cannot distinguish a printable byte
// that types a character from one that selects option 2. Screen-scraping the
// VT for known prompt shapes would make a generic host application-specific
// and would still miss every prompt it had not been taught.
//
// Fallback, stated plainly: a notice delivered during an inline modal CAN
// select that modal's default. The residual risk is bounded, not eliminated —
// the notice is a single, whole, logged write, never a fragment, and the two
// refusal conditions above remove the cases the terminal can actually see.
// Removing the rest needs an application-side inject API (the harness's own
// message-injection capability), not a smarter terminal.
//
// # Which is why the permission is DECLARED, not inferred
//
// Because that residual risk cannot be observed from here, it is not managed
// here: this method refuses outright unless the harness whose child owns this
// PTY declared agent.NoticeDeliveryPTYNotice (Spec.NoticeDelivery). That
// declaration is true for exactly one harness — `shell` — because it is the
// only one with no agent behind the terminal, so an inline modal cannot exist
// to be selected. Every harness that runs its own UI declares its own
// application-level channel instead, and gets ErrNoticeUnsupported here.
//
// The refusal is a structural error, not the (false, nil) "try again later":
// nothing about it changes for the life of the session, so a caller that
// retries it is spinning, and a caller that treats it as delivered is lying.
//
// # "Try" bounds the OUTCOME, not always the LATENCY
//
// This call is not lock-free: it shares writeMu with every other PTY-master
// author, including WriteAttributedInput's SYSTEM-attributed last-hop pacing
// (systeminput.go), which can hold that mutex asleep for up to
// systemInputPacingGap (~120ms in production) mid-call. A notice racing that
// window blocks for the remainder of the sleep before it can even evaluate
// compose/alt-screen and decide refuse-or-accept — bounded (the sleep itself
// is bounded and rare: only a bare CR/LF attributed to the shared SYSTEM
// sentinel triggers it), but real, and worth knowing before assuming this
// call is always cheap.
func (s *Session) TryWriteNotice(p []byte) (bool, error) {
	if len(p) == 0 {
		return false, nil
	}
	if s.notice != agent.NoticeDeliveryPTYNotice {
		return false, fmt.Errorf(
			"ptyhost: write notice: %w: this session's harness declares notice delivery %q, not %q — "+
				"a PTY write here is a keystroke into the child's own UI, not a message to the agent",
			agent.ErrUnsupported, s.declaredNotice(), agent.NoticeDeliveryPTYNotice,
		)
	}
	if s.closedFlag.Load() {
		return false, errExited
	}
	if s.altActive.Load() {
		return false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.inputFrozen.Load() {
		return false, ErrInputFrozen
	}
	if s.compose.pending() {
		return false, nil
	}
	n, err := s.ptmx.Write(p)
	if err != nil {
		return n > 0, fmt.Errorf("ptyhost: write notice: %w", err)
	}
	if n != len(p) {
		return true, fmt.Errorf("ptyhost: write notice: short write (%d of %d bytes)", n, len(p))
	}
	// A notice is self-submitting (the caller appends the submit byte), so
	// the line editor is left exactly as empty as it was found — the compose
	// model needs no update here.
	//
	// lastInputWriteAt DOES need updating: it is the timeline
	// WriteAttributedInput's last-hop pacing measures "the previous write"
	// against (systeminput.go), from every author, and a notice is as much a
	// PTY-master write as any of them. Omitting it would leave a hole in the
	// guarantee — a SYSTEM-attributed nudge CR landing right after a notice
	// would not see the notice as recent and would go unpaced against it.
	s.lastInputWriteAt = time.Now()
	return true, nil
}

// AlternateScreenActive reports whether the child is driving the alternate
// screen buffer (a full-screen UI where every byte is a command). It is the
// observable half of the modal input state: a push notice must refuse while
// it holds. Pull delivery never touches the terminal so it never consults
// this; an inline application-level modal is invisible here by construction.
func (s *Session) AlternateScreenActive() bool {
	if s == nil {
		return false
	}
	return s.altActive.Load()
}

// declaredNotice renders the session's declared mechanism for an error
// message, distinguishing "the manifest said none" from "the manifest said
// nothing" — an omission and a refusal are different defects to chase.
func (s *Session) declaredNotice() string {
	if s.notice == "" {
		return "<undeclared>"
	}
	return string(s.notice)
}

// Resize applies geometry verbatim to the PTY (TIOCSWINSZ, §8), resizes the VT,
// and emits the applied-Resize echo frame in the host sequence (§8). cols == 0
// || rows == 0 is a framing error.
func (s *Session) Resize(cols, rows, pxWidth, pxHeight uint32) error {
	payload, err := attachwire.ResizePayload{
		Cols:     uint64(cols),
		Rows:     uint64(rows),
		PxWidth:  uint64(pxWidth),
		PxHeight: uint64(pxHeight),
	}.Encode()
	if err != nil {
		return err // FramingError (§8: cols==0 || rows==0)
	}

	s.sequenceBarrier.RLock()
	defer s.sequenceBarrier.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited {
		return errExited
	}
	//nolint:gosec // G115: terminal geometry is small; the relay is the authoritative source (same trust boundary as attachclient/inbound.go's uint64->uint32 narrowing)
	if err := s.setWinsizeLocked(uint16(cols), uint16(rows), uint16(pxWidth), uint16(pxHeight)); err != nil {
		return err
	}
	s.vt.resize(int(cols), int(rows))

	f := s.allocFrameLocked(attachwire.TypeResize, payload)
	s.publishLocked(f)
	s.rec.resize(f.RelTime, uint64(cols), uint64(rows))
	return nil
}

// Snapshot serializes the current screen (§12.1) with the host output sequence
// it reflects (atSeq), emitting nothing. After Exit it keeps returning the final
// screen with atSeq == the Exit seq (§12.2).
func (s *Session) Snapshot() (attachwire.Screen, attachwire.HostSeq, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scr := s.buildScreenLocked()
	return scr, s.lastSeqLocked(), nil
}

func (s *Session) buildScreenLocked() attachwire.Screen {
	raw := s.vt.raw()
	return buildScreen(raw, s.epoch, s.echoMode(), s.logger)
}

// echoMode reads the PTY's termios ECHO flag (§10, §12.1) via SyscallConn so it
// is race-safe against the concurrent teardown Close and does not disturb the
// read loop's poller-managed reads (os.File.Fd would force blocking mode and
// race with Close). A closed or unreadable master reports EchoUnknown, which
// biases predictive echo to SUPPRESSED.
func (s *Session) echoMode() uint8 {
	if s.closedFlag.Load() {
		return attachwire.EchoUnknown
	}
	rc, err := s.ptmx.SyscallConn()
	if err != nil {
		return attachwire.EchoUnknown
	}
	echo := attachwire.EchoUnknown
	if cerr := rc.Control(func(fd uintptr) { echo = echoModeOfFd(fd) }); cerr != nil {
		return attachwire.EchoUnknown
	}
	return echo
}

// setWinsizeLocked applies the TIOCSWINSZ ioctl via SyscallConn so the fd access
// is race-safe against teardown Close (unlike pty.Setsize, which calls
// os.File.Fd).
func (s *Session) setWinsizeLocked(cols, rows, pxW, pxH uint16) error {
	rc, err := s.ptmx.SyscallConn()
	if err != nil {
		return fmt.Errorf("ptyhost: setsize conn: %w", err)
	}
	var ioErr error
	if cerr := rc.Control(func(fd uintptr) { ioErr = applyWinsize(fd, cols, rows, pxW, pxH) }); cerr != nil {
		return fmt.Errorf("ptyhost: setsize control: %w", cerr)
	}
	if ioErr != nil {
		return fmt.Errorf("ptyhost: setsize: %w", ioErr)
	}
	return nil
}

// EmitSnapshot produces a Snapshot frame in answer to a snapshot_request (§12).
// Before Exit it allocates the next host seq, rides the ring and every
// subscription (inStream == true). After Exit it returns a seq==0 frame with
// atSeq == the Exit seq and inStream == false (§12.2 out-of-namespace).
func (s *Session) EmitSnapshot() (attachwire.Frame, bool, error) {
	s.sequenceBarrier.RLock()
	defer s.sequenceBarrier.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitSnapshotLocked()
}

func (s *Session) emitSnapshotLocked() (attachwire.Frame, bool, error) {
	scr := s.buildScreenLocked()
	snapBytes, err := scr.Encode()
	if err != nil {
		return attachwire.Frame{}, false, fmt.Errorf("ptyhost: snapshot encode: %w", err)
	}

	if s.exited {
		env := attachwire.SnapshotEnvelope{
			AtSeq:      uint64(s.exitSeq),
			SnapFormat: attachwire.SnapFormatScreen,
			Snap:       snapBytes,
		}
		return attachwire.Frame{
			Type:    attachwire.TypeSnapshot,
			Seq:     attachwire.PostExitSnapshotSeq,
			RelTime: 0,
			Payload: env.Encode(),
		}, false, nil
	}

	seq := s.nextSeq
	s.nextSeq++
	env := attachwire.SnapshotEnvelope{
		AtSeq:      uint64(seq - 1), // the screen reflects every frame before this one
		SnapFormat: attachwire.SnapFormatScreen,
		Snap:       snapBytes,
	}
	f := attachwire.Frame{
		Type:    attachwire.TypeSnapshot,
		Seq:     uint64(seq),
		RelTime: s.relTimeLocked(),
		Payload: env.Encode(),
	}
	s.publishLocked(f)
	return f, true, nil
}

// EmitMarker appends a seq-bearing Marker frame (§3.1) to the stream and the
// recording. Returns an error after Exit (§12.2).
func (s *Session) EmitMarker(label string) error {
	s.sequenceBarrier.RLock()
	defer s.sequenceBarrier.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitMarkerLocked(label)
}

func (s *Session) emitMarkerLocked(label string) error {
	if s.exited {
		return fmt.Errorf("ptyhost: EmitMarker: %w", errExited)
	}
	f := s.allocFrameLocked(attachwire.TypeMarker, attachwire.MarkerPayload{Label: label}.Encode())
	s.publishLocked(f)
	s.rec.marker(f.RelTime, label)
	return nil
}

// OutputBarrier freezes positive host-sequence allocation at one exact live
// boundary. It is intentionally narrow: snapshots/reads/subscriptions remain
// available, while every sequence allocator blocks until Release or
// EmitSnapshot. The latter allocates the mandatory Snapshot atomically as the
// first successor before releasing queued PTY output.
type OutputBarrier struct {
	session *Session
	once    sync.Once
}

// BeginOutputBarrier freezes sequence allocation and returns the exact current
// LastSeq. Callers must eventually Release or EmitSnapshot.
func (s *Session) BeginOutputBarrier() (*OutputBarrier, attachwire.HostSeq) {
	s.sequenceBarrier.Lock()
	s.mu.Lock()
	s.barrierActive = true
	last := s.lastSeqLocked()
	s.mu.Unlock()
	return &OutputBarrier{session: s}, last
}

// Release ends the barrier without allocating a frame. It is idempotent.
func (b *OutputBarrier) Release() {
	if b == nil || b.session == nil {
		return
	}
	b.once.Do(b.release)
}

func (b *OutputBarrier) release() {
	s := b.session
	s.mu.Lock()
	done := s.afterRefusal
	s.barrierActive, s.afterRefusal = false, nil
	if done != nil && !s.closedFlag.Load() {
		_ = s.emitMarkerLocked(agent.MarkerMoveRefused)
	}
	s.mu.Unlock()
	s.sequenceBarrier.Unlock()
	if done != nil {
		done()
	}
}

// EmitSnapshot allocates the mandatory recovery Snapshot as the exact first
// successor to the frozen boundary, then releases queued output. Calling it
// after the barrier was already released is a typed error.
func (b *OutputBarrier) EmitSnapshot() (attachwire.Frame, bool, error) {
	if b == nil || b.session == nil {
		return attachwire.Frame{}, false, errors.New("ptyhost: output barrier is unavailable")
	}
	var (
		frame    attachwire.Frame
		inStream bool
		err      error
		emitted  bool
	)
	b.once.Do(func() {
		emitted = true
		b.session.mu.Lock()
		frame, inStream, err = b.session.emitSnapshotLocked()
		b.session.mu.Unlock()
		b.release()
	})
	if !emitted {
		return attachwire.Frame{}, false, errors.New("ptyhost: output barrier is already released")
	}
	return frame, inStream, err
}

// Subscribe returns a live feed of host-produced seq-bearing frames starting at
// fromSeq+1 (§13). A ring hit replays buffered frames then continues live; an
// evicted fromSeq returns agent.ErrRingMiss; fromSeq 0 is served from the oldest
// buffered frame.
func (s *Session) Subscribe(fromSeq attachwire.HostSeq) (agent.InteractiveSubscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	replay, hit := s.ring.replayFrom(fromSeq)
	if !hit {
		return nil, agent.ErrRingMiss
	}
	sub := newSubscription(s, replay, s.flow)
	if s.exited {
		sub.finish() // no live frames will follow; close after the replay drains
	} else {
		s.subs[sub] = struct{}{}
	}
	return sub, nil
}

func (s *Session) removeSub(sub *subscription) {
	s.mu.Lock()
	delete(s.subs, sub)
	s.mu.Unlock()
}

// PID reports the harness child's process id, or 0 before the child exists.
//
// The host is otherwise deliberately transport-free and does not surface process
// details, but a PID paired with the OS-reported start time is the only way an
// out-of-process owner can later PROVE the process group it reaped was the one
// it started — and proving that, rather than assuming it, is what separates a
// terminal observation from a guess (ADR-2026-08-17 §D2/§D10). It is read-only:
// nothing here lets a caller signal the child, which remains Stop's job.
func (s *Session) PID() int {
	if s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// FirstBufferedSeq is the oldest host sequence still replayable from the ring,
// or 0 when nothing is buffered.
//
// It is the lower bound of the replay window, and an out-of-process owner needs
// it to answer "can I still serve this resume position?" BEFORE promising
// contiguous replay — which is what lets a gap be declared honestly instead of
// discovered halfway through (§D5).
func (s *Session) FirstBufferedSeq() attachwire.HostSeq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ring.firstSeq()
}

// OutputFlowState reports the session's PTY-read back-pressure state. It is the
// zero value when Spec.OutputFlowControl was not configured.
//
// It exists so an out-of-process owner can publish "this session is degraded
// because nothing is draining it" as a FACT rather than inferring it from a
// silence that looks identical to an idle terminal.
func (s *Session) OutputFlowState() OutputFlowState { return s.flow.state() }

// Done is closed after the child has exited AND the master has been drained to
// EOF with every pending Output emitted (§12.2).
func (s *Session) Done() <-chan struct{} { return s.done }

// Exit reports the terminal Exit payload. ok is false until Done is closed.
func (s *Session) Exit() (attachwire.ExitPayload, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitPayload, s.exited
}

// ---- helpers ---------------------------------------------------------------

// exitPayloadFrom maps a cmd.Wait error to the §12.2 Exit payload: normal exit
// carries the code; signal death carries the signal name and exitCode = 128 +
// signum.
func exitPayloadFrom(err error) attachwire.ExitPayload {
	if err == nil {
		return attachwire.NewNormalExit(0)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				sig := ws.Signal()
				return attachwire.NewSignalExit(signalName(sig), int(sig))
			}
			// cmd.Wait() only returns once the child has terminated, so a
			// non-signaled WaitStatus here is always Exited(): ExitStatus()
			// is therefore in [0,255], never the -1 "didn't exit" sentinel.
			return attachwire.NewNormalExit(uint64(ws.ExitStatus())) //nolint:gosec // G115: guaranteed Exited() per cmd.Wait() contract, so ExitStatus() is in [0,255]
		}
		// This package is unix-only (see the `unix` build-tagged files
		// alongside this one); ee.Sys() is always a syscall.WaitStatus on
		// unix, so this branch is unreachable in any supported build.
		return attachwire.NewNormalExit(uint64(ee.ExitCode())) //nolint:gosec // G115: unreachable on the unix-only build (ee.Sys() is always syscall.WaitStatus above)
	}
	return attachwire.NewNormalExit(1)
}

func termEnv(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") {
			return kv[len("TERM="):]
		}
	}
	return "xterm-256color"
}
