package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// successorFileName marks the one successor a predecessor resumes into.
	successorFileName = "successor"
	// resumeFileName holds a successor's resume outcome.
	resumeFileName = "resume.json"
	// retentionFileName holds a session's retention override in days.
	retentionFileName = "retention-days"
)

// ReasonPredecessorAlreadyResumed reports a predecessor that another
// successor already resumed: a predecessor resumes at most once.
const ReasonPredecessorAlreadyResumed = "predecessor_already_resumed"

// ResumeOutcome is what the host decided when it admitted a successor
// carrying a resume directive: the mode it asked for, the mode it used, and
// why they differ.
type ResumeOutcome struct {
	// EndStatus is empty until the daemon observes a terminal event.
	EndStatus string `json:"endStatus,omitempty"`
	// RequiredCredential binds even a fresh briefing or an automatic fallback to the predecessor.
	RequiredCredential   *Credential `json:"requiredCredential,omitempty"`
	PredecessorSessionID string      `json:"predecessorSessionId"`
	RequestedMode        Mode        `json:"requestedMode"`
	Mode                 Mode        `json:"mode"`
	Reasons              []Reason    `json:"reasons,omitempty"`
	Harness              string      `json:"harness,omitempty"`
	ConversationID       string      `json:"conversationId,omitempty"`
	// RetentionDays overrides how long this successor's own conversation
	// is retained after it ends. Nil keeps the host's configured period.
	RetentionDays *int `json:"retentionDays,omitempty"`
	// Workspace records how the successor's isolated worktree handled the
	// predecessor's branch (verified pushed branch, clean-base, or unverified).
	Workspace *WorkspaceOutcome `json:"workspace,omitempty"`
}

// SnapshotEndedOverrides saves prior settings for rollback on a failed start.
// An absent record also needs rollback, even on a first launch.
func (s *Store) SnapshotEndedOverrides(id string) (func() error, error) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Lstat(dir)
	if err == nil && !info.IsDir() {
		return nil, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	rec, found, err := s.getLocked(id)
	if err != nil || found && !rec.Ended() {
		return nil, err
	}
	saved := make(map[string][]byte)
	for _, name := range []string{resumeFileName, retentionFileName} {
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() || fi.Size() > maxRecordBytes {
			return nil, errors.New("conversation: invalid run override")
		}
		raw, err := os.ReadFile(path) //nolint:gosec // G304: validated session directory and fixed filename.
		if err != nil {
			return nil, err
		}
		saved[name] = raw
	}
	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		current, ok, err := s.getLocked(id)
		if err != nil || ok && !found {
			return err
		}
		if found && !ok {
			// Sweep removed the prior run. Remove this attempt's settings
			// without resurrecting the expired run's outcome.
			saved = nil
		}
		if ok && (!current.Ended() || !current.RunPublishedAt.Equal(rec.RunPublishedAt) || !current.CapturedAt.Equal(rec.CapturedAt) || !current.EndedAt.Equal(*rec.EndedAt)) {
			return nil
		}
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) && len(saved) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		var errs []error
		for _, name := range []string{resumeFileName, retentionFileName} {
			if raw, ok := saved[name]; ok {
				errs = append(errs, root.WriteFile(name, raw, fileMode))
			} else if err := root.Remove(name); !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}, nil
}

// KeepRetention stores the session's setting in an open run that has none of
// its own, before the next launch replaces it. One that is lost stays missing.
func (s *Store) KeepRetention(id string, period time.Duration, lost bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, found, err := s.getLocked(id)
	if err != nil || !found || rec.Ended() || rec.RunRetention != nil || rec.RunRetentionLost {
		return err
	}
	if rec.RunRetentionLost = lost; !lost {
		rec.RunRetention = &period
	}
	return s.putLocked(rec)
}

