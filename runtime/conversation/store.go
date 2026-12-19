package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	recordFileName = "record.json"
	// retainedDirName holds the retained copy of a session's conversation.
	retainedDirName = "state"
	// stagedDirName holds the copy a successor resumes from.
	stagedDirName = "staged"
	dirMode       = 0o700
	fileMode      = 0o600
)

// ErrInvalidSessionID refuses a session id that is not a plain path
// segment.
var ErrInvalidSessionID = errors.New("conversation: invalid session id")

// Store keeps one directory per session under root:
//
//	<root>/<session-id>/record.json          the Record
//	<root>/<session-id>/launch-receipt.json  launch-time identity receipt + locator
//	<root>/<session-id>/state/               the retained conversation copy
//	<root>/<session-id>/staged/              a copy staged for this session to resume from
//
// Every method is safe for concurrent use within one process.
type Store struct {
	root string
	mu   sync.Mutex
}

// NewStore returns a store rooted at root. The directory is created lazily.
func NewStore(root string) *Store { return &Store{root: root} }

// Root returns the store's root directory.
func (s *Store) Root() string { return s.root }

// sessionIDPattern is the shape of a session id the store accepts as a
// directory name: one path element of letters, digits, '.', '_' and '-'.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

func (s *Store) sessionDir(id string) (string, error) {
	if !sessionIDPattern.MatchString(id) || strings.Contains(id, "..") {
		return "", ErrInvalidSessionID
	}
	return filepath.Join(s.root, id), nil
}

// RetainedPath is where a session's retained conversation copy lives.
func (s *Store) RetainedPath(id string) (string, error) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, retainedDirName), nil
}

// Get reads a session's record. found is false when none exists.
func (s *Store) Get(id string) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked(id)
}

func (s *Store) getLocked(id string) (Record, bool, error) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return Record{}, false, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, recordFileName)) //nolint:gosec // G304: dir is this store's own root joined with a validated session id.
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("conversation: read record: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, false, fmt.Errorf("conversation: decode record: %w", err)
	}
	return rec, true, nil
}

