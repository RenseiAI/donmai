package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// yamlWatchInterval is how often startYamlWatcher looks at the config file. An
// edit takes effect after one to two intervals.
const yamlWatchInterval = 250 * time.Millisecond

// startYamlWatcher watches the daemon's config file for direct edits and
// hot-reloads `projects[]` into the running daemon (in-memory config +
// spawner allowlist). The heartbeat goroutine's GetAllowlist callback
// then picks up the new entries on the next beat, which lets the
// platform emit a daemon.allowlist.reported audit event without operator
// action.
//
// Phase 3b of platform/runs/2026-05-18-daemon-config-sync-DESIGN.md.
//
// It looks at the file at an interval instead of subscribing to the kernel's
// change events. On macOS the event library closed a file descriptor twice when
// it was closed during a change, and the second close could hit any file or
// socket the daemon had just opened under the same number.
//
// A changed file is loaded once two looks in a row find it the same, so that the
// steps of one save (editors write, rename and chmod) cause one reload. A look
// follows symbolic links.
//
// Echo suppression:
//   - The daemon's own mutation-apply path (mutation_apply.go) writes the
//     yaml then calls SetProjects on the spawner; the in-memory config is
//     already updated. The watcher's reload reads the same content back
//     and finds no diff to apply, so the cost is one file read per write.
//     No timestamp/checksum gate needed.
//
// Lifecycle:
//   - Returns a stop function the caller invokes during Daemon.Stop. It does not
//     wait for a reload that is already running.
//   - Errors during initial setup are returned synchronously; a file that is
//     missing or cannot be loaded is logged at WARN, and the daemon keeps the
//     config it has.
func startYamlWatcher(
	ctx context.Context,
	configPath string,
	onChange func(*Config),
) (stop func(), err error) {
	if configPath == "" {
		return nil, errors.New("yaml-watcher: configPath empty")
	}
	absPath, err := filepath.Abs(configPath)
	if err != nil {
		return nil, err
	}

	// Best-effort: confirm the file exists at startup so a misconfigured
	// path fails loudly rather than silently never firing.
	loaded, statErr := os.Stat(absPath)
	if statErr != nil {
		slog.Warn("[yaml-watcher] config path missing at startup",
			"path", absPath, "err", statErr.Error())
	}

	reload := func() {
		cfg, err := LoadConfig(absPath)
		if err != nil {
			slog.Warn("[yaml-watcher] reload failed",
				"path", configPath, "err", err.Error())
			return
		}
		if cfg == nil {
			// File deleted while we were watching. Don't push an empty
			// config — leave the daemon's in-memory state intact and
			// let the next operator action restore the file.
			slog.Warn("[yaml-watcher] config missing", "path", configPath)
			return
		}
		onChange(cfg)
	}

	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		ticker := time.NewTicker(yamlWatchInterval)
		defer ticker.Stop()
		previous := loaded
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if ctx.Err() != nil {
				return
			}
			// A file that cannot be looked at counts as missing: loading it
			// reports the reason once.
			current, _ := os.Stat(absPath)
			settled := sameFileVersion(current, previous)
			previous = current
			if !settled || sameFileVersion(current, loaded) {
				continue
			}
			// What was seen before the load counts as loaded, so an edit during
			// the load is noticed at the next look.
			loaded = current
			reload()
		}
	}()
	return cancel, nil
}

// sameFileVersion reports whether two looks at a path found the same content, as
// far as the file's identity, size and modification time tell. A nil look found
// no file.
func sameFileVersion(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
