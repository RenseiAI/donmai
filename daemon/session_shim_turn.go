package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// session_shim_turn.go — the sessions of a host reconnect one after another.
//
// A reconnect prepares the adoption with the control plane, adopts, and commits
// a batch that names every session of the organization on this host. The control
// plane refuses a batch while another session has an open preparation that the
// batch does not have. When many sessions lose their carriers together, as in a
// restart of the relay, they refuse each other's batches this way, and every
// refusal costs a backoff. The daemon itself refuses every preparation until the
// heartbeat after the last batch is acknowledged, at the same cost. So each session
// takes a turn from before its preparation until after that heartbeat, or until its
// abandoned preparation is reported.
//
// A shim has to answer before its session joins the queue. One that goes silent
// after that keeps the turn for the dials of one adoption, nine seconds, and not
// for the whole attempt: only the preparation may take longer.
//
// There is one queue for all organizations of the host. The control plane refuses
// only sessions of the same one, but the batch and the wait for the heartbeat are
// for the whole host, and an attempt whose clock runs must not spend it on the
// reconnect of another organization.
//
// A batch that only republishes the current projection takes no turn. It prepares
// nothing, so it is in nobody's way; and if it is refused because of an open
// preparation, the batch of that session presents the same projection.

const (
	// sessionShimTurnAskPause is the pause between two questions to a shim that
	// does not answer.
	sessionShimTurnAskPause = time.Second
	// sessionShimTurnNoteworthy is the shortest wait for a turn that is logged.
	sessionShimTurnNoteworthy = time.Second
)

// sessionShimTurns hands out one turn at a time.
type sessionShimTurns struct {
	mu    sync.Mutex
	taken bool
	// launches is served before reconnects, but never twice in a row while a
	// reconnect waits. Both are served in the order of arrival.
	launches, reconnects []chan struct{}
	lastWasLaunch        bool
}

// sessionShimTurnPlace is a place in the queue. It ends with leave, which may be
// called more than once, before the turn came or after.
type sessionShimTurnPlace struct {
	// came is closed when the turn has come.
	came  <-chan struct{}
	leave func()
}

// join takes a place in the queue.
func (t *sessionShimTurns) join(launch bool) sessionShimTurnPlace {
	mine := make(chan struct{})
	t.mu.Lock()
	defer t.mu.Unlock()
	if launch {
		t.launches = append(t.launches, mine)
	} else {
		t.reconnects = append(t.reconnects, mine)
	}
	t.callNextLocked()
	return sessionShimTurnPlace{came: mine, leave: sync.OnceFunc(func() { t.leave(mine) })}
}

func (t *sessionShimTurns) leave(mine chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case <-mine:
		t.taken = false
		t.callNextLocked()
	default:
		is := func(c chan struct{}) bool { return c == mine }
		t.launches = slices.DeleteFunc(t.launches, is)
		t.reconnects = slices.DeleteFunc(t.reconnects, is)
	}
}

func (t *sessionShimTurns) callNextLocked() {
	if t.taken || len(t.launches)+len(t.reconnects) == 0 {
		return
	}
	line := &t.reconnects
	launch := len(t.launches) > 0 && (len(t.reconnects) == 0 || !t.lastWasLaunch)
	if launch {
		line = &t.launches
	}
	close((*line)[0])
	*line = (*line)[1:]
	t.taken, t.lastWasLaunch = true, launch
}

// sessionShimTurnWait says how long a session waits for its turn.
type sessionShimTurnWait struct {
	// limit is the first limit. A negative one waits as long as the context allows.
	limit time.Duration
	// atLimit is asked when the limit has passed. It returns the next limit for a
	// session that waits on in its place, or over with the disposition that ends
	// it. Without atLimit the session then goes ahead without a turn, which can
	// cost a refused batch.
	atLimit func() (next time.Duration, disposition sessionShimReadoptionDisposition, over bool)
	// afterWait is asked once the turn has come after a wait, and can end the
	// session as well.
	afterWait func() (disposition sessionShimReadoptionDisposition, over bool)
}

var sessionShimTurnUnlimited = sessionShimTurnWait{limit: -1}

// sessionShimTurnOver ends a session that was waiting for its turn.
type sessionShimTurnOver struct {
	disposition sessionShimReadoptionDisposition
}

func (*sessionShimTurnOver) Error() string {
	return "session shim: the re-adoption ended while it waited for its turn"
}

