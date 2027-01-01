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
	// These flags deliberately reset on restart. Current children have their
	// own end event. Older servers get retries only on ordinary registrations.
	current bool
	sent    bool
}

type directSessions struct {
	mu      sync.Mutex
	path    string
	workers map[string]directWorker
	alive   func(sessionshim.ProcessIdentity) (bool, error)
}

// Detect damage even when a changed PID or timestamp is still valid JSON.
type directSessionFile struct {
	Workers  json.RawMessage `json:"workers"`
	Checksum uint32          `json:"checksum"`
}

const maxDirectSessionBytes = 4 << 20

func loadDirectSessions(path string) *directSessions {
	l := &directSessions{path: path, workers: make(map[string]directWorker), alive: sessionshim.ProcessIdentity.Alive}
	root, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return l
	}
	if err != nil {
		slog.Warn("cannot open direct session directory", "err", err)
		return nil
	}
	defer func() { _ = root.Close() }()
	data, info, err := readPackageRegular(root, filepath.Base(path), maxDirectSessionBytes)
	if errors.Is(err, os.ErrNotExist) {
		return l
	}
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		slog.Warn("cannot read private direct session list", "err", err)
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

func (l *directSessions) saveLocked() error {
	workers, err := json.Marshal(l.workers)
	if err != nil {
		return err
	}
	b, err := json.Marshal(directSessionFile{workers, crc32.ChecksumIEEE(workers)})
	if err != nil {
		return err
	}
	if len(b) > maxDirectSessionBytes {
		return errors.New("direct session list too large")
	}
	return durableAtomicReplace(filepath.Dir(l.path), filepath.Base(l.path), b, 0o600)
}

func (l *directSessions) begin(id string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.workers[id]; exists {
		return fmt.Errorf("direct session %q still pending", id)
	}
	l.workers[id] = directWorker{current: true}
	if err := l.saveLocked(); err != nil {
		delete(l.workers, id)
		return fmt.Errorf("record direct session: %w", err)
	}
	return nil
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
	l.mu.Lock()
	defer l.mu.Unlock()
	l.workers[id] = directWorker{ProcessIdentity: p, current: true}
	if err := l.saveLocked(); err != nil {
		slog.Warn("cannot persist direct worker identity", "err", err)
	}
}

func (l *directSessions) ended(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.workers, id)
	if err := l.saveLocked(); err != nil {
		slog.Warn("cannot remove ended direct session", "err", err)
	}
}

// pending also reports whether any unsent identity needs another check.
// Never infer death from a failed probe or the pre-launch placeholder.
func (l *directSessions) pending(unsentOnly bool) (dead []DeadSession, watch bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, w := range l.workers {
		if (unsentOnly && w.sent) || id == "" || w.current || w.PID <= 0 || w.StartedAt <= 0 {
			continue
		}
		watch = watch || !w.sent
		if alive, err := l.alive(w.ProcessIdentity); err == nil && !alive {
			dead = append(dead, DeadSession{id, time.Unix(0, w.StartedAt).UTC()})
		}
	}
	return dead, watch
}

func (l *directSessions) delivered(batch []DeadSession, accepted []string) {
	if len(batch) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	changed := false
	for _, d := range batch {
		w, ok := l.workers[d.SessionID]
		if !ok || w.current || w.StartedAt != d.StartedAt.UnixNano() {
			continue
		}
		if slices.Contains(accepted, d.SessionID) {
			delete(l.workers, d.SessionID)
			changed = true
		} else {
			// An absent field means the peer may predate this protocol.
			w.sent = accepted == nil
			l.workers[d.SessionID] = w
		}
	}
	if changed {
		if err := l.saveLocked(); err != nil {
			slog.Warn("cannot persist direct session acknowledgements", "err", err)
		}
	}
}

func (l *directSessions) monitor(ctx context.Context, r *CredentialRefresher) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		dead, watch := l.pending(true)
		if !watch {
			return
		}
		if len(dead) > 0 {
			select {
			case <-ctx.Done():
				return
			case <-r.RequestReregister(ctx):
			}
		}
	}
}
