package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// ─── deterministic retry clock ─────────────────────────────────────────────

// noticeRetryClock is a fake interviewClock for the interactive notice-retry
// timer. It is BOTH the clock and the timer (the supervisor arms exactly one),
// and it publishes every Reset on a channel so a test can wait for "the loop
// attempted delivery and re-armed" instead of sleeping.
type noticeRetryClock struct {
	mu     sync.Mutex
	ch     chan time.Time
	resets chan time.Duration
	armed  bool
}

func newNoticeRetryClock() *noticeRetryClock {
	return &noticeRetryClock{
		ch:     make(chan time.Time, 1),
		resets: make(chan time.Duration, 32),
	}
}

func (c *noticeRetryClock) NewTimer(time.Duration) interviewTimer { return c }

func (c *noticeRetryClock) Chan() <-chan time.Time { return c.ch }

func (c *noticeRetryClock) Reset(d time.Duration) {
	c.mu.Lock()
	c.armed = d > 0
	c.mu.Unlock()
	select {
	case c.resets <- d:
	default:
	}
}

func (c *noticeRetryClock) Stop() {
	c.mu.Lock()
	c.armed = false
	c.mu.Unlock()
}

// waitArmed blocks until the supervisor re-arms the retry timer — i.e. it
// attempted a delivery and the notice is still held.
func (c *noticeRetryClock) waitArmed(t *testing.T) {
	t.Helper()
	select {
	case <-c.resets:
	case <-time.After(testlimit.Hang):
		t.Fatal("retry timer was never re-armed — the supervisor did not hold the notice")
	}
}

// fire trips the retry tick.
func (c *noticeRetryClock) fire(t *testing.T) {
	t.Helper()
	select {
	case c.ch <- time.Now():
	case <-time.After(testlimit.Hang):
		t.Fatal("supervisor never consumed the retry tick")
	}
}

// ─── supervisor harness ────────────────────────────────────────────────────

// fakeInteractivePulser is an interactivePulser double that records every
// delivery acknowledgement the supervisor issues, so a test can assert WHEN
// an ack happens rather than merely that one eventually did.
type deadLetterRecord struct {
	deliveryID string
	reason     string
}

type fakeInteractivePulser struct {
	mu   sync.Mutex
	acks []string
	dead []deadLetterRecord
	lost chan struct{}
	// lastStatus is what LastFailureStatus reports: the HTTP status of
	// the failed lock-refresh tick that tripped lost-ownership, or 0
	// when the trip carried no HTTP response.
	lastStatus int
}

func newFakeInteractivePulser() *fakeInteractivePulser {
	return &fakeInteractivePulser{lost: make(chan struct{})}
}

func (p *fakeInteractivePulser) AckInject(deliveryID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.acks = append(p.acks, deliveryID)
}

// DeadLetterInject records a delivery the supervisor gave up on. Recording it
// separately from acks is the point: "delivered" and "will never be delivered"
// are different facts and a test must be able to tell them apart — conflating
// them is how nine messages were reported delivered and destroyed.
func (p *fakeInteractivePulser) DeadLetterInject(deliveryID, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dead = append(p.dead, deadLetterRecord{deliveryID: deliveryID, reason: reason})
}

func (p *fakeInteractivePulser) LostOwnership() <-chan struct{} { return p.lost }
func (p *fakeInteractivePulser) StopRequested() bool            { return false }
func (p *fakeInteractivePulser) LastFailureStatus() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastStatus
}

func (p *fakeInteractivePulser) deadLettered() []deadLetterRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]deadLetterRecord(nil), p.dead...)
}

// waitDeadLettered blocks until deliveryID has been dead-lettered and returns
// the reason, or fails.
func (p *fakeInteractivePulser) waitDeadLettered(t *testing.T, deliveryID string) string {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for {
		for _, got := range p.deadLettered() {
			if got.deliveryID == deliveryID {
				return got.reason
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivery %q was never dead-lettered; a payload this session cannot place must be "+
				"reported, not silently held forever. got %v", deliveryID, p.deadLettered())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (p *fakeInteractivePulser) acked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.acks...)
}

// waitAcked polls until deliveryID has been acked, or fails.
func (p *fakeInteractivePulser) waitAcked(t *testing.T, deliveryID string) {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for {
		for _, got := range p.acked() {
			if got == deliveryID {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivery %q was written to the PTY but never acked; got %v", deliveryID, p.acked())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type interactiveDispatch struct {
	session  *recordingInteractiveSession
	injectCh chan heartbeat.InjectPayload
	clock    *noticeRetryClock
	pulser   *fakeInteractivePulser
	res      *Result
	done     chan error
	stop     sync.Once
	// events is the handle's live event channel: sending on it models
	// harness activity (a turn ending, transcript tail events) reaching
	// the supervisor, which resets the pull channel's idle clock.
	events chan agent.Event
}

// startInteractiveDispatch runs dispatchInteractive against a live recording
// PTY surface that DECLARES pty-notice — the one harness shape where writing a
// notice into the terminal is the correct primitive. The caller ends the
// session with finish().
func startInteractiveDispatch(t *testing.T, sessionID string) *interactiveDispatch {
	t.Helper()
	return startInteractiveDispatchOn(t, sessionID, agent.NoticeDeliveryPTYNotice)
}

// startInteractiveDispatchOn is the same harness with the declared
// notice-delivery channel under the test's control, so the refusal path can be
// driven as directly as the delivery path.
func startInteractiveDispatchOn(t *testing.T, sessionID string, channel agent.NoticeDelivery) *interactiveDispatch {
	t.Helper()
	return startInteractiveDispatchWith(t, sessionID, channel, nil)
}

// startInteractiveDispatchWith adds a PULL channel to the harness. Passing nil
// models a session whose harness declares a pull mechanism but which exposed no
// channel — the fallback case, not an impossible one.
func startInteractiveDispatchWith(
	t *testing.T, sessionID string, channel agent.NoticeDelivery, nch agent.NoticeChannel,
) *interactiveDispatch {
	t.Helper()
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	d := &interactiveDispatch{
		session:  liveRecordingInteractiveSession(),
		injectCh: make(chan heartbeat.InjectPayload, 8),
		clock:    newNoticeRetryClock(),
		pulser:   newFakeInteractivePulser(),
		res:      &Result{SessionID: sessionID},
		done:     make(chan error, 1),
		events:   make(chan agent.Event),
	}
	r := minimalRunner(t)
	r.interactiveNoticeClock = d.clock

	var handle agent.InteractiveCapable = &testInteractiveHandle{
		Handle:  &fakeHandle{events: d.events},
		session: d.session,
	}
	if nch != nil {
		handle = &testNoticeChannelHandle{InteractiveCapable: handle, channel: nch}
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		SessionID: sessionID,
		Mode:      interactiveRunMode,
	}}
	go func() {
		_, err := r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, d.res, &recordingSink{}, d.pulser, d.injectCh, channel,
		)
		d.done <- err
	}()
	t.Cleanup(func() { d.finish(t) })
	return d
}

// startInteractiveDispatchWithBounds is startInteractiveDispatchWith with an
// explicit idle/claim bound: negative disables that bound (the operator opt-out
// that leaves the offer in place). It drives the same production supervisor
// (dispatchInteractive); only the Runner's resolved bounds differ.
func startInteractiveDispatchWithBounds(
	t *testing.T, sessionID string, channel agent.NoticeDelivery, nch agent.NoticeChannel,
	idlePolls, claimPolls int,
) *interactiveDispatch {
	t.Helper()
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	d := &interactiveDispatch{
		session:  liveRecordingInteractiveSession(),
		injectCh: make(chan heartbeat.InjectPayload, 8),
		clock:    newNoticeRetryClock(),
		pulser:   newFakeInteractivePulser(),
		res:      &Result{SessionID: sessionID},
		done:     make(chan error, 1),
		events:   make(chan agent.Event),
	}
	r := minimalRunner(t)
	r.interactiveNoticeClock = d.clock
	r.interactiveNoticeIdlePolls = idlePolls
	r.interactiveNoticeClaimGracePolls = claimPolls

	var handle agent.InteractiveCapable = &testInteractiveHandle{
		Handle:  &fakeHandle{events: d.events},
		session: d.session,
	}
	if nch != nil {
		handle = &testNoticeChannelHandle{InteractiveCapable: handle, channel: nch}
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		SessionID: sessionID,
		Mode:      interactiveRunMode,
	}}
	go func() {
		_, err := r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, d.res, &recordingSink{}, d.pulser, d.injectCh, channel,
		)
		d.done <- err
	}()
	t.Cleanup(func() { d.finish(t) })
	return d
}

// finish ends the PTY session and waits for the supervisor to return.
// Idempotent: tests that assert on the terminal Result call it explicitly and
// the cleanup hook calls it again.
func (d *interactiveDispatch) finish(t *testing.T) {
	t.Helper()
	d.stop.Do(func() {
		close(d.session.done)
		select {
		case <-d.done:
		case <-time.After(testlimit.Hang):
			t.Error("dispatchInteractive did not return after the session ended")
		}
	})
}

