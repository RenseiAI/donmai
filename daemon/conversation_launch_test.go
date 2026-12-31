package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// The provider stands in for the vendor process. Admission, launch env,
// credential checks and the authenticated capture route all run in full.
type followupProvider struct {
	agent.Provider
	harness agent.HarnessName
	state   agent.ConversationState
	resumes atomic.Int32
}

func (p *followupProvider) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{Name: p.harness}
}

func (p *followupProvider) ConversationState(agent.Spec, string) (agent.ConversationState, bool) {
	return p.state, true
}

func (p *followupProvider) Resume(ctx context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	p.resumes.Add(1)
	if spec.Interactive != nil {
		return p.Spawn(ctx, spec)
	}
	return p.Provider.Resume(ctx, id, spec)
}

type followupPTY struct {
	agent.InteractiveCapable
}

func (followupPTY) SessionID() string { return "thread-1" }
func (p *followupProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	h, err := p.Provider.Spawn(ctx, spec)
	if err != nil || spec.Interactive == nil {
		return h, err
	}
	return followupPTY{h.(agent.InteractiveCapable)}, nil
}

func TestFollowupLaunch(t *testing.T) {
	for _, h := range []agent.HarnessName{agent.HarnessCodex, agent.HarnessClaudeCode} {
		for _, mode := range []string{"headless", interactiveRunMode} {
			for _, source := range []string{"login", "hook"} {
				t.Run(string(h)+"/"+mode+"/"+source, func(t *testing.T) {
					testFollowupLaunch(t, h, mode, source)
				})
			}
		}
	}
}

// drainSeed reads the whole typed prompt and exits one second after the last
// byte. Exiting after the first line would break off a longer prompt's write.
const drainSeed = "read -r line; stty -icanon min 0 time 10; cat >/dev/null"

func testFollowupLaunch(t *testing.T, h agent.HarnessName, mode, source string) {
	t.Setenv("HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CODEX_HOME", config)
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	for _, k := range []string{"CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	inner, err := stub.New(stub.WithSessionIDFunc(func() string { return "thread-1" }), stub.WithStubAgentCommand("/bin/sh", "-c", drainSeed))
	if err != nil {
		t.Fatal(err)
	}
	p := &followupProvider{Provider: inner, harness: h}
	key := "CODEX_API_KEY"
	if h == agent.HarnessCodex {
		if err := os.WriteFile(filepath.Join(config, "auth.json"), codexLogin("account"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := codexConversationFixture(t)
		p.state = agent.ConversationState{Kind: c.StateKind, Path: c.StatePath}
	} else {
		key = "CLAUDE_CODE_OAUTH_TOKEN"
		if err := os.WriteFile(filepath.Join(config, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"account"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		writeClaudeTranscript(t, config, "thread-1")
		p.state = agent.ConversationState{Kind: conversation.StateKindClaudeConfig, Path: config}
	}
	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = nil
	store := d.conversationStore()
	srv := newQuotaTestServer(t, d)
	platform := interactiveRetentionPlatform(t).server
	repo := interactiveRetentionBareRemote(t)
	manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	poster, err := result.NewPoster(result.Options{PlatformURL: platform.URL, WorkerID: "worker", HTTPClient: platform.Client()})
	if err != nil {
		t.Fatal(err)
	}
	reg := runner.NewRegistry()
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	r, err := runner.New(runner.Options{Registry: reg, WorktreeManager: manager, Poster: poster, HTTPClient: platform.Client(), SkipBackstop: true, SkipSteering: true, SkipPostSession: true, ConversationReporter: runner.NewDaemonConversationReporter(srv.Client(), srv.URL, "", nil)})
	if err != nil {
		t.Fatal(err)
	}
	if source == "hook" {
		d.opts.SpawnerOptions.OnPreSpawn = func(spec SessionSpec, env []string) ([]string, error) {
			value := "first"
			if spec.SessionID == "changed" || spec.SessionID == "fallback" {
				value = "other"
			}
			return append(env, key+"="+value), nil
		}
	}
	run := func(id string) error {
		t.Helper()
		spec := SessionSpec{SessionID: id, Harness: string(h), Mode: mode}
		detail := &SessionDetail{SessionID: id, Mode: mode}
		if id != "original" {
			spec.Resume = &ResumeDirective{PredecessorSessionID: "original", Mode: "native", RequireSameAccount: true, Prompt: "continue"}
			if id == "fallback" {
				spec.Resume.Mode = "auto"
				spec.Resume.RequireSameAccount = false
				spec.Resume.Briefing = "continue"
			}
			if _, err := d.admitResume(spec, detail); err != nil {
				t.Fatal(err)
			}
		}
		lease, ok := d.sessionDetails.Reserve(id, "", "")
		if !ok || !d.sessionDetails.Publish(lease, detail) {
			t.Fatal("publish")
		}
		defer d.sessionDetails.DeleteIfOwner(lease)
		published, _ := d.SessionDetail(id)
		// Use the shim spawn path to compose the worker environment. Only
		// copy the fixture key into the in-process runner.
		opts := d.opts.SpawnerOptions
		opts.ShimSpawn = func(_ SessionSpec, _ ProjectConfig, env []string) (*SessionHandle, error) {
			for _, entry := range env {
				if k, v, _ := strings.Cut(entry, "="); k == key {
					t.Setenv(k, v)
				}
			}
			return &SessionHandle{}, nil
		}
		spawner := NewWorkerSpawner(opts)
		_, claim, handled, err := spawner.spawnThroughShim(spec, &ProjectConfig{})
		if !handled || err != nil {
			t.Fatal("worker launch failed")
		}
		defer spawner.cleanupSessionTmpClaim(id, claim)
		qw := interactiveRetentionWork(repo, id, platform.URL)
		qw.Mode = mode
		qw.ResolvedProfile.Provider = agent.ProviderStub
		qw.NativeResume, qw.Resume, qw.RunPublishedAt = published.NativeResume, published.Resume, published.RunPublishedAt
		_, err = r.Run(t.Context(), qw)
		return err
	}
	if err := run("original"); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := store.Finalize("original", conversation.EndStatusEnded, "", time.Now(), time.Hour)
	if err != nil || !ok || !rec.Credential.Known() {
		t.Fatal("no verified launch capture")
	}
	if source == "hook" {
		if rec.Credential != conversation.KeyCredential(string(h), key, "first") {
			t.Fatal("hook key missed")
		}
		if err := run("changed"); err == nil || p.resumes.Load() != 0 {
			t.Fatal("changed key reached provider")
		}
		if _, ok := store.SuccessorOf("original"); ok {
			t.Fatal("refused credential consumed claim")
		}
		if err := run("fallback"); err != nil || p.resumes.Load() != 0 {
			t.Fatal("expected fresh fallback")
		}
		if _, ok := store.SuccessorOf("original"); ok {
			t.Fatal("fallback consumed claim")
		}
	} else if rec.Credential.Kind != conversation.CredentialKindHostLogin {
		t.Fatal("host login lost")
	}
	if err := run("matching"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.Get("matching")
	if err != nil || !ok || got.ResumedFrom != "original" || got.Credential != rec.Credential || p.resumes.Load() != 1 {
		t.Fatal("matching resume did not reach provider")
	}
}
