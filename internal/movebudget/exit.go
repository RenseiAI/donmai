package movebudget

import (
	"context"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// Exit is the one clock of a move commit. It starts at the first TERM, whoever
// sends it. Adapters and the shim stop processes on different goroutines.
type Exit struct {
	mu     sync.Mutex
	timed  bool // false when the controller negotiated no grace
	grace  time.Duration
	killed bool
	end    time.Time
	limit  time.Time
	termed map[int]bool // process groups that already got TERM
}

type exitKey struct{}

// WithExit binds a move commit to its clock and to the record of forced kills.
// Without a negotiated grace every stop keeps its own wait.
func WithExit(ctx context.Context, graceMs *int64, reserve time.Duration) (context.Context, *Exit) {
	exit := &Exit{}
	if graceMs != nil {
		deadline, _ := ctx.Deadline()
		exit.timed = true
		exit.grace = time.Duration(*graceMs) * time.Millisecond
		exit.limit = deadline.Add(-reserve)
	}
	return context.WithValue(ctx, exitKey{}, exit), exit
}

// Result returns the grace of the move and whether a process had to be killed.
func (e *Exit) Result() (grace time.Duration, killed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.grace, e.killed
}

func exitOf(ctx context.Context) *Exit {
	exit, _ := ctx.Value(exitKey{}).(*Exit)
	return exit
}

// TermGrace returns how long a process may still run after TERM. The first
// call of a move starts the clock. Later calls return what is left of it. A
// stop outside a move keeps its own wait.
func TermGrace(ctx context.Context, own time.Duration) time.Duration {
	exit := exitOf(ctx)
	if exit == nil || !exit.timed {
		return own
	}
	exit.mu.Lock()
	defer exit.mu.Unlock()
	if exit.end.IsZero() {
		// Use the deadline, not ctx.Err. Losing the controller does not
		// shorten the time a process has to save its files.
		left := DefaultTimeout
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		exit.grace = capGrace(exit.grace, time.Until(exit.limit), left)
		exit.end = time.Now().Add(exit.grace)
		return exit.grace
	}
	return max(0, time.Until(exit.end))
}

// killMargin keeps the KILL inside the deadline of the phase that sends it.
const killMargin = 15 * time.Millisecond

// capGrace shortens a grace that would spend the final capture reserve or
// outlive the current phase.
func capGrace(grace, untilReserve, untilDeadline time.Duration) time.Duration {
	return max(0, min(grace, untilReserve, untilDeadline-killMargin)).Truncate(time.Millisecond)
}

// Term reports whether a process group still needs TERM and notes that it gets
// one. In a move each group gets a single TERM. A second one would end the
// children of a process that is already saving.
func Term(ctx context.Context, pgid int) bool {
	exit := exitOf(ctx)
	if exit == nil {
		return true
	}
	exit.mu.Lock()
	defer exit.mu.Unlock()
	if exit.termed[pgid] {
		return false
	}
	if exit.termed == nil {
		exit.termed = make(map[int]bool)
	}
	exit.termed[pgid] = true
	return true
}

// RecordKill records a forced kill for the move reply.
func RecordKill(ctx context.Context) {
	if exit := exitOf(ctx); exit != nil {
		exit.mu.Lock()
		exit.killed = true
		exit.mu.Unlock()
	}
}

type groupKey struct{}

// WithGroups receives the process groups that only an adapter knows.
func WithGroups(ctx context.Context, watch func(pgid int)) context.Context {
	return context.WithValue(ctx, groupKey{}, watch)
}

// Clock tells the stop of one process how long to wait after TERM. Its zero
// value is an ordinary stop with its own wait. A move can join a stop that is
// already waiting, and one that is over. A nil Clock is an ordinary stop too.
type Clock struct {
	mu     sync.Mutex
	move   context.Context
	joined chan struct{}
	// What happened before a move joined. Join tells the move.
	termed  []int // process groups that got TERM
	watched []int // process groups that the shim does not know
	killed  bool
}

// Join binds the stop to the move in ctx. Outside a move it does nothing. Join
// also a process that has already exited: a helper in its group may still run,
// and it may have been killed.
func (c *Clock) Join(ctx context.Context) {
	exit := exitOf(ctx)
	if exit == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.move != nil {
		return
	}
	c.move = ctx
	for _, pgid := range c.termed {
		Term(ctx, pgid)
	}
	for _, pgid := range c.watched {
		watch(ctx, pgid)
	}
	if c.killed {
		RecordKill(ctx)
	}
	if exit.timed {
		close(c.joinedLocked())
	}
}

func (c *Clock) joinedLocked() chan struct{} {
	if c.joined == nil {
		c.joined = make(chan struct{})
	}
	return c.joined
}

func (c *Clock) state() (context.Context, <-chan struct{}) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.move, c.joinedLocked()
}

// Moving reports whether a move runs this stop.
func (c *Clock) Moving() bool {
	move, _ := c.state()
	return move != nil
}

// Left starts the clock of the move, or returns what is left of it. ok is
// false for a stop that keeps its own wait.
func (c *Clock) Left() (left time.Duration, ok bool) {
	move, _ := c.state()
	if move == nil || !exitOf(move).timed {
		return 0, false
	}
	return TermGrace(move, 0), true
}

// Wait returns true once done closes and false when the process must be
// killed. An ordinary stop waits for its own time, and no longer than ctx. In
// a move only the clock of the move ends the wait.
func (c *Clock) Wait(ctx context.Context, done <-chan struct{}, own time.Duration) bool {
	_, joined := c.state()
	timer := time.NewTimer(own)
	defer timer.Stop()
	select {
	case <-done:
		return true
	default:
	}
	select {
	case <-joined:
	default:
		select {
		case <-done:
			return true
		case <-joined:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	left, moving := c.Left()
	if !moving {
		return false
	}
	grace := time.NewTimer(left)
	defer grace.Stop()
	select {
	case <-done:
		return true
	default:
	}
	select {
	case <-done:
		return true
	case <-grace.C:
		return false
	}
}

// Term is the package function of that name for the move that runs this stop.
// An ordinary stop always sends its TERM.
func (c *Clock) Term(pgid int) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.move != nil {
		return Term(c.move, pgid)
	}
	c.termed = append(c.termed, pgid)
	return true
}

// RecordKill records a forced kill. A move that joins later reports it too.
func (c *Clock) RecordKill() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killed = true
	if c.move != nil {
		RecordKill(c.move)
	}
}

// KillAtRunEnd kills a process that outlives the context of its run: at once,
// or in a move when the clock of the move has run down. Start the process
// without that context, because os/exec would kill it in a move too.
func (c *Clock) KillAtRunEnd(run context.Context, exited <-chan struct{}, kill func()) {
	select {
	case <-exited:
		return
	case <-run.Done():
	}
	if !c.Wait(context.Background(), exited, 0) {
		c.RecordKill()
		kill()
	}
}

// Watch hands the shim a process group that it must stop and prove gone. A move
// that joins later gets the group too.
func (c *Clock) Watch(pgid int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.move != nil {
		watch(c.move, pgid)
		return
	}
	c.watched = append(c.watched, pgid)
}

// watch skips a group that ended long ago if a stranger has its number now.
func watch(move context.Context, pgid int) {
	if hand, _ := move.Value(groupKey{}).(func(int)); hand != nil && !processgroup.Reused(pgid) {
		hand(pgid)
	}
}