// waitWrites blocks until the PTY has recorded exactly n writes (failing on a
// timeout, or immediately if it overshoots) and returns them.
func (d *interactiveDispatch) waitWrites(t *testing.T, n int) [][]byte {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for {
		writes := d.session.recordedWrites()
		switch {
		case len(writes) == n:
			return writes
		case len(writes) > n:
			t.Fatalf("expected %d PTY write(s), got %d: %q", n, len(writes), writes)
		case time.Now().After(deadline):
			t.Fatalf("timed out waiting for %d PTY write(s); got %d: %q", n, len(writes), writes)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ─── formatInteractiveNotice ───────────────────────────────────────────────

func TestFormatInteractiveNotice(t *testing.T) {
	longLine := strings.Repeat("x", 4000)
	multibyte := strings.Repeat("あ", 1000) // 3 bytes per rune

	tests := []struct {
		name    string
		text    string
		wantNil bool
		want    string // exact expected notice (when short enough to state)
	}{
		{name: "empty", text: "", wantNil: true},
		{name: "whitespace only", text: "   \n\t ", wantNil: true},
		{name: "simple line gains one submit byte", text: "hello there", want: "hello there\r"},
		{name: "surrounding whitespace trimmed", text: "  hello  ", want: "hello\r"},
		{name: "newlines flattened to spaces", text: "line one\nline two\r\nline three", want: "line one line two  line three\r"},
		{name: "vertical whitespace flattened", text: "a\vb\fc", want: "a b c\r"},
		{name: "oversize line truncated", text: longLine},
		{name: "oversize multibyte truncated on a rune boundary", text: multibyte},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatInteractiveNotice(tc.text)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("formatInteractiveNotice = %q; want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("formatInteractiveNotice returned nil for non-empty text")
			}
			if tc.want != "" && string(got) != tc.want {
				t.Fatalf("formatInteractiveNotice = %q; want %q", got, tc.want)
			}

			// Invariants that hold for EVERY non-nil notice.
			if n := bytes.Count(got, []byte{interactiveNoticeSubmit}); n != 1 {
				t.Fatalf("notice carries %d submit bytes; want exactly 1 (self-submitting, one turn)", n)
			}
			if n := bytes.Count(got, []byte("\n")); n != 0 {
				t.Fatalf("notice carries %d LF bytes; a raw-mode TUI reads LF as a key that is NOT Return", n)
			}
			if got[len(got)-1] != interactiveNoticeSubmit {
				t.Fatalf("notice must end with the submit byte; got %q", got)
			}
			if len(got) > maxInitialPromptBytes+1 {
				t.Fatalf("notice is %d bytes; the canonical-mode bound is %d", len(got), maxInitialPromptBytes+1)
			}
			if !utf8.Valid(got) {
				t.Fatalf("notice is not valid UTF-8 (a rune was split): %q", got)
			}
			if len(tc.text) > maxInitialPromptBytes && !bytes.Contains(got, []byte(interactiveNoticeTruncated)) {
				t.Fatalf("an oversize notice must be marked truncated; got %q", got)
			}
		})
	}
}

// ─── the submit byte, against a raw-mode reader ────────────────────────────

// spawnRawKeys re-execs this test binary as the raw-mode key reader (see
// main_test.go) under a real PTY and returns it with a subscription
// positioned after the readiness marker.
func spawnRawKeys(t *testing.T) (*ptyhost.Session, agent.InteractiveSubscription) {
	t.Helper()
	sess, err := ptyhost.Spawn(ptyhost.Spec{
		Command: []string{os.Args[0]},
		Env:     []string{testRoleEnv + "=rawkeys"},
		// The fixture stands in for the shell shape — the one harness whose
		// declaration permits a PTY notice at all.
		NoticeDelivery: agent.NoticeDeliveryPTYNotice,
	})
	if err != nil {
		t.Fatalf("ptyhost.Spawn(raw key reader): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		_ = sess.Stop(ctx)
	})
	sub, err := sess.Subscribe(0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	if !waitForTerminalOutput(sub, rawKeysReady, testlimit.Hang) {
		t.Fatal("the raw-mode key reader never signalled readiness")
	}
	return sess, sub
}

// TestInteractiveNotice_SubmitByteDistinguishesReturnFromCtrlJ closes the gap
// the reviewers named: every other harness in this suite is an environment
// where LF works trivially (a cooked-mode `read` loop, or `stty raw -echo;
// exec cat`, which echoes and interprets nothing), so none of them can tell
// "the bytes reached the PTY" from "the message arrived as a TURN".
//
// This one drives a raw-mode reader that treats CR and LF as DIFFERENT KEYS —
// which is what a raw-mode TUI's keypress parser does — and asserts that the
// notice the runner actually builds commits a line there, while the previously
// shipped LF-terminated form does not.
//
// STILL UNVERIFIED, stated plainly: this proves the byte we send is the byte
// the application receives and that the two are separable. It does not, and
// in this environment cannot, prove any specific third-party REPL's key
// bindings. The argument for CR is that a terminal emulator emits CR for the
// Return key (LF is Ctrl-J), so CR is what a Return-bound app is waiting for,
// and ICRNL makes CR work for cooked-mode children too — which the sibling
// runLoop test exercises end to end.
func TestInteractiveNotice_SubmitByteDistinguishesReturnFromCtrlJ(t *testing.T) {
	const text = "PING-4c1e from chief-of-staff"

	tests := []struct {
		name       string
		notice     []byte
		wantMarker string
		wantSubmit bool
	}{
		{
			name:       "the notice the runner builds submits a turn",
			notice:     formatInteractiveNotice(text),
			wantMarker: rawKeysSubmit + text,
			wantSubmit: true,
		},
		{
			name:       "an LF-terminated notice is a different key and never submits",
			notice:     append([]byte(text), '\n'),
			wantMarker: rawKeysNotSubmit + "0x0a",
			wantSubmit: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess, sub := spawnRawKeys(t)

			written, err := sess.TryWriteNotice(tc.notice)
			if err != nil {
				t.Fatalf("TryWriteNotice: %v", err)
			}
			if !written {
				t.Fatal("the raw-mode reader refused the notice at an idle prompt")
			}
			if !waitForTerminalOutput(sub, tc.wantMarker, testlimit.Hang) {
				t.Fatalf("the raw-mode reader never reported %q", tc.wantMarker)
			}
			if tc.wantSubmit {
				return
			}
			// The non-submit marker is emitted only AFTER every text byte has
			// been consumed, so its arrival proves no turn was committed.
			if waitForTerminalOutput(sub, rawKeysSubmit, 500*time.Millisecond) {
				t.Fatal("an LF-terminated notice committed a turn; the fixture cannot tell CR from LF")
			}
		})
	}
}

// ─── the drain itself ──────────────────────────────────────────────────────

// TestInteractive_InjectDeliveredAsSingleWrite is the core regression for the
// production defect: an interactive session buffered injects on injectCh and
// NOBODY read them, so the first 8 messages were accepted, acked, and lost.
// It must arrive, and it must arrive as exactly ONE PTY write.
func TestInteractive_InjectDeliveredAsSingleWrite(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-notice-single")

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-1", Text: "PING-9f2a from chief-of-staff"}

	writes := d.waitWrites(t, 1)
	got := string(writes[0])
	if !strings.Contains(got, "PING-9f2a from chief-of-staff") {
		t.Fatalf("PTY write %q does not carry the inject text", got)
	}
	if !strings.HasSuffix(got, string(interactiveNoticeSubmit)) {
		t.Fatalf("PTY write %q must end with the submit byte", got)
	}
	if len(writes[0]) > maxInitialPromptBytes+1 {
		t.Fatalf("PTY write is %d bytes; bound is %d", len(writes[0]), maxInitialPromptBytes+1)
	}
}

// TestInteractive_InjectSkipsEmptyPayload keeps an empty/whitespace inject off
// the PTY entirely — it would submit a bare newline as a turn.
func TestInteractive_InjectSkipsEmptyPayload(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-notice-empty")

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-empty", Text: "  \n\t "}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-real", Text: "real message"}

	writes := d.waitWrites(t, 1)
	if !strings.Contains(string(writes[0]), "real message") {
		t.Fatalf("expected only the real message on the PTY; got %q", writes[0])
	}
}

// TestInteractive_InjectRefusedWhileHumanComposing is the typing-safety
// contract: while the human has unsubmitted bytes in the line editor the
// notice is NOT written, is NOT dropped, and lands on a later retry once the
// line has been submitted.
func TestInteractive_InjectRefusedWhileHumanComposing(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-notice-composing")
	d.session.setRefuseNotice(true)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-hold", Text: "message during typing"}

	// The supervisor attempted delivery, was refused, and re-armed the retry.
	d.clock.waitArmed(t)
	if got := d.session.recordedWrites(); len(got) != 0 {
		t.Fatalf("notice was written while the human was composing: %q", got)
	}

	// A retry while STILL composing must not write either.
	d.clock.fire(t)
	d.clock.waitArmed(t)
	if got := d.session.recordedWrites(); len(got) != 0 {
		t.Fatalf("notice was written on retry while still composing: %q", got)
	}

	// Human submits: the very next retry delivers the held notice.
	d.session.setRefuseNotice(false)
	d.clock.fire(t)
	writes := d.waitWrites(t, 1)
	if !strings.Contains(string(writes[0]), "message during typing") {
		t.Fatalf("held notice did not land after the human submitted: %q", writes[0])
	}
}

