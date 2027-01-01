package movebudget

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestCapGrace(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name                          string
		grace, reserve, deadline, out time.Duration
	}{
		{"uncapped", 5000 * ms, 100_000 * ms, 120_000 * ms, 5000 * ms},
		{"capture reserve", 5000 * ms, 450 * ms, 1100 * ms, 450 * ms},
		{"phase deadline leaves time to kill", 5000 * ms, 1100 * ms, 450 * ms, 435 * ms},
		{"whole milliseconds", 5000 * ms, 450*ms + 999*time.Microsecond, 1100 * ms, 450 * ms},
		{"reserve already spent", 5000 * ms, -ms, 1100 * ms, 0},
		{"deadline passed", 5000 * ms, 1100 * ms, -ms, 0},
		{"zero", 0, 1100 * ms, 1100 * ms, 0},
	} {
		if got := capGrace(tc.grace, tc.reserve, tc.deadline); got != tc.out {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.out)
		}
	}
}

func TestExitClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bounded, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		ctx, exit := WithExit(bounded, new(int64(10_000)), 5*time.Second)
		time.Sleep(8 * time.Second)
		cancel() // Losing the controller does not shorten the grace.
		if got := TermGrace(ctx, time.Hour); got != 7*time.Second {
			t.Fatalf("first TERM: %v, want the time up to the capture reserve", got)
		}
		time.Sleep(3 * time.Second)
		if got := TermGrace(ctx, time.Hour); got != 4*time.Second {
			t.Fatalf("second TERM: %v, want the rest", got)
		}
		time.Sleep(time.Minute)
		if got := TermGrace(ctx, time.Hour); got != 0 {
			t.Fatalf("spent clock: %v", got)
		}
		if grace, killed := exit.Result(); grace != 7*time.Second || killed {
			t.Fatalf("result %v, %v", grace, killed)
		}
	})
}

// A group gets one TERM in a move, also when the move joins a stop that already
// sent it. An ordinary stop is not limited.
func TestTermOncePerGroup(t *testing.T) {
	ctx, _ := WithExit(t.Context(), nil, 0)
	var clock Clock
	for range 2 {
		if !clock.Term(1) {
			t.Fatal("an ordinary stop kept its TERM back")
		}
	}
	clock.Join(ctx)
	if clock.Term(1) || Term(ctx, 1) {
		t.Fatal("the move repeated the TERM of the stop that it joined")
	}
	if !Term(ctx, 2) || clock.Term(2) || !clock.Term(3) || Term(ctx, 3) {
		t.Fatal("each group needs one TERM, whoever sends it")
	}
}

// A stop can be over before the move joins it.
func TestJoinAfterStop(t *testing.T) {
	var clock Clock
	clock.Watch(1 << 30)
	clock.RecordKill()
	ctx, exit := WithExit(t.Context(), nil, 0)
	var groups []int
	ctx = WithGroups(ctx, func(pgid int) { groups = append(groups, pgid) })
	clock.Join(ctx)
	clock.Join(ctx)
	clock.Watch(1<<30 + 1)
	if _, killed := exit.Result(); !killed || !slices.Equal(groups, []int{1 << 30, 1<<30 + 1}) {
		t.Fatalf("kill reported %v, groups %v", killed, groups)
	}
}

func TestClockWait(t *testing.T) {
	const own = 5 * time.Second
	for _, tc := range []struct {
		name   string
		grace  *int64
		move   bool
		join   time.Duration // when the move joins the waiting stop
		ctx    time.Duration // when the context of the stop ends
		exit   time.Duration // when the process exits
		ended  time.Duration
		exited bool
	}{
		{name: "ordinary kill", ended: own},
		{name: "ordinary exit", exit: time.Second, ended: time.Second, exited: true},
		{name: "ordinary context", ctx: time.Second, ended: time.Second},
		{name: "move", grace: new(int64(10_000)), move: true, exit: 7 * time.Second, ended: 7 * time.Second, exited: true},
		{name: "move kill", grace: new(int64(1000)), move: true, ended: time.Second},
		{name: "move outlives context", grace: new(int64(10_000)), move: true, ctx: time.Second, ended: 10 * time.Second},
		{name: "move joins", grace: new(int64(10_000)), move: true, join: 4 * time.Second, exit: 13 * time.Second, ended: 13 * time.Second, exited: true},
		{name: "move without grace", move: true, ended: own},
		{name: "move without grace keeps the running wait", move: true, join: 4 * time.Second, ended: own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var clock Clock
				move, exit := WithExit(t.Context(), tc.grace, 0)
				if tc.grace != nil {
					bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					move, exit = WithExit(bounded, tc.grace, 0)
				}
				if tc.move {
					if tc.join == 0 {
						clock.Join(move)
					} else {
						time.AfterFunc(tc.join, func() { clock.Join(move) })
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.ctx > 0 {
					time.AfterFunc(tc.ctx, cancel)
				}
				done := make(chan struct{})
				if tc.exit > 0 {
					time.AfterFunc(tc.exit, func() { close(done) })
				}
				start := time.Now()
				exited := clock.Wait(ctx, done, own)
				if took := time.Since(start); exited != tc.exited || took != tc.ended {
					t.Fatalf("exited %v after %v, want %v after %v", exited, took, tc.exited, tc.ended)
				}
				clock.RecordKill()
				if _, killed := exit.Result(); killed != tc.move {
					t.Fatalf("kill reported %v", killed)
				}
			})
		})
	}
	if (*Clock)(nil).Moving() {
		t.Fatal("a nil clock belongs to no move")
	}
}

// A run can end before, during or without a move.
func TestKillAtRunEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		joins  time.Duration // when a move with a grace of ten seconds joins, zero for never
		ends   time.Duration
		exits  time.Duration
		killed time.Duration
	}{
		{name: "ordinary", ends: 2 * time.Second, killed: 2 * time.Second},
		{name: "exited before the run", exits: time.Second, ends: 2 * time.Second},
		{name: "exits in the grace", joins: time.Second, ends: 2 * time.Second, exits: 9 * time.Second},
		{name: "outlives the grace", joins: time.Second, ends: 2 * time.Second, killed: 11 * time.Second},
		{name: "move joins after the kill", ends: 2 * time.Second, joins: 3 * time.Second, killed: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				move, exit := WithExit(bounded, new(int64(10_000)), 0)
				run, end := context.WithCancel(t.Context())
				defer end()
				var clock Clock
				exited := make(chan struct{})
				time.AfterFunc(tc.ends, end)
				if tc.joins > 0 {
					time.AfterFunc(tc.joins, func() { clock.Join(move); clock.Left() })
				}
				if tc.exits > 0 {
					time.AfterFunc(tc.exits, func() { close(exited) })
				}
				var killed time.Duration
				start := time.Now()
				clock.KillAtRunEnd(run, exited, func() { killed = time.Since(start) })
				time.Sleep(20 * time.Second)
				if _, reported := exit.Result(); killed != tc.killed || reported != (tc.killed > 0 && tc.joins > 0) {
					t.Fatalf("killed after %v, reported %v", killed, reported)
				}
			})
		})
	}
}
