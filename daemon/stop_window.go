package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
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

	// StopTimeout bounds one stop attempt.
	StopTimeout = stopSessionWait + stopSessionGrace + stopSessionReap + time.Second
	// stopServerTimeout bounds closing the HTTP server after the stop.
	stopServerTimeout = 500 * time.Millisecond
)

// stopWindow is the session part of a stop. Tests shorten it.
type stopWindow struct{ wait, grace, reap time.Duration }

func (d *Daemon) sessionStopWindow() stopWindow {
	w := stopWindow{wait: stopSessionWait, grace: stopSessionGrace, reap: stopSessionReap}
	if d.stopWindowOverride != nil {
		w = *d.stopWindowOverride
	}
	w.wait = min(w.wait, d.drainTimeout())
	return w
}

// StopDaemon stops the daemon within StopTimeout and then closes the HTTP
// server. The server stays up while sessions finish, because they renew their
// credentials and report their final state through it, and because closing it
// first would wait for an open drain request.
func (s *Server) StopDaemon() error {
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	err := s.daemon.Stop(ctx)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), stopServerTimeout)
	defer shutCancel()
	if shutErr := s.Shutdown(shutCtx); shutErr != nil && !errors.Is(shutErr, http.ErrServerClosed) {
		slog.Debug("daemon HTTP server did not close cleanly", "err", shutErr)
	}
	return err
}

// drainThenStop closes admission and waits until deadline for sessions to exit
// on their own. It then sends the rest SIGTERM; the reaper kills what still runs
// after the grace. It returns nil once every session is gone, so that the daemon
// does not exit before they are. ctx bounds the whole call.
func (s *WorkerSpawner) drainThenStop(ctx context.Context, deadline time.Time, w stopWindow) error {
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	err := s.awaitDrained(waitCtx)
	cancelWait()
	var incomplete *DrainIncompleteError
	if !errors.As(err, &incomplete) {
		return err
	}
	slog.Info("daemon stop: ending the sessions that still run",
		"activeSessions", incomplete.ActiveSessions, "grace", w.grace.String())
	s.stopAllSessions(w.grace)
	endCtx, cancelEnd := context.WithTimeout(ctx, w.grace+w.reap)
	defer cancelEnd()
	return s.awaitDrained(endCtx)
}