// TestInteractive_AckHappensOnDeliveryNotOnBuffer is the ack-or-requeue
// contract, at the only instant that can honour it.
//
// The regression: the payload was acked the moment it landed on the inject
// channel. A notice held for a composing human is not delivered, so acking
// there told the producer "delivered" about bytes that had not left the
// process — and once the producer stamps it acked, it is never re-offered.
func TestInteractive_AckHappensOnDeliveryNotOnBuffer(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-ack-on-delivery")
	d.session.setRefuseNotice(true)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-ack", Text: "message during typing"}

	// Attempted, refused, held — and NOT acked.
	d.clock.waitArmed(t)
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("payload acked while it was only buffered/held: %v", got)
	}
	d.clock.fire(t)
	d.clock.waitArmed(t)
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("payload acked on a retry that still wrote nothing: %v", got)
	}

	// The human submits; the write lands; NOW it may be acked.
	d.session.setRefuseNotice(false)
	d.clock.fire(t)
	d.waitWrites(t, 1)
	d.pulser.waitAcked(t, "dlv-ack")
}

// TestInteractive_UndeliveredNoticeIsNeverAckedAtSessionEnd is the other half
// of the same contract: a notice the session never managed to write must stay
// unacked so the producer re-offers it somewhere else. Acking it here is
// exactly how nine messages were destroyed with a success reported to each
// sender.
func TestInteractive_UndeliveredNoticeIsNeverAckedAtSessionEnd(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-ack-session-end")
	d.session.setRefuseNotice(true)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-lost-1", Text: "never delivered"}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-lost-2", Text: "also never delivered"}
	d.clock.waitArmed(t)

	d.finish(t)

	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("undelivered notices were acked at session end: %v — the producer will never re-offer them", got)
	}
	if got := d.session.recordedWrites(); len(got) != 0 {
		t.Fatalf("expected no PTY writes at all; got %q", got)
	}
}

// TestInteractive_InjectHoldsOrderAcrossARefusal proves the single-slot
// discipline: while one notice is held the supervisor does not consume the
// next payload (so nothing can overtake it), and both are delivered in order
// once the PTY accepts writes again.
func TestInteractive_InjectHoldsOrderAcrossARefusal(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-notice-order")
	d.session.setRefuseNotice(true)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-1", Text: "A2A-SEQ-01"}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-2", Text: "A2A-SEQ-02"}

	d.clock.waitArmed(t)
	if got := len(d.injectCh); got != 1 {
		t.Fatalf("second payload was consumed while the first was held (buffered=%d, want 1)", got)
	}

	d.session.setRefuseNotice(false)
	d.clock.fire(t)

	writes := d.waitWrites(t, 2)
	if !strings.Contains(string(writes[0]), "A2A-SEQ-01") || !strings.Contains(string(writes[1]), "A2A-SEQ-02") {
		t.Fatalf("notices arrived out of order: %q then %q", writes[0], writes[1])
	}
}

// TestInteractive_InjectSurfacesAHardWriteError keeps a failed write visible:
// it is surfaced on the Result and the notice is held for retry rather than
// swallowed the way injectDirective swallows agent.ErrUnsupported.
func TestInteractive_InjectSurfacesAHardWriteError(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-notice-writeerr")
	d.session.mu.Lock()
	d.session.noticeErr = errors.New("pty master closed")
	d.session.mu.Unlock()

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-err", Text: "will not land"}
	d.clock.waitArmed(t)

	// Recover the surface; the held notice must still be delivered.
	d.session.mu.Lock()
	d.session.noticeErr = nil
	d.session.mu.Unlock()
	d.clock.fire(t)
	d.waitWrites(t, 1)

	d.finish(t)
	if len(d.res.PostSessionWarnings) == 0 {
		t.Fatal("a failed notice write must be surfaced on the Result")
	}
	if !strings.Contains(strings.Join(d.res.PostSessionWarnings, "|"), "pty master closed") {
		t.Fatalf("warning does not carry the write error: %v", d.res.PostSessionWarnings)
	}
}

// noNoticeSession is an agent.InteractiveSession that is deliberately NOT an
// agent.InteractiveNotifier — the shape of a PTY surface that predates the
// capability.
type noNoticeSession struct {
	agent.InteractiveSession
	mu     sync.Mutex
	writes int
	done   chan struct{}
}

func (s *noNoticeSession) WriteInput(p []byte) (int, error) {
	s.mu.Lock()
	s.writes++
	s.mu.Unlock()
	return len(p), nil
}
func (s *noNoticeSession) Done() <-chan struct{} { return s.done }
func (s *noNoticeSession) Exit() (attachwire.ExitPayload, bool) {
	return attachwire.NewNormalExit(0), true
}

func (s *noNoticeSession) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

// TestInteractive_SurfaceThatCannotNotifyIsDeadLetteredNotHeld covers the
// surface half of the capability gate.
//
// Two properties, and the second is the one that changed. A surface without
// TryWriteNotice must NOT be written to through WriteInput — that would splice
// runner text into a live line. And the payload must be DEAD-LETTERED rather
// than held forever: "this surface cannot take notices" does not become true
// later, so retrying it is theatre, and holding it occupies the single in-flight
// slot for the life of the session, starving every payload behind it. Neither
// path may ack.
func TestInteractive_SurfaceThatCannotNotifyIsDeadLetteredNotHeld(t *testing.T) {
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	sess := &noNoticeSession{done: make(chan struct{})}
	clock := newNoticeRetryClock()
	pulser := newFakeInteractivePulser()
	r := minimalRunner(t)
	r.interactiveNoticeClock = clock

	injectCh := make(chan heartbeat.InjectPayload, 8)
	handle := &testInteractiveHandle{
		Handle:  &fakeHandle{events: make(chan agent.Event)},
		session: sess,
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "sess-no-notifier", Mode: interactiveRunMode}}
	res := &Result{SessionID: qw.SessionID}
	done := make(chan error, 1)
	go func() {
		_, err := r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, res, &recordingSink{}, pulser, injectCh,
			agent.NoticeDeliveryPTYNotice,
		)
		done <- err
	}()

	injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-1", Text: "first"}
	injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-2", Text: "second"}

	if reason := pulser.waitDeadLettered(t, "dlv-1"); reason != noticeDeadSurfaceNotNotifier {
		t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadSurfaceNotNotifier)
	}
	// The slot freed, so the SECOND payload was consumed and settled too — the
	// head-of-line block is gone.
	pulser.waitDeadLettered(t, "dlv-2")
	if got := sess.writeCount(); got != 0 {
		t.Fatalf("a non-notifier surface received %d raw WriteInput call(s)", got)
	}
	if got := pulser.acked(); len(got) != 0 {
		t.Fatalf("an undeliverable payload was acked: %v", got)
	}

	close(sess.done)
	select {
	case <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("dispatchInteractive did not return")
	}
}

// TestInteractive_UndrivenChannelRefusesWithoutWritingOrAcking is the ruling in
// one test: PTY writes are reserved for harnesses with no agent behind them.
//
// A claude or codex interactive session declares its own application-level
// channel (hook / mcp-rpc). This runner does not drive either, and a PTY write
// there is a keystroke into a live agent UI where the submit byte selects
// whatever option is drawn. So the supervisor must write NOTHING, ack NOTHING,
// and say why — the message stays with its producer, which is the only place it
// is durable.
func TestInteractive_UndrivenChannelRefusesWithoutWritingOrAcking(t *testing.T) {
	channels := []agent.NoticeDelivery{
		agent.NoticeDeliveryMCPRPC,      // codex
		agent.NoticeDeliveryHTTPSession, // opencode
		agent.NoticeDeliveryRPCSteer,    // pi
		agent.NoticeDeliveryNone,        // ollama (no delivery channel)
		"",                              // a manifest that never answered
	}
	for _, channel := range channels {
		t.Run(declaredOrUndeclared(channel), func(t *testing.T) {
			d := startInteractiveDispatchOn(t, "sess-undriven", channel)

			d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-undriven", Text: "hello peer"}

			if reason := d.pulser.waitDeadLettered(t, "dlv-undriven"); reason != noticeDeadChannelNotDriven {
				t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadChannelNotDriven)
			}
			if got := d.session.recordedWrites(); len(got) != 0 {
				t.Fatalf("bytes were written into a session whose harness declares %q: %q", channel, got)
			}
			if got := d.pulser.acked(); len(got) != 0 {
				t.Fatalf("a refused delivery was acked: %v — the producer will never re-offer it", got)
			}
		})
	}
}

