package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/sessionshim"
)

// ConversationReporter receives one session's harness conversation
// capture. Delivery is best-effort: a failure never fails the session.
type ConversationReporter func(ctx context.Context, sessionID string, capture conversation.Capture)

// ErrNativeResumeRefused marks a native resume the runner refused before
// starting the harness.
var ErrNativeResumeRefused = errors.New("native resume refused")

// withHarnessPIDCapture records the harness process id the provider reports
// at spawn into pid, keeping any callback the spec already carries.
func withHarnessPIDCapture(spec agent.Spec, pid *atomic.Int64) agent.Spec {
	next := spec.OnProcessSpawned
	spec.OnProcessSpawned = func(p int) {
		pid.Store(int64(p))
		if next != nil {
			next(p)
		}
	}
	return spec
}

// loginSource is where the host-login account is read: the real process
// environment and home directory unless a test substitutes fixtures.
func (r *Runner) loginSource() (func(string) string, string) {
	if r.loginLookup != nil {
		return r.loginLookup()
	}
	home, _ := os.UserHomeDir()
	return os.Getenv, home
}

// resumeBriefingFile is where a briefing too large for the harness's
// launch arguments is written, inside the session's checkout-resident
// runner state directory (never committed, never untracked noise).
const resumeBriefingFile = "resume-briefing.md"

// briefingTruncatedMarker ends a briefing cut to fit when it could not be
// written to its file.
const briefingTruncatedMarker = "\n\n[briefing truncated: the rest did not fit the launch input]"

