package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

type polledClaude struct {
	agent.Provider
	t      *testing.T
	config string
}

func (p polledClaude) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{Name: agent.HarnessClaudeCode}
}

func (p polledClaude) ConversationState(spec agent.Spec, id string) (agent.ConversationState, bool) {
	if spec.Env["ANTHROPIC_API_KEY"] == "" || spec.Env["ANTHROPIC_AUTH_TOKEN"] == "" {
		p.t.Error("runner did not receive the polled credentials")
	}
	writeClaudeTranscript(p.t, p.config, id)
	return agent.ConversationState{Kind: conversation.StateKindClaudeConfig, Path: p.config}, true
}

func writeClaudeTranscript(t *testing.T, config, id string) {
	t.Helper()
	dir := filepath.Join(config, "projects", "example")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte("turn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPolledClaudeResume(t *testing.T) {
	for _, mode := range []agent.AuthMode{agent.AuthHostSession, agent.AuthLocal} {
		t.Run(string(mode), func(t *testing.T) {
			config := t.TempDir()
			login := filepath.Join(config, ".claude.json")
			if err := os.WriteFile(login, []byte(`{"oauthAccount":{"accountUuid":"first"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			item := PollWorkItem{
				SessionID: "original", Harness: conversation.HarnessClaude,
				ResolvedProfile: &SessionResolvedProfile{AuthMode: string(mode)},
				Env: map[string]string{
					"CLAUDE_CONFIG_DIR":    config,
					"ANTHROPIC_API_KEY":    "example-key",
					"ANTHROPIC_AUTH_TOKEN": "example-token",
				},
			}
			// The worker inherits declared credentials from the spawner.
			for k, v := range item.Env {
				t.Setenv(k, v)
			}
			t.Setenv("DONMAI_INJECTED_ENV_KEYS", "ANTHROPIC_API_KEY,ANTHROPIC_AUTH_TOKEN")
			t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
			d := newConversationDaemon(t)
			d.opts.conversationHostCredential = nil
			store := d.conversationStore()
			server := interactiveRetentionPlatform(t).server
			repo := interactiveRetentionBareRemote(t)
			manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			poster, err := result.NewPoster(result.Options{PlatformURL: server.URL, WorkerID: "worker", HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			reg := runner.NewRegistry()
			if err := reg.Register(polledClaude{inner, t, config}); err != nil {
				t.Fatal(err)
			}
			r, err := runner.New(runner.Options{
				Registry: reg, WorktreeManager: manager, Poster: poster, HTTPClient: server.Client(), SkipBackstop: true, SkipSteering: true, SkipPostSession: true,
				ConversationReporter: func(_ context.Context, id string, c conversation.Capture) {
					if _, err := store.Capture(id, c, time.Now()); err != nil {
						t.Error(err)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			run := func(spec SessionSpec, detail *SessionDetail) {
				t.Helper()
				var qw runner.QueuedWork
				qw.SessionID, qw.Repository, qw.Body = spec.SessionID, repo, "continue"
				qw.WorkerID, qw.PlatformURL = "worker", server.URL
				qw.ResolvedProfile = runner.ResolvedProfile{Provider: agent.ProviderStub, AuthMode: agent.AuthMode(spec.AuthMode)}
				qw.Env, qw.NativeResume = spec.Env, detail.NativeResume
				if _, err := r.Run(t.Context(), qw); err != nil {
					t.Fatal(err)
				}
			}
			first := PollItemToSessionSpec(item, nil)
			d.recordLaunchReceipt(first, nil, nil)
			receipt, ok, err := store.GetLaunchReceipt(first.SessionID)
			if err != nil || !ok || receipt.Credential != conversation.LoginFileCredential(item.Harness, login) {
				t.Fatalf("wrong launch credential: %v", err)
			}
			run(first, &SessionDetail{})
			rec, found, err := store.Finalize(first.SessionID, conversation.EndStatusEnded, "", time.Now(), time.Hour)
			if err != nil || !found || !rec.Credential.Known() || rec.Credential != conversation.LoginFileCredential(item.Harness, login) {
				t.Fatalf("missing host capture: %v", err)
			}
			item.SessionID = "followup"
			item.Resume = &ResumeDirective{Mode: "native", PredecessorSessionID: first.SessionID, ConversationID: rec.ConversationID, RequireSameAccount: true, Prompt: "continue"}
			next := PollItemToSessionSpec(item, nil)
			detail := PollItemToSessionDetail(item, nil, server.URL, "", "worker")
			release, err := d.admitResume(next, detail)
			if err != nil {
				t.Fatal(err)
			}
			defer release(true)
			if detail.NativeResume == nil || detail.NativeResume.ExpectedCredentialFingerprint == "" {
				t.Fatal("no verified native admission")
			}
			run(next, detail)
			got, found, err := store.Get(next.SessionID)
			if err != nil || !found || got.ResumedFrom != first.SessionID || got.ConversationID != rec.ConversationID || got.Credential != rec.Credential {
				t.Fatalf("original conversation not resumed: %v", err)
			}
		})
	}
}

func TestPolledClaudeAccountCheck(t *testing.T) {
	const first = `{"oauthAccount":{"accountUuid":"first"}}`
	const other = `{"oauthAccount":{"accountUuid":"other"}}`
	const mismatch = conversation.ReasonCredentialMismatch
	// A work item alone cannot prove that a blocked credential reached the runner.
	const unverified = conversation.ReasonCredentialUnverified
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	for _, tc := range []struct {
		name                     string
		keyed                    bool
		login, mode, key, reason string
	}{
		{"switched login", false, other, "host-session", "one", mismatch},
		{"unknown login", false, "{}", "local", "one", conversation.ReasonCredentialUnverified},
		{"key to login", true, first, "host-session", "one", mismatch},
		{"login to key", false, first, "byok", "one", unverified},
		{"different keys", true, first, "byok", "two", unverified},
		{"missing mode", false, first, "", "one", unverified},
		{"unknown mode", false, first, "future", "one", unverified},
		{"no override", false, first, "byok", "", ""},
		{"same login", false, first, "local", "one", ""},
	} {
		for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
			for _, mode := range []string{"native", "lossy"} {
				t.Run(tc.name+"/"+mode+"/"+name, func(t *testing.T) {
					d := newConversationDaemon(t)
					d.opts.conversationHostCredential = nil
					store := d.conversationStore()
					config := t.TempDir()
					login := filepath.Join(config, ".claude.json")
					if err := os.WriteFile(login, []byte(first), 0o600); err != nil {
						t.Fatal(err)
					}
					env := map[string]string{"CLAUDE_CONFIG_DIR": config}
					if tc.keyed {
						env[name] = "one"
					}
					c := conversation.Capture{
						LaunchCredentialVersion: conversation.LaunchCredentialVersion,
						Harness:                 conversation.HarnessClaude, StateKind: conversation.StateKindClaudeConfig,
						StatePath: config, ConversationID: "thread",
						Credential: conversation.CredentialFor(conversation.HarnessClaude, env, nil, ""),
					}
					writeClaudeTranscript(t, config, c.ConversationID)
					if _, err := store.Capture("original", c, time.Now()); err != nil {
						t.Fatal(err)
					}
					if _, _, err := store.Finalize("original", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(login, []byte(tc.login), 0o600); err != nil {
						t.Fatal(err)
					}
					env[name] = tc.key
					item := PollWorkItem{
						SessionID: "followup", Harness: c.Harness, Env: env, ResolvedProfile: &SessionResolvedProfile{AuthMode: tc.mode},
						Resume: &ResumeDirective{Mode: mode, PredecessorSessionID: "original", RequireSameAccount: true},
					}
					release, err := d.admitResume(PollItemToSessionSpec(item, nil), &SessionDetail{})
					defer release(true)
					if tc.reason == "" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					var refusal *ResumeRefusal
					if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, tc.reason) {
						t.Fatalf("expected %s, got %v", tc.reason, err)
					}
				})
			}
		}
	}
}