// TestInteractive_AttemptCapDeadLettersAndUnblocksTheQueue is the head-of-line
// regression.
//
// The rail allows ONE notice in flight per session. With no attempt cap and no
// exit other than success, a single payload the session can never place — the
// human walked away mid-line, the child is parked in a pager — holds that slot
// for the life of the session and starves everything behind it, including
// agent-memory injects that have nothing to do with the stuck message. Nobody
// upstream can see it happen.
//
// The cap gives the slot an exit that is not delivery, and the dead letter makes
// it visible.
func TestInteractive_AttemptCapDeadLettersAndUnblocksTheQueue(t *testing.T) {
	d := startInteractiveDispatch(t, "sess-attempt-cap")
	d.session.setRefuseNotice(true)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-stuck", Text: "never placeable"}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-behind", Text: "starved behind it"}

	// Burn the cap. The first attempt happens on receipt, so the remaining
	// attempts ride the retry timer.
	d.clock.waitArmed(t)
	for i := 1; i < interactiveNoticeMaxAttempts; i++ {
		d.clock.fire(t)
		if i < interactiveNoticeMaxAttempts-1 {
			d.clock.waitArmed(t)
		}
	}

	if reason := d.pulser.waitDeadLettered(t, "dlv-stuck"); reason != noticeDeadAttemptCap {
		t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadAttemptCap)
	}
	// The queue moved on: the payload behind it got its own turn instead of
	// waiting on a slot that would never free. It is attempted (and refused,
	// the surface is still shut) the moment the slot frees, so wait for that
	// attempt before letting the surface accept and firing its retry.
	d.clock.waitArmed(t)
	d.session.setRefuseNotice(false)
	d.clock.fire(t)
	writes := d.waitWrites(t, 1)
	if !strings.Contains(string(writes[0]), "starved behind it") {
		t.Fatalf("the payload behind the stuck one never got a turn; wrote %q", writes[0])
	}
	d.pulser.waitAcked(t, "dlv-behind")
	if got := d.pulser.acked(); len(got) != 1 || got[0] != "dlv-behind" {
		t.Fatalf("acks = %v; want exactly the delivered payload", got)
	}
}

// ─── the runLoop seam ──────────────────────────────────────────────────────

// TestInteractive_RunLoopHandsInjectChToDispatch drives the FULL runner:
// runLoop spawns a real PTY child, the heartbeat piggybacks an inject on a
// lock-refresh response, and the child must read the text as a submitted line.
//
// This is the seam the production defect lived on — runLoop returned via
// dispatchInteractive without passing injectCh — so it fails outright if the
// channel is not handed over, no matter how correct the drain itself is.
//
// It runs over BOTH provider injection capabilities. An interactive session
// never calls Handle.Inject; it writes into its PTY, and every interactive
// session has one. Gating the rail on the provider capability silently
// disabled it for the harnesses that declare SupportsMessageInjection=false
// (codex, shell, ollama) while the platform still reported the
// message delivered — so the capability=false row is the regression.
func TestInteractive_RunLoopHandsInjectChToDispatch(t *testing.T) {
	tests := []struct {
		name          string
		supportsInjec bool
	}{
		{name: "provider supports message injection", supportsInjec: true},
		{name: "provider does NOT support message injection", supportsInjec: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runInteractiveInjectViaRunLoop(t, tc.supportsInjec, agent.NoticeDeliveryPTYNotice, "")
		})
	}
}

func runInteractiveInjectViaRunLoop(t *testing.T, supportsInjection bool, channel agent.NoticeDelivery, wantReason string) {
	t.Helper()
	requireSh(t)

	const (
		sessionID = "sess-runloop-inject"
		ping      = "PING-runloop-4c1e"
	)

	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")
	t.Setenv(envAttachTokenFile, "")

	platform := newRecordingPlatformServer(t)
	platform.queueInject(heartbeat.InjectPayload{DeliveryID: "dlv-runloop-1", Text: ping})

	bareRepo := makeBareRepo(t)
	wtm, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: platform.URL,
		WorkerID:    "w1",
		AuthToken:   "tok",
		HTTPClient:  platform.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}

	reg := NewRegistry()
	spawned := make(chan *ptyhost.Session, 1)
	prov := &interactivePTYProvider{
		command: []string{
			"/bin/sh", "-c",
			`while IFS= read -r line; do echo "got:$line"; [ "$line" = quit ] && break; done`,
		},
		// The PROVIDER capability answers "can Handle.Inject deliver a
		// message?", which an interactive session never asks: its delivery
		// surface is the PTY. Both values must therefore behave identically
		// here.
		caps: agent.Capabilities{SupportsMessageInjection: supportsInjection},
		// The harness's DECLARED channel. runLoop reads it off the manifest,
		// so a regression that stops plumbing the declaration fails here too.
		noticeDelivery: channel,
		spawned:        spawned,
	}
	if err := reg.Register(prov); err != nil {
		t.Fatalf("Register: %v", err)
	}

	r, err := New(Options{
		Registry:           reg,
		WorktreeManager:    wtm,
		Poster:             poster,
		HTTPClient:         platform.Client(),
		HeartbeatInterval:  50 * time.Millisecond,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxSessionDuration: -1,
		SkipBackstop:       true,
		SkipSteering:       true,
		SkipPostSession:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			SessionID:       sessionID,
			IssueID:         "issue-runloop-inject",
			IssueIdentifier: "INT-RUNLOOP",
			WorkType:        "development",
			Body:            "interactive session",
			Mode:            interactiveRunMode,
			InitialPrompt:   "seed",
			Repository:      bareRepo,
		},
		WorkerID:        "w1",
		AuthToken:       "tok",
		PlatformURL:     platform.URL,
		ResolvedProfile: ResolvedProfile{Provider: agent.ProviderShell},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	resCh := make(chan *Result, 1)
	go func() {
		res, _ := r.Run(ctx, qw)
		resCh <- res
	}()

	var sess *ptyhost.Session
	select {
	case sess = <-spawned:
	case <-time.After(60 * time.Second):
		t.Fatal("the interactive provider never spawned a PTY session")
	}
	sub, err := sess.Subscribe(0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	if channel == agent.NoticeDeliveryPTYNotice {
		// The child echoes "got:<line>" for every SUBMITTED line, so seeing it
		// proves the notice arrived as a turn, not merely as bytes on the master.
		if !waitForTerminalOutput(sub, "got:"+ping, 60*time.Second) {
			t.Fatal("the inject never reached the live PTY as a submitted line")
		}
	} else {
		// An undriven channel: the bytes must NOT appear, and the refusal must
		// ride the real wire as a dead letter rather than an ack.
		if waitForTerminalOutput(sub, "got:"+ping, 3*time.Second) {
			t.Fatalf("the inject was typed into a session whose harness declares %q", channel)
		}
		waitFor(t, testlimit.Hang, "the dead letter never reached the platform", func() bool {
			_, dead := platform.injectReports()
			return len(dead) > 0
		})
		acks, dead := platform.injectReports()
		if len(acks) != 0 {
			t.Fatalf("an undeliverable inject was acked to the platform: %v — it is now destroyed, "+
				"because acked_at is what stops it being re-offered", acks)
		}
		if dead[0] != "dlv-runloop-1:"+wantReason {
			t.Fatalf("dead letter = %q; want the delivery id and the %s reason", dead[0], wantReason)
		}
	}

	if _, err := sess.WriteInput([]byte("quit\n")); err != nil {
		t.Fatalf("WriteInput quit: %v", err)
	}
	select {
	case res := <-resCh:
		if res.Status != "completed" {
			t.Fatalf("Run status=%q error=%q; want completed", res.Status, res.Error)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not finish after the interactive child exited")
	}
}

// waitForTerminalOutput drains a live PTY subscription until want appears in
// the accumulated Output bytes.
func waitForTerminalOutput(sub agent.InteractiveSubscription, want string, d time.Duration) bool {
	var seen []byte
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-sub.Frames():
			if !ok {
				return false
			}
			if f.Type != attachwire.TypeOutput {
				continue
			}
			seen = append(seen, attachwire.DecodeOutput(f.Payload).Data...)
			if bytes.Contains(seen, []byte(want)) {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// waitFor polls cond until it holds, or fails with msg.
func waitFor(t *testing.T, d time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInteractive_RunLoopNeverAcksAnUndeliverableInject drives the FULL runner
// over the seam that decides WHERE the ack happens.
//
// The rail acked the instant a payload landed on the 8-slot channel. For an
// interactive session that is a lie by construction: the write waits on the
// terminal and may never happen at all. Here it can never happen — the harness
// declares a channel this build does not drive — so the platform must see a
// dead letter and NEVER an ackedInject echo.
//
// It is deliberately end-to-end over the real HTTP heartbeat: the wiring
// (runLoop choosing ack-on-delivery for interactive), the refusal (the consumer
// declining a channel it cannot drive) and the report (the dead letter on the
// wire) are three separate places a regression can hide, and only a test that
// crosses all three catches a change to any one of them.
func TestInteractive_RunLoopNeverAcksAnUndeliverableInject(t *testing.T) {
	runInteractiveInjectViaRunLoop(t, true, agent.NoticeDeliveryMCPRPC, noticeDeadChannelNotDriven)
}

func TestInteractive_RunLoopRPCSteerDeadLettersWithoutAck(t *testing.T) {
	runInteractiveInjectViaRunLoop(t, true, agent.NoticeDeliveryRPCSteer, noticeDeadChannelNotDriven)
}

// TestInteractive_RunLoopDeadLettersAChannelThisSessionLacks is the FALLBACK
// proof, end-to-end over the real heartbeat.
//
// A harness can declare a live-turn channel this build drives and still fail to
// establish one for a given session — the Stop-hook drop directory could not be
// created, or the session was spawned by a path that does not build one. That
// is a degraded session, not a broken one: the durable mailbox is the floor and
// the agent can still pull.
//
// What must NOT happen is the runner treating a declared mechanism as proof a
// channel exists. Here the harness declares `hook` and the spawned session
// exposes no agent.NoticeChannel, so the platform must see a dead letter naming
// exactly that, and never an ack — an acked message is a destroyed message,
// because acked_at is what stops it being re-offered to a session that can take
// it.
func TestInteractive_RunLoopDeadLettersAChannelThisSessionLacks(t *testing.T) {
	runInteractiveInjectViaRunLoop(t, true, agent.NoticeDeliveryHook, noticeDeadChannelAbsent)
}

// ─── pull channels (agent.NoticeChannel) ───────────────────────────────────

// testNoticeChannelHandle adds a pull channel to an interactive handle,
// mirroring what a harness like claude does at spawn.
type testNoticeChannelHandle struct {
	agent.InteractiveCapable
	channel agent.NoticeChannel
}

func (h *testNoticeChannelHandle) NoticeChannel() agent.NoticeChannel { return h.channel }

// fakeNoticeChannel is an agent.NoticeChannel double whose CONSUMPTION is under
// the test's control, separately from whether the offer succeeded.
//
// Keeping those two facts on separate switches is the entire point of the
// double: the defect this rail exists to prevent is a channel that reports a
// message delivered because the OFFER succeeded. A double that could not
// express "offered but not consumed" could not detect it.
type fakeNoticeChannel struct {
	mu sync.Mutex

	offers    []fakeOffer
	offerErr  error
	consumed  bool
	consumErr error
	retracts  int
	retractOK bool
}

type fakeOffer struct {
	deliveryID string
	text       string
}

func (c *fakeNoticeChannel) Offer(deliveryID, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.offerErr != nil {
		return c.offerErr
	}
	c.offers = append(c.offers, fakeOffer{deliveryID: deliveryID, text: text})
	return nil
}

func (c *fakeNoticeChannel) Consumed() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.consumed, c.consumErr
}

func (c *fakeNoticeChannel) Retract() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retracts++
	return c.retractOK, nil
}

func (c *fakeNoticeChannel) setConsumed(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consumed = v
}

// setRetractOK flips what the next Retract reports: true while the offer is
// still outstanding (it is withdrawn), false once the hook has claimed it
// (pending.json is gone; only the acceptance record can settle the delivery).
func (c *fakeNoticeChannel) setRetractOK(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retractOK = v
}

func (c *fakeNoticeChannel) offered() []fakeOffer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]fakeOffer(nil), c.offers...)
}

