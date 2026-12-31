package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// fakeClock is a limitClock that stands still until advance is called.
type fakeClock struct {
	mu   sync.Mutex
	now  time.Duration
	open map[*fakeDeadline]struct{}
}

// newFakeClock returns a clock and a context whose limits it measures.
func newFakeClock() (*fakeClock, context.Context) {
	c := &fakeClock{open: map[*fakeDeadline]struct{}{}}
	return c, context.WithValue(context.Background(), limitClockKey{}, limitClock(c))
}

// advance lets d pass, and with it every limit that ends in that time.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now += d
	var over []*fakeDeadline
	for f := range c.open {
		if f.at <= c.now {
			over = append(over, f)
			delete(c.open, f)
		}
	}
	c.mu.Unlock()
	for _, f := range over {
		f.end(context.DeadlineExceeded)
	}
}

func (c *fakeClock) withTimeout(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	f := &fakeDeadline{Context: parent, done: make(chan struct{})}
	c.mu.Lock()
	f.at = c.now + limit
	c.open[f] = struct{}{}
	c.mu.Unlock()
	stop := context.AfterFunc(parent, func() { f.end(parent.Err()) })
	return f, func() {
		stop()
		c.mu.Lock()
		delete(c.open, f)
		c.mu.Unlock()
		f.end(context.Canceled)
	}
}

// fakeDeadline is the context of one limit of a fakeClock.
type fakeDeadline struct {
	context.Context // the parent
	at              time.Duration
	done            chan struct{}
	mu              sync.Mutex
	err             error
}

func (f *fakeDeadline) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
		close(f.done)
	}
}

func (f *fakeDeadline) Done() <-chan struct{} { return f.done }

func (f *fakeDeadline) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// TestWithLimit: without a clock in the context the limit is real time; with
// one it ends when the clock says so, and with its parent.
func TestWithLimit(t *testing.T) {
	t.Parallel()
	ended := func(ctx context.Context, want error) {
		t.Helper()
		select {
		case <-ctx.Done():
		case <-time.After(testlimit.Hang):
			t.Fatal("the limit did not end")
		}
		if err := ctx.Err(); !errors.Is(err, want) {
			t.Errorf("Err = %v; want %v", err, want)
		}
	}
	realTime, cancel := withLimit(context.Background(), time.Millisecond)
	defer cancel()
	ended(realTime, context.DeadlineExceeded)

	clock, ctx := newFakeClock()
	ctx, stop := context.WithCancel(ctx)
	short, cancelShort := withLimit(ctx, time.Minute)
	defer cancelShort()
	long, cancelLong := withLimit(ctx, time.Hour)
	defer cancelLong()
	clock.advance(time.Minute)
	ended(short, context.DeadlineExceeded)
	if err := long.Err(); err != nil {
		t.Fatalf("the longer limit ended too: %v", err)
	}
	stop()
	ended(long, context.Canceled)
}
