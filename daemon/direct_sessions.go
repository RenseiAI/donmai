package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// DeadSession identifies the original direct worker by its OS start time.
type DeadSession struct {
	SessionID string    `json:"sessionId"`
	StartedAt time.Time `json:"startedAt"`
}

type directWorker struct {
	sessionshim.ProcessIdentity
	// Neither flag is saved. A session of this daemon has its own end event, and
	// a report that arrived is not repeated before the next start.
	current bool
	sent    bool
}

type directSessions struct {
	path  string
	alive func(sessionshim.ProcessIdentity) (bool, error)
	write func([]byte) error

	saveMu sync.Mutex // one write at a time; taken before mu

	mu      sync.Mutex
	workers map[string]directWorker
	dirty   bool // workers differ from the file
}

// deadReport is the part of one registration that names dead sessions.
type deadReport struct {
	sessions []DeadSession
	arrived  bool // the orchestrator answered 2xx
	accepted []string
}

// Detect damage even when a changed PID or timestamp is still valid JSON.
type directSessionFile struct {
	Workers  json.RawMessage `json:"workers"`
	Checksum uint32          `json:"checksum"`
}

const maxDirectSessionBytes = 4 << 20

// loadDirectSessions returns nil when the file cannot be read or other users
// can open it. Then this daemon records and reports nothing, and the file stays
// as it is until somebody repairs it.
func loadDirectSessions(path string) *directSessions {
	l := &directSessions{path: path, workers: make(map[string]directWorker), alive: sessionshim.ProcessIdentity.Alive}
	l.write = func(b []byte) error {
		return durableAtomicReplace(filepath.Dir(path), filepath.Base(path), b, 0o600)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return l
	}
	if err != nil {
		slog.Warn("cannot open direct session directory", "err", err)
		return nil
	}
	defer func() { _ = root.Close() }()
	// A crash during a save leaves its temporary file. A later host with the
	// same process number could not write until that file is gone.
	_ = root.Remove(fmt.Sprintf("%s.tmp-%d", filepath.Base(path), os.Getpid()))
	data, info, err := readPackageRegular(root, filepath.Base(path), maxDirectSessionBytes)
	if errors.Is(err, os.ErrNotExist) {
		return l
	}
	if err == nil && info.Mode().Perm()&0o077 != 0 {
		err = fmt.Errorf("mode %#o lets other users in, want 0600", info.Mode().Perm())
	}
	if err != nil {
		slog.Warn("cannot read private direct session list", "path", path, "err", err)
		return nil
	}
	var file directSessionFile
	var workers map[string]directWorker
	if json.Unmarshal(data, &file) != nil || crc32.ChecksumIEEE(file.Workers) != file.Checksum ||
		json.Unmarshal(file.Workers, &workers) != nil || workers == nil {
		slog.Warn("damaged direct session list")
		return l
	}
	l.workers = workers
	return l
}

// save writes the newest state of the list if the file does not hold it yet.
// The list is bookkeeping: a failed write costs at most a later report or a
// needless one, and never stops a session.
func (l *directSessions) save() {
	if l == nil {
		return
	}
	l.saveMu.Lock()
	defer l.saveMu.Unlock()
	l.mu.Lock()
	dirty := l.dirty
	l.dirty = false
	workers, err := json.Marshal(l.workers)
	l.mu.Unlock()
	if !dirty {
		return
	}
	var b []byte
	if err == nil {
		b, err = json.Marshal(directSessionFile{workers, crc32.ChecksumIEEE(workers)})
	}
	if err == nil && len(b) > maxDirectSessionBytes {
		err = errors.New("direct session list too large")
	}
	if err == nil {
		err = l.write(b)
	}
	if err != nil {
		l.mu.Lock()
		l.dirty = true
		l.mu.Unlock()
		slog.Warn("cannot save direct session list", "err", err)
	}
}

func (l *directSessions) set(id string, w directWorker) {
	l.mu.Lock()
	l.workers[id] = w
	l.dirty = true
	l.mu.Unlock()
	l.save()
}

// begin records a session before its process starts. It replaces an entry an
// earlier daemon left for the same session.
func (l *directSessions) begin(id string) {
	if l != nil {
		l.set(id, directWorker{current: true})
	}
}

func (l *directSessions) started(id string, pid int) {
	if l == nil {
		return
	}
	p, err := sessionshim.ProcessIdentityFor(pid)
	if err != nil {
		slog.Warn("direct worker identity unavailable", "err", err)
		return
	}
	l.set(id, directWorker{ProcessIdentity: p, current: true})
}

// forget drops the entry in memory only; the caller saves.
func (l *directSessions) forget(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.workers[id]; ok {
		delete(l.workers, id)
		l.dirty = true
	}
}

func (l *directSessions) ended(id string) {
	l.forget(id)
	l.save()
}

// pending returns the dead sessions of an earlier daemon that no report has
// delivered yet, and whether any entry still has to be watched. Never infer
// death from a failed probe or from an entry without a process.
func (l *directSessions) pending() (dead []DeadSession, watch bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, w := range l.workers {
		if w.sent || id == "" || w.current || w.PID <= 0 || w.StartedAt <= 0 {
			continue
		}
		watch = true
		if alive, err := l.alive(w.ProcessIdentity); err == nil && !alive {
			dead = append(dead, DeadSession{id, time.Unix(0, w.StartedAt).UTC()})
		}
	}
	return dead, watch
}

// delivered settles a report that arrived. Accepted entries leave the list, the
// others wait for the next start. An answer names only session IDs, so the start
// time decides whether an entry is still the one that was reported. It changes
// the list in memory only; the caller saves.
func (l *directSessions) delivered(report *deadReport) {
	l.mu.Lock()
	for _, d := range report.sessions {
		w, ok := l.workers[d.SessionID]
		if !ok || w.current || w.StartedAt != d.StartedAt.UnixNano() {
			continue
		}
		if slices.Contains(report.accepted, d.SessionID) {
			delete(l.workers, d.SessionID)
			l.dirty = true
		} else {
			w.sent = true
			l.workers[d.SessionID] = w
		}
	}
	l.mu.Unlock()
}

// monitor reports the dead sessions of an earlier daemon until none is left to
// watch or ctx ends. Each report is a full registration of its own, so two are
// at least the floor between full registrations apart. Sessions that end in
// between go together. A failed report changes nothing and is repeated. A step
// that needs the identity goes first: the report waits for the next check.
func (l *directSessions) monitor(ctx context.Context, r *CredentialRefresher, identityUse *sync.RWMutex) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		dead, watch := l.pending()
		if !watch {
			return
		}
		if len(dead) == 0 || time.Now().Before(next) || !identityUse.TryLock() {
			continue
		}
		report := &deadReport{sessions: dead}
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := r.reregister(callCtx, "dead-sessions", report)
		cancel()
		identityUse.Unlock()
		if report.arrived {
			l.delivered(report)
			// In the background: a stop waits for the watcher, and a hanging disk
			// must not fail it.
			go l.save()
		}
		if err != nil && ctx.Err() == nil {
			// The error may include an upstream body. Keep it out of the log.
			slog.Warn("cannot report dead sessions", "errorType", fmt.Sprintf("%T", err))
		}
		r.mu.Lock()
		pause := minReregisterInterval(r.opts.Registration)
		r.mu.Unlock()
		next = time.Now().Add(pause)
	}
}
