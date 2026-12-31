package sessionshim

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/shimwire"
)

// waitForAck drains c.Events() until an accumulated "ack:<token>" has
// appeared, across either event shape a controller emits — EventOutput for
// selected < v3, EventHostFrame for selected v3+ (both populate Data with the
// decoded output bytes; see decodeHostFrameEvent in controller.go). It
// returns the instant the full token was observed, so a caller can measure
// the gap between sending a write and the harness actually seeing it land.
func waitForAck(t *testing.T, c *Controller, token string, deadline time.Duration) time.Time {
	t.Helper()
	want := "ack:" + token
	var seen strings.Builder
	timer := time.After(deadline)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatalf("controller stream closed before %q; saw %q", want, seen.String())
			}
			if ev.Kind != EventOutput && ev.Kind != EventHostFrame {
				continue
			}
			seen.Write(ev.Data)
			if strings.Contains(seen.String(), want) {
				return time.Now()
			}
		case <-timer:
			t.Fatalf("timed out waiting for %q; saw %q", want, seen.String())
		}
	}
}

// TestShimAttributedInputSystemPacedHumanImmediate is the shim-path
// counterpart to ptyhost/systeminput_test.go's fake-writer coverage: it
// drives the REAL wire (Controller.WriteAttributedInput ->
// shimwire.TypeAttributedInput -> Shim.dispatch -> Session.WriteAttributedInput
// -> the real PTY) and proves attribution actually reaches the last-hop
// write boundary through every hop — a SYSTEM-attributed bare CR sent right
// after SYSTEM-attributed text is paced (systeminput.go's ~120ms production
// gap, unshrunk here — ptyhost.systemInputPacingGap is package-private, not
// reachable from this package), while the exact same shape sent under an
// ordinary human userId is not.
//
// A paced round trip can never be shorter than the production gap, however slow
// the machine is. So one human round trip below the gap proves that human input
// is not paced, and a machine that is too busy for one simply needs more of them.
//
// The harness here is a plain `sh` line reader, not a paste-heuristic TUI —
// it cannot itself demonstrate the "CR swallowed as a literal newline"
// symptom (that failure mode belongs to an application-level line editor,
// exhaustively covered against a fake writer in ptyhost). What this test
// proves is squarely its own: the WIRE plumbing carries userId end to end and
// actually triggers the delay at the real ptyhost.Session boundary.
func TestShimAttributedInputSystemPacedHumanImmediate(t *testing.T) {
	fixture := startInProcessV4Fixture(t, 0)
	if !fixture.controller.SupportsAttributedInput() {
		t.Fatalf("fixture selected v%d, want attributed-input support (v4+)", fixture.controller.SelectedVersion())
	}

	const (
		humanUserID = "user_01hz3k9xyz"
		pacingGap   = 120 * time.Millisecond // ptyhost's systemInputPacingGap
	)
	roundTrip := func(userID, token string) time.Duration {
		t.Helper()
		// The gap runs from the write of the text, which may reach the PTY before
		// this goroutine goes on: the time starts before the text.
		started := time.Now()
		if err := fixture.controller.WriteAttributedInput([]byte(userID), []byte(token)); err != nil {
			t.Fatalf("WriteAttributedInput(%s text): %v", userID, err)
		}
		if err := fixture.controller.WriteAttributedInput([]byte(userID), []byte("\r")); err != nil {
			t.Fatalf("WriteAttributedInput(%s CR): %v", userID, err)
		}
		return waitForAck(t, fixture.controller, token, testlimit.Hang).Sub(started)
	}

	started := time.Now()
	for n := 1; ; n++ {
		elapsed := roundTrip(humanUserID, fmt.Sprintf("human-token-%d.", n))
		if elapsed < pacingGap {
			break
		}
		if time.Since(started) > testlimit.Hang {
			t.Fatalf("none of %d human round trips was shorter than %v (the last took %v); human input must never be delayed", n, pacingGap, elapsed)
		}
	}
	if elapsed := roundTrip(attachwire.SystemNudgeUserID, "system-token"); elapsed < pacingGap {
		t.Errorf("system-attributed round trip took only %v, want >= %v (the last-hop pacing gap)", elapsed, pacingGap)
	}
}

// TestControllerWriteAttributedInputFallsBackBelowV4 pins
// Controller.WriteAttributedInput's degrade path: a controller pinned to a
// pre-v4 selected version never sends shimwire.TypeAttributedInput at all
// (which an older shim could not decode) — it falls back to the exact
// byte-identical TypeInput/EncodeInput send those versions have always used,
// and the write still lands, verbatim.
func TestControllerWriteAttributedInputFallsBackBelowV4(t *testing.T) {
	id := Identity{OrgID: "org-attributed-fallback", SessionID: "session-attributed-fallback"}
	f := startShimHelper(t, id, 0)
	result := f.adoptAsMax(t, "controller-attributed-fallback", shimwire.V2)
	if len(result.Adopted) != 1 {
		t.Fatalf("adopt = %+v", result)
	}
	c := result.Adopted[0]
	if c.SupportsAttributedInput() {
		t.Fatalf("selected v%d, want NO attributed-input support (pinned below v4)", c.SelectedVersion())
	}
	if err := c.WriteAttributedInput([]byte(attachwire.SystemNudgeUserID), []byte("fallback-token\r")); err != nil {
		t.Fatalf("WriteAttributedInput (fallback): %v", err)
	}
	waitForAck(t, c, "fallback-token", testlimit.Hang)
}
