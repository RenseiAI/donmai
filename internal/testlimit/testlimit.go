// Package testlimit keeps tests independent of the speed of the machine.
//
// A test waits for an event, and a time limit only ends one that has hung. Where
// a deadline is the subject of a test, the test decides when it passes.
package testlimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// Hang ends a test that has hung. Nothing measures it: on a busy machine a
// process can stand still for many seconds, so a test must never depend on how
// much of it a step has used.
const Hang = time.Minute

// Deadline returns a context with a deadline far away and the func that makes it
// pass. The context then ends with context.DeadlineExceeded, as with a real one.
func Deadline(parent context.Context) (ctx context.Context, pass func()) {
	inner, cancel := context.WithCancelCause(parent)
	c := &deadline{Context: inner, at: time.Now().Add(24 * time.Hour), done: make(chan struct{})}
	if at, ok := parent.Deadline(); ok && at.Before(c.at) {
		c.at = at
	}
	context.AfterFunc(inner, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.err = inner.Err()
		if errors.Is(context.Cause(inner), context.DeadlineExceeded) {
			c.err = context.DeadlineExceeded
		}
		close(c.done)
	})
	return c, func() {
		cancel(context.DeadlineExceeded)
		<-c.done
	}
}

// deadline is a context whose end does not come from the clock. Its Done channel
// is its own: a derived context would otherwise take the end, and with it the
// error, straight from inner.
type deadline struct {
	context.Context
	at   time.Time
	done chan struct{}

	mu  sync.Mutex
	err error
}

func (c *deadline) Deadline() (time.Time, bool) { return c.at, true }
func (c *deadline) Done() <-chan struct{}       { return c.done }

func (c *deadline) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Beside runs fn beside the test, and the test does not end before fn has
// returned. A goroutine that outlives its test must not use t: that stops the
// whole test binary. fn has to return once t.Context is done.
func Beside(t testing.TB, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	t.Cleanup(func() { <-done })
}

// DeadlineOnce returns a context whose deadline passes once cond holds. A test
// that waits for cond longer than Hang fails, and the deadline passes then too.
func DeadlineOnce(t testing.TB, what string, cond func() bool) context.Context {
	ctx, pass := Deadline(t.Context())
	Beside(t, func() {
		defer pass()
		for end := time.Now().Add(Hang); ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
			late := time.Now().After(end) // Before the look, which then is the last one.
			if cond() {
				return
			}
			if late {
				t.Errorf("waited %v for %s", Hang, what)
				return
			}
		}
	})
	return ctx
}

// Wait polls until cond holds.
func Wait(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(Hang); ; time.Sleep(5 * time.Millisecond) {
		late := time.Now().After(end) // Before the look, which then is the last one.
		if cond() {
			return
		}
		if late {
			t.Fatalf("waited %v for %s", Hang, what)
		}
	}
}

// Receive returns the next value of ch, or the zero value once ch is closed.
func Receive[T any](t testing.TB, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(Hang):
	}
	var v T
	select {
	case v = <-ch: // Both were ready.
	default:
		t.Fatalf("waited %v for %s", Hang, what)
	}
	return v
}
