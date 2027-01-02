package conversation

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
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
	stagedDirName  = "staged"
	dirMode        = 0o700
	fileMode       = 0o600
	maxRecordBytes = 1 << 20
)

// ErrInvalidSessionID refuses a session id that is not a plain path
// segment.
var ErrInvalidSessionID = errors.New("conversation: invalid session id")

// ErrRecordCorrupt reports a conversation record file whose contents cannot
// be decoded or lack required fields.
var ErrRecordCorrupt = errors.New("conversation: corrupt record")

// ErrRecordUnreadable reports a conversation record file that exists on
// disk (or whose directory cannot be inspected) but cannot be safely read
// (for example permission denied, non-regular file, or symlink).
var ErrRecordUnreadable = errors.New("conversation: unreadable record")

// RecordState classifies the state of a session's durable record on disk.
type RecordState string

// Durable record classification states returned by Store.Inspect.
const (
	RecordStateAbsent     RecordState = "absent"
	RecordStateValid      RecordState = "valid"
	RecordStateCorrupt    RecordState = "corrupt"
	RecordStateUnreadable RecordState = "unreadable"
	RecordStateExpired    RecordState = "expired"
)

// FinalizeOptions controls how a conversation record is closed and retained.
type FinalizeOptions struct {
	// Expected fences a decision made from an earlier read.
	Expected *Record
	// ExpectedPublication fences a late first capture when no record was visible at exit.
	ExpectedPublication *time.Time
	Status              string
	Reason              string
	// EndedAt is the original session end time. When zero, time.Now() is used.
	EndedAt time.Time
	// Retention is the configured retention period applied from EndedAt.
	Retention time.Duration
	// RetainUntil, when non-zero, imposes an upper bound on the retention
	// deadline: the stricter (earlier) of EndedAt+Retention and RetainUntil
	// is kept so clocks are never restarted forward.
	RetainUntil time.Time
	// Now decides whether an earlier copy's deadline has passed. Zero: time.Now().
	Now time.Time
}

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
// A relative root is resolved once, so the saved copies keep an absolute path.
func NewStore(root string) *Store {
	if abs, err := filepath.Abs(root); root != "" && err == nil {
		root = abs
	}
	return &Store{root: root}
}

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

// Inspect reads and classifies a session's durable record at now,
// distinguishing absent, valid, expired, corrupt, and unreadable records
// without mutating disk state.
func (s *Store) Inspect(id string, now time.Time) (Record, RecordState, error) {
	rec, found, err := s.Get(id)
	switch {
	case errors.Is(err, ErrRecordCorrupt):
		return Record{}, RecordStateCorrupt, err
	case errors.Is(err, ErrRecordUnreadable), errors.Is(err, ErrInvalidSessionID), err != nil:
		return Record{}, RecordStateUnreadable, err
	case !found:
		return Record{}, RecordStateAbsent, nil
	case rec.Expired(now):
		return rec, RecordStateExpired, nil
	default:
		return rec, RecordStateValid, nil
	}
}

func (s *Store) getLocked(id string) (Record, bool, error) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return Record{}, false, err
	}
	path := filepath.Join(dir, recordFileName)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("%w: stat record: %w", ErrRecordUnreadable, err)
	}
	if !info.Mode().IsRegular() {
		return Record{}, false, fmt.Errorf("%w: record is not a regular file", ErrRecordUnreadable)
	}
	if info.Size() > maxRecordBytes {
		return Record{}, false, fmt.Errorf("%w: record exceeds %d bytes", ErrRecordCorrupt, maxRecordBytes)
	}
	f, err := os.Open(path) //nolint:gosec // G304: dir is this store's own root joined with a validated session id.
	if err != nil {
		return Record{}, false, fmt.Errorf("%w: open record: %w", ErrRecordUnreadable, err)
	}
	raw, rerr := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	cerr := f.Close()
	if err := errors.Join(rerr, cerr); err != nil {
		return Record{}, false, fmt.Errorf("%w: read record: %w", ErrRecordUnreadable, err)
	}
	if len(raw) > maxRecordBytes {
		return Record{}, false, fmt.Errorf("%w: record exceeds %d bytes", ErrRecordCorrupt, maxRecordBytes)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, false, fmt.Errorf("%w: decode record: %w", ErrRecordCorrupt, err)
	}
	if strings.TrimSpace(rec.SessionID) == "" || strings.TrimSpace(rec.Harness) == "" || strings.TrimSpace(rec.ConversationID) == "" {
		return Record{}, false, fmt.Errorf("%w: record missing required fields", ErrRecordCorrupt)
	}
	if rec.LaunchCredentialVersion != LaunchCredentialVersion || rec.CredentialUnverified {
		rec.Credential = Credential{}
		rec.CredentialUnverified = true
	}
	if e := rec.Earlier; e != nil && !e.Until.IsZero() {
		// An older version can replace the copy and leave the entry as it was.
		if at, err := s.copiedAt(id); err == nil && !at.Equal(e.CopiedAt) {
			rec.Earlier = nil
		}
	}
	return rec, true, nil
}

