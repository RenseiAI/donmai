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
	EndStatus            string   `json:"endStatus,omitempty"`
	PredecessorSessionID string   `json:"predecessorSessionId"`
	RequestedMode        Mode     `json:"requestedMode"`
	Mode                 Mode     `json:"mode"`
	Reasons              []Reason `json:"reasons,omitempty"`
	Harness              string   `json:"harness,omitempty"`
	ConversationID       string   `json:"conversationId,omitempty"`
	// RetentionDays overrides how long this successor's own conversation
	// is retained after it ends. Nil keeps the host's configured period.
	RetentionDays *int `json:"retentionDays,omitempty"`
	// Workspace records how the successor's isolated worktree handled the
	// predecessor's branch (verified pushed branch, clean-base, or unverified).
	Workspace *WorkspaceOutcome `json:"workspace,omitempty"`
}

// ClaimSuccessor records successor as the one session that resumes
// predecessor. It is idempotent for the same successor (a re-delivered
// claim); for any other it reports the holder and ok=false. The marker is
// created exclusively, so two concurrent claims cannot both win.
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
	return holder, holder == successor, nil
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
	dir, err := s.sessionDir(successor)
	if err != nil {
		return ResumeOutcome{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, resumeFileName)) //nolint:gosec // G304: as above.
	if err != nil {
		return ResumeOutcome{}, false
	}
	var out ResumeOutcome
	if json.Unmarshal(raw, &out) != nil {
		return ResumeOutcome{}, false
	}
	return out, true
}

// DiscardSession removes everything the store holds for id: used when a
// successor's admission failed after its staged copy was made.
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
	dir, err := s.sessionDir(id)
	if err != nil {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, retentionFileName)) //nolint:gosec // G304: this store's own root joined with a validated session id.
	if err != nil {
		return 0, false
	}
	days, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, false
	}
	return days, true
}
