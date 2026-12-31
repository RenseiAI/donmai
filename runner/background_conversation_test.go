package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

type backgroundProvider struct {
	agent.Provider
	harness agent.HarnessName
	state   agent.ConversationState
}

func (p backgroundProvider) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{Name: p.harness}
}

func (p backgroundProvider) ConversationState(agent.Spec, string) (agent.ConversationState, bool) {
	return p.state, true
}

func TestBackgroundConversation(t *testing.T) {
	defer func(limit time.Duration) { conversationReportTimeout = limit }(conversationReportTimeout)
	conversationReportTimeout = 10 * testlimit.Hang
	for _, tc := range []struct {
		harness   agent.HarnessName
		kind, key string
	}{
		{agent.HarnessCodex, conversation.StateKindCodexHome, "CODEX_API_KEY"},
		{agent.HarnessClaudeCode, conversation.StateKindClaudeConfig, "ANTHROPIC_API_KEY"},
	} {
		t.Run(string(tc.harness), func(t *testing.T) {
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			p := backgroundProvider{inner, tc.harness, agent.ConversationState{Kind: tc.kind, Path: home}}
			provider := agent.DecorateProvider(p, func(agent.Spec) []agent.ExtensionDelivery { return nil })
			store := conversation.NewStore(t.TempDir())
			qw := QueuedWork{}
			qw.SessionID = "background"
			spec := agent.Spec{Env: map[string]string{tc.key: t.Name()}}
			// A forwarder may need more than 1.5 seconds to dispatch and
			// drop the request if its client disconnects in the meantime.
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/api/daemon/sessions/background/conversation" {
					t.Error("wrong capture endpoint")
				}
				calls.Add(1)
				var c conversation.Capture
				if err := json.NewDecoder(req.Body).Decode(&c); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-req.Context().Done():
					return
				case <-time.After(1700 * time.Millisecond):
				}
				if _, err := store.Capture("background", c, time.Now()); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			r := &Runner{
				logger:               slog.Default(),
				loginLookup:          codexLoginAt(home),
				conversationReporter: NewDaemonConversationReporter(srv.Client(), srv.URL, "", nil),
			}
			h, err := r.spawnWithRetry(t.Context(), provider, spec, &qw)
			if err != nil {
				t.Fatal(err)
			}
			var conversationID string
			for event := range h.Events() {
				if init, ok := event.(agent.InitEvent); ok {
					conversationID = init.SessionID
				}
			}
			r.finishConversationCapture(qw.SessionID)
			rec, found, err := store.Finalize(qw.SessionID, conversation.EndStatusEnded, "", time.Now(), time.Hour)
			if !found || err != nil || calls.Load() != 1 {
				t.Fatalf("expected one successful capture (found=%v, err=%v, attempts=%d)", found, err, calls.Load())
			}
			want := conversation.CredentialFor(string(tc.harness), spec.Env, nil, home)
			if !want.Known() || rec.Credential != want || rec.ConversationID != conversationID {
				t.Fatal("wrong conversation or account")
			}
		})
	}
}

func TestConversationReportRetry(t *testing.T) {
	var calls atomic.Int32
	store := conversation.NewStore(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var c conversation.Capture
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
		}
		if _, err := store.Capture("background", c, time.Now()); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	report := NewDaemonConversationReporter(srv.Client(), srv.URL, "", nil)
	report(t.Context(), "background", conversation.Capture{Harness: conversation.HarnessCodex, ConversationID: "thread", StateKind: conversation.StateKindCodexHome, StatePath: t.TempDir()})
	if _, found, err := store.Get("background"); !found || err != nil || calls.Load() != 2 {
		t.Fatalf("capture missing after temporary refusal, attempts=%d", calls.Load())
	}
}

func TestConversationReportWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "private detail", http.StatusForbidden) }))
	defer srv.Close()
	var buf bytes.Buffer
	report := NewDaemonConversationReporter(srv.Client(), srv.URL, "", slog.New(slog.NewTextHandler(&buf, nil)))
	report(t.Context(), "background", conversation.Capture{})
	if s := buf.String(); !strings.Contains(s, "WARN") || !strings.Contains(s, "403") || strings.Contains(s, "private detail") {
		t.Fatal("missing safe warning with refusal status")
	}
}

func TestConversationReportTimeout(t *testing.T) {
	for _, tc := range []struct {
		clientTimeout time.Duration
		wantCalls     int
	}{
		{0, 1},
		{1500 * time.Millisecond, 3},
	} {
		synctest.Test(t, func(t *testing.T) {
			var buf bytes.Buffer
			calls := 0
			client := &http.Client{Timeout: tc.clientTimeout, Transport: deliveryTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				<-req.Context().Done()
				return nil, req.Context().Err()
			})}
			report := NewDaemonConversationReporter(client, "http://example.invalid", "", slog.New(slog.NewTextHandler(&buf, nil)))
			start := time.Now()
			report(t.Context(), "background", conversation.Capture{})
			if calls != tc.wantCalls || time.Since(start) > conversationReportTimeout || !strings.Contains(buf.String(), "request timed out") {
				t.Fatalf("unexpected timeout handling after %d calls in %s", calls, time.Since(start))
			}
		})
	}
}

