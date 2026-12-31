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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runtime/conversation"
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

// harnessNameOf returns the provider's harness identity, or "" when the
// provider does not declare one.
func harnessNameOf(provider agent.Provider) string {
	if hp, ok := provider.(agent.HarnessProvider); ok {
		return string(hp.Manifest().Name)
	}
	return ""
}

// LaunchCredential compares the projected launch, including endpoint-only
// bindings. A capture can also supply the session's private login location.
func LaunchCredential(c conversation.Capture, spec agent.Spec, getenv func(string) string, home string) conversation.Credential {
	switch c.Harness {
	case conversation.HarnessCodex:
		return codex.LaunchCredential(c, spec, getenv, home)
	case conversation.HarnessClaude:
		return claude.LaunchCredential(c, spec, getenv, home)
	default:
		return conversation.Credential{}
	}
}

func (r *Runner) checkCredential(provider agent.Provider, spec agent.Spec, want conversation.Credential) error {
	getenv, home := r.loginSource()
	got := LaunchCredential(conversation.Capture{Harness: harnessNameOf(provider)}, spec, getenv, home)
	if !got.Known() || !want.Known() {
		return fmt.Errorf("%w (%s): the session's account or key cannot be identified", ErrNativeResumeRefused, conversation.ReasonCredentialUnverified)
	}
	if got != want {
		return fmt.Errorf("%w (%s): the session runs with a different account or key than the conversation", ErrNativeResumeRefused, conversation.ReasonCredentialMismatch)
	}
	return nil
}

func (r *Runner) reportUnusedResume(ctx context.Context, qw QueuedWork) {
	if qw.NativeResume != nil && r.conversationReporter != nil && !qw.RunPublishedAt.IsZero() {
		r.conversationReporter(ctx, qw.SessionID, conversation.Capture{RunPublishedAt: qw.RunPublishedAt, ResumeNotStarted: true})
	}
}

// resumeNatively continues the predecessor's harness conversation from the
// staged copy the host prepared. It refuses before any harness starts when
// the provider cannot resume, is a different harness, or runs with a
// different account or key than the predecessor recorded.
func (r *Runner) resumeNatively(ctx context.Context, provider agent.Provider, spec agent.Spec, qw QueuedWork) (agent.Handle, error) {
	nr := *qw.NativeResume
	if err := r.checkNativeResume(provider, spec, qw); err != nil {
		// Only a normal refusal before provider.Resume proves that the
		// predecessor was unused. Keep the claim on crashes or provider errors.
		r.reportUnusedResume(ctx, qw)
		return nil, err
	}
	// spec's prompt already is the resumed conversation's first new user turn
	// (launchPromptsFor). It must not change here: a prepared plan covers it.
	spec.NativeResume = &nr
	handle, err := provider.Resume(ctx, nr.ConversationID, spec)
	if err != nil {
		return nil, fmt.Errorf("native resume of conversation %s: %w", nr.ConversationID, err)
	}
	return handle, nil
}

