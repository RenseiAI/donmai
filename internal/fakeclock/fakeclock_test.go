package fakeclock

import (
	"testing"
	"time"
)

func TestRunningCountsCallbacksUntilTheyReturn(t *testing.T) {
	c := New(time.Unix(0, 0))
	release := make(chan struct{})
	entered := make(chan struct{})
	c.AfterFunc(time.Second, func() {
		close(entered)
		<-release
	})
	if got := c.Running(); got != 0 {
		t.Fatalf("Running before the timer fired = %d, want 0", got)
	}
	if fired := c.Advance(time.Second); fired != 1 {
		t.Fatalf("Advance fired %d timers, want 1", fired)
	}
	<-entered
	if got := c.Running(); got != 1 {
		t.Fatalf("Running while the callback blocks = %d, want 1", got)
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for c.Running() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("Running did not return to 0 after the callback returned")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAfterWaitDoesNotCountAsRunning(t *testing.T) {
	c := New(time.Unix(0, 0))
	ch := c.After(time.Second)
	c.Advance(time.Second)
	<-ch
	if got := c.Running(); got != 0 {
		t.Fatalf("Running after an After wait fired = %d, want 0", got)
	}
}