// sessionShimTurn is what one reconnect or launch got from the queue.
type sessionShimTurn struct {
	// end ends the turn. It is never nil and may be called more than once.
	end func()
	// asking is the time it took until the shim answered. It counts as time of the
	// attempt; the wait in the queue does not.
	asking time.Duration
}

// errSessionShimSilent reports a shim that answered nothing for a whole attempt.
var errSessionShimSilent = errors.New("session shim: the shim does not answer")

// awaitSessionShimTurn waits until the session of hello may reconnect. The shim
// has to answer first, outside the queue: one that does not would keep the turn
// while every other session waits.
func (d *Daemon) awaitSessionShimTurn(
	ctx context.Context, registry *sessionshim.Registry, cfg SessionShimConfig,
	id sessionshim.Identity, hello shimwire.Hello, wait sessionShimTurnWait,
) (sessionShimTurn, error) {
	asked := time.Now()
	if err := d.awaitSessionShimAnswer(ctx, registry, cfg, id, hello); err != nil {
		return sessionShimTurn{end: func() {}}, err
	}
	asking := time.Since(asked)
	turn, err := d.takeSessionShimTurn(ctx, id, false, wait)
	turn.asking = asking
	return turn, err
}

// takeSessionShimTurn waits for the turn alone.
func (d *Daemon) takeSessionShimTurn(
	ctx context.Context, id sessionshim.Identity, launch bool, wait sessionShimTurnWait,
) (sessionShimTurn, error) {
	none := sessionShimTurn{end: func() {}}
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	began := time.Now()
	place := d.shims.turns.join(launch)
	for {
		select {
		case <-place.came:
			return sessionShimTurn{end: place.leave}, nil
		default:
		}
		limit, stop := sessionShimTurnTimer(wait.limit)
		select {
		case <-place.came:
			stop()
			if took := time.Since(began); took >= sessionShimTurnNoteworthy {
				slog.Info("session shim: waited for other sessions to reconnect", "session", id.String(), "waited", took)
			}
			if wait.afterWait != nil {
				if disposition, over := wait.afterWait(); over {
					place.leave()
					return none, &sessionShimTurnOver{disposition}
				}
			}
			return sessionShimTurn{end: place.leave}, nil
		case <-ctx.Done():
			stop()
			place.leave()
			return none, ctx.Err()
		case <-limit:
		}
		if wait.atLimit == nil {
			place.leave()
			slog.Warn("session shim: other sessions are still reconnecting; this one goes ahead without its turn, and its batch may be refused",
				"session", id.String(), "waited", time.Since(began))
			return none, nil
		}
		next, disposition, over := wait.atLimit()
		if over {
			place.leave()
			return none, &sessionShimTurnOver{disposition}
		}
		wait.limit = next
	}
}

func sessionShimTurnTimer(limit time.Duration) (<-chan time.Time, func()) {
	if limit < 0 {
		return nil, func() {}
	}
	timer := time.NewTimer(limit)
	return timer.C, func() { timer.Stop() }
}

// awaitSessionShimAnswer asks the shim for its Hello until it gives one, for at
// most the time of one attempt. The question neither adopts the shim nor extends
// its orphan deadline.
func (d *Daemon) awaitSessionShimAnswer(
	ctx context.Context, registry *sessionshim.Registry, cfg SessionShimConfig, id sessionshim.Identity, hello shimwire.Hello,
) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.readoptionAttemptTimeout())
	defer cancel()
	for {
		rec, err := registry.Get(id)
		if err != nil || rec.ShimID != hello.ShimID || rec.ProcessEpoch != hello.ProcessEpoch {
			return nil // The attempt finds out what became of it.
		}
		if _, err = sessionshim.Observe(ctx, rec, sessionshim.KeepAliveOptions{}); !errors.Is(err, sessionshim.ErrKeepAliveUnobservable) {
			return nil
		}
		select {
		case <-time.After(sessionShimTurnAskPause):
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", errSessionShimSilent, err)
		}
	}
}

// fixedAttemptTurnLimit is how long one of policy's fixed attempts may wait for
// its turn. Nothing extends the shim's orphan deadline between fixed attempts, so
// only the part of it that the attempts themselves do not need is there to wait.
func (c SessionShimConfig) fixedAttemptTurnLimit(policy SessionShimReadoptionPolicy) time.Duration {
	deadline := c.orphanDeadlineOfResolvedConfig()
	spare := deadline - startupDeadlineReserve(deadline) - policy.WorstCaseWindow()
	return max(0, spare) / time.Duration(max(1, policy.Attempts))
}
