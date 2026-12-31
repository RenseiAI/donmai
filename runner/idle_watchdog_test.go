package runner

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// idleManualClock is a fake interviewClock driving the consumeEvents
// idle/no-progress watchdog deterministically: the test trips expiry
// explicitly via fire() instead of sleeping past a wall-clock window, so
// loaded-machine scheduling can never flip the outcome. Each fire models
// one silent idle window elapsing while the events channel stays open.
//
// The clock hands out one independent timer per NewTimer call: consumeEvents
// arms the idle watchdog and the stalled-model-request detector as two
// separate timers, and the shared reset-count handshake the tests wait on
// counts re-arms of the IDLE timer only. The stall timer re-arms alongside
// it on every observed event but never contributes to the count, so the
// existing handshake stays exact while both windows stay armed.
type idleManualClock struct {
	mu sync.Mutex
	// idleTimer is the handle on the FIRST timer handed out — the idle
	// watchdog's. It stays reachable after NewTimer gives it away so
	// resets keeps counting its re-arms.
	idleTimer *idleManualTimer
	handedOut bool
	stalled   []*idleManualTimer
}

func newIdleManualClock() *idleManualClock {
	return &idleManualClock{idleTimer: &idleManualTimer{ch: make(chan time.Time, 1)}}
}

func (c *idleManualClock) NewTimer(d time.Duration) interviewTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.handedOut {
		c.handedOut = true
		t := c.idleTimer
		t.mu.Lock()
		t.armed, t.window = d > 0, d
		t.mu.Unlock()
		return t
	}
	t := &idleManualTimer{ch: make(chan time.Time, 1), window: d}
	t.mu.Lock()
	t.armed = d > 0
	t.mu.Unlock()
	c.stalled = append(c.stalled, t)
	return t
}

// fire trips the watchdog once (no-op when disarmed). The tick sits in the
// buffered channel until the consumer's select observes it, so the test
// never races the consumer: fire, then wait for the reset count to grow.
func (c *idleManualClock) fire() {
	c.mu.Lock()
	timers := append([]*idleManualTimer{c.idleTimer}, c.stalled...)
	c.mu.Unlock()
	for _, t := range timers {
		if t == nil {
			continue
		}
		t.mu.Lock()
		armed := t.armed
		ch := t.ch
		t.mu.Unlock()
		if !armed {
			continue
		}
		select {
		case ch <- time.Now():
		default:
		}
	}
}

// pass ends the windows of length d that run now and returns once the consumer
// has taken the end of each, or ctx has ended: a consumer that is gone takes
// nothing. It reports whether there was one.
func (c *idleManualClock) pass(ctx context.Context, d time.Duration) bool {
	ended := false
	for _, t := range c.running(d) {
		t.expire()
		ended = true
		for ctx.Err() == nil && len(t.ch) > 0 && !t.isStopped() {
			time.Sleep(time.Millisecond)
		}
	}
	return ended
}

// silence lets the window of length d pass while quiet holds, until the consumer
// that waits for it gives up.
func (c *idleManualClock) silence(d time.Duration, quiet func() bool) {
	for end := time.Now().Add(testlimit.Hang); len(c.running(d)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			return // No consumer: the session ended without one.
		}
	}
	for idle := c.running(d); len(idle) > 0 && !idle[0].isStopped(); {
		if quiet() {
			c.pass(context.Background(), d)
		}
		time.Sleep(time.Millisecond)
	}
}

// running returns the timers of the windows of length d that run now.
func (c *idleManualClock) running(d time.Duration) []*idleManualTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*idleManualTimer
	for _, t := range append([]*idleManualTimer{c.idleTimer}, c.stalled...) {
		if t.window == d && t.isArmed() {
			out = append(out, t)
		}
	}
	return out
}

// resets reports how many times the consumer re-armed the IDLE watchdog
// via Reset. Event observation and in-flight re-arms both count; a fired
// window the consumer re-arms therefore shows up as exactly one more
// reset, which is the handshake the tests wait on. The stall detector's
// own re-arms never count here.
func (c *idleManualClock) resets() int {
	c.mu.Lock()
	t := c.idleTimer
	c.mu.Unlock()
	if t == nil {
		return 0
	}
	return t.resetCount()
}

// waitForIdleResets polls until the consumer has re-armed the watchdog
// want times, or fails. It is a liveness poll, not a timing assertion:
// there is no sleep-versus-timeout ratio left to lose.
func (c *idleManualClock) waitForIdleResets(t *testing.T, want int) {
	t.Helper()
	waitFor(t, testlimit.Hang, "idle watchdog re-arm was never observed", func() bool {
		return c.resets() == want
	})
}

type idleManualTimer struct {
	mu      sync.Mutex
	ch      chan time.Time
	armed   bool
	stopped bool
	window  time.Duration
	resets  int
}

// expire ends the window. A timer that has fired does not run any more until
// the consumer re-arms it.
func (t *idleManualTimer) expire() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.armed = false
	select {
	case t.ch <- time.Now():
	default:
	}
}

func (t *idleManualTimer) isStopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

func (t *idleManualTimer) isArmed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.armed
}

func (t *idleManualTimer) Chan() <-chan time.Time { return t.ch }

func (t *idleManualTimer) Reset(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.armed, t.stopped = d > 0, false
	if d > 0 {
		t.resets++
	}
	// Drain a stale tick so a fire() from a prior window cannot trip the
	// next select — the same contract realInterviewTimer keeps.
	select {
	case <-t.ch:
	default:
	}
}

func (t *idleManualTimer) Stop() {
	t.mu.Lock()
	t.armed, t.stopped = false, true
	t.mu.Unlock()
}

func (t *idleManualTimer) resetCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.resets
}