// briefingSeed returns the first user turn that delivers briefing to an
// interactive harness whose launch input holds at most limit bytes. A
// briefing that fits is returned as is. A larger one is written to
// <cwd>/.agent/resume-briefing.md and the seed points to that file (with as
// much of the briefing's opening as fits), so its size never fails the
// spawn. When the file cannot be written the briefing is truncated to fit,
// with a marker that says so.
func briefingSeed(cwd, briefing string, limit int) string {
	if len(briefing) <= limit || limit <= 0 {
		return briefing
	}
	if cwd != "" {
		dir := filepath.Join(cwd, state.AgentDirName)
		path := filepath.Join(dir, resumeBriefingFile)
		if err := os.MkdirAll(dir, 0o700); err == nil {
			if err := os.WriteFile(path, []byte(briefing), 0o600); err == nil {
				pointer := fmt.Sprintf("Your briefing from the session you continue (%d bytes) is in %s. Read the whole file before you do anything else.", len(briefing), path)
				const opening = "\n\nIt begins:\n"
				if room := limit - len(pointer) - len(opening); room > 0 {
					return pointer + opening + truncateUTF8(briefing, room)
				}
				if len(pointer) <= limit {
					return pointer
				}
			}
		}
	}
	if limit <= len(briefingTruncatedMarker) {
		return truncateUTF8(briefing, limit)
	}
	return truncateUTF8(briefing, limit-len(briefingTruncatedMarker)) + briefingTruncatedMarker
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// withUserPrompt returns spec with text as its user prompt, in both the
// plain prompt and the typed prompt plan the provider compiles. Blank text
// keeps spec's own prompt.
func withUserPrompt(spec agent.Spec, text string) agent.Spec {
	if strings.TrimSpace(text) == "" {
		return spec
	}
	spec.Prompt = text
	if spec.PromptPlan != nil {
		plan := *spec.PromptPlan
		plan.UserPrompt = agent.PromptContent{ID: plan.UserPrompt.ID, Text: text, Required: true}
		if plan.UserPrompt.ID == "" {
			plan.UserPrompt.ID = "runner-user-task"
		}
		spec.PromptPlan = &plan
	}
	return spec
}

// harnessNameOf returns the provider's harness identity, or "" when the
// provider does not declare one.
func harnessNameOf(provider agent.Provider) string {
	if hp, ok := provider.(agent.HarnessProvider); ok {
		return string(hp.Manifest().Name)
	}
	return ""
}

// resumeNatively continues the predecessor's harness conversation from the
// staged copy the host prepared. It refuses before any harness starts when
// the provider cannot resume, is a different harness, or runs with a
// different account or key than the predecessor recorded.
func (r *Runner) resumeNatively(ctx context.Context, provider agent.Provider, spec agent.Spec, qw QueuedWork) (agent.Handle, error) {
	nr := *qw.NativeResume
	if !provider.Capabilities().SupportsSessionResume {
		return nil, fmt.Errorf("%w (%s): provider %s cannot resume a session", ErrNativeResumeRefused, conversation.ReasonUnsupportedHarness, provider.Name())
	}
	if harness := harnessNameOf(provider); nr.Harness != "" && harness != nr.Harness {
		return nil, fmt.Errorf("%w (%s): the session runs %s, the conversation is %s", ErrNativeResumeRefused, conversation.ReasonHarnessMismatch, harness, nr.Harness)
	}
	if nr.ExpectedCredentialFingerprint != "" {
		getenv, home := r.loginSource()
		got := conversation.CredentialFor(nr.Harness, spec.Env, getenv, home)
		want := conversation.Credential{Kind: nr.ExpectedCredentialKind, Fingerprint: nr.ExpectedCredentialFingerprint}
		if !got.Known() {
			return nil, fmt.Errorf("%w (%s): the session's account or key cannot be identified", ErrNativeResumeRefused, conversation.ReasonCredentialUnverified)
		}
		if got != want {
			return nil, fmt.Errorf("%w (%s): the session runs with a different account or key than the conversation", ErrNativeResumeRefused, conversation.ReasonCredentialMismatch)
		}
	}
	spec.NativeResume = &nr
	// The directive's prompt is the resumed conversation's first new user
	// turn, in place of the session's ordinary prompt.
	spec = withUserPrompt(spec, nr.Prompt)
	handle, err := provider.Resume(ctx, nr.ConversationID, spec)
	if err != nil {
		return nil, fmt.Errorf("native resume of conversation %s: %w", nr.ConversationID, err)
	}
	return handle, nil
}

// reportConversation hands the started session's conversation locator to
// the configured reporter. For a native successor, resumeErr is nil when
// the harness started the resume and the error that made an auto resume
// fall back to a fresh conversation otherwise. A resume counts as
// confirmed only when the harness reports the requested conversation;
// anything else is recorded as harness_resume_unconfirmed. A handle that
// learns its conversation only after start (agent.ConversationResolver: an
// interactive codex TUI creates its thread on the first turn) is watched
// until it resolves, with a final attempt when the run ends
// (finishConversationCapture). Otherwise the provider locates the
// conversation by the handle's id; a provider that cannot, or a handle
// with no id, reports nothing.
func (r *Runner) reportConversation(ctx context.Context, provider agent.Provider, spec agent.Spec, qw QueuedWork, handle agent.Handle, pid int, resumeErr error) {
	if r == nil || r.conversationReporter == nil || handle == nil || qw.SessionID == "" {
		return
	}
	started := qw.NativeResume != nil && resumeErr == nil
	// The harness process, pinned NOW while it runs: its pid plus OS start
	// identity let a later host prove an unended session dead (the pid is
	// gone, or is another process). An interactive PTY session reports no
	// OnProcessSpawned; its handle knows the pid (agent.HarnessProcess).
	if pid <= 0 {
		if hp, ok := handle.(agent.HarnessProcess); ok {
			pid = hp.HarnessPID()
		}
	}
	proc := harnessProcessIdentity(pid)
	launchGetenv, launchHome := r.loginSource()
	launchHostCred := conversation.CredentialFor(harnessNameOf(provider), spec.Env, launchGetenv, launchHome)
	capture := func(id string, where agent.ConversationState) conversation.Capture {
		harness := harnessNameOf(provider)
		c := conversation.Capture{
			Harness:         harness,
			AdapterVersion:  qw.toolLifecycleProfileID,
			ConversationID:  id,
			StateKind:       where.Kind,
			StatePath:       where.Path,
			CredentialFiles: append([]string(nil), where.CredentialFiles...),
			Cwd:             spec.Cwd,
			Repository:      qw.Repository,
			Branch:          qw.Branch,
			HarnessPID:      pid,
		}
		c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = proc.StartedAt, proc.StartTicks, proc.BootID
		// The account the session itself ran with: its own state login
		// file (a private codex home's auth.json), else the host login
		// captured at launch (falling back to the current host login if
		// launch-time resolution was unavailable).
		c.Credential = conversation.StateCredential(c)
		if !c.Credential.Known() {
			c.Credential = launchHostCred
		}
		if !c.Credential.Known() {
			getenv, home := r.loginSource()
			c.Credential = conversation.SessionCredential(c, spec.Env, getenv, home)
		}
		if nr := qw.NativeResume; nr != nil {
			c.ResumedFrom, c.ResumeReasons = resumeOutcome(*nr, id, resumeErr)
			if resumeErr == nil && len(c.ResumeReasons) > 0 {
				// Started, but on another conversation: the status posts
				// report the session as lossy from here on.
				conversation.DowngradeStatusOutcome(qw.SessionID, c.ResumeReasons[0])
			}
		}
		return c
	}
	if resolver, ok := handle.(agent.ConversationResolver); ok {
		if id, where, ok := resolver.ResolveConversation(); ok {
			r.conversationReporter(ctx, qw.SessionID, capture(id, where))
			return
		}
		r.watchConversation(ctx, qw.SessionID, resolver, capture)
		return
	}
	locator, ok := provider.(agent.ConversationLocator)
	if !ok {
		return
	}
	id := handle.SessionID()
	if id == "" && started {
		id = qw.NativeResume.ConversationID
	}
	if id == "" {
		return
	}
	where, ok := locator.ConversationState(spec, id)
	if !ok {
		return
	}
	r.conversationReporter(ctx, qw.SessionID, capture(id, where))
}

// harnessProcessIdentity reads pid's OS start identity, or the zero
// identity when pid is unknown or no longer readable.
func harnessProcessIdentity(pid int) sessionshim.ProcessIdentity {
	if pid <= 0 {
		return sessionshim.ProcessIdentity{}
	}
	id, err := sessionshim.ProcessIdentityFor(pid)
	if err != nil {
		return sessionshim.ProcessIdentity{}
	}
	return id
}

// resumeOutcome judges a native successor's resume from what the harness
// reported: the predecessor it continues when the harness confirmed the
// requested conversation, otherwise the harness_resume_unconfirmed reason.
func resumeOutcome(nr agent.NativeResume, reportedID string, resumeErr error) (string, []conversation.Reason) {
	switch {
	case resumeErr != nil:
		return "", []conversation.Reason{{
			Code:    conversation.ReasonHarnessResumeUnconfirmed,
			Message: "the harness did not start the resume; the session runs a fresh conversation: " + resumeErr.Error(),
		}}
	case reportedID != nr.ConversationID:
		return "", []conversation.Reason{{
			Code:    conversation.ReasonHarnessResumeUnconfirmed,
			Message: fmt.Sprintf("the harness reports conversation %s, not the requested %s", reportedID, nr.ConversationID),
		}}
	default:
		return nr.PredecessorSessionID, nil
	}
}

// conversationWatchInterval is how often a session whose conversation is
// not yet known is re-resolved.
var conversationWatchInterval = 10 * time.Second

// conversationWatch is one session's pending capture.
type conversationWatch struct {
	once    sync.Once
	stop    chan struct{}
	attempt func() bool
}

// watchConversation re-resolves the session's conversation until it is
// known, reporting it once. The run's end makes one final attempt and
// stops the watch (finishConversationCapture).
func (r *Runner) watchConversation(ctx context.Context, sessionID string, resolver agent.ConversationResolver, capture func(string, agent.ConversationState) conversation.Capture) {
	w := &conversationWatch{stop: make(chan struct{})}
	var reported atomic.Bool
	w.attempt = func() bool {
		if reported.Load() {
			return true
		}
		id, where, ok := resolver.ResolveConversation()
		if !ok || !reported.CompareAndSwap(false, true) {
			return ok
		}
		r.conversationReporter(context.WithoutCancel(ctx), sessionID, capture(id, where))
		return true
	}
	r.conversationWatchMu.Lock()
	if r.conversationWatches == nil {
		r.conversationWatches = map[string]*conversationWatch{}
	}
	r.conversationWatches[sessionID] = w
	r.conversationWatchMu.Unlock()
	go func() {
		ticker := time.NewTicker(conversationWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if w.attempt() {
					return
				}
			}
		}
	}()
}