// copiedAt is the modification time of a session's copy, zero without one.
func (s *Store) copiedAt(id string) (time.Time, error) {
	dst, err := s.RetainedPath(id)
	if err != nil {
		return time.Time{}, err
	}
	info, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime().UTC(), nil
}

func (s *Store) putLocked(rec Record) error {
	return s.publishLocked(rec, false)
}

func (s *Store) publishLocked(rec Record, exclusive bool) error {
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
	if exclusive {
		defer func() { _ = os.Remove(tmp.Name()) }()
		return os.Link(tmp.Name(), filepath.Join(dir, recordFileName))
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
	return s.CaptureForRun(id, c, now, time.Time{})
}

func sameCapture(a, b Record) bool {
	return a.ResolvedStatePath == b.ResolvedStatePath && a.OriginalSessionID == b.OriginalSessionID && a.SessionID == b.SessionID && a.CapturedAt.Equal(b.CapturedAt) && reflect.DeepEqual(a.Capture, b.Capture)
}

// The session digest scopes unreadable archives to their owner without
// embedding a variable-length id. Readable records carry the identity.
func archivePrefix(id string) string { return fmt.Sprintf("run-%x-", sha256.Sum256([]byte(id))) }

// ArchiveKey identifies a captured run independently of session id length.
func ArchiveKey(id string, at time.Time) string {
	return fmt.Sprintf("%s%x", archivePrefix(id), sha256.Sum256([]byte(at.UTC().Format(time.RFC3339Nano))))
}

// archiveLocked publishes the old run before replacing the primary record.
// After a crash the same run may already be here, possibly already copied.
func (s *Store) archiveLocked(rec Record) error {
	rec.OriginalSessionID = rec.SessionID
	rec.SessionID = ArchiveKey(rec.SessionID, rec.CapturedAt)
	rec.Earlier = &EarlierCopy{}
	dir, err := s.sessionDir(rec.SessionID)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if info != nil && !info.IsDir() {
		return errors.New("conversation: unsafe archive destination")
	}
	prior, found, err := s.getLocked(rec.SessionID)
	if err != nil {
		return err
	}
	if found {
		if !sameCapture(prior, rec) {
			return errors.New("conversation: archive name in use")
		}
		return nil
	}
	// A staged session can own a directory before it has a record.
	// Only an interrupted publication can leave an empty directory or
	// temporary record files here without occupying the name.
	if info != nil {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), ".record-") {
				return errors.New("conversation: archive directory in use")
			}
		}
	}
	if err := s.publishLocked(rec, true); err != nil {
		return fmt.Errorf("conversation: archive open run: %w", err)
	}
	slog.Info("conversation archived open run", "record", rec.SessionID)
	return nil
}

// CaptureForRun compares publications because recovery may close an earlier
// run after the next worker has already started.
func (s *Store) CaptureForRun(id string, c Capture, now, started time.Time) (Record, error) {
	return s.CaptureWithRetention(id, c, now, started, nil)
}

