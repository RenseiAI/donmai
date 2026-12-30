package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// A stop has to be over before the service manager kills the daemon. launchd
// allows 60 seconds at most: it caps a longer ExitTimeOut. So a stop waits for
// the sessions this daemon runs directly, ends the rest itself, and leaves them
// time to record their final state. A longer wait belongs before the stop: Drain
// ends no session and has no limit.
const (
	// stopSessionWait is how long a stop lets sessions finish on their own. A
	// shorter drainTimeoutSeconds shortens it.
	stopSessionWait = 45 * time.Second
	// stopSessionGrace is the time from SIGTERM to SIGKILL for a session that is
	// still running then.
	stopSessionGrace = 10 * time.Second
	// stopSessionReap is the time for the killed sessions to be cleaned up.
	stopSessionReap = 2 * time.Second
	// stopRest is the time for the rest of a stop: poll loop, gateway, stores.
	stopRest = time.Second

	// StopTimeout bounds one stop attempt.
	StopTimeout = stopSessionWait + stopSessionGrace + stopSessionReap + stopRest
	// stopServerTimeout bounds closing the HTTP server after the stop.
	stopServerTimeout = 500 * time.Millisecond
)

// stopWindow is the session part of a stop. Tests shorten it.
type stopWindow struct{ wait, grace, reap, rest time.Duration }

func (d *Daemon) sessionStopWindow() stopWindow {
	w := stopWindow{wait: stopSessionWait, grace: stopSessionGrace, reap: stopSessionReap, rest: stopRest}
	if d.stopWindowOverride != nil {
		w = *d.stopWindowOverride
	}
	w.wait = min(w.wait, d.drainTimeout())
	return w
}

// waitUntil is the end of the wait for sessions in a stop that starts now. It
// is early enough to leave the sessions their whole grace before ctx ends.
func (w stopWindow) waitUntil(ctx context.Context, now time.Time) time.Time {
	until := now.Add(w.wait)
	if end, ok := ctx.Deadline(); ok {
		if latest := end.Add(-w.grace - w.reap - w.rest); latest.Before(until) {
			return latest
		}
	}
	return until
}

// graceWithin is the time from SIGTERM to SIGKILL when SIGTERM is sent now: the
// whole grace, or what ctx leaves for it. At least a quarter of a short rest is
// kept for the killed sessions to be cleaned up.
func (w stopWindow) graceWithin(ctx context.Context, now time.Time) time.Duration {
	end, ok := ctx.Deadline()
	if !ok {
		return w.grace
	}
	left := end.Sub(now)
	return max(min(w.grace, left-min(w.reap+w.rest, left/4)), sessionTerminationGrace)
}

// stopCallers holds the deadlines of the callers that wait for a stop now. One
// of them runs the stop and the others wait for it, so it has to be over at the
// earliest of their deadlines.
type stopCallers struct {
	mu     sync.Mutex
	ends   map[*time.Time]struct{}
	joined chan struct{} // closed when another caller joins
}

// join adds the deadline of ctx until leave is called. A deadline that is over
// is left out: no stop can keep it, and it must not cost the sessions their time.
func (c *stopCallers) join(ctx context.Context) (leave func()) {
	end, ok := ctx.Deadline()
	if !ok || ctx.Err() != nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ends == nil {
		c.ends = make(map[*time.Time]struct{})
	}
	c.ends[&end] = struct{}{}
	if c.joined != nil {
		close(c.joined)
		c.joined = nil
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.ends, &end)
	}
}

// within returns ctx with the earliest deadline of all callers, and a channel
// that is closed when another caller joins.
func (c *stopCallers) within(ctx context.Context) (context.Context, context.CancelFunc, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.joined == nil {
		c.joined = make(chan struct{})
	}
	var first *time.Time
	for end := range c.ends {
		if first == nil || end.Before(*first) {
			first = end
		}
	}
	if first == nil {
		return ctx, func() {}, c.joined
	}
	ctx, cancel := context.WithDeadline(ctx, *first)
	return ctx, cancel, c.joined
}

