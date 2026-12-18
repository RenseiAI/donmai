// Package fakeclock is a manually advanced clock for tests that must drive
// timers living in more than one component — a shim's orphan deadline and a
// daemon's retry waits — on one shared notion of time.
package fakeclock

import (
	"sort"
	"sync"
	"time"
)

// Clock is a fake clock. Time moves only when Advance is called. The zero
// value is not usable; call New.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*Timer
	seq    uint64
	// running counts AfterFunc callbacks fired and not yet returned.
	running int
}

// New returns a clock reading start.
func New(start time.Time) *Clock { return &Clock{now: start} }

// Now reports the clock's current instant.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Timer is a fake timer. It satisfies the Stop/Reset subset of *time.Timer.
type Timer struct {
	c      *Clock
	at     time.Time
	seq    uint64
	fn     func()
	ch     chan time.Time
	active bool
}

// AfterFunc runs f in its own goroutine once the clock reaches now+d.
func (c *Clock) AfterFunc(d time.Duration, f func()) *Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &Timer{c: c, fn: f}
	c.armLocked(t, d)
	return t
}

// After returns a channel that receives once the clock reaches now+d. A
// non-positive d fires at once.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	t := &Timer{c: c, ch: ch}
	c.armLocked(t, d)
	return ch
}

// Running reports how many AfterFunc callbacks have fired and not returned.
func (c *Clock) Running() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running
}

func (c *Clock) armLocked(t *Timer, d time.Duration) {
	c.seq++
	t.seq = c.seq
	t.at = c.now.Add(d)
	if !t.active {
		c.timers = append(c.timers, t)
	}
	t.active = true
}

// Stop disarms t and reports whether it was armed.
func (t *Timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	return t.c.removeLocked(t)
}

// Reset re-arms t for d from now and reports whether it was armed.
func (t *Timer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.c.removeLocked(t)
	t.c.armLocked(t, d)
	return was
}

func (c *Clock) removeLocked(t *Timer) bool {
	if !t.active {
		return false
	}
	t.active = false
	for i, cand := range c.timers {
		if cand == t {
			c.timers = append(c.timers[:i], c.timers[i+1:]...)
			break
		}
	}
	return true
}

// Pending reports how many timers and After waits are armed.
func (c *Clock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// NextDue reports when the earliest pending timer falls due, and whether one
// is pending.
func (c *Clock) NextDue() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var next time.Time
	for _, t := range c.timers {
		if next.IsZero() || t.at.Before(next) {
			next = t.at
		}
	}
	return next, !next.IsZero()
}

// Advance moves the clock forward by d, firing every timer that falls due in
// deadline order, and reports how many fired. Each AfterFunc callback runs in
// its own goroutine, as with the real clock.
func (c *Clock) Advance(d time.Duration) (fired int) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		sort.SliceStable(c.timers, func(i, j int) bool {
			if c.timers[i].at.Equal(c.timers[j].at) {
				return c.timers[i].seq < c.timers[j].seq
			}
			return c.timers[i].at.Before(c.timers[j].at)
		})
		if len(c.timers) == 0 || c.timers[0].at.After(target) {
			break
		}
		t := c.timers[0]
		c.timers = c.timers[1:]
		t.active = false
		fired++
		if t.at.After(c.now) {
			c.now = t.at
		}
		if t.fn != nil {
			c.running++
			go func(fn func()) {
				defer func() {
					c.mu.Lock()
					c.running--
					c.mu.Unlock()
				}()
				fn()
			}(t.fn)
		} else {
			t.ch <- c.now
		}
	}
	c.now = target
	c.mu.Unlock()
	return fired
}