func (c *fakeNoticeChannel) retractCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retracts
}

// waitOffers blocks until the channel has taken exactly n offers.
func (c *fakeNoticeChannel) waitOffers(t *testing.T, n int) []fakeOffer {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for {
		got := c.offered()
		switch {
		case len(got) == n:
			return got
		case len(got) > n:
			t.Fatalf("expected %d offer(s), got %d: %+v", n, len(got), got)
		case time.Now().After(deadline):
			t.Fatalf("timed out waiting for %d offer(s); got %d", n, len(got))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestInteractive_PullChannelAcksOnlyOnConsumption is the WP-12 core.
//
// 53 of 53 real interactive sessions run a harness whose manifest declares
// agent.NoticeDeliveryHook, and this rail used to dead-letter every one of
// their messages as channel-not-driven. Driving the channel is only half the
// fix; the other half is WHERE the ack falls.
//
// A pull channel's offer succeeding proves the message is somewhere the harness
// will look. It does not prove the harness looked, and on a Stop hook the gap
// between the two is an entire agent turn — or forever. So the assertion is
// two-sided and both sides are load-bearing:
//
//   - while the channel reports NOT consumed, however many polls elapse, there
//     must be no ack. An ack here destroys the message: acked_at is what stops
//     the producer re-offering it.
//   - the instant the channel reports consumed, there must be exactly one.
func TestInteractive_PullChannelAcksOnlyOnConsumption(t *testing.T) {
	nch := &fakeNoticeChannel{}
	d := startInteractiveDispatchWith(t, "sess-pull-ack", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-pull", Text: "the build is green"}
	nch.waitOffers(t, 1)

	// Poll while the recipient has not taken it. The channel keeps custody and
	// upstream is told nothing.
	for range 5 {
		d.clock.waitArmed(t)
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("an offered-but-unconsumed notice was acked: %v", got)
		}
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("a notice still awaiting collection was dead-lettered: %+v", got)
		}
		d.clock.fire(t)
	}

	// Prove the last false-consumption poll completed and re-armed before
	// changing the channel. A buffered fake-clock fire only proves enqueue.
	d.clock.waitArmed(t)
	nch.setConsumed(true)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-pull")

	if got := d.session.recordedWrites(); len(got) != 0 {
		t.Fatalf("a pull channel wrote %d byte-sequence(s) into the terminal: %q — "+
			"a PTY write on a harness with an agent behind it is a keystroke into its UI", len(got), got)
	}
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a consumed notice was also dead-lettered: %+v", got)
	}
}

// TestInteractive_PullChannelOffersOnceAndPreservesTheMessage pins two
// properties of the offer that a retry loop is very good at breaking.
//
// ONCE: every poll re-offering the same payload would, on a real Stop-hook
// drop, rewrite the file the harness is at that moment reading.
//
// VERBATIM: the PTY renderer flattens newlines to spaces and appends a CR,
// because a terminal submits on a line break and the trailing byte IS the
// submit key. Neither is true of a channel that carries the message as a
// structured field — there the CR is a stray character and the flattening
// destroys a multi-line message the harness could have carried intact.
func TestInteractive_PullChannelOffersOnceAndPreservesTheMessage(t *testing.T) {
	const text = "line one\nline two\n\n  indented three"

	nch := &fakeNoticeChannel{}
	d := startInteractiveDispatchWith(t, "sess-pull-verbatim", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-verbatim", Text: text}
	offers := nch.waitOffers(t, 1)

	for range 4 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	if got := nch.offered(); len(got) != 1 {
		t.Fatalf("the payload was offered %d times across polls; want exactly 1", len(got))
	}

	if offers[0].text != text {
		t.Fatalf("offered text = %q; want the producer's text verbatim %q", offers[0].text, text)
	}
	if strings.ContainsRune(offers[0].text, interactiveNoticeSubmit) {
		t.Fatalf("offered text carries the PTY submit byte: %q", offers[0].text)
	}
	if offers[0].deliveryID != "dlv-verbatim" {
		t.Fatalf("offered deliveryID = %q; want dlv-verbatim", offers[0].deliveryID)
	}
}

// TestInteractive_PullChannelWaitsPastTheRefusalCap separates the two bounds.
//
// The refusal cap (interactiveNoticeMaxAttempts, ~1 minute) answers "the
// session keeps saying no". Waiting for a turn to end is not the session saying
// no — it is the session working. Spending the refusal budget on that would
// dead-letter every message sent to a session doing more than a minute of work,
// which is most of them, and the failure would look exactly like a broken
// channel.
func TestInteractive_PullChannelWaitsPastTheRefusalCap(t *testing.T) {
	nch := &fakeNoticeChannel{}
	d := startInteractiveDispatchWith(t, "sess-pull-patient", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-patient", Text: "still working?"}
	nch.waitOffers(t, 1)

	for range interactiveNoticeMaxAttempts + 10 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	// The final fire above is buffered; wait until the supervisor has consumed
	// it and re-armed so every one of these polls definitively observed false.
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a notice awaiting collection was dead-lettered at the REFUSAL cap: %+v — "+
			"waiting for a turn to end is not a refusal", got)
	}

	nch.setConsumed(true)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-patient")
}

// TestInteractive_PullChannelIdleDeadLettersAsNeedsOperator is the idle
// half of the pull boundedness contract: a notice offered on a hook channel
// that sees no session life must not hold the slot to the 15-minute cap.
//
// A session idle at an empty prompt has already fired its Stop hook and will
// not fire another until a human interacts, so the offered message waits
// while the producer hears nothing. After interactiveNoticeIdlePolls of
// silence the supervisor withdraws the offer (a message reported dead must
// not stay collectable) and reports the typed needs-operator receipt, so the
// producer learns an operator nudge — not another silent wait — is what will
// move the message. The receipt reports which happened: needs-operator here,
// not-consumed for a session that stayed busy to the long cap (see the
// activity test below).
func TestInteractive_PullChannelIdleDeadLettersAsNeedsOperator(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-idle", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-stuck", Text: "never collected"}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-behind", Text: "starved behind it"}
	nch.waitOffers(t, 1)

	// The first poll happens on receipt; the rest ride the retry timer. No
	// handle event ever arrives, so the idle clock trips long before the
	// pull cap would.
	for range interactiveNoticeIdlePolls - 1 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}

	if reason := d.pulser.waitDeadLettered(t, "dlv-stuck"); reason != noticeDeadNeedsOperator {
		t.Fatalf("dead-letter reason = %q; want %q (an idle hook session needs an operator, not a longer wait)", reason, noticeDeadNeedsOperator)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1 — a message reported dead must not stay collectable", got)
	}
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a never-consumed notice was acked: %v", got)
	}
	if warns := strings.Join(d.res.PostSessionWarnings, "|"); !strings.Contains(warns, noticeDeadNeedsOperator) || !strings.Contains(warns, "dlv-stuck") {
		t.Fatalf("PostSessionWarnings = %q; want the typed needs-operator receipt naming dlv-stuck", warns)
	}

	// The slot freed, so the payload behind it got its own offer.
	offers := nch.waitOffers(t, 2)
	if offers[1].deliveryID != "dlv-behind" {
		t.Fatalf("second offer = %+v; want the payload that was queued behind the stuck one", offers[1])
	}
}

