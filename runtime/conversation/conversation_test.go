package conversation

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestCredentialFor(t *testing.T) {
	t.Parallel()
	getenv := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	key := CredentialFor(HarnessClaude, map[string]string{"ANTHROPIC_API_KEY": "k1"}, nil, "/home/u")
	home := t.TempDir()
	writeClaudeAccount(t, home, "acct-1")
	codexHome := t.TempDir()
	writeCodexAuth(t, codexHome, "acct-1", "user-1")
	tests := []struct {
		name     string
		harness  string
		env      map[string]string
		process  map[string]string
		wantKind string
		sameAs   *Credential
		differs  *Credential
	}{
		{name: "claude api key", harness: HarnessClaude, env: map[string]string{"ANTHROPIC_API_KEY": "k1"}, wantKind: CredentialKindAPIKey, sameAs: &key},
		{name: "claude other key differs", harness: HarnessClaude, env: map[string]string{"ANTHROPIC_API_KEY": "k2"}, wantKind: CredentialKindAPIKey, differs: &key},
		{name: "claude host login", harness: HarnessClaude, wantKind: CredentialKindHostLogin},
		{name: "codex api key", harness: HarnessCodex, env: map[string]string{"OPENAI_API_KEY": "sk"}, wantKind: CredentialKindAPIKey},
		{name: "codex host login from process home", harness: HarnessCodex, process: map[string]string{"CODEX_HOME": codexHome}, wantKind: CredentialKindHostLogin},
		{name: "codex login without an account is unknown", harness: HarnessCodex, process: map[string]string{"CODEX_HOME": t.TempDir()}, wantKind: ""},
		{name: "unknown harness", harness: "pi", env: map[string]string{"ANTHROPIC_API_KEY": "k1"}, wantKind: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := CredentialFor(tc.harness, tc.env, getenv(tc.process), home)
			if got.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if tc.wantKind != "" && len(got.Fingerprint) != 32 {
				t.Fatalf("fingerprint %q is not a 128-bit hex digest", got.Fingerprint)
			}
			for _, secret := range tc.env {
				if got.Fingerprint == secret {
					t.Fatal("fingerprint carries the secret")
				}
			}
			if tc.sameAs != nil && got != *tc.sameAs {
				t.Fatalf("same key gave %+v, want %+v", got, *tc.sameAs)
			}
			if tc.differs != nil && got == *tc.differs {
				t.Fatal("a different key produced the same fingerprint")
			}
		})
	}
}

func TestCaptureValidate(t *testing.T) {
	t.Parallel()
	ok := Capture{Harness: HarnessCodex, ConversationID: "t1", StateKind: StateKindCodexHome, StatePath: "/h", CredentialFiles: []string{"/h/auth.json"}}
	tests := []struct {
		name   string
		mutate func(*Capture)
		valid  bool
	}{
		{"valid", func(*Capture) {}, true},
		{"no harness", func(c *Capture) { c.Harness = "" }, false},
		{"traversal id", func(c *Capture) { c.ConversationID = "../x" }, false},
		{"unknown kind", func(c *Capture) { c.StateKind = "other" }, false},
		{"relative path", func(c *Capture) { c.StatePath = "rel" }, false},
		{"credential outside state", func(c *Capture) { c.CredentialFiles = []string{"/etc/passwd"} }, false},
		{"gateway bearer", func(c *Capture) { c.CredentialFiles = []string{"/h/mcp-gateway-fallback-bearer"} }, true},
		{"undeclared file in state", func(c *Capture) { c.CredentialFiles = []string{"/h/config.toml"} }, false},
		{"credential nested in state", func(c *Capture) { c.CredentialFiles = []string{"/h/sessions/auth.json"} }, false},
		{"claude config declares none", func(c *Capture) {
			c.Harness, c.StateKind, c.CredentialFiles = HarnessClaude, StateKindClaudeConfig, []string{"/h/auth.json"}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := ok
			c.CredentialFiles = slices.Clone(ok.CredentialFiles)
			tc.mutate(&c)
			if err := c.Validate(); (err == nil) != tc.valid {
				t.Fatalf("Validate() = %v, want valid=%v", err, tc.valid)
			}
		})
	}
}

