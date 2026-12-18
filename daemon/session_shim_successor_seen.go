package daemon

// session_shim_successor_seen.go — the first sighting of a shim that predates
// successor holds, shared by every successor on the host.
//
// A shim that predates holds reports no orphanedSince and enforces no hold
// ceiling, so the daemon bounds it. The bound must survive the daemon: a
// successor that reaches the ceiling fails startup and is restarted, and a
// restarted successor that measured from its own first sighting would grant a
// fresh ceiling every time. The earliest sighting of each shim incarnation is
// therefore kept in a small file under the registry directory; the first
// writer wins, so the earliest sighting is the one every successor reads.
//
// The files hold one timestamp and nothing else (registry safety: no secret),
// live in a mode-0700 subdirectory the registry's own scans skip, and are
// pruned once their incarnation is no longer in the registry.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

const (
	sessionShimSeenDir    = "successor-seen"
	sessionShimSeenSuffix = ".seen"
)

func sessionShimSeenName(rec sessionshim.Record) string {
	sum := sha256.Sum256([]byte(rec.OrgID + "\x00" + rec.SessionID + "\x00" + rec.ShimID + "\x00" +
		strconv.FormatUint(rec.ProcessEpoch, 10)))
	return hex.EncodeToString(sum[:16]) + sessionShimSeenSuffix
}

func (h *sessionShimSuccessorHold) seenDir() (string, error) {
	if h.registry == nil {
		return "", errors.New("no registry")
	}
	dir := filepath.Join(h.registry.Dir(), sessionShimSeenDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	return dir, nil
}

// legacyFirstSeen returns the earliest instant any successor saw this shim
// incarnation, recording now when none has.
func (h *sessionShimSuccessorHold) legacyFirstSeen(rec sessionshim.Record) (time.Time, error) {
	dir, err := h.seenDir()
	if err != nil {
		return time.Time{}, err
	}
	path := filepath.Join(dir, sessionShimSeenName(rec))
	now := h.d.shimNow()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: path is derived from a hash under the registry directory
	if err == nil {
		_, werr := f.WriteString(strconv.FormatInt(now.UnixNano(), 10))
		cerr := f.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(path)
			return time.Time{}, fmt.Errorf("write %s: %w", path, errors.Join(werr, cerr))
		}
		return now, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return time.Time{}, fmt.Errorf("create %s: %w", path, err)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: path is derived from a hash under the registry directory
	if err != nil {
		return time.Time{}, fmt.Errorf("read %s: %w", path, err)
	}
	nanos, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return time.Unix(0, nanos), nil
}

// pruneLegacyFirstSeen removes sightings of incarnations no longer in the
// registry. Best effort.
func (h *sessionShimSuccessorHold) pruneLegacyFirstSeen(records []sessionshim.Record) {
	if h.registry == nil {
		return
	}
	dir := filepath.Join(h.registry.Dir(), sessionShimSeenDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	live := make(map[string]struct{}, len(records))
	for _, rec := range records {
		live[sessionShimSeenName(rec)] = struct{}{}
	}
	for _, entry := range entries {
		if _, ok := live[entry.Name()]; ok || !strings.HasSuffix(entry.Name(), sessionShimSeenSuffix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("session shim: prune a successor sighting", "error", err)
		}
	}
}