// TestInteractive_PullChannelActivityDefersTheIdleBound is the busy half:
// session life resets the idle clock, so a notice offered to a working
// session still waits for the next turn end under the long pull cap instead
// of being reported needs-operator mid-turn.
func TestInteractive_PullChannelActivityDefersTheIdleBound(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-busy", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-busy", Text: "long turn running"}
	nch.waitOffers(t, 1)

	// A handle event before every poll keeps the session looking busy: the
	// supervisor resets the idle clock on each one, so the notice must
	// survive the idle bound and die only at the long pull cap. The send
	// rendezvouses with the supervisor's receive, so the reset lands before
	// the fired tick is processed.
	for range interactiveNoticePullMaxPolls - 1 {
		d.clock.waitArmed(t)
		d.events <- agent.SystemEvent{Subtype: "user_message", Message: "turn still running"}
		d.clock.fire(t)
	}

	if reason := d.pulser.waitDeadLettered(t, "dlv-busy"); reason != noticeDeadNotConsumed {
		t.Fatalf("dead-letter reason = %q; want %q (a busy session waits out the long cap)", reason, noticeDeadNotConsumed)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1", got)
	}
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a never-consumed notice was acked: %v", got)
	}
}

type fakeACPNotifierHandle struct {
	agent.InteractiveCapable
	deliver func(ctx context.Context, text string) error
}

func (h *fakeACPNotifierHandle) DeliverACPNotice(ctx context.Context, text string) error {
	return h.deliver(ctx, text)
}

var _ agent.InteractiveACPNotifier = (*fakeACPNotifierHandle)(nil)

func startInteractiveDispatchACP(
	t *testing.T, sessionID string, deliver func(ctx context.Context, text string) error,
) *interactiveDispatch {
	t.Helper()
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	d := &interactiveDispatch{
		session:  liveRecordingInteractiveSession(),
		injectCh: make(chan heartbeat.InjectPayload, 8),
		clock:    newNoticeRetryClock(),
		pulser:   newFakeInteractivePulser(),
		res:      &Result{SessionID: sessionID},
		done:     make(chan error, 1),
		events:   make(chan agent.Event),
	}
	r := minimalRunner(t)
	r.interactiveNoticeClock = d.clock

	var handle agent.Handle = &testInteractiveHandle{
		Handle:  &fakeHandle{events: d.events},
		session: d.session,
	}
	if deliver != nil {
		handle = &fakeACPNotifierHandle{
			InteractiveCapable: handle.(agent.InteractiveCapable),
			deliver:            deliver,
		}
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		SessionID: sessionID,
		Mode:      interactiveRunMode,
	}}
	go func() {
		_, err := r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, d.res, &recordingSink{}, d.pulser, d.injectCh, agent.NoticeDeliveryACP,
		)
		d.done <- err
	}()
	t.Cleanup(func() { d.finish(t) })
	return d
}

// TestInteractive_ACPNoticeLeg covers the ACP-driven interactive notice leg:
// idle start, mid-turn steer confirmation, mid-composition hold, unknown
// outcome dead-letter (never retried), transient ErrNoTurnRunning retry,
// and declared-but-absent channel dead-letter.
func TestInteractive_ACPNoticeLeg(t *testing.T) {
	t.Run("idle start delivers and acks without typing to PTY", func(t *testing.T) {
		var gotTexts []string
		var mu sync.Mutex
		d := startInteractiveDispatchACP(t, "sess-acp-idle", func(_ context.Context, text string) error {
			mu.Lock()
			gotTexts = append(gotTexts, text)
			mu.Unlock()
			return nil
		})

		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-idle", Text: "line one\nline two"}
		d.pulser.waitAcked(t, "dlv-acp-idle")

		mu.Lock()
		defer mu.Unlock()
		if len(gotTexts) != 1 || gotTexts[0] != "line one\nline two" {
			t.Fatalf("delivered texts = %v, want exact multiline payload", gotTexts)
		}
		if writes := d.session.recordedWrites(); len(writes) != 0 {
			t.Fatalf("ACP delivery wrote %d sequences to PTY; must never type into terminal", len(writes))
		}
	})

	t.Run("mid-turn steer acks only on confirmation", func(t *testing.T) {
		started := make(chan struct{})
		confirm := make(chan struct{})
		d := startInteractiveDispatchACP(t, "sess-acp-steer", func(ctx context.Context, _ string) error {
			close(started)
			select {
			case <-confirm:
				return nil
			case <-ctx.Done():
				return agent.ErrDeliveryUnknown
			}
		})

		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-steer", Text: "steer now"}
		<-started
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("notice acked before program confirmation: %v", got)
		}
		close(confirm)
		d.pulser.waitAcked(t, "dlv-acp-steer")
	})

	t.Run("mid-composition hold blocks ack until line submitted or cleared", func(t *testing.T) {
		holding := make(chan struct{})
		release := make(chan struct{})
		d := startInteractiveDispatchACP(t, "sess-acp-compose", func(ctx context.Context, _ string) error {
			close(holding)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return agent.ErrNoTurnRunning
			}
		})

		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-compose", Text: "wait for prompt"}
		<-holding
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("held mid-composition notice was acked early: %v", got)
		}
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("held mid-composition notice was dead-lettered: %+v", got)
		}
		if writes := d.session.recordedWrites(); len(writes) != 0 {
			t.Fatalf("held notice mixed bytes into PTY: %q", writes)
		}
		close(release)
		d.pulser.waitAcked(t, "dlv-acp-compose")
	})

	t.Run("unknown outcome dead-letters immediately and never retries", func(t *testing.T) {
		var calls int
		var mu sync.Mutex
		d := startInteractiveDispatchACP(t, "sess-acp-unknown", func(_ context.Context, _ string) error {
			mu.Lock()
			calls++
			mu.Unlock()
			return agent.ErrDeliveryUnknown
		})

		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-unknown", Text: "uncertain"}
		reason := d.pulser.waitDeadLettered(t, "dlv-acp-unknown")
		if reason != noticeDeadDeliveryUnknown {
			t.Fatalf("dead-letter reason = %q, want %q", reason, noticeDeadDeliveryUnknown)
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("DeliverACPNotice called %d times, want 1 (ErrDeliveryUnknown is final)", gotCalls)
		}
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("unknown delivery was acked: %v", got)
		}
	})

	t.Run("ErrNoTurnRunning holds and retries until delivered", func(t *testing.T) {
		var calls int
		var mu sync.Mutex
		d := startInteractiveDispatchACP(t, "sess-acp-retry", func(_ context.Context, _ string) error {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c == 1 {
				return agent.ErrNoTurnRunning
			}
			return nil
		})

		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-retry", Text: "retry me"}
		d.clock.waitArmed(t)
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("transient ErrNoTurnRunning was acked: %v", got)
		}
		d.clock.fire(t)
		d.pulser.waitAcked(t, "dlv-acp-retry")
	})

	t.Run("declared but absent ACP channel dead-letters immediately", func(t *testing.T) {
		d := startInteractiveDispatchACP(t, "sess-acp-absent", nil)
		d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-acp-absent", Text: "no channel"}
		reason := d.pulser.waitDeadLettered(t, "dlv-acp-absent")
		if reason != noticeDeadChannelAbsent {
			t.Fatalf("dead-letter reason = %q, want %q", reason, noticeDeadChannelAbsent)
		}
	})
}

// TestInteractive_PullChannelUnconsumedAtSessionEndIsNeverAcked covers the exit
// the cap never reaches: the session simply ends first.
//
// Left unacked is the CORRECT outcome — the producer still holds the durable
// record and re-offers it to a session that can take it. A dead letter here
// would be wrong for the opposite reason to an ack: it tells the producer the
// message failed when nothing established that.
func TestInteractive_PullChannelUnconsumedAtSessionEndIsNeverAcked(t *testing.T) {
	nch := &fakeNoticeChannel{}
	d := startInteractiveDispatchWith(t, "sess-pull-end", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-orphan", Text: "arrived too late"}
	nch.waitOffers(t, 1)
	d.clock.waitArmed(t)

	d.finish(t)

	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a notice the session never consumed was acked at session end: %v", got)
	}
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a notice left for requeue was dead-lettered at session end: %+v", got)
	}
}