// codexFixture builds a per-session codex home with one rollout of the
// session's thread, one of an unrelated thread, and a credential link.
func codexFixture(t *testing.T) Capture {
	t.Helper()
	home := filepath.Join(t.TempDir(), "donmai-codex-home-1")
	writeFile(t, filepath.Join(home, "sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl"), "rollout-of-thread-1\n")
	writeFile(t, filepath.Join(home, "sessions/2026/12/17/rollout-2026-12-17T00-00-00-other.jsonl"), "other\n")
	writeFile(t, filepath.Join(home, "auth.json"), `{"secret":"x"}`)
	writeFile(t, filepath.Join(home, "config.toml"), "")
	return Capture{
		LaunchCredentialVersion: LaunchCredentialVersion,
		Harness:                 HarnessCodex, ConversationID: "thread-1", StateKind: StateKindCodexHome, StatePath: home,
		CredentialFiles: []string{filepath.Join(home, "auth.json")},
		Credential:      Credential{Kind: CredentialKindHostLogin, Fingerprint: "f"},
	}
}

func claudeFixture(t *testing.T) Capture {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), ".claude")
	writeFile(t, filepath.Join(cfg, "projects/-old-cwd/conv-1.jsonl"), "{\"type\":\"user\"}\n")
	writeFile(t, filepath.Join(cfg, "projects/-old-cwd/conv-1/subagents/a.jsonl"), "side\n")
	writeFile(t, filepath.Join(cfg, "projects/-old-cwd/conv-2.jsonl"), "unrelated\n")
	writeFile(t, filepath.Join(cfg, ".credentials.json"), "secret")
	return Capture{Harness: HarnessClaude, ConversationID: "conv-1", StateKind: StateKindClaudeConfig, StatePath: cfg, Cwd: "/old/cwd"}
}

func TestRecapturePreservesKnownCredential(t *testing.T) {
	t.Parallel()
	store := NewStore(t.TempDir())
	c := codexFixture(t)
	want := Credential{Kind: CredentialKindHostLogin, Fingerprint: "login-a"}
	c.Credential = want
	now := time.Now()
	if _, err := store.Capture("s1", c, now); err != nil {
		t.Fatal(err)
	}
	c.Credential = Credential{}
	rec, err := store.Capture("s1", c, now.Add(time.Minute))
	if err != nil || rec.Credential != want {
		t.Fatalf("refresh credential = %v, err = %v, want %v", rec.Credential, err, want)
	}
}