func (s *Store) putLocked(rec Record) error {
	dir, err := s.sessionDir(rec.SessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("conversation: create session dir: %w", err)
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("conversation: encode record: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return fmt.Errorf("conversation: write record: %w", err)
	}
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("conversation: write record: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, recordFileName)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("conversation: publish record: %w", err)
	}
	return nil
}

// Capture records (or refreshes) what a running session reported. A
// capture after the session ended is refused: the end froze the record.
func (s *Store) Capture(id string, c Capture, now time.Time) (Record, error) {
	if err := c.Validate(); err != nil {
		return Record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil {
		return Record{}, err
	}
	if found && rec.Ended() {
		return Record{}, fmt.Errorf("conversation: session %s already ended", id)
	}
	if !found {
		rec = Record{SessionID: id, CapturedAt: now}
	}
	prev := rec.Capture
	rec.Capture = c
	if rec.HarnessPID == 0 {
		// A later capture that learned no process keeps the earlier one.
		rec.HarnessPID, rec.HarnessStartedAt = prev.HarnessPID, prev.HarnessStartedAt
		rec.HarnessStartTicks, rec.HarnessBootID = prev.HarnessStartTicks, prev.HarnessBootID
	}
	return rec, s.putLocked(rec)
}

// Finalize closes a session's record: it copies the harness conversation
// into retention, deletes the declared credential files from the harness
// state location, and stamps the end and the retention deadline. It is
// idempotent: a record that already ended is returned unchanged. A session
// with no record has nothing to retain and returns found=false.
func (s *Store) Finalize(id, status, reason string, now time.Time, retention time.Duration) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil || !found {
		return rec, found, err
	}
	if rec.Ended() {
		return rec, true, nil
	}
	retained, rerr := s.retainLocked(rec)
	rec.RetainedFiles = retained
	rec.Retained = retained > 0
	// A record that names no account yet (an adopted or pre-ship home)
	// takes it from the login file in its own state location, and that is
	// recorded durably BEFORE the file is deleted: once it is gone the
	// account can never be proven again.
	if !rec.Credential.Known() && len(rec.CredentialFiles) > 0 {
		if cred := StateCredential(rec.Capture); cred.Known() {
			rec.Credential = cred
			if err := s.putLocked(rec); err != nil {
				return rec, true, err
			}
		}
	}
	// Credentials go whether or not the copy succeeded: a credential is
	// never kept for the sake of a conversation.
	deleted, derr := deleteCredentialFiles(rec.Capture)
	rec.CredentialsDeleted = deleted
	end := now
	until := now.Add(retention)
	rec.EndedAt, rec.EndStatus, rec.EndReason, rec.RetainUntil = &end, status, reason, &until
	if err := s.putLocked(rec); err != nil {
		return rec, true, err
	}
	return rec, true, errors.Join(rerr, derr)
}

// retainLocked copies the conversation named by rec into the session's
// retention directory and reports how many files it copied.
func (s *Store) retainLocked(rec Record) (int, error) {
	dst, err := s.RetainedPath(rec.SessionID)
	if err != nil {
		return 0, err
	}
	if err := os.RemoveAll(dst); err != nil {
		return 0, fmt.Errorf("conversation: reset retained copy: %w", err)
	}
	files, err := conversationFiles(rec.Capture)
	if err != nil {
		return 0, err
	}
	copied := 0
	for _, f := range files {
		if err := copyFile(f.src, filepath.Join(dst, f.rel)); err != nil {
			return copied, err
		}
		copied++
	}
	return copied, nil
}

type stateFile struct{ src, rel string }

// conversationFiles lists the harness files that make up the conversation,
// each with its path relative to the retained copy's root. The retained
// copy mirrors the harness's own layout below the state location, so a
// successor stages it back byte for byte.
func conversationFiles(c Capture) ([]stateFile, error) {
	var out []stateFile
	add := func(path string) error {
		rel, err := filepath.Rel(c.StatePath, path)
		if err != nil {
			return fmt.Errorf("conversation: relative path: %w", err)
		}
		for _, cred := range c.CredentialFiles {
			if filepath.Clean(cred) == filepath.Clean(path) {
				return nil
			}
		}
		out = append(out, stateFile{src: path, rel: rel})
		return nil
	}
	switch c.StateKind {
	case StateKindCodexHome:
		// Only the rollout files of this thread: an ambient home holds every
		// other conversation too, and none of them is this session's.
		root := filepath.Join(c.StatePath, "sessions")
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.Type().IsRegular() && strings.Contains(d.Name(), c.ConversationID) {
				return add(path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("conversation: list codex rollouts: %w", err)
		}
	case StateKindClaudeConfig:
		projects := filepath.Join(c.StatePath, "projects")
		entries, err := os.ReadDir(projects)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("conversation: list claude projects: %w", err)
		}
		for _, project := range entries {
			if !project.IsDir() {
				continue
			}
			transcript := filepath.Join(projects, project.Name(), c.ConversationID+".jsonl")
			if info, err := os.Lstat(transcript); err == nil && info.Mode().IsRegular() {
				if err := add(transcript); err != nil {
					return nil, err
				}
			}
			side := filepath.Join(projects, project.Name(), c.ConversationID)
			_ = filepath.WalkDir(side, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil //nolint:nilerr // an absent sidechain directory is normal
				}
				if d.Type().IsRegular() {
					return add(path)
				}
				return nil
			})
		}
	}
	return out, nil
}

// deleteCredentialFiles removes the capture's declared credential files and
// reports which ones it removed.
func deleteCredentialFiles(c Capture) ([]string, error) {
	var deleted []string
	var errs []error
	for _, f := range c.CredentialFiles {
		if !within(c.StatePath, f) {
			continue
		}
		err := os.Remove(f)
		switch {
		case err == nil:
			deleted = append(deleted, f)
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, fmt.Errorf("conversation: delete credential %s: %w", filepath.Base(f), err))
		}
	}
	return deleted, errors.Join(errs...)
}

