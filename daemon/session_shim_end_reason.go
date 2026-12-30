package daemon

import (
	"cmp"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
)

// When this daemon ends a session it only held, nobody is connected to that
// session, so the person it belongs to sees it stop without a word. The reason
// is therefore kept in a small file beside the registry, where it outlives both
// the shim and this daemon. It is shown in the local diagnostics, and it goes out
// with the session's terminal evidence (SessionShimTerminalEvidence.EndReason)
// once a setup delivers that. The tombstone itself cannot carry it: released
// daemons refuse a tombstone with a field they do not know.

const (
	sessionShimEndReasonDir    = "end-reasons"
	sessionShimEndReasonSuffix = ".json"
	sessionShimEndReasonKept   = 7 * 24 * time.Hour
	sessionShimEndReasonsShown = 50
)

type sessionShimEndReason struct {
	OrgID           string `json:"orgId"`
	SessionID       string `json:"sessionId"`
	ShimID          string `json:"shimId"`
	ProcessEpoch    uint64 `json:"processEpoch"`
	Reason          string `json:"reason"`
	EndedAtUnixNano int64  `json:"endedAt"`
}

func sessionShimEndReasonPath(registryDir string, rec sessionshim.Record) string {
	name := strings.TrimSuffix(sessionShimSeenName(rec), sessionShimSeenSuffix) + sessionShimEndReasonSuffix
	return filepath.Join(registryDir, sessionShimEndReasonDir, name)
}

// cancelHeld ends one held session and records why. The reason is written first,
// so that it is there when the end is noticed.
func (h *sessionShimSuccessorHold) cancelHeld(rec sessionshim.Record, generation uint64, reason string) error {
	dir := h.cfg.RegistryDir
	if h.registry != nil {
		dir = h.registry.Dir()
	}
	path := sessionShimEndReasonPath(dir, rec)
	earlier, _ := os.ReadFile(path) //nolint:gosec // G304: the path is under the registry directory
	raw, err := json.Marshal(sessionShimEndReason{
		OrgID: rec.OrgID, SessionID: rec.SessionID, ShimID: rec.ShimID, ProcessEpoch: rec.ProcessEpoch,
		Reason: reason, EndedAtUnixNano: h.d.shimNow().UnixNano(),
	})
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, raw, 0o600)
	}
	if err != nil {
		slog.Warn("session shim: record why a held session ends", "session", rec.Identity().String(), "error", err)
	}
	ctx, cancel := h.d.sessionShimHoldContext()
	defer cancel()
	opts := h.options(rec)
	opts.HolderGeneration, opts.Reason = generation, reason
	if _, err := sessionshim.CancelHeldOrphan(ctx, rec, opts); err != nil {
		// This attempt may not have ended it, but an earlier one with a reason of
		// its own may have: that shim refuses everything while it ends, and does
		// not answer once it is gone.
		refused := errors.Is(err, sessionshim.ErrHoldSuperseded) || errors.Is(err, sessionshim.ErrKeepAliveRefused)
		if len(earlier) > 0 {
			if err := os.WriteFile(path, earlier, 0o600); err != nil { //nolint:gosec // G703: the same path as above
				slog.Warn("session shim: restore why a held session ended", "session", rec.Identity().String(), "error", err)
			}
		} else if refused {
			_ = os.Remove(path)
		}
		return err
	}
	h.d.shims.mu.Lock()
	h.d.shims.endedHolds[sessionShimRecordIncarnation(rec)] = struct{}{}
	h.d.shims.mu.Unlock()
	return nil
}

func sessionShimRecordIncarnation(rec sessionshim.Record) shimIncarnation {
	return shimIncarnation{identity: rec.Identity(), shimID: rec.ShimID, processEpoch: rec.ProcessEpoch}
}

func readSessionShimEndReason(path string) (sessionShimEndReason, bool) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is under the registry directory
	if err != nil {
		return sessionShimEndReason{}, false
	}
	var ended sessionShimEndReason
	if err := json.Unmarshal(raw, &ended); err != nil || ended.Reason == "" {
		return sessionShimEndReason{}, false
	}
	return ended, true
}