// TestInteractive_PullChannelSurfacesOfferAndConsumeErrors keeps genuinely
// transient plumbing failures on the RETRY path — a full disk clears, an
// unreadable transcript becomes readable — while still bounding them with the
// refusal cap so they cannot hold the slot forever.
func TestInteractive_PullChannelSurfacesOfferAndConsumeErrors(t *testing.T) {
	tests := []struct {
		name string
		ch   *fakeNoticeChannel
	}{
		{name: "offer fails", ch: &fakeNoticeChannel{offerErr: errors.New("drop dir is read-only")}},
		{name: "consumption check fails", ch: &fakeNoticeChannel{consumErr: errors.New("transcript unreadable")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := startInteractiveDispatchWith(t, "sess-pull-err", agent.NoticeDeliveryHook, tc.ch)

			d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-err", Text: "hello"}
			for range interactiveNoticeMaxAttempts - 1 {
				d.clock.waitArmed(t)
				if got := d.pulser.acked(); len(got) != 0 {
					t.Fatalf("a failing channel acked: %v", got)
				}
				d.clock.fire(t)
			}
			if reason := d.pulser.waitDeadLettered(t, "dlv-err"); reason != noticeDeadAttemptCap {
				t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadAttemptCap)
			}
			if got := d.pulser.acked(); len(got) != 0 {
				t.Fatalf("a failing channel acked: %v", got)
			}
		})
	}
}

// TestInteractive_DeclaredPullChannelWithNoSessionChannelIsDeadLettered is the
// FALLBACK contract at the unit seam (its end-to-end twin is
// TestInteractive_RunLoopDeadLettersAChannelThisSessionLacks).
//
// A manifest declaration describes the HARNESS; a channel describes one running
// SESSION. Treating the first as proof of the second is how a message gets
// accepted into a door that was never built. The session keeps running — the
// durable mailbox is the floor — and every message aimed at it is reported.
func TestInteractive_DeclaredPullChannelWithNoSessionChannelIsDeadLettered(t *testing.T) {
	d := startInteractiveDispatchWith(t, "sess-pull-absent", agent.NoticeDeliveryHook, nil)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-absent", Text: "hello"}

	if reason := d.pulser.waitDeadLettered(t, "dlv-absent"); reason != noticeDeadChannelAbsent {
		t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadChannelAbsent)
	}
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a message aimed at a session with no channel was acked: %v", got)
	}
	if got := d.session.recordedWrites(); len(got) != 0 {
		t.Fatalf("the absent channel fell back to typing at the terminal: %q", got)
	}
}

// TestNoticeRoutingIsKeyedOnTheDeclarationNotTheHarness pins the routing table
// itself, exhaustively over the declared mechanisms.
//
// A hardcoded provider-name exemption on this rail has already caused one live
// regression, where three harnesses could not spawn at all in a connected
// session. The defence is that the ONLY input to routing is the manifest's own
// answer — so this asserts on the mechanism, and the registry test below
// asserts that every real harness's mechanism comes from its manifest.
func TestNoticeRoutingIsKeyedOnTheDeclarationNotTheHarness(t *testing.T) {
	tests := []struct {
		channel    agent.NoticeDelivery
		wantDriven bool
		wantPull   bool
	}{
		{channel: agent.NoticeDeliveryPTYNotice, wantDriven: true, wantPull: false},
		{channel: agent.NoticeDeliveryHook, wantDriven: true, wantPull: true},
		{channel: agent.NoticeDeliveryMCPRPC},
		{channel: agent.NoticeDeliveryHTTPSession},
		{channel: agent.NoticeDeliveryRPCSteer},
		{channel: agent.NoticeDeliveryACP, wantDriven: true, wantPull: false},
		{channel: agent.NoticeDeliveryResumeInject},
		{channel: agent.NoticeDeliveryInBoxLoop},
		{channel: agent.NoticeDeliveryNone},
		{channel: ""},
	}
	for _, tc := range tests {
		t.Run(declaredOrUndeclared(tc.channel), func(t *testing.T) {
			if got := noticeChannelDrivenByRunner(tc.channel); got != tc.wantDriven {
				t.Fatalf("noticeChannelDrivenByRunner(%q) = %v; want %v", tc.channel, got, tc.wantDriven)
			}
			if got := noticeChannelIsPull(tc.channel); got != tc.wantPull {
				t.Fatalf("noticeChannelIsPull(%q) = %v; want %v", tc.channel, got, tc.wantPull)
			}
			if tc.wantPull && !tc.wantDriven {
				t.Fatal("a mechanism cannot be pull-driven without being driven")
			}
		})
	}
}

// TestInteractive_PullChannelQuietToolRunDoesNotTripIdleBound is the B1
// regression: a turn that emits its tool-start event and then runs a
// foreground build quiet for minutes must not read as idle. Silence with a
// tool outstanding is work — the idle clock holds at zero until the result
// lands — while the long pull cap keeps bounding regardless.
func TestInteractive_PullChannelQuietToolRunDoesNotTripIdleBound(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-quiet-tool", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-tool", Text: "is the build green?"}
	nch.waitOffers(t, 1)

	// The Bash build starts, then emits nothing until it finishes. Run twice
	// the idle bound of silence across it: no dead letter, no ack.
	d.events <- agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "toolu-build"}
	for range 2 * interactiveNoticeIdlePolls {
		d.clock.waitArmed(t)
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("a notice offered to a turn with a running tool was dead-lettered mid-turn: %+v", got)
		}
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("a notice no turn has collected was acked: %v", got)
		}
		d.clock.fire(t)
	}
	// The final fire above is buffered; wait until the supervisor has consumed
	// it so every quiet poll above definitively saw the outstanding tool.
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a notice offered to a turn with a running tool was dead-lettered mid-turn: %+v", got)
	}

	// The build finishes and the hook collects at the next Stop: acked once,
	// never dead-lettered.
	nch.setConsumed(true)
	d.events <- agent.ToolResultEvent{ToolName: "Bash", ToolUseID: "toolu-build"}
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-tool")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a consumed notice was also dead-lettered: %+v", got)
	}
}

// TestInteractive_PullChannelPreHoldToolRunDoesNotTripIdleBound is the
// pre-hold ordering sibling: a tool that starts BEFORE the notice is held
// must also hold the idle clock. The supervisor tracks starts even while
// idle and hold preserves outstanding-tool state, so an inject arriving
// mid-build survives quiet work instead of dead-lettering as needs-operator
// and retracting the offer the next Stop would have collected.
func TestInteractive_PullChannelPreHoldToolRunDoesNotTripIdleBound(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-prehold-tool", agent.NoticeDeliveryHook, nch)

	// The Bash build starts before any notice is held, then the inject
	// arrives mid-build. The send rendezvouses with the supervisor's
	// receive, so the start is recorded before the hold parks the payload.
	d.events <- agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "toolu-pre"}
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-pre", Text: "mid-build status?"}
	nch.waitOffers(t, 1)

	// Twice the idle bound of silence across the running build: no dead
	// letter, no ack.
	for range 2 * interactiveNoticeIdlePolls {
		d.clock.waitArmed(t)
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("a notice arriving mid-build was dead-lettered as idle: %+v", got)
		}
		if got := d.pulser.acked(); len(got) != 0 {
			t.Fatalf("a notice no turn has collected was acked: %v", got)
		}
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a notice arriving mid-build was dead-lettered as idle: %+v", got)
	}

	// The build finishes and the hook collects at the next Stop: acked once,
	// never dead-lettered.
	nch.setConsumed(true)
	d.events <- agent.ToolResultEvent{ToolName: "Bash", ToolUseID: "toolu-pre"}
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-pre")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a consumed notice was also dead-lettered: %+v", got)
	}
}

// TestInteractive_PullChannelSecondNoticeSurvivesAckClearedBuild pins the
// ack-clears-build race: the hook records acceptance of notice A and starts
// a quiet Bash build before the runner polls A's receipt. A's ack must not
// clear the live tool ID, or notice B queued during that build is retracted
// at the idle threshold instead of remaining available for the next Stop.
// Drives the production supervisor (dispatchInteractive) end to end.
func TestInteractive_PullChannelSecondNoticeSurvivesAckClearedBuild(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-second-build", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-A", Text: "first"}
	nch.waitOffers(t, 1)
	// The Bash build starts while A waits; the start rendezvouses before the
	// receipt poll below.
	d.events <- agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "toolu-build-2"}
	// The hook records A; the next poll acks it while the build still runs.
	nch.setConsumed(true)
	d.clock.waitArmed(t)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-A")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("first notice dead-lettered: %+v", got)
	}
	// B arrives mid-build (still no result). The offer must survive quiet
	// work past the idle bound instead of retracting as needs-operator.
	nch.setConsumed(false)
	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-B", Text: "second"}
	nch.waitOffers(t, 2)
	for range 2 * interactiveNoticeIdlePolls {
		d.clock.waitArmed(t)
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("second notice retracted while Bash still running: %+v; ack=%v", got, d.pulser.acked())
		}
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("second notice retracted while Bash still running: %+v", got)
	}
	// The build finishes and the hook collects B: acked once, never
	// dead-lettered.
	nch.setConsumed(true)
	d.events <- agent.ToolResultEvent{ToolName: "Bash", ToolUseID: "toolu-build-2"}
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-B")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a consumed second notice was also dead-lettered: %+v", got)
	}
}