// StopDaemon stops the daemon and then closes the HTTP server. The server stays
// up while sessions finish, because they renew their credentials and report
// their final state through it, and because closing it first would wait for an
// open drain request.
//
// It takes at most StopTimeout and half a second for the server. A caller with
// cleanup of its own passes the time by which StopDaemon has to return, for
// example the time of the service manager's signal, plus the time the service
// manager allows, minus the cleanup that comes after. An earlier deadline
// shortens the wait for sessions first; they keep their time to record their
// final state unless the deadline is too short even for that. The zero time, or
// a later deadline, changes nothing. A call while another stop is waiting for
// sessions shortens that stop in the same way. The parameter is not a context because the
// one at hand in a signal handler has often been cancelled by the signal.
func (s *Server) StopDaemon(deadline time.Time) error {
	stopLimit, serverLimit := StopTimeout, stopServerTimeout
	if !deadline.IsZero() {
		left := time.Until(deadline)
		serverLimit = max(min(serverLimit, left/4), 0)
		stopLimit = min(stopLimit, left-serverLimit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopLimit)
	defer cancel()
	err := s.daemon.Stop(ctx)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), serverLimit)
	defer shutCancel()
	if shutErr := s.Shutdown(shutCtx); shutErr != nil && !errors.Is(shutErr, http.ErrServerClosed) {
		slog.Debug("daemon HTTP server did not close cleanly", "err", shutErr)
	}
	return err
}

// cutOutput ends the reading of output from sessions that have already exited,
// for good: the daemon is about to exit.
func (s *WorkerSpawner) cutOutput() {
	s.outputCutOnce.Do(func() { close(s.outputCut) })
}

// drainThenStop closes admission and waits until deadline for sessions to exit
// on their own. It then sends the rest SIGTERM; the reaper kills what still runs
// after the grace. It returns nil once every session is gone, so that the daemon
// does not exit before they are. ctx bounds the whole call. A caller that joins
// while it waits can shorten the wait and the grace.
func (s *WorkerSpawner) drainThenStop(ctx context.Context, deadline time.Time, w stopWindow, callers *stopCallers) error {
	var incomplete *DrainIncompleteError
	for {
		within, cancel, joined := callers.within(ctx)
		until := w.waitUntil(within, time.Now())
		if deadline.Before(until) {
			until = deadline
		}
		waitCtx, cancelWait := context.WithDeadline(within, until)
		go func() {
			select {
			case <-joined:
				cancelWait()
			case <-waitCtx.Done():
			}
		}()
		err := s.awaitDrained(waitCtx)
		again := errors.Is(waitCtx.Err(), context.Canceled) && ctx.Err() == nil
		cancelWait()
		cancel()
		if !errors.As(err, &incomplete) {
			return err
		}
		if !again {
			break
		}
	}
	soonest, cancelSoonest, _ := callers.within(ctx)
	defer cancelSoonest()
	grace := w.graceWithin(soonest, time.Now())
	slog.Info("daemon stop: ending the sessions that still run",
		"activeSessions", incomplete.ActiveSessions, "grace", grace.String())
	s.stopAllSessions(grace)
	reap := w.reap
	if end, ok := soonest.Deadline(); ok {
		reap = min(reap, time.Until(end)-grace)
	}
	// A helper that outlived its session can keep the session's output open.
	// The reaper would read on for up to pumpDrainGrace, past the end of the stop.
	cut := time.AfterFunc(grace+reap/2, s.cutOutput)
	defer cut.Stop()
	endCtx, cancelEnd := context.WithTimeout(ctx, grace+w.reap)
	defer cancelEnd()
	return s.awaitDrained(endCtx)
}

// errDaemonStopping refuses a lifecycle operation once a stop has begun.
var errDaemonStopping = errors.New("the daemon is stopping")

// shimReleaseWait bounds the wait for the shim event consumers when the daemon
// lets its shims go.
const shimReleaseWait = 5 * time.Second

// shimReleaseMinimum is the part of shimReleaseWait that a caller whose time is
// already used up still gets: consumers normally end at once.
const shimReleaseMinimum = 250 * time.Millisecond

// waitShimConsumersWithin is waitShimConsumers for at most limit, or until the
// deadline of ctx, but at least for shimReleaseMinimum.
func (d *Daemon) waitShimConsumersWithin(ctx context.Context, limit time.Duration) {
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end))
	}
	if ctx.Err() != nil {
		limit = 0
	}
	timer := time.NewTimer(max(limit, shimReleaseMinimum))
	defer timer.Stop()
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		d.waitShimConsumers()
	}()
	select {
	case <-joined:
	case <-timer.C:
		slog.Warn("daemon stop: a session event is still being recorded; not waiting for it")
	}
}