// sessionShimEndReason returns why this host ended tombstone's session while it
// was only held, or "" when it did not.
func (d *Daemon) sessionShimEndReason(tombstone sessionshim.Tombstone) string {
	ended, _ := readSessionShimEndReason(sessionShimEndReasonPath(d.sessionShimEndReasonsRegistry(), sessionshim.Record{
		OrgID: tombstone.OrgID, SessionID: tombstone.SessionID,
		ShimID: tombstone.ShimID, ProcessEpoch: tombstone.ProcessEpoch,
	}))
	return ended.Reason
}

// sessionShimEndReasonsRegistry is the registry directory of the setup in effect
// or, while there is none, of the one the options announce.
func (d *Daemon) sessionShimEndReasonsRegistry() string {
	if declared := d.opts.SessionShimPendingSetup; declared != nil && !d.sessionShimEnabled() {
		return resolveSessionShimConfig(SessionShimConfig{RegistryDir: declared.RegistryDir}).RegistryDir
	}
	return d.sessionShimConfig().RegistryDir
}

// endedSessionShims lists the sessions this host ended while they were only
// held, newest first.
func (d *Daemon) endedSessionShims() []afclient.DaemonSessionShimEnded {
	dir := filepath.Join(d.sessionShimEndReasonsRegistry(), sessionShimEndReasonDir)
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var ended []sessionShimEndReason
	for _, file := range files {
		// A session that is still held or served did not end: its shim has not
		// answered the attempt.
		if one, ok := readSessionShimEndReason(filepath.Join(dir, file.Name())); ok && !d.sessionShimPresent(one) {
			ended = append(ended, one)
		}
	}
	slices.SortFunc(ended, func(a, b sessionShimEndReason) int { return cmp.Compare(b.EndedAtUnixNano, a.EndedAtUnixNano) })
	out := make([]afclient.DaemonSessionShimEnded, 0, min(len(ended), sessionShimEndReasonsShown))
	for _, one := range ended[:cap(out)] {
		out = append(out, afclient.DaemonSessionShimEnded{
			OrgID: one.OrgID, SessionID: one.SessionID, Reason: one.Reason,
			EndedAt: time.Unix(0, one.EndedAtUnixNano).UTC().Format(time.RFC3339Nano),
		})
	}
	return out
}

// sessionShimPresent reports whether this daemon holds or serves the shim ended
// names.
func (d *Daemon) sessionShimPresent(ended sessionShimEndReason) bool {
	id := sessionshim.Identity{OrgID: ended.OrgID, SessionID: ended.SessionID}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	held, holding := d.shims.pendingHolds[id]
	served, serving := d.shims.adopted[id]
	return holding && held.record.ShimID == ended.ShimID || serving && served.shimID == ended.ShimID
}

// forgetSessionShimEndReasons removes the reasons of sessions this daemon has
// adopted: an attempt to end them did not reach their shims.
func forgetSessionShimEndReasons(registryDir string, adopted map[sessionshim.Identity]adoptedShim) {
	for id, entry := range adopted {
		_ = os.Remove(sessionShimEndReasonPath(registryDir, sessionshim.Record{
			OrgID: id.OrgID, SessionID: id.SessionID,
			ShimID: entry.shimID, ProcessEpoch: entry.controller.Hello().ProcessEpoch,
		}))
	}
}

// pruneSessionShimEndReasons removes reasons nobody has asked for in a week.
func pruneSessionShimEndReasons(registryDir string, now time.Time) {
	dir := filepath.Join(registryDir, sessionShimEndReasonDir)
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, file := range files {
		if info, err := file.Info(); err == nil && now.Sub(info.ModTime()) > sessionShimEndReasonKept {
			_ = os.Remove(filepath.Join(dir, file.Name()))
		}
	}
}