func (r *Runner) checkNativeResume(provider agent.Provider, spec agent.Spec, qw QueuedWork) error {
	nr := qw.NativeResume
	if !provider.Capabilities().SupportsSessionResume {
		return fmt.Errorf("%w (%s): provider %s cannot resume a session", ErrNativeResumeRefused, conversation.ReasonUnsupportedHarness, provider.Name())
	}
	if harness := harnessNameOf(provider); nr.Harness != "" && harness != nr.Harness {
		return fmt.Errorf("%w (%s): the session runs %s, the conversation is %s", ErrNativeResumeRefused, conversation.ReasonHarnessMismatch, harness, nr.Harness)
	}
	want := conversation.Credential{Kind: nr.ExpectedCredentialKind, Fingerprint: nr.ExpectedCredentialFingerprint}
	required := qw.Resume != nil && qw.Resume.RequiredCredential != nil
	if required && *qw.Resume.RequiredCredential != want {
		return fmt.Errorf("%w (%s): inconsistent credential requirement", ErrNativeResumeRefused, conversation.ReasonCredentialUnverified)
	}
	if nr.ExpectedCredentialFingerprint != "" || required {
		return r.checkCredential(provider, spec, want)
	}
	return nil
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
	harness := harnessNameOf(provider)
	getenv, home := r.loginSource()
	credential := func(c conversation.Capture) conversation.Credential { return LaunchCredential(c, spec, getenv, home) }
	capture := func(id string, where agent.ConversationState) conversation.Capture {
		c := conversation.Capture{
			LaunchCredentialVersion: conversation.LaunchCredentialVersion,
			RunPublishedAt:          qw.RunPublishedAt,
			Harness:                 harness,
			AdapterVersion:          qw.toolLifecycleProfileID,
			ConversationID:          id,
			StateKind:               where.Kind,
			StatePath:               where.Path,
			CredentialFiles:         append([]string(nil), where.CredentialFiles...),
			Cwd:                     spec.Cwd,
			Repository:              qw.Repository,
			Branch:                  qw.Branch,
			HarnessPID:              pid,
		}
		c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = proc.StartedAt, proc.StartTicks, proc.BootID
		c.Credential = credential(c)
		c.CredentialUnverified = !c.Credential.Known()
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
		// The thread may appear much later. Freeze the launch identity now,
		// before the process environment or host login can change.
		initial := credential(conversation.Capture{Harness: harness})
		credential = func(c conversation.Capture) conversation.Credential {
			// A login of the session's own replaces only the host's. A key keeps
			// its precedence and an unknown login stays unknown. Only a private
			// folder declares credential files: the shared one can hold another
			// account by now.
			if initial.Kind == conversation.CredentialKindHostLogin && len(c.CredentialFiles) > 0 {
				if own := conversation.StateCredential(c); own.Known() {
					return own
				}
			}
			return initial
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

// conversationReportTimeout bounds all attempts to report a capture to the
// daemon. It is a var so that a test can keep it away from what it proves.
var conversationReportTimeout = 5 * time.Second

func reportSetting(logger *slog.Logger, key string, fallback, maximum int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maximum {
		logger.Warn("invalid conversation report setting", "key", key, "default", fallback)
		return fallback
	}
	return n
}

// NewDaemonConversationReporter posts captures to the admitting daemon's
// POST /api/daemon/sessions/<id>/conversation with the session's own
// credential. An empty daemonURL returns nil (no reporting).
// At launch DONMAI_CONVERSATION_REPORT_ATTEMPTS sets total attempts (1–10,
// default 4). DONMAI_CONVERSATION_REPORT_BACKOFF_MS sets the linear delay
// increment (1–5000 ms, default 100). All attempts share five seconds.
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
	attempts := reportSetting(logger, "DONMAI_CONVERSATION_REPORT_ATTEMPTS", 4, 10)
	backoff := time.Duration(reportSetting(logger, "DONMAI_CONVERSATION_REPORT_BACKOFF_MS", 100, 5000)) * time.Millisecond
	return func(ctx context.Context, sessionID string, capture conversation.Capture) {
		body, err := json.Marshal(capture)
		if err != nil {
			logger.Warn("conversation capture failed", "reason", "cannot encode capture")
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		// Let each request use the remaining budget so a slow forwarder
		// can finish. Retry early failures with the same capture (including
		// its account) even if the first write succeeded but its reply was lost.
		budget, cancel := context.WithTimeout(context.WithoutCancel(ctx), conversationReportTimeout)
		defer cancel()

		url := daemonURL + "/api/daemon/sessions/" + sessionID + "/conversation"
		for attempt := 1; attempt <= attempts; attempt++ {
			status, reason := postConversation(budget, client, url, token, body)
			if reason == "" {
				return
			}
			if attempt == attempts || budget.Err() != nil {
				logger.Warn("conversation capture failed", "reason", reason, "status", status, "attempts", attempt)
				return
			}
			select {
			case <-budget.Done():
				logger.Warn("conversation capture failed", "reason", "report deadline exceeded", "last_failure", reason, "status", status, "attempts", attempt)
				return
			case <-time.After(time.Duration(attempt) * backoff):
			}
		}
	}
}

// Return only safe diagnostics. Neither transport errors nor daemon response
// bodies are suitable for logging.
func postConversation(ctx context.Context, client *http.Client, url, token string, body []byte) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "invalid capture request"
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, "request timed out"
		}
		return 0, "transport error"
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, "daemon refused capture"
	}
	return resp.StatusCode, ""
}