func TestFinalizeRetainsConversationAndDeletesCredentials(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		capture      func(*testing.T) Capture
		wantRetained []string
		wantAbsent   []string
		wantDeleted  []string
		keepsSource  []string
	}{
		{
			name:         "codex keeps only this thread and deletes the auth link",
			capture:      codexFixture,
			wantRetained: []string{"sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl"},
			wantAbsent:   []string{"sessions/2026/12/17/rollout-2026-12-17T00-00-00-other.jsonl", "auth.json", "config.toml"},
			wantDeleted:  []string{"auth.json"},
			keepsSource:  []string{"sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl", "config.toml"},
		},
		{
			name:         "claude keeps the transcript and its sidechain, never the login",
			capture:      claudeFixture,
			wantRetained: []string{"projects/-old-cwd/conv-1.jsonl", "projects/-old-cwd/conv-1/subagents/a.jsonl"},
			wantAbsent:   []string{"projects/-old-cwd/conv-2.jsonl", ".credentials.json"},
			keepsSource:  []string{".credentials.json", "projects/-old-cwd/conv-1.jsonl"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(t.TempDir())
			c := tc.capture(t)
			if _, err := store.Capture("s1", c, now); err != nil {
				t.Fatal(err)
			}
			rec, found, err := store.Finalize("s1", EndStatusEnded, "completed", now, 30*24*time.Hour)
			if err != nil || !found {
				t.Fatalf("Finalize: found=%v err=%v", found, err)
			}
			if !rec.Retained || rec.RetainedFiles != len(tc.wantRetained) {
				t.Fatalf("retained=%v files=%d, want %d", rec.Retained, rec.RetainedFiles, len(tc.wantRetained))
			}
			if want := now.Add(30 * 24 * time.Hour); rec.RetainUntil == nil || !rec.RetainUntil.Equal(want) {
				t.Fatalf("retainUntil = %v, want %v", rec.RetainUntil, want)
			}
			root, _ := store.RetainedPath("s1")
			for _, rel := range tc.wantRetained {
				if !exists(filepath.Join(root, rel)) {
					t.Errorf("retained copy lacks %s", rel)
				}
			}
			for _, rel := range tc.wantAbsent {
				if exists(filepath.Join(root, rel)) {
					t.Errorf("retained copy holds %s", rel)
				}
			}
			for _, rel := range tc.wantDeleted {
				if exists(filepath.Join(c.StatePath, rel)) {
					t.Errorf("credential %s survived the end", rel)
				}
			}
			for _, rel := range tc.keepsSource {
				if !exists(filepath.Join(c.StatePath, rel)) {
					t.Errorf("finalize removed harness file %s it does not own", rel)
				}
			}
			// Idempotent: a second end changes nothing.
			again, _, err := store.Finalize("s1", EndStatusFailed, "later", now.Add(time.Hour), time.Hour)
			if err != nil || again.EndStatus != EndStatusEnded || !again.EndedAt.Equal(now) {
				t.Fatalf("second Finalize rewrote the end: %+v err=%v", again, err)
			}
			if _, err := store.Capture("s1", c, now); err == nil {
				t.Fatal("capture after the end was accepted")
			}
		})
	}
}

func TestSweepHonoursRetention(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	retention := 30 * 24 * time.Hour
	tests := []struct {
		name      string
		endedAt   time.Time
		retention time.Duration
		removed   bool
	}{
		{"inside retention", now.Add(-29 * 24 * time.Hour), retention, false},
		{"past retention", now.Add(-31 * 24 * time.Hour), retention, true},
		{"configured shorter retention", now.Add(-2 * time.Hour), time.Hour, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(t.TempDir())
			if _, err := store.Capture("s1", codexFixture(t), tc.endedAt); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.Finalize("s1", EndStatusEnded, "", tc.endedAt, tc.retention); err != nil {
				t.Fatal(err)
			}
			removed, err := store.Sweep(now, tc.retention, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(removed, "s1"); got != tc.removed {
				t.Fatalf("removed=%v, want %v", got, tc.removed)
			}
			_, found, _ := store.Get("s1")
			if found == tc.removed {
				t.Fatalf("record present=%v after sweep, want %v", found, !tc.removed)
			}
		})
	}
}