// classifyReport distinguishes a refresh from a replacement and a report
// without enough evidence. A replacement sharing the same files needs no archive.
// A worker that sends no time may refresh the run it began. It replaces only a
// run without a time in the same files, where nothing can be lost.
func classifyReport(rec Record, found bool, c Capture, home string, started, now time.Time) (replace, shared bool, err error) {
	missing := c.RunPublishedAt.IsZero()
	if started.After(now) || (!missing && !started.Equal(c.RunPublishedAt)) ||
		(found && (started.Before(rec.RunPublishedAt) || missing && !rec.RunPublishedAt.IsZero() && !rec.RunPublicationAssumed)) {
		return false, false, errors.New("conversation: stale run")
	}
	if !found {
		return false, false, nil
	}
	prior := rec.ResolvedStatePath
	// Released records carry no resolved path. An ended run is judged by its
	// times alone, and a folder that is gone shares no files with the new one.
	if prior == "" && !rec.Ended() {
		prior, err = filepath.EvalSymlinks(rec.StatePath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, false, fmt.Errorf("conversation: resolve previous state: %w", err)
		}
	}
	shared = prior == home && (home != "" || rec.StatePath == c.StatePath) &&
		rec.ConversationID == c.ConversationID && rec.StateKind == c.StateKind
	replace = started.After(rec.RunPublishedAt) || (!rec.Ended() && !shared)
	untimed := rec.RunPublishedAt.IsZero() && !rec.Ended()
	switch {
	case untimed:
		replace = !shared || !rec.Owns(Evidence{Started: started})
	case rec.RunPublishedAt.IsZero():
		replace = started.After(*rec.EndedAt)
	}
	if missing && replace && !(untimed && shared) {
		return false, false, errors.New("conversation: stale run")
	}
	return replace, shared, nil
}