// ClearRunOverrides removes policy left by an earlier run before a
// newly reserved worker can publish a capture or finish.
func (s *Store) ClearRunOverrides(id string, keepResume bool) error {
	dir, err := s.sessionDir(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An absent or linked directory cannot hold a local run's overrides.
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{retentionFileName, resumeFileName} {
		if name == resumeFileName && keepResume {
			continue
		}
		if err := root.Remove(filepath.Join(id, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ClaimSuccessor records successor as the one session that resumes
// predecessor. Even the same id may represent a new run after a crash.
// Only exclusive creation wins. Existing markers always return ok=false.
func (s *Store) ClaimSuccessor(predecessor, successor string) (holder string, ok bool, err error) {
	if _, err := s.sessionDir(successor); err != nil {
		return "", false, err
	}
	dir, err := s.sessionDir(predecessor)
	if err != nil {
		return "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", false, fmt.Errorf("conversation: create session dir: %w", err)
	}
	path := filepath.Join(dir, successorFileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode) //nolint:gosec // G304: this store's own root joined with a validated session id.
	if err == nil {
		_, werr := f.WriteString(successor)
		if err := errors.Join(werr, f.Close()); err != nil {
			_ = os.Remove(path)
			return "", false, fmt.Errorf("conversation: write successor marker: %w", err)
		}
		return successor, true, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return "", false, fmt.Errorf("conversation: create successor marker: %w", err)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: as above.
	if err != nil {
		return "", false, fmt.Errorf("conversation: read successor marker: %w", err)
	}
	holder = strings.TrimSpace(string(raw))
	return holder, false, nil
}

// SuccessorOf reports the successor that claimed predecessor, if any.
func (s *Store) SuccessorOf(predecessor string) (string, bool) {
	dir, err := s.sessionDir(predecessor)
	if err != nil {
		return "", false
	}
	raw, err := os.ReadFile(filepath.Join(dir, successorFileName)) //nolint:gosec // G304: as above.
	if err != nil {
		return "", false
	}
	holder := strings.TrimSpace(string(raw))
	return holder, holder != ""
}

// ReleaseSuccessor withdraws successor's claim on predecessor (its launch
// did not happen). Another successor's claim is left alone.
func (s *Store) ReleaseSuccessor(predecessor, successor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if holder, ok := s.SuccessorOf(predecessor); !ok || holder != successor {
		return
	}
	if dir, err := s.sessionDir(predecessor); err == nil {
		_ = os.Remove(filepath.Join(dir, successorFileName))
	}
}

// PutResumeOutcome records a successor's resume outcome.
func (s *Store) PutResumeOutcome(successor string, out ResumeOutcome) error {
	dir, err := s.sessionDir(successor)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("conversation: encode resume outcome: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("conversation: create session dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, resumeFileName), raw, fileMode); err != nil {
		return fmt.Errorf("conversation: write resume outcome: %w", err)
	}
	return nil
}

// ResumeOutcomeOf reads a successor's resume outcome, if one was recorded.
func (s *Store) ResumeOutcomeOf(successor string) (ResumeOutcome, bool) {
	out, ok, err := s.readResumeOutcome(successor)
	return out, ok && err == nil
}

// readResumeOutcome also says when an outcome exists that cannot be read now.
// One whose content is malformed never counts, so it is reported as none.
func (s *Store) readResumeOutcome(successor string) (out ResumeOutcome, ok bool, err error) {
	dir, err := s.sessionDir(successor)
	if err != nil {
		return ResumeOutcome{}, false, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, resumeFileName)) //nolint:gosec // G304: as above.
	if errors.Is(err, fs.ErrNotExist) {
		return ResumeOutcome{}, false, nil
	}
	if err != nil {
		return ResumeOutcome{}, false, fmt.Errorf("conversation: read resume outcome: %w", err)
	}
	if json.Unmarshal(raw, &out) != nil {
		return ResumeOutcome{}, false, nil
	}
	return out, true, nil
}

// DiscardAdmission removes only the failed admission's staging and outcome.
// An earlier ended run may still own the record and retained conversation.
func (s *Store) DiscardAdmission(id string) {
	if _, err := s.sessionDir(id); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = root.RemoveAll(filepath.Join(id, stagedDirName))
	_ = root.Remove(filepath.Join(id, resumeFileName))
}

// DiscardStaged removes only the unused staged copy of a session that has
// started. Its outcome stays: a later follow-up needs it to find the session
// that owns the conversation.
func (s *Store) DiscardStaged(id string) {
	if _, err := s.sessionDir(id); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	_ = root.RemoveAll(filepath.Join(id, stagedDirName))
}

// DiscardSession removes everything the store holds for id.
func (s *Store) DiscardSession(id string) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return
	}
	s.mu.Lock()
	_ = os.RemoveAll(dir)
	s.mu.Unlock()
}

// PutRetentionDays records how long the session's conversation is retained
// after it ends, overriding the host's configured period.
func (s *Store) PutRetentionDays(id string, days int) error {
	dir, err := s.sessionDir(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("conversation: create session dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, retentionFileName), []byte(strconv.Itoa(days)), fileMode); err != nil {
		return fmt.Errorf("conversation: write retention: %w", err)
	}
	return nil
}

// RetentionDaysOf reads a session's retention override, if one was set.
func (s *Store) RetentionDaysOf(id string) (int, bool) {
	days, err := s.retentionDays(id)
	if err != nil || days == nil {
		return 0, false
	}
	return *days, true
}

// RetentionOverride distinguishes an absent policy from one that cannot
// safely be snapshotted. A successor's explicit directive takes precedence.
func (s *Store) RetentionOverride(id string) (*int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.sessionDir(id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, resumeFileName)) //nolint:gosec // validated session directory
	if err == nil {
		var out *ResumeOutcome
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		if out == nil {
			return nil, errors.New("conversation: invalid resume outcome")
		}
		if out.RetentionDays != nil {
			return out.RetentionDays, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return s.retentionDays(id)
}

func (s *Store) retentionDays(id string) (*int, error) {
	dir, err := s.sessionDir(id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, retentionFileName)) //nolint:gosec // validated session directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	days, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	return &days, nil
}
