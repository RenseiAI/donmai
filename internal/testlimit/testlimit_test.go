package testlimit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeadlinePassesWhenTheTestSaysSo(t *testing.T) {
	t.Parallel()
	type key struct{}
	ctx, pass := Deadline(context.WithValue(t.Context(), key{}, "value"))
	child, cancel := context.WithTimeout(ctx, 48*time.Hour)
	defer cancel()
	if at, ok := child.Deadline(); !ok || time.Until(at) < time.Hour {
		t.Errorf("deadline = %v, %t; want one far away", at, ok)
	}
	if ctx.Err() != nil || child.Err() != nil || child.Value(key{}) != "value" {
		t.Errorf("before the deadline: err = %v, child = %v, value = %v", ctx.Err(), child.Err(), child.Value(key{}))
	}
	pass()
	pass()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", ctx.Err())
	}
	Receive(t, "the derived context to end", child.Done())
	if !errors.Is(child.Err(), context.DeadlineExceeded) || !errors.Is(context.Cause(child), context.DeadlineExceeded) {
		t.Errorf("derived err = %v, cause = %v, want the deadline", child.Err(), context.Cause(child))
	}
}

func TestDeadlineOnceTheConditionHolds(t *testing.T) {
	t.Parallel()
	var holds atomic.Bool
	ctx := DeadlineOnce(t, "the condition", holds.Load)
	if ctx.Err() != nil {
		t.Fatalf("err = %v before the condition holds", ctx.Err())
	}
	holds.Store(true)
	Receive(t, "the deadline", ctx.Done())
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", ctx.Err())
	}
}

// What runs beside a test ends before it: later it could not use t any more.
func TestNothingOutlivesItsTest(t *testing.T) {
	t.Parallel()
	var ctx context.Context
	looks, ended := 0, false // Without a lock: the race detector sees a goroutine that is left.
	t.Run("a test that ends first", func(t *testing.T) {
		ctx = DeadlineOnce(t, "what never happens", func() bool { looks++; return false })
		Beside(t, func() {
			<-t.Context().Done()
			time.Sleep(20 * time.Millisecond)
			ended = true
		})
	})
	if !ended {
		t.Error("the test ended before the func beside it")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("err = %v, want canceled with the test", ctx.Err())
	}
	before := looks
	time.Sleep(20 * time.Millisecond)
	if looks != before {
		t.Error("the condition is still looked at after the test")
	}
}

func TestDeadlineEndsWithItsParent(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(t.Context())
	ctx, _ := Deadline(parent)
	cancel()
	Receive(t, "the context to end", ctx.Done())
	if !errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("err = %v, want canceled", ctx.Err())
	}
}