// TestInteractive_PullChannelIdleDetailCountsSilentPolls pins the idle
// receipt's wording: a session busy for 10 polls then silent for 60 must
// report 60 polls of silence (the idle count), not the 70 total polls.
func TestInteractive_PullChannelIdleDetailCountsSilentPolls(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-idle-detail", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-detail", Text: "detail check"}
	nch.waitOffers(t, 1)

	for range 10 {
		d.clock.waitArmed(t)
		d.events <- agent.SystemEvent{Subtype: "user_message", Message: "still working"}
		d.clock.fire(t)
	}
	for range interactiveNoticeIdlePolls - 1 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	if reason := d.pulser.waitDeadLettered(t, "dlv-detail"); reason != noticeDeadNeedsOperator {
		t.Fatalf("dead-letter reason = %q; want %q", reason, noticeDeadNeedsOperator)
	}
	warns := strings.Join(d.res.PostSessionWarnings, "|")
	if !strings.Contains(warns, "for 60 polls") {
		t.Fatalf("PostSessionWarnings = %q; want the silent count (for 60 polls)", warns)
	}
	if strings.Contains(warns, "for 70 polls") {
		t.Fatalf("PostSessionWarnings = %q; must not report total polls", warns)
	}
}

// TestInteractive_PullChannelClaimBeforeIdleCutoffWaitsForAcceptance is the
// B3 regression: when the hook claims the offer just before the idle cutoff
// (Retract reports false) while the transcript acceptance record still lags,
// the runner must keep asking the recipient's own record — not report the
// delivery dead and clear it before the record can acknowledge it.
func TestInteractive_PullChannelClaimBeforeIdleCutoffWaitsForAcceptance(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWith(t, "sess-pull-claim", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-claim", Text: "status update"}
	nch.waitOffers(t, 1)

	// Run to the cutoff poll with no session life, then claim between polls.
	for range interactiveNoticeIdlePolls - 2 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	nch.setRetractOK(false)
	d.clock.fire(t)
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a notice the hook claimed before the cutoff was dead-lettered before its acceptance record landed: %+v", got)
	}

	// The acceptance record lands: acked once, never dead-lettered, and the
	// claimed offer was withdrawn exactly once, never re-retracted.
	nch.setConsumed(true)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-claim")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a claimed-and-accepted notice was also dead-lettered: %+v", got)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1 — a claimed offer must not be re-retracted", got)
	}
}

// TestInteractive_PullChannelIdleBoundDisabledWaitsForLongCap pins the
// operator opt-out: with the idle shortcut disabled the offer survives idle
// silence past the default two-minute bound and reports only at the long pull
// cap — so an operator who returns just after the threshold and starts the
// turn that would collect the offer does not lose it. Drives the production
// supervisor with a Runner carrying InteractiveNoticeIdlePolls=-1.
func TestInteractive_PullChannelIdleBoundDisabledWaitsForLongCap(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: true}
	d := startInteractiveDispatchWithBounds(t, "sess-pull-idle-off", agent.NoticeDeliveryHook, nch, -1, 0)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-idle-off", Text: "operator returns soon"}
	nch.waitOffers(t, 1)

	// Past the default idle bound with no session life: still held, not
	// dead-lettered, because the idle shortcut is disabled.
	for range 2 * interactiveNoticeIdlePolls {
		d.clock.waitArmed(t)
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("idle-disabled offer dead-lettered at the idle bound: %+v", got)
		}
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("idle-disabled offer dead-lettered at the idle bound: %+v", got)
	}

	// The operator returns after the threshold and the hook collects at the
	// next Stop: acked once, never dead-lettered.
	nch.setConsumed(true)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-idle-off")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a collected offer was also dead-lettered: %+v", got)
	}
}

// TestInteractive_PullChannelClaimGraceDisabledWaitsForAcceptance pins the
// claim-grace opt-out: with a negative grace the runner keeps asking the
// recipient's own record past the default minute instead of reporting the
// claimed offer as discarded output.
func TestInteractive_PullChannelClaimGraceDisabledWaitsForAcceptance(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: false}
	d := startInteractiveDispatchWithBounds(t, "sess-pull-grace-off", agent.NoticeDeliveryHook, nch, 0, -1)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-grace-off", Text: "slow acceptance"}
	nch.waitOffers(t, 1)

	for range interactiveNoticeIdlePolls - 1 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a claimed offer was dead-lettered inside its disabled grace: %+v", got)
	}
	// Past the default grace with still no record: still held.
	for range 2 * interactiveNoticeClaimGracePolls {
		d.clock.fire(t)
		d.clock.waitArmed(t)
		if got := d.pulser.deadLettered(); len(got) != 0 {
			t.Fatalf("a claimed offer was dead-lettered inside its disabled grace: %+v", got)
		}
	}
	nch.setConsumed(true)
	d.clock.fire(t)
	d.pulser.waitAcked(t, "dlv-grace-off")
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a claimed-and-accepted notice was also dead-lettered: %+v", got)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1", got)
	}
}

// TestInteractive_PullChannelClaimGraceExpiresAsDiscardedOutput bounds the
// B3 wait: a claim whose acceptance record never appears still cannot hold
// the slot forever. Past the claim grace it reads as discarded output under
// the cutoff's own reason.
// TestInteractive_PullChannelClaimGraceDisabledBoundedByLongCap pins the
// claimed opt-out bound: with a negative claim grace the runner waits without
// expiring the grace, but the long pull cap still frees the single notice
// slot so a claim whose acceptance record never arrives cannot starve later
// notices indefinitely. Drives the production supervisor (dispatchInteractive)
// with a Runner carrying InteractiveNoticeClaimGracePolls=-1.
func TestInteractive_PullChannelClaimGraceDisabledBoundedByLongCap(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: false}
	d := startInteractiveDispatchWithBounds(t, "sess-pull-grace-off-cap", agent.NoticeDeliveryHook, nch, 0, -1)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-grace-off-cap", Text: "record never arrives"}
	nch.waitOffers(t, 1)

	// The idle cutoff claims the offer (Retract reports false); the disabled
	// grace then holds past the default minute. Keep polling with no session
	// life to the long pull cap: the slot must free under the cutoff's own
	// reason instead of holding forever.
	for range interactiveNoticePullMaxPolls - 1 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	if reason := d.pulser.waitDeadLettered(t, "dlv-grace-off-cap"); reason != noticeDeadNeedsOperator {
		t.Fatalf("dead-letter reason = %q; want %q (the idle cutoff that saw the claim, bounded by the long cap)", reason, noticeDeadNeedsOperator)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1 — a claimed offer must not be re-retracted", got)
	}
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a never-accepted notice was acked: %v", got)
	}
}

func TestInteractive_PullChannelClaimGraceExpiresAsDiscardedOutput(t *testing.T) {
	nch := &fakeNoticeChannel{retractOK: false}
	d := startInteractiveDispatchWith(t, "sess-pull-claim-lost", agent.NoticeDeliveryHook, nch)

	d.injectCh <- heartbeat.InjectPayload{DeliveryID: "dlv-claim-lost", Text: "never accepted"}
	nch.waitOffers(t, 1)

	// The receipt poll plus the idle bound trips the cutoff with the offer
	// already claimed: grace, not death.
	for range interactiveNoticeIdlePolls - 1 {
		d.clock.waitArmed(t)
		d.clock.fire(t)
	}
	d.clock.waitArmed(t)
	if got := d.pulser.deadLettered(); len(got) != 0 {
		t.Fatalf("a claimed offer was dead-lettered inside its grace: %+v", got)
	}

	// The grace expires with no acceptance record: dead under the idle
	// cutoff's own reason, withdrawn exactly once. Each grace fire re-arms
	// (held), so fire-then-wait pairs chain; the final fire spends the grace
	// and settles terminally with no re-arm.
	for range interactiveNoticeClaimGracePolls - 1 {
		d.clock.fire(t)
		d.clock.waitArmed(t)
	}
	d.clock.fire(t)
	if reason := d.pulser.waitDeadLettered(t, "dlv-claim-lost"); reason != noticeDeadNeedsOperator {
		t.Fatalf("dead-letter reason = %q; want %q (the cutoff that saw the claim)", reason, noticeDeadNeedsOperator)
	}
	if got := nch.retractCount(); got != 1 {
		t.Fatalf("Retract called %d times; want exactly 1", got)
	}
	if got := d.pulser.acked(); len(got) != 0 {
		t.Fatalf("a never-accepted notice was acked: %v", got)
	}
}