// finishConversationCapture makes the final capture attempt for a session
// whose conversation was still unresolved, and stops its watch. Called
// when the run ends, before the worker exits and the host closes the
// session's record.
func (r *Runner) finishConversationCapture(sessionID string) {
	if r == nil {
		return
	}
	r.conversationWatchMu.Lock()
	w := r.conversationWatches[sessionID]
	delete(r.conversationWatches, sessionID)
	r.conversationWatchMu.Unlock()
	if w == nil {
		return
	}
	w.once.Do(func() { close(w.stop) })
	w.attempt()
}

// conversationReportTimeout bounds one capture POST to the daemon.
const conversationReportTimeout = 5 * time.Second

// NewDaemonConversationReporter posts captures to the admitting daemon's
// POST /api/daemon/sessions/<id>/conversation with the session's own
// credential. An empty daemonURL returns nil (no reporting).
func NewDaemonConversationReporter(client *http.Client, daemonURL, token string, logger *slog.Logger) ConversationReporter {
	daemonURL = strings.TrimRight(daemonURL, "/")
	if daemonURL == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: conversationReportTimeout}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, sessionID string, capture conversation.Capture) {
		body, err := json.Marshal(capture)
		if err != nil {
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), conversationReportTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, daemonURL+"/api/daemon/sessions/"+sessionID+"/conversation", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			logger.Debug("conversation capture dropped", "sessionId", sessionID, "err", err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 300 {
			logger.Debug("conversation capture refused", "sessionId", sessionID, "status", resp.StatusCode)
		}
	}
}
