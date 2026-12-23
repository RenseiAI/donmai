package daemon

import (
	"errors"
	"io/fs"
	"log/slog"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// The end of a connection and the end of a shim are seen apart: the shim's
// process, its record and the controller it still names all lag the socket.
// shimDropSettle is how long shimDropRecovers looks before it decides without a
// clear answer.
const (
	shimDropSettle = 2 * time.Second
	shimDropPoll   = 25 * time.Millisecond
)

// shimDropRecovers decides what a stream that ended for no known reason says
// about the session. The reason is no verdict: the session is taken back unless
// one of these is proven.
//
//   - The session is over: a tombstone, a withdrawn record, or the shim says so.
//   - The shim's process is gone and nothing answers at its socket. A shim that
//     answers is there, whatever the process table says.
//   - Another controller owns the shim: it is attached under a generation newer
//     than lost, and no rebind of this daemon is running.
//
// A registry that cannot be read proves nothing, so it is read again. Everything
// else, a shim that does not answer included, is tried again.
func (d *Daemon) shimDropRecovers(id sessionshim.Identity, lost *sessionshim.Controller) bool {
	registry, err := d.sessionShimRegistry()
	if err != nil {
		return true
	}
	ctx := d.shims.recoveryCtx
	hello := lost.Hello()
	key := shimIncarnation{identity: id, shimID: hello.ShimID, processEpoch: hello.ProcessEpoch}
	for deadline := time.Now().Add(shimDropSettle); ; {
		record, over, err := sessionShimStanding(registry, key)
		if over {
			return false
		}
		var seen shimwire.Hello
		if err == nil {
			seen, err = sessionshim.Observe(ctx, record, sessionshim.KeepAliveOptions{
				Timeout: shimDropSettle, ExpectedShimID: hello.ShimID, ExpectedProcessEpoch: hello.ProcessEpoch,
			})
			// A timeout or a strange socket is not silence.
			deaf := errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist)
			if deaf && d.sessionShimProcessGone(key, record, "connection loss") {
				return false
			}
		}
		if err == nil && seen.Phase == shimwire.PhaseExited {
			return false
		}
		otherOwner := err == nil && seen.Phase == shimwire.PhaseRunning && seen.Generation > lost.Generation()
		if err == nil && !otherOwner {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if !time.Now().Before(deadline) {
			if otherOwner && !d.sessionShimRecoveryRunning(id) {
				slog.Warn("session shim: another controller owns the session; not taking it back",
					"session", id.String(), "generation", uint64(lost.Generation()), "ownerGeneration", uint64(seen.Generation))
				return false
			}
			return true
		}
		select {
		case <-time.After(shimDropPoll):
		case <-ctx.Done():
			return false
		}
	}
}

// sessionShimRecoveryRunning reports whether an attempt or a rebind of this
// daemon is in flight for id.
func (d *Daemon) sessionShimRecoveryRunning(id sessionshim.Identity) bool {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.recoveryClaims[id] != nil
}

// sessionShimStanding reads what the registry says about one incarnation: its
// live record, or that it is over. Only a read that succeeds says so. With an
// error nothing is known, and over is false.
func sessionShimStanding(registry *sessionshim.Registry, key shimIncarnation) (record sessionshim.Record, over bool, err error) {
	if _, err := registry.GetTombstoneIncarnation(key.identity, key.shimID, key.processEpoch); err == nil {
		return sessionshim.Record{}, true, nil
	}
	entries, err := registry.Scan()
	if err != nil {
		return sessionshim.Record{}, false, err
	}
	for _, entry := range entries {
		switch {
		case entry.Err != nil:
			if entry.Name == key.identity.RecordName() {
				err = entry.Err
			}
		case entry.Record.Identity() == key.identity && entry.Record.ShimID == key.shimID && entry.Record.ProcessEpoch == key.processEpoch:
			return entry.Record, false, nil
		}
	}
	return sessionshim.Record{}, err == nil, err
}
