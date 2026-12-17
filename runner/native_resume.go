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
	"strings"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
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
		home, _ := os.UserHomeDir()
		got := conversation.CredentialFor(nr.Harness, spec.Env, os.Getenv, home)
		want := conversation.Credential{Kind: nr.ExpectedCredentialKind, Fingerprint: nr.ExpectedCredentialFingerprint}
		if got != want {
			return nil, fmt.Errorf("%w (%s): the session runs with a different account or key than the conversation", ErrNativeResumeRefused, conversation.ReasonCredentialMismatch)
		}
	}
	spec.NativeResume = &nr
	handle, err := provider.Resume(ctx, nr.ConversationID, spec)
	if err != nil {
		return nil, fmt.Errorf("native resume of conversation %s: %w", nr.ConversationID, err)
	}
	return handle, nil
}

// reportConversation hands the started session's conversation locator to
// the configured reporter. resumed is true when the harness continued the
// predecessor's conversation natively, false for a fresh one (including an
// auto resume that fell back). A provider that cannot locate its
// conversation, or a handle with no conversation id yet, reports nothing.
func (r *Runner) reportConversation(ctx context.Context, provider agent.Provider, spec agent.Spec, qw QueuedWork, handle agent.Handle, pid int, resumed bool) {
	if r == nil || r.conversationReporter == nil || handle == nil || qw.SessionID == "" {
		return
	}
	locator, ok := provider.(agent.ConversationLocator)
	if !ok {
		return
	}
	id := handle.SessionID()
	if id == "" && resumed {
		id = qw.NativeResume.ConversationID
	}
	if id == "" {
		return
	}
	where, ok := locator.ConversationState(spec, id)
	if !ok {
		return
	}
	harness := harnessNameOf(provider)
	home, _ := os.UserHomeDir()
	capture := conversation.Capture{
		Harness:         harness,
		AdapterVersion:  qw.toolLifecycleProfileID,
		ConversationID:  id,
		StateKind:       where.Kind,
		StatePath:       where.Path,
		CredentialFiles: append([]string(nil), where.CredentialFiles...),
		Cwd:             spec.Cwd,
		Repository:      qw.Repository,
		Branch:          qw.Branch,
		Credential:      conversation.CredentialFor(harness, spec.Env, os.Getenv, home),
		HarnessPID:      pid,
	}
	if resumed {
		capture.ResumedFrom = qw.NativeResume.PredecessorSessionID
	}
	r.conversationReporter(ctx, qw.SessionID, capture)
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