func TestStageCopiesAndKeepsTheOriginal(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tests := []struct {
		name    string
		capture func(*testing.T) Capture
		place   func(t *testing.T, staged string) string
	}{
		{
			name:    "codex rollout lands in the successor home",
			capture: codexFixture,
			place: func(t *testing.T, staged string) string {
				home := t.TempDir()
				if err := StageCodexHome(staged, home, "thread-1"); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(home, "sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl")
			},
		},
		{
			name:    "claude transcript lands under the successor cwd's project",
			capture: claudeFixture,
			place: func(t *testing.T, staged string) string {
				cfg := t.TempDir()
				cwd := filepath.Join(t.TempDir(), "new.wt", "succ")
				if err := os.MkdirAll(cwd, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := StageClaudeConfig(staged, cfg, cwd, "conv-1"); err != nil {
					t.Fatal(err)
				}
				if !exists(filepath.Join(cfg, "projects", ClaudeProjectDirName(cwd), "conv-1", "subagents", "a.jsonl")) {
					t.Fatal("sidechain was not staged")
				}
				return filepath.Join(cfg, "projects", ClaudeProjectDirName(cwd), "conv-1.jsonl")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(t.TempDir())
			c := tc.capture(t)
			if _, err := store.Capture("pred", c, now); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.Finalize("pred", EndStatusEnded, "", now, time.Hour); err != nil {
				t.Fatal(err)
			}
			staged, err := store.Stage("pred", "succ")
			if err != nil {
				t.Fatal(err)
			}
			placed := tc.place(t, staged)
			if !exists(placed) {
				t.Fatalf("conversation not placed at %s", placed)
			}
			if !store.RetainedReadable("pred") {
				t.Fatal("staging moved the retained copy")
			}
			if _, err := store.Stage("pred", "pred"); err == nil {
				t.Fatal("staging onto the predecessor itself was accepted")
			}
		})
	}
}

func TestClaudeProjectDirName(t *testing.T) {
	t.Parallel()
	if got := ClaudeProjectDirName("/home/dev/x.wt/b_c"); got != "-home-dev-x-wt-b-c" {
		t.Fatalf("got %q", got)
	}
}

func TestDecide(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	cred := Credential{Kind: CredentialKindAPIKey, Fingerprint: "aa"}
	good := func() *Record {
		return &Record{SessionID: "p", Capture: Capture{Harness: HarnessCodex, ConversationID: "t", Credential: cred}, EndedAt: &past, Retained: true, RetainUntil: &future}
	}
	tests := []struct {
		name     string
		rec      func() *Record
		readable bool
		liveness Liveness
		req      Request
		wantMode Mode
		refused  bool
		code     string
	}{
		{"all preconditions hold", good, true, LivenessEnded, Request{Mode: ModeAuto, Credential: cred}, ModeNative, false, ""},
		{"unidentified successor native", good, true, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonCredentialUnverified},
		{"unidentified successor auto", good, true, LivenessEnded, Request{Mode: ModeAuto}, ModeLossy, false, ReasonCredentialUnverified},
		{"lossy asked", good, true, LivenessEnded, Request{Mode: ModeLossy}, ModeLossy, false, ""},
		{"running refuses even lossy", good, true, LivenessRunning, Request{Mode: ModeLossy}, "", true, ReasonPredecessorRunning},
		{"unproven refuses", good, true, LivenessUnproven, Request{Mode: ModeAuto}, "", true, ReasonPredecessorLivenessUnproven},
		{"missing record auto", func() *Record { return nil }, false, LivenessEnded, Request{Mode: ModeAuto}, ModeLossy, false, ReasonStateMissing},
		{"missing record native", func() *Record { return nil }, false, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonStateMissing},
		{"state gone from disk", good, false, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonStateMissing},
		{"expired", func() *Record { r := good(); r.RetainUntil = &past; return r }, true, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonStateExpired},
		{"unsupported harness", func() *Record { r := good(); r.Harness = "pi"; return r }, true, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonUnsupportedHarness},
		{"unqualified adapter version", func() *Record { r := good(); r.AdapterVersion = "codex/interactive/tool-lifecycle-v3"; return r }, true, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonUnsupportedHarness},
		{"qualified adapter version", func() *Record { r := good(); r.AdapterVersion = "codex/headless/tool-lifecycle-v1"; return r }, true, LivenessEnded, Request{Mode: ModeNative, Credential: cred}, ModeNative, false, ""},
		{"harness mismatch", good, true, LivenessEnded, Request{Mode: ModeNative, Harness: HarnessClaude}, "", true, ReasonHarnessMismatch},
		{"credential mismatch auto", good, true, LivenessEnded, Request{Mode: ModeAuto, Credential: Credential{Kind: CredentialKindAPIKey, Fingerprint: "bb"}}, ModeLossy, false, ReasonCredentialMismatch},
		{"credential mismatch native", good, true, LivenessEnded, Request{Mode: ModeNative, Credential: Credential{Kind: CredentialKindHostLogin, Fingerprint: "aa"}}, "", true, ReasonCredentialMismatch},
		{"no recorded credential", func() *Record { r := good(); r.Credential = Credential{}; return r }, true, LivenessEnded, Request{Mode: ModeNative}, "", true, ReasonCredentialUnverified},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Decide(tc.rec(), tc.readable, tc.liveness, tc.req, now)
			if got.Mode != tc.wantMode || got.Refused != tc.refused {
				t.Fatalf("Decide = %+v, want mode=%q refused=%v", got, tc.wantMode, tc.refused)
			}
			has := tc.code == ""
			for _, r := range got.Reasons {
				has = has || r.Code == tc.code
			}
			if !has {
				t.Fatalf("reasons %+v lack %q", got.Reasons, tc.code)
			}
			if tc.code == "" && len(got.Reasons) != 0 {
				t.Fatalf("unexpected reasons %+v", got.Reasons)
			}
		})
	}
}