// CaptureWithRetention snapshots the daemon's policy on the first report that
// has one. Without it the run is stored but must stay open.
func (s *Store) CaptureWithRetention(id string, c Capture, now, started time.Time, retention *time.Duration) (Record, error) {
	if err := c.Validate(); err != nil {
		return Record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil {
		return Record{}, err
	}
	if found && rec.OriginalSessionID != "" && rec.OriginalSessionID != id {
		return Record{}, errors.New("conversation: archive name in use")
	}
	// The first report of a run fixes its home. A link that moved or vanished
	// since must not lead the run to files and logins of somebody else.
	home := rec.ResolvedStatePath
	if home == "" || started.IsZero() && c.StatePath != rec.StatePath || !started.Equal(rec.RunPublishedAt) ||
		rec.ConversationID != c.ConversationID || rec.StateKind != c.StateKind {
		home, err = filepath.EvalSymlinks(c.StatePath)
		// Claude creates its folder after its first report.
		if errors.Is(err, fs.ErrNotExist) && c.StateKind == StateKindClaudeConfig {
			home, err = "", nil
		}
		if err != nil {
			return Record{}, fmt.Errorf("conversation: resolve state: %w", err)
		}
	}
	assumed := c.RunPublishedAt.IsZero() && !started.IsZero()
	replacing, shared, err := classifyReport(rec, found, c, home, started, now)
	if err != nil {
		return Record{}, err
	}
	c.RunPublishedAt = started
	earlier := &EarlierCopy{}
	if replacing {
		earlier = s.earlierCopyLocked(rec, now, retention)
		if c.OrganizationID == "" && !rec.Ended() {
			c.OrganizationID = rec.OrganizationID
		}
		// An open run may have been recorded before its organization was known.
		if rec.SessionID != id || rec.OrganizationID != c.OrganizationID && (rec.Ended() || rec.OrganizationID != "") {
			return Record{}, errors.New("conversation: run organization changed")
		}
		// Another conversation of the same run ends with that run.
		if started.After(rec.RunPublishedAt) && started.After(rec.CapturedAt) {
			rec.SupersededAt = started
		}
		if !rec.Ended() && !shared {
			if err := s.archiveLocked(rec); err != nil {
				return Record{}, err
			}
		}
		found = false
	}
	if found && rec.Ended() {
		return Record{}, fmt.Errorf("conversation: session %s already ended", id)
	}
	if !found {
		rec = Record{SessionID: id, OriginalSessionID: id, CapturedAt: now, Earlier: earlier}
	}
	if rec.RunRetention == nil && !rec.RunRetentionLost {
		rec.RunRetention = retention
	}
	rec.ResolvedStatePath, rec.RunPublicationAssumed = home, assumed
	if c.LaunchCredentialVersion != LaunchCredentialVersion || c.CredentialUnverified {
		c.Credential = Credential{}
		c.CredentialUnverified = true
	}
	if rec.SessionID != id || (rec.OrganizationID != "" && c.OrganizationID != "" && rec.OrganizationID != c.OrganizationID) {
		return Record{}, errors.New("conversation: capture does not match recorded owner")
	}
	if c.OrganizationID == "" {
		c.OrganizationID = rec.OrganizationID
	}
	prev := rec.Capture
	rec.Capture = c
	if !rec.Credential.Known() && !rec.CredentialUnverified && prev.Credential.Known() {
		// Preserve the earlier recorded account identity if a later refresh
		// capture did not include one. One that could not verify it wins.
		rec.Credential = prev.Credential
	}
	if rec.HarnessPID == 0 {
		// A later capture that learned no process keeps the earlier one.
		rec.HarnessPID, rec.HarnessStartedAt = prev.HarnessPID, prev.HarnessStartedAt
		rec.HarnessStartTicks, rec.HarnessBootID = prev.HarnessStartTicks, prev.HarnessBootID
	}
	if err := s.putLocked(rec); err != nil {
		return rec, err
	}
	if replacing {
		// A successor claimed the previous conversation, never this new one.
		dir, _ := s.sessionDir(id)
		if err := os.Remove(filepath.Join(dir, successorFileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return rec, fmt.Errorf("conversation: clear prior successor: %w", err)
		}
	}
	return rec, nil
}

// Finalize closes a session's record: it copies the harness conversation
// into retention, deletes the declared credential files from the harness
// state location only after retention succeeds, and stamps the end and the
// retention deadline. It is idempotent: a record that already ended is
// returned unchanged. A session with no record has nothing to retain and
// returns found=false.
func (s *Store) Finalize(id, status, reason string, now time.Time, retention time.Duration) (Record, bool, error) {
	return s.FinalizeWith(id, FinalizeOptions{
		Status:    status,
		Reason:    reason,
		EndedAt:   now,
		Retention: retention,
		Now:       now,
	})
}

// FinalizeWith closes a session's record using explicit end time and
// stricter expiry options. If copying conversation files into retention
// fails, declared credential files are NOT deleted and the record is NOT
// marked ended, preserving both the transcript and account proof for retry.
func (s *Store) FinalizeWith(id string, opts FinalizeOptions) (Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil || !found {
		return rec, found, err
	}
	if publication := opts.ExpectedPublication; publication != nil && !rec.RunPublishedAt.Equal(*publication) {
		return Record{}, false, nil
	}
	if expected := opts.Expected; expected != nil && !sameCapture(rec, *expected) {
		return Record{}, false, nil
	}
	if rec.Ended() {
		return rec, true, nil
	}
	// A launch may have replaced the setting since the caller read it.
	if rec.RunRetention == nil && rec.RunRetentionLost {
		return rec, true, errors.New("conversation: retention setting of the run is lost")
	}
	// A record that names no account yet (an adopted or pre-ship home)
	// takes it from the login file in its own state location, and that is
	// recorded durably BEFORE anything deletes credentials: once deleted
	// the account can never be proven again.
	if !rec.CredentialUnverified && !rec.Credential.Known() && len(rec.CredentialFiles) > 0 {
		if cred := StateCredential(rec.StateCapture()); cred.Known() {
			rec.Credential = cred
			if err := s.putLocked(rec); err != nil {
				return rec, true, err
			}
		}
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	retained, kept, rerr := s.retainLocked(rec, opts.Now)
	if rerr != nil {
		// Never delete credential files or seal the record when copying
		// state failed: the source transcript and its credential proof must
		// survive for a retry.
		return rec, true, rerr
	}
	if !kept {
		// state/ now holds this run's own copy. Without this an interrupted end
		// would leave the earlier deadline on it.
		rec.Earlier = &EarlierCopy{}
		if err := s.putLocked(rec); err != nil {
			return rec, true, err
		}
	}
	rec.RetainedFiles = retained
	rec.Retained = retained > 0
	deleted, derr := deleteCredentialFiles(rec.StateCapture())
	rec.CredentialsDeleted = deleted
	end := opts.EndedAt
	if end.IsZero() {
		end = time.Now()
	}
	if rec.RunRetention != nil {
		opts.Retention = *rec.RunRetention
	}
	until := end.Add(opts.Retention)
	if !opts.RetainUntil.IsZero() && opts.RetainUntil.Before(until) {
		until = opts.RetainUntil
	}
	if rec.RetainUntil != nil && rec.RetainUntil.Before(until) {
		until = *rec.RetainUntil
	}
	if e := rec.Earlier; e != nil && !e.Until.IsZero() && e.Until.Before(until) {
		until = e.Until
	}
	rec.EndedAt, rec.EndStatus, rec.EndReason, rec.RetainUntil = &end, opts.Status, opts.Reason, &until
	if err := s.putLocked(rec); err != nil {
		return rec, true, err
	}
	return rec, true, derr
}

// retainLocked copies the conversation named by rec into the session's
// retention directory atomically via a temporary sibling directory, so a
// mid-copy failure or crash never leaves partial state or destroys a prior
// retained copy.
func (s *Store) retainLocked(rec Record, now time.Time) (int, bool, error) {
	dir, err := s.sessionDir(rec.SessionID)
	if err != nil {
		return 0, false, err
	}
	dst, err := s.RetainedPath(rec.SessionID)
	if err != nil {
		return 0, false, err
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return 0, false, fmt.Errorf("conversation: create session dir: %w", err)
	}
	files, err := conversationFiles(rec.StateCapture())
	if err != nil {
		return 0, false, err
	}
	kept, err := s.keptFilesLocked(rec, files, now)
	if err != nil {
		return 0, false, err
	}
	if len(kept) > 0 {
		return len(kept), true, os.RemoveAll(dst + ".old")
	}
	// Publish even an empty copy so the previous run's files cannot
	// inherit this run's retention deadline.
	tmpDir, err := os.MkdirTemp(dir, ".state-tmp-*")
	if err != nil {
		return 0, false, fmt.Errorf("conversation: create temp retained dir: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	copied := 0
	for _, f := range files {
		if err := copyFile(f.src, filepath.Join(tmpDir, f.rel)); err != nil {
			return 0, false, err
		}
		copied++
	}
	if e := rec.Earlier; e != nil && !e.Until.IsZero() {
		// If the end breaks off from here on, nobody can tell whose copy it is:
		// a later run must not take this one for the earlier run's.
		rec.Earlier = nil
		if err := s.putLocked(rec); err != nil {
			return 0, false, err
		}
	}
	// Swap into place safely: move any previous retained dir aside first so
	// a failure renaming tmpDir into dst restores the previous copy.
	var backup string
	if _, err := os.Lstat(dst); err == nil {
		backup = dst + ".old"
		_ = os.RemoveAll(backup)
		if err := os.Rename(dst, backup); err != nil {
			return 0, false, fmt.Errorf("conversation: rotate previous retained copy: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, false, fmt.Errorf("conversation: inspect previous retained copy: %w", err)
	}
	if err := os.Rename(tmpDir, dst); err != nil {
		if backup != "" {
			_ = os.Rename(backup, dst)
		}
		return 0, false, fmt.Errorf("conversation: publish retained copy: %w", err)
	}
	cleanupTmp = false
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return copied, false, nil
}

type stateFile struct{ src, rel string }

// earlierCopyLocked says what the next run of the session must know about the
// copy in state/ when it replaces rec.
func (s *Store) earlierCopyLocked(rec Record, now time.Time, period *time.Duration) *EarlierCopy {
	at, err := s.copiedAt(rec.SessionID)
	if err != nil {
		return nil
	}
	e := &EarlierCopy{CopiedAt: at, Credential: rec.Credential, OrganizationID: rec.OrganizationID}
	if rec.Ended() {
		if rec.Retained && rec.RetainUntil != nil {
			e.Until = *rec.RetainUntil
			return e
		}
		return &EarlierCopy{}
	}
	if rec.Earlier == nil || !rec.Earlier.Until.IsZero() {
		return rec.Earlier
	}
	// The end of rec may have been interrupted after copying.
	if files, err := s.savedFilesLocked(rec); err == nil && len(files) == 0 {
		return &EarlierCopy{}
	}
	if rec.RunRetention != nil {
		period = rec.RunRetention
	}
	if period == nil {
		return nil
	}
	e.Until = now.Add(*period)
	return e
}

func (s *Store) savedFilesLocked(rec Record) ([]stateFile, error) {
	dst, err := s.RetainedPath(rec.SessionID)
	if err != nil {
		return nil, err
	}
	saved := rec.Capture
	saved.StatePath, saved.CredentialFiles = dst, nil
	return conversationFiles(saved)
}

// keptFilesLocked lists the saved copy that stays because the run left no
// conversation of its own (files).
func (s *Store) keptFilesLocked(rec Record, files []stateFile, now time.Time) ([]stateFile, error) {
	e := rec.Earlier
	if holdsConversation(rec.Capture, files) || e == nil {
		return nil, nil
	}
	if !e.Until.IsZero() && (!now.Before(e.Until) || !e.Credential.Known() || e.Credential != rec.Credential || e.OrganizationID != rec.OrganizationID) {
		return nil, nil
	}
	saved, err := s.savedFilesLocked(rec)
	if err != nil && e.Until.IsZero() {
		return nil, nil // the run's own copy: waiting for it could keep the run open for good
	}
	if err != nil || !holdsConversation(rec.Capture, saved) {
		return nil, err
	}
	return saved, nil
}

// holdsConversation: Claude's side files alone cannot be resumed.
func holdsConversation(c Capture, files []stateFile) bool {
	for _, f := range files {
		dir, name := filepath.Split(f.rel)
		if c.StateKind != StateKindClaudeConfig || name == c.ConversationID+".jsonl" && filepath.Dir(filepath.Clean(dir)) == "projects" {
			return true
		}
	}
	return false
}

// PreviewRetained tells without writing whether closing the open run rec, as
// stored, leaves a readable copy, and the deadline of an earlier run's copy.
func (s *Store) PreviewRetained(rec Record, now time.Time) (bool, time.Time) {
	if !rec.CredentialUnverified && !rec.Credential.Known() && len(rec.CredentialFiles) > 0 {
		rec.Credential = StateCredential(rec.StateCapture())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := conversationFiles(rec.StateCapture())
	if err != nil {
		return false, time.Time{}
	}
	kept, err := s.keptFilesLocked(rec, files, now)
	if err != nil {
		return false, time.Time{}
	}
	if len(kept) > 0 {
		return true, rec.Earlier.Until
	}
	return CaptureReadable(rec.StateCapture()), time.Time{}
}

// removeEarlierCopy deletes only an earlier run's copy whose deadline passed.
// It reads the record again: a run that ended since has its own copy there.
func (s *Store) removeEarlierCopy(id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil || !found || !rec.earlierDue(now) {
		return err
	}
	dst, err := s.RetainedPath(id)
	if err != nil {
		return err
	}
	// Without the copy the entry counts no more, so the copy goes last.
	return errors.Join(os.RemoveAll(dst+".old"), os.RemoveAll(dst))
}

func (r Record) earlierDue(now time.Time) bool {
	return !r.Ended() && r.Earlier != nil && !r.Earlier.Until.IsZero() && !now.Before(r.Earlier.Until)
}

// forbiddenRetainedFiles are raw credential/login filenames that must never
// enter a retained conversation copy even if omitted from CredentialFiles.
var forbiddenRetainedFiles = map[string]bool{
	CodexLoginFile:                true,
	"mcp-gateway-fallback-bearer": true,
	claudeAccountFile:             true,
	".credentials.json":           true,
}

// CaptureReadable reports whether at least one regular, readable
// conversation file named by c currently exists on disk. It performs zero
// writes and is used by read-only previews of unended proven-dead records.
func CaptureReadable(c Capture) bool {
	files, err := conversationFiles(c)
	if err != nil || len(files) == 0 {
		return false
	}
	for _, f := range files {
		info, err := os.Lstat(f.src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(f.src) //nolint:gosec // G304: verified regular file inside capture state path.
		if err == nil {
			_ = file.Close()
			return true
		}
	}
	return false
}

// conversationFiles lists the harness files that make up the conversation,
// each with its path relative to the retained copy's root. The retained
// copy mirrors the harness's own layout below the state location, so a
// successor stages it back byte for byte. A capture it cannot interpret, for
// example one of a later version, is an error and not an empty conversation.
func conversationFiles(c Capture) ([]stateFile, error) {
	if !knownStateKind(c.StateKind) {
		return nil, fmt.Errorf("conversation: unknown state kind %q", c.StateKind)
	}
	if !filepath.IsAbs(c.StatePath) {
		return nil, fmt.Errorf("conversation: state path %q is not absolute", c.StatePath)
	}
	var out []stateFile
	add := func(path string) error {
		if forbiddenRetainedFiles[filepath.Base(path)] {
			return nil
		}
		rel, err := filepath.Rel(c.StatePath, path)
		if err != nil {
			return fmt.Errorf("conversation: relative path: %w", err)
		}
		if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("conversation: path %q escapes state root", path)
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
		if info, err := os.Lstat(root); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return out, nil
			}
			return nil, fmt.Errorf("conversation: inspect codex sessions: %w", err)
		} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("conversation: codex sessions path is not a regular directory")
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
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
		// A folder of somebody else may be unreadable. It matters only when no
		// other one holds the transcript.
		var unread error
		found := false
		for _, project := range entries {
			if !project.IsDir() || project.Type()&fs.ModeSymlink != 0 {
				continue
			}
			transcript := filepath.Join(projects, project.Name(), c.ConversationID+".jsonl")
			if info, err := os.Lstat(transcript); err == nil && info.Mode().IsRegular() {
				if err := add(transcript); err != nil {
					return nil, err
				}
				found = true
			} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
				unread = fmt.Errorf("conversation: inspect claude transcript: %w", err)
				continue
			}
			side := filepath.Join(projects, project.Name(), c.ConversationID)
			err := filepath.WalkDir(side, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					if path == side && errors.Is(err, fs.ErrNotExist) {
						return nil // The conversation may have no sidechains.
					}
					return err
				}
				if d.Type()&fs.ModeSymlink != 0 {
					return nil
				}
				if d.Type().IsRegular() {
					return add(path)
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("conversation: list claude sidechains: %w", err)
			}
		}
		if unread != nil && !found {
			return nil, unread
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

// PendingScratch protects all runs during recovery. At worker exit only
// state inside the claim blocks removal, or an open record that does not say
// where its state is or has a kind this version does not know. A failed read
// always blocks it.
func (s *Store) PendingScratch(id, dir string) bool {
	if s == nil {
		return false
	}
	if _, err := s.sessionDir(id); err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	prefix := archivePrefix(id)
	for _, entry := range entries {
		name := entry.Name()
		if name != id && !strings.HasPrefix(name, prefix) && !strings.HasPrefix(name, id+"-run-") {
			continue
		}
		if !entry.IsDir() {
			return true
		}
		rec, found, err := s.getLocked(name)
		if err != nil || found && rec.SessionID != name {
			return true
		}
		if rec.OriginalSessionID != "" && rec.OriginalSessionID != id {
			continue
		}
		if !found || rec.Ended() && (!rec.Retained || s.RetainedReadable(name)) {
			continue
		}
		if dir == "" {
			return true
		}
		if !filepath.IsAbs(rec.StatePath) || !knownStateKind(rec.StateKind) {
			return true // nobody can tell where its files are
		}
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return true
		}
		if rec.ResolvedStatePath == root || within(root, rec.ResolvedStatePath) || holdsPath(root, rec.ResolvedStatePath) {
			return true
		}
		state, err := filepath.EvalSymlinks(rec.StatePath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return true
		}
		rel, err := filepath.Rel(root, state)
		if err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) || holdsPath(root, state) {
			return true
		}
	}
	return false
}

func knownStateKind(kind string) bool {
	return kind == StateKindCodexHome || kind == StateKindClaudeConfig
}

// holdsPath reports whether path is the folder root or lies in it, by the
// identity of the folders: a volume may ignore upper and lower case, and
// resolving links keeps the spelling. A path that does not exist is in no
// folder. One that cannot be read counts as held.
func holdsPath(root, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	want, err := os.Stat(root)
	if err != nil {
		return true
	}
	for {
		info, err := os.Stat(path)
		if err != nil {
			return !errors.Is(err, fs.ErrNotExist)
		}
		if os.SameFile(want, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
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

// Sweep removes expired conversations and abandoned launches. A running
// session sharing an expired record's id keeps its launch files. A nil
// running function means the caller knows no sessions are running.
func (s *Store) Sweep(now time.Time, retention time.Duration, running func(id, org string) bool) ([]string, error) {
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
		dir := filepath.Join(s.root, id)
		before, err := folderSnapshot(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		rec, found, err := s.Get(id)
		org := rec.OrganizationID
		expired := false
		switch {
		case err != nil:
			continue
		case found:
			expired = rec.Expired(now)
			if rec.earlierDue(now) {
				if err := s.removeEarlierCopy(id, now); err != nil {
					errs = append(errs, fmt.Errorf("conversation: remove earlier copy of %s: %w", id, err))
				}
			}
		default:
			receipt, hasReceipt, rerr := s.GetLaunchReceipt(id)
			org = receipt.OrganizationID
			if rerr != nil {
				errs = append(errs, fmt.Errorf("conversation: inspect receipt for %s: %w", id, rerr))
				continue
			}
			if hasReceipt {
				expired = receipt.Expired(now, retention)
			} else {
				expired = now.Sub(before["."].ModTime()) > retention
			}
		}
		if !expired {
			continue
		}
		// Rollback can hold a session lock while entering the store.
		// Ask outside the store lock, then recheck before deleting.
		live := running != nil && running(id, org)
		if live && !found {
			continue
		}
		if found && !live && running != nil {
			// A newer launch can reuse the id under another organization.
			receipt, launched, err := s.GetLaunchReceipt(id)
			live = err != nil || launched && receipt.OrganizationID != org && running(id, receipt.OrganizationID)
		}
		deleted, err := s.removeExpired(id, dir, before, live)
		if err != nil {
			errs = append(errs, fmt.Errorf("conversation: remove %s: %w", id, err))
			continue
		}
		if deleted {
			removed = append(removed, id)
		}
	}
	return removed, errors.Join(errs...)
}

func folderSnapshot(dir string) (map[string]fs.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	// Resume outcomes can be overwritten without touching the directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := map[string]fs.FileInfo{".": info}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = info
	}
	return files, nil
}

func (s *Store) removeExpired(id, dir string, before map[string]fs.FileInfo, live bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	after, err := folderSnapshot(dir)
	if err != nil {
		return false, err
	}
	if !maps.EqualFunc(before, after, func(a, b fs.FileInfo) bool {
		return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}) {
		return false, nil
	}
	if !live {
		return true, os.RemoveAll(dir)
	}
	names := []string{retainedDirName, retainedDirName + ".old", successorFileName}
	// A terminal outcome belongs to the expired run, not to the launch.
	// Without its record it would lead a follow-up to the predecessor, so the
	// record also stays while the outcome cannot be read.
	out, ok, err := s.readResumeOutcome(id)
	if err != nil {
		return false, err
	}
	if ok && out.EndStatus != "" {
		names = append(names, resumeFileName)
	}
	// Keep the record until last so a partial cleanup is retried.
	for _, name := range append(names, recordFileName) {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return false, err
		}
	}
	return true, nil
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
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, found, err := s.getLocked(e.Name())
		if err != nil {
			errs = append(errs, fmt.Errorf("conversation: inventory %s: %w", e.Name(), err))
			continue
		}
		if found && !rec.Ended() {
			out = append(out, rec)
		}
	}
	return out, errors.Join(errs...)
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