// RetainedReadable reports whether a record's retained copy is on disk.
func (s *Store) RetainedReadable(id string) bool {
	dst, err := s.RetainedPath(id)
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(dst)
	return err == nil && len(entries) > 0
}

// Stage copies the predecessor's retained conversation into a directory
// owned by the successor and returns it. The retained copy is never moved
// or modified: the original's evidence survives the resume.
func (s *Store) Stage(predecessorID, successorID string) (string, error) {
	src, err := s.RetainedPath(predecessorID)
	if err != nil {
		return "", err
	}
	dir, err := s.sessionDir(successorID)
	if err != nil {
		return "", err
	}
	if predecessorID == successorID {
		return "", errors.New("conversation: a successor needs its own session id")
	}
	dst := filepath.Join(dir, stagedDirName)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.RemoveAll(dst); err != nil {
		return "", fmt.Errorf("conversation: reset staged copy: %w", err)
	}
	if err := CopyTree(src, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// Sweep deletes every session directory whose retention passed at now, and
// every directory without a record that has sat untouched for longer than
// retention (a staged copy whose successor never reported). It returns the
// session ids it removed.
func (s *Store) Sweep(now time.Time, retention time.Duration) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("conversation: list store: %w", err)
	}
	var removed []string
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		rec, found, err := s.getLocked(id)
		expired := false
		switch {
		case err != nil:
			continue
		case found:
			expired = rec.Expired(now)
		default:
			if receipt, hasReceipt, rerr := s.getLaunchReceiptLocked(id); rerr == nil && hasReceipt {
				expired = receipt.Expired(now, retention)
			} else {
				info, ierr := e.Info()
				expired = ierr == nil && now.Sub(info.ModTime()) > retention
			}
		}
		if !expired {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.root, id)); err != nil {
			errs = append(errs, fmt.Errorf("conversation: remove %s: %w", id, err))
			continue
		}
		removed = append(removed, id)
	}
	return removed, errors.Join(errs...)
}

// Unended lists the records that carry no end.
func (s *Store) Unended() ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("conversation: list store: %w", err)
	}
	var out []Record
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, found, err := s.getLocked(e.Name())
		if err == nil && found && !rec.Ended() {
			out = append(out, rec)
		}
	}
	return out, nil
}

// CopyTree copies the regular files under src into dst, keeping their
// relative paths. Symlinks and special files are skipped, never followed.
func CopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("conversation: walk %s: %w", src, err)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return fmt.Errorf("conversation: relative path: %w", err)
		}
		return copyFile(path, filepath.Join(dst, rel))
	})
}

// copyFile copies one regular file, refusing a symlink source and never
// overwriting through a symlink at the destination.
func copyFile(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("conversation: inspect %s: %w", filepath.Base(src), err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("conversation: %s is not a regular file", filepath.Base(src))
	}
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return fmt.Errorf("conversation: create %s: %w", filepath.Dir(dst), err)
	}
	if existing, err := os.Lstat(dst); err == nil && !existing.Mode().IsRegular() {
		return fmt.Errorf("conversation: refusing to write through non-regular %s", filepath.Base(dst))
	}
	in, err := os.Open(src) //nolint:gosec // src is a harness state file named by the session's own capture
	if err != nil {
		return fmt.Errorf("conversation: open %s: %w", filepath.Base(src), err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode) //nolint:gosec // dst is under a session-owned directory
	if err != nil {
		return fmt.Errorf("conversation: create %s: %w", filepath.Base(dst), err)
	}
	_, cerr := io.Copy(out, in)
	if err := errors.Join(cerr, out.Close()); err != nil {
		return fmt.Errorf("conversation: copy %s: %w", filepath.Base(src), err)
	}
	return nil
}