func TestProcessGone(t *testing.T) {
	t.Parallel()
	if ProcessGone(os.Getpid()) {
		t.Fatal("this process reported gone")
	}
	if ProcessGone(0) {
		t.Fatal("pid 0 is not proof of anything")
	}
}

// TestStoreRefusesUnsafeSessionIDs pins the store's path guard: an id that
// is not one plain path element never names a directory.
func TestStoreRefusesUnsafeSessionIDs(t *testing.T) {
	t.Parallel()
	store := NewStore(t.TempDir())
	for _, id := range []string{"", ".", "..", "../x", "a/b", `a\b`, "a..b", "-flag", strings.Repeat("a", 201)} {
		if _, err := store.RetainedPath(id); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("RetainedPath(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
	}
	for _, id := range []string{"sess-1", "0b1f6a52-3c1e-4f0e-9d39-7a4c2f1d8e60", "a.b_c"} {
		if _, err := store.RetainedPath(id); err != nil {
			t.Errorf("RetainedPath(%q) err = %v, want accepted", id, err)
		}
	}
}

func TestLaunchCredentialLegacy(t *testing.T) {
	store := NewStore(t.TempDir())
	writeFile(t, filepath.Join(store.Root(), "old", recordFileName), `{"sessionId":"old","conversationId":"thread","harness":"codex","credential":{"kind":"host-login","fingerprint":"previous"}}`)
	rec, found, err := store.Get("old")
	if err != nil || !found || rec.Credential.Known() {
		t.Fatal("legacy credential trusted")
	}
}

func TestLaunchCredentialAmbiguous(t *testing.T) {
	c := codexFixture(t)
	writeCodexAuth(t, c.StatePath, "account", "user")
	c.Credential = SessionCredential(c, map[string]string{"OPENAI_API_KEY": "first", "CODEX_API_KEY": "second"}, nil, "")
	if c.Credential.Known() {
		t.Fatal("several sources selected")
	}
	c.CredentialUnverified = true
	store := NewStore(t.TempDir())
	if _, err := store.Capture("ambiguous", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	rec, _, err := store.Finalize("ambiguous", EndStatusEnded, "", time.Now(), time.Hour)
	if err != nil || rec.Credential.Known() {
		t.Fatal("ambiguous launch inherited private login")
	}
}

func TestConcurrentSuccessorReplacement(t *testing.T) {
	t.Parallel()
	store := NewStore(t.TempDir())
	for range 64 {
		if _, ok, err := store.ClaimSuccessor("pred", "old"); err != nil || !ok {
			t.Fatalf("initial claim: %v", err)
		}
		start := make(chan struct{})
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() { <-start; store.ReleaseSuccessor("pred", "old") })
		}
		close(start)
		store.ReleaseSuccessor("pred", "old")
		_, ok, err := store.ClaimSuccessor("pred", "new")
		group.Wait()
		if holder, found := store.SuccessorOf("pred"); err != nil || !ok || !found || holder != "new" {
			t.Fatalf("replacement claim: ok %v, holder %q, err %v", ok, holder, err)
		}
		store.ReleaseSuccessor("pred", "new")
	}
}