func TestConversationReportBackoff(t *testing.T) {
	for _, tc := range []struct {
		name, attempts, delay string
		latency, elapsed      time.Duration
		calls                 int
		warning               string
	}{
		{"deadline", "", "", 4930 * time.Millisecond, 5 * time.Second, 1, "status=503"},
		{"recovery", "", "", 0, 600 * time.Millisecond, 4, ""},
		{"configured", "2", "250", 0, 250 * time.Millisecond, 2, "status=503"},
		{"invalid", "999", "-1", 0, 600 * time.Millisecond, 4, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DONMAI_CONVERSATION_REPORT_ATTEMPTS", tc.attempts)
			t.Setenv("DONMAI_CONVERSATION_REPORT_BACKOFF_MS", tc.delay)
			synctest.Test(t, func(t *testing.T) {
				var buf bytes.Buffer
				start := time.Now()
				calls := 0
				client := &http.Client{Transport: deliveryTransport(func(*http.Request) (*http.Response, error) {
					calls++
					time.Sleep(tc.latency)
					status := http.StatusServiceUnavailable
					if time.Since(start) >= 500*time.Millisecond && tc.latency == 0 {
						status = http.StatusOK
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				})}
				report := NewDaemonConversationReporter(client, "http://example.invalid", "", slog.New(slog.NewTextHandler(&buf, nil)))
				report(t.Context(), "background", conversation.Capture{})
				if calls != tc.calls || time.Since(start) != tc.elapsed || !strings.Contains(buf.String(), tc.warning) || (tc.warning == "" && buf.Len() != 0) {
					t.Fatalf("calls=%d elapsed=%s logs=%s", calls, time.Since(start), buf.String())
				}
			})
		})
	}
}

func TestShadowClaudeCapture(t *testing.T) {
	for _, mode := range []agent.AuthMode{agent.AuthHostSession, agent.AuthLocal} {
		t.Run(string(mode), func(t *testing.T) {
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			login := filepath.Join(home, ".claude.json")
			writeLogin := func(account string) {
				t.Helper()
				if err := os.WriteFile(login, []byte(`{"oauthAccount":{"accountUuid":"`+account+`"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeLogin("first")
			p := backgroundProvider{inner, agent.HarnessClaudeCode, agent.ConversationState{Kind: conversation.StateKindClaudeConfig, Path: home}}
			provider := agent.DecorateProvider(p, func(agent.Spec) []agent.ExtensionDelivery { return nil })
			var captured conversation.Capture
			r := &Runner{logger: slog.Default(), loginLookup: codexLoginAt(home), conversationReporter: func(_ context.Context, _ string, c conversation.Capture) { captured = c }}
			spec := agent.Spec{AuthMode: mode, Env: map[string]string{"CLAUDE_CONFIG_DIR": home, "ANTHROPIC_API_KEY": t.Name(), "ANTHROPIC_AUTH_TOKEN": t.Name()}}
			qw := QueuedWork{}
			qw.SessionID = "original"
			spawn := func() error {
				h, err := r.spawnWithRetry(t.Context(), provider, spec, &qw)
				if err != nil {
					return err
				}
				for event := range h.Events() {
					if _, failed := event.(agent.ErrorEvent); failed {
						t.Error("unexpected provider error during Claude conversation")
					}
				}
				return nil
			}
			if err := spawn(); err != nil {
				t.Fatal(err)
			}
			want := conversation.LoginFileCredential(conversation.HarnessClaude, login)
			if !want.Known() || captured.Credential != want {
				t.Fatalf("captured=%s want=host-login", captured.Credential.Kind)
			}
			qw.SessionID = "successor"
			qw.NativeResume = &agent.NativeResume{Strict: true, Harness: captured.Harness, ConversationID: captured.ConversationID, ExpectedCredentialKind: want.Kind, ExpectedCredentialFingerprint: want.Fingerprint}
			if err := spawn(); err != nil {
				t.Fatal(err)
			}
			spec.Env = map[string]string{"CLAUDE_CONFIG_DIR": home}
			if err := spawn(); err != nil {
				t.Fatal(err)
			}
			writeLogin("second")
			if err := spawn(); err == nil || !strings.Contains(err.Error(), conversation.ReasonCredentialMismatch) {
				t.Fatalf("changed account should be refused, got %v", err)
			}
			if err := os.Remove(login); err != nil {
				t.Fatal(err)
			}
			if err := spawn(); err == nil || !strings.Contains(err.Error(), conversation.ReasonCredentialUnverified) {
				t.Fatalf("unknown account should be refused, got %v", err)
			}
		})
	}
}
