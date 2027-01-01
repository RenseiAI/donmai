package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// codexConversationFixture builds a per-session codex home holding one
// rollout of thread-1 and the per-session auth link, and returns the
// capture a runner would post for it.
func codexConversationFixture(t *testing.T) conversation.Capture {
	t.Helper()
	home := filepath.Join(t.TempDir(), "donmai-codex-home-test")
	for path, body := range map[string]string{
		"sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl": "turn\n",
		"auth.json":   `{"tokens":{}}`,
		"config.toml": "",
	} {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return conversation.Capture{
		LaunchCredentialVersion: conversation.LaunchCredentialVersion,
		Harness:                 conversation.HarnessCodex, ConversationID: "thread-1",
		StateKind: conversation.StateKindCodexHome, StatePath: home,
		CredentialFiles: []string{filepath.Join(home, "auth.json")},
		Branch:          "feature/x",
		Credential:      conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "login-a"},
		HarnessPID:      424242,
	}
}

func privateRegistryDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	requireScratchOK(t, os.Chmod(dir, sessionshim.RegistryDirMode))
	return dir
}

func newConversationDaemon(t *testing.T) *Daemon {
	t.Helper()
	// A private shim registry: a resume without a record consults it.
	return New(Options{ConversationDir: t.TempDir(), SessionShim: SessionShimConfig{RegistryDir: privateRegistryDir(t)}, conversationHostCredential: testHostCredential})
}

func postJSON(t *testing.T, url string, body any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(raw)) //nolint:gosec,noctx // test server URL.
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

// TestConversationCaptureRoute pins the capture leaf: a running session's
// capture is stored and readable after the session's detail is gone; an
// unknown session 404s; an invalid capture 400s.
func TestConversationCaptureRoute(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "sess-a"})
	srv := newQuotaTestServer(t, d)
	capture := codexConversationFixture(t)

	tests := []struct {
		name    string
		session string
		body    any
		want    int
	}{
		{"running session", "sess-a", capture, http.StatusOK},
		{"unknown session", "sess-missing", capture, http.StatusNotFound},
		{"invalid capture", "sess-a", conversation.Capture{Harness: "codex"}, http.StatusBadRequest},
		{"undeclarable credential", "sess-a", func() conversation.Capture {
			c := capture
			c.CredentialFiles = []string{filepath.Join(c.StatePath, "config.toml")}
			return c
		}(), http.StatusBadRequest},
	}
	for _, tc := range tests {
		resp, body := postJSON(t, srv.URL+"/api/daemon/sessions/"+tc.session+"/conversation", tc.body)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status = %d (%s), want %d", tc.name, resp.StatusCode, body, tc.want)
		}
	}

	d.sessionDetails.Delete("sess-a")
	resp, err := http.Get(srv.URL + "/api/daemon/sessions/sess-a/conversation") //nolint:noctx // test server URL.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var view ConversationView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || view.ConversationID != "thread-1" || view.Branch != "feature/x" || view.Running {
		t.Fatalf("GET conversation = %d %+v, want the stored capture of a session no longer running", resp.StatusCode, view)
	}
}

// TestConversationEndHookRetainsAndDeletesCredentials pins the end of a
// session: the conversation is copied into retention for the configured
// period, the declared credential is deleted, and a failed exit is
// recorded as failed.
func TestConversationEndHookRetainsAndDeletesCredentials(t *testing.T) {
	t.Parallel()
	days := 7
	tests := []struct {
		name       string
		exitErr    error
		wantStatus string
	}{
		{"clean exit", nil, conversation.EndStatusEnded},
		{"failed exit", errors.New("exit status 1"), conversation.EndStatusFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			d.config = &Config{SessionConversation: SessionConversationConfig{RetentionDays: &days}}
			capture := codexConversationFixture(t)
			if _, err := d.conversationStore().Capture("sess-end", capture, time.Now()); err != nil {
				t.Fatal(err)
			}
			d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: SessionSpec{SessionID: "sess-end"}, ExitErr: tc.exitErr})

			rec, found, err := d.conversationStore().Get("sess-end")
			if err != nil || !found {
				t.Fatalf("record after end: found=%v err=%v", found, err)
			}
			if rec.EndStatus != tc.wantStatus || !rec.Retained || rec.RetainedFiles == 0 {
				t.Fatalf("record = %+v, want %s with the conversation retained", rec, tc.wantStatus)
			}
			if rec.RetainUntil == nil || rec.EndedAt == nil || rec.RetainUntil.Sub(*rec.EndedAt) != 7*24*time.Hour {
				t.Errorf("retention %v..%v, want the configured 7 days", rec.EndedAt, rec.RetainUntil)
			}
			if _, err := os.Lstat(capture.CredentialFiles[0]); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("credential survived the session end: %v", err)
			}
			if !d.conversationStore().RetainedReadable("sess-end") {
				t.Error("retained conversation is not readable")
			}
		})
	}
}

// TestSessionConversationRetentionPeriod pins the configured retention.
func TestSessionConversationRetentionPeriod(t *testing.T) {
	t.Parallel()
	intp := func(v int) *int { return &v }
	tests := []struct {
		name string
		days *int
		want time.Duration
	}{
		{"absent", nil, 30 * 24 * time.Hour},
		{"zero means default", intp(0), 30 * 24 * time.Hour},
		{"configured", intp(3), 3 * 24 * time.Hour},
		{"negative keeps nothing", intp(-1), 0},
	}
	for _, tc := range tests {
		if got := (SessionConversationConfig{RetentionDays: tc.days}).RetentionPeriod(); got != tc.want {
			t.Errorf("%s: RetentionPeriod() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestConversationSweepClosesProvenDeadAndExpires pins the periodic sweep:
// an unended record whose harness process is proven gone is closed as
// failed and retained; one whose process may be alive is left open; a
// record past retention is removed.
func TestConversationSweepClosesProvenDeadAndExpires(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	d.opts.conversationProcessGone = func(pid int) bool { return pid == 424242 }
	store := d.conversationStore()
	dead := codexConversationFixture(t)
	alive := codexConversationFixture(t)
	alive.HarnessPID = 7
	if _, err := store.Capture("sess-dead", dead, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Capture("sess-alive", alive, time.Now()); err != nil {
		t.Fatal(err)
	}
	d.sweepConversations(time.Now())
	rec, _, _ := store.Get("sess-dead")
	if rec.EndStatus != conversation.EndStatusFailed || !rec.Retained {
		t.Errorf("proven-dead record = %+v, want closed as failed and retained", rec)
	}
	rec, _, _ = store.Get("sess-alive")
	if rec.Ended() {
		t.Errorf("record with a possibly live harness was closed: %+v", rec)
	}
	d.sweepConversations(time.Now().Add(31 * 24 * time.Hour))
	if _, found, _ := store.Get("sess-dead"); found {
		t.Error("record past retention survived the sweep")
	}
}

// TestSessionResumeDecisions pins every refusal and downgrade of the
// resume route against a dry run, so nothing launches.
func TestSessionResumeDecisions(t *testing.T) {
	t.Parallel()
	type setup func(t *testing.T, d *Daemon)
	ended := func(mutate func(*conversation.Capture)) setup {
		return func(t *testing.T, d *Daemon) {
			c := codexConversationFixture(t)
			if mutate != nil {
				mutate(&c)
			}
			if _, err := d.conversationStore().Capture("pred", c, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.conversationStore().Finalize("pred", conversation.EndStatusEnded, "", time.Now(), 24*time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	unended := func(gone bool) setup {
		return func(t *testing.T, d *Daemon) {
			d.opts.conversationProcessGone = func(int) bool { return gone }
			if _, err := d.conversationStore().Capture("pred", codexConversationFixture(t), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	running := func(t *testing.T, d *Daemon) {
		ended(nil)(t, d)
		d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
	}
	resumedBy := func(holder string) setup {
		return func(t *testing.T, d *Daemon) {
			ended(nil)(t, d)
			if _, _, err := d.conversationStore().ClaimSuccessor("pred", holder); err != nil {
				t.Fatal(err)
			}
		}
	}
	otherKey := &conversation.Credential{Kind: conversation.CredentialKindAPIKey, Fingerprint: "other"}
	sameLogin := &conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "login-a"}
	tests := []struct {
		name       string
		setup      setup
		mode       string
		harness    string
		credential *conversation.Credential
		later      time.Duration
		wantStatus int
		wantMode   conversation.Mode
		wantCode   string
	}{
		{"native ok", ended(nil), "native", "codex", sameLogin, 0, http.StatusOK, conversation.ModeNative, ""},
		{"auto prefers native", ended(nil), "", "", sameLogin, 0, http.StatusOK, conversation.ModeNative, ""},
		// No credential from the client: the host's own current credential
		// for the harness is compared, here one the predecessor never used.
		{"host credential compared without the client", ended(nil), "auto", "", nil, 0, http.StatusOK, conversation.ModeLossy, conversation.ReasonCredentialMismatch},
		{"host credential matches without the client", ended(func(c *conversation.Capture) { c.Credential = hostCodexCredential() }), "native", "", nil, 0, http.StatusOK, conversation.ModeNative, ""},
		{"already resumed native", resumedBy("other-succ"), "native", "", sameLogin, 0, http.StatusConflict, "", conversation.ReasonPredecessorAlreadyResumed},
		{"already resumed auto", resumedBy("other-succ"), "auto", "", sameLogin, 0, http.StatusOK, conversation.ModeLossy, conversation.ReasonPredecessorAlreadyResumed},
		{"lossy on request", ended(nil), "lossy", "", nil, 0, http.StatusOK, conversation.ModeLossy, ""},
		{"no record native", func(*testing.T, *Daemon) {}, "native", "", nil, 0, http.StatusConflict, "", conversation.ReasonStateMissing},
		{"no record auto", func(*testing.T, *Daemon) {}, "auto", "", nil, 0, http.StatusOK, conversation.ModeLossy, conversation.ReasonStateMissing},
		{"unsupported harness", ended(func(c *conversation.Capture) { c.Harness = "pi" }), "native", "", nil, 0, http.StatusConflict, "", conversation.ReasonUnsupportedHarness},
		{"other harness", ended(nil), "native", "claude-code", nil, 0, http.StatusConflict, "", conversation.ReasonHarnessMismatch},
		{"other key native", ended(nil), "native", "", otherKey, 0, http.StatusConflict, "", conversation.ReasonCredentialMismatch},
		{"other key auto", ended(nil), "auto", "", otherKey, 0, http.StatusOK, conversation.ModeLossy, conversation.ReasonCredentialMismatch},
		{"no credential recorded", ended(func(c *conversation.Capture) { c.Credential = conversation.Credential{} }), "native", "", nil, 0, http.StatusConflict, "", conversation.ReasonCredentialUnverified},
		{"running", running, "lossy", "", nil, 0, http.StatusConflict, "", conversation.ReasonPredecessorRunning},
		{"liveness unproven", unended(false), "auto", "", nil, 0, http.StatusConflict, "", conversation.ReasonPredecessorLivenessUnproven},
		{"proven dead closes", unended(true), "native", "", sameLogin, 0, http.StatusOK, conversation.ModeNative, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			tc.setup(t, d)
			req := ResumeRequest{Mode: tc.mode, DryRun: true, Credential: tc.credential, Harness: tc.harness}
			resp, status := d.ResumeSession("pred", req)
			if status != tc.wantStatus || resp.Mode != tc.wantMode {
				t.Fatalf("status=%d mode=%q reasons=%+v; want %d %q", status, resp.Mode, resp.Reasons, tc.wantStatus, tc.wantMode)
			}
			if tc.wantCode != "" {
				found := false
				for _, r := range resp.Reasons {
					found = found || r.Code == tc.wantCode
				}
				if !found {
					t.Fatalf("reasons = %+v, want %s", resp.Reasons, tc.wantCode)
				}
			}
		})
	}
}

// TestSessionResumeExpiredState pins retention expiry: past the period a
// native resume is refused and auto falls back to lossy.
func TestSessionResumeExpiredState(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	if _, err := d.conversationStore().Capture("pred", codexConversationFixture(t), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.conversationStore().Finalize("pred", conversation.EndStatusEnded, "", time.Now().Add(-48*time.Hour), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]int{"native": http.StatusConflict, "auto": http.StatusOK} {
		resp, status := d.ResumeSession("pred", ResumeRequest{Mode: mode, DryRun: true})
		if status != want || len(resp.Reasons) == 0 || resp.Reasons[0].Code != conversation.ReasonStateExpired {
			t.Errorf("%s: status=%d reasons=%+v; want %d state_expired", mode, status, resp.Reasons, want)
		}
	}
}

// TestSessionResumeRequestValidation pins the 400 legs over HTTP.
func TestSessionResumeRequestValidation(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	srv := newQuotaTestServer(t, d)
	tests := []struct {
		name string
		body ResumeRequest
	}{
		{"unknown mode", ResumeRequest{Mode: "teleport", DryRun: true}},
		// The route is a preflight: a launch goes through the claim path.
		{"launch", ResumeRequest{Mode: "auto"}},
	}
	for _, tc := range tests {
		resp, body := postJSON(t, srv.URL+"/api/daemon/sessions/pred/resume", tc.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d (%s), want 400", tc.name, resp.StatusCode, body)
		}
	}
}

// testHostAccount is the account the test host's login holds, and
// testHostLogin its credential identity: tests never read this host's real
// login files.
const testHostAccount = "acct-host"

var testHostLogin = conversation.AccountCredential(conversation.HarnessCodex, codexLogin(testHostAccount))

// codexLogin is a codex auth.json naming account ("" names none).
func codexLogin(account string) []byte {
	if account == "" {
		return []byte(`{"tokens":{"access_token":"secret"}}`)
	}
	return []byte(`{"tokens":{"access_token":"secret","account_id":"` + account + `"}}`)
}

// testHostCredential is the daemon's host credential seam in tests: an
// API key in env, else testHostLogin.
func testHostCredential(harness string, env map[string]string) conversation.Credential {
	if c := conversation.CredentialFor(harness, env, func(string) string { return "" }, "/nonexistent"); c.Known() {
		return c
	}
	return testHostLogin
}

// hostCodexCredential is the credential identity the test host's codex
// login has for a session with no key in its env.
func hostCodexCredential() conversation.Credential { return testHostLogin }

// claimKeyEnv is a successor claim's env: its codex key decides the
// successor's credential identity, independent of the host.
var claimKeyEnv = map[string]string{"CODEX_API_KEY": "key-a"}

func claimKeyCredential() conversation.Credential {
	return conversation.CredentialFor(conversation.HarnessCodex, claimKeyEnv, func(string) string { return "" }, "/nonexistent")
}

// claimResumeDaemon is a running daemon whose spawner runs a no-op worker
// and records each admitted session's detail; "pred" ended with a retained
// codex conversation recorded under credential.
func claimResumeDaemon(t *testing.T, credential conversation.Credential) (*Daemon, func(string) *SessionDetail, <-chan struct{}) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]SessionDetail{}
	var d *Daemon
	d = newSessionDetailLifecycleDaemon(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "x", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 4,
		WorkerCommand:         []string{"/bin/sh", "-c", "exit 0"},
		StdoutPrefixWriter:    discardPrefixWriter{},
		StderrPrefixWriter:    discardPrefixWriter{},
		OnPreSpawn: func(spec SessionSpec, env []string) ([]string, error) {
			if stored, ok := d.SessionDetail(spec.SessionID); ok {
				mu.Lock()
				seen[spec.SessionID] = *stored
				mu.Unlock()
			}
			return env, nil
		},
	})
	d.opts.ConversationDir = t.TempDir()
	d.opts.SessionShim = SessionShimConfig{RegistryDir: privateRegistryDir(t)}
	d.opts.conversationHostCredential = testHostCredential
	ended := sessionEnds(d.spawner)
	c := codexConversationFixture(t)
	c.Credential = credential
	if _, err := d.conversationStore().Capture("pred", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.conversationStore().Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	get := func(id string) *SessionDetail {
		mu.Lock()
		defer mu.Unlock()
		if got, ok := seen[id]; ok {
			return &got
		}
		return nil
	}
	return d, get, ended
}

func resumeClaim(successor, mode string) (SessionSpec, *SessionDetail) {
	return SessionSpec{
			SessionID: successor, Repository: "github.com/a/b", Harness: conversation.HarnessCodex, Env: claimKeyEnv,
			Resume: &ResumeDirective{PredecessorSessionID: "pred", Mode: mode, ConversationID: "thread-1", Prompt: "continue from where you stopped"},
		},
		&SessionDetail{SessionID: successor}
}

// TestClaimResumeDirective pins the claim path: a claimed session carrying
// a resume directive is launched by the ordinary admission, resuming the
// predecessor natively when every precondition holds. auto degrades a
// failed precondition to a fresh launch and records why; native refuses
// the claim with the reason code and starts nothing. The outcome is on the
// session's detail and in the conversation store.
func TestClaimResumeDirective(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		recorded    conversation.Credential
		mode        string
		mutate      func(*SessionSpec)
		wantRefused string
		wantMode    conversation.Mode
		wantReason  string
	}{
		{name: "native resumes", recorded: claimKeyCredential(), mode: "native", wantMode: conversation.ModeNative},
		{name: "auto resumes", recorded: claimKeyCredential(), mode: "auto", wantMode: conversation.ModeNative},
		{name: "native refuses another key", recorded: hostCodexCredential(), mode: "native", wantRefused: conversation.ReasonCredentialMismatch},
		{name: "auto degrades on another key", recorded: hostCodexCredential(), mode: "auto", wantMode: conversation.ModeLossy, wantReason: conversation.ReasonCredentialMismatch},
		{
			name: "native refuses another harness", recorded: claimKeyCredential(), mode: "native", wantRefused: conversation.ReasonHarnessMismatch,
			mutate: func(s *SessionSpec) { s.Harness = conversation.HarnessClaude },
		},
		{
			name: "native refuses an unexpected conversation", recorded: claimKeyCredential(), mode: "native", wantRefused: conversation.ReasonStateMissing,
			mutate: func(s *SessionSpec) { s.Resume.ConversationID = "thread-9" },
		},
		{
			name: "native refuses an unknown predecessor", recorded: claimKeyCredential(), mode: "native", wantRefused: conversation.ReasonStateMissing,
			mutate: func(s *SessionSpec) { s.Resume.PredecessorSessionID = "nobody" },
		},
		{name: "lossy on request", recorded: claimKeyCredential(), mode: "lossy", wantMode: conversation.ModeLossy},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, seen, ended := claimResumeDaemon(t, tc.recorded)
			spec, detail := resumeClaim("succ", tc.mode)
			if tc.mutate != nil {
				tc.mutate(&spec)
			}
			handle, err := d.AcceptWorkWithDetail(spec, detail)
			if tc.wantRefused != "" {
				var refusal *ResumeRefusal
				if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, tc.wantRefused) {
					t.Fatalf("err = %v, want a resume refusal with %s", err, tc.wantRefused)
				}
				if handle != nil || len(d.ActiveSessions()) != 0 {
					t.Fatal("a refused claim started a session")
				}
				if holder, ok := d.conversationStore().SuccessorOf("pred"); ok {
					t.Errorf("a refused claim holds the predecessor for %s", holder)
				}
				return
			}
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			waitSessionEnd(t, ended)
			got := seen("succ")
			if got == nil || got.Resume == nil || got.Resume.Mode != tc.wantMode || got.Resume.PredecessorSessionID != "pred" {
				t.Fatalf("successor detail = %+v, want resume outcome %s", got, tc.wantMode)
			}
			if tc.wantReason != "" && !hasReason(got.Resume.Reasons, tc.wantReason) {
				t.Errorf("outcome reasons = %+v, want %s", got.Resume.Reasons, tc.wantReason)
			}
			stored, ok := d.conversationStore().ResumeOutcomeOf("succ")
			if !ok || stored.Mode != tc.wantMode {
				t.Errorf("stored outcome = %+v, %v; want mode %s", stored, ok, tc.wantMode)
			}
			holder, claimed := d.conversationStore().SuccessorOf("pred")
			if tc.wantMode != conversation.ModeNative {
				if got.NativeResume != nil || claimed {
					t.Errorf("a fresh successor carries a native resume (%+v) or holds the predecessor (%v)", got.NativeResume, claimed)
				}
				return
			}
			nr := got.NativeResume
			if nr == nil || nr.ConversationID != "thread-1" || nr.Strict != (tc.mode == "native") || nr.Prompt != "continue from where you stopped" {
				t.Fatalf("native resume = %+v, want thread-1 with the directive's prompt", nr)
			}
			if _, err := os.Stat(nr.StagedPath); err != nil {
				t.Errorf("staged copy missing: %v", err)
			}
			if got.Branch != "feature/x" {
				t.Errorf("successor branch = %q, want the predecessor's feature/x", got.Branch)
			}
			if !claimed || holder != "succ" {
				t.Errorf("predecessor claimed by %q (%v), want succ", holder, claimed)
			}
			if !d.conversationStore().RetainedReadable("pred") {
				t.Error("staging moved the retained copy; it must copy")
			}
		})
	}
}

// TestClaimResumeAtMostOnce pins the idempotency key on the predecessor:
// a second successor cannot resume it natively (native refuses, auto
// starts fresh), and a failed admission releases its own claim.
func TestClaimResumeAtMostOnce(t *testing.T) {
	t.Parallel()
	d, seen, ended := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("succ-1", "native")
	if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended)

	spec, detail = resumeClaim("succ-2", "native")
	var refusal *ResumeRefusal
	if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonPredecessorAlreadyResumed) {
		t.Fatalf("second native successor err = %v, want predecessor_already_resumed", err)
	}
	spec, detail = resumeClaim("succ-3", "auto")
	if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended)
	if got := seen("succ-3"); got == nil || got.NativeResume != nil || got.Resume == nil || got.Resume.Mode != conversation.ModeLossy ||
		!hasReason(got.Resume.Reasons, conversation.ReasonPredecessorAlreadyResumed) {
		t.Fatalf("second auto successor = %+v, want a fresh launch with predecessor_already_resumed", got)
	}
	if holder, _ := d.conversationStore().SuccessorOf("pred"); holder != "succ-1" {
		t.Fatalf("predecessor held by %q, want succ-1", holder)
	}

	// A failed admission withdraws only the claim it created.
	other, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail = resumeClaim("succ-x", "native")
	detail.SessionID = "mismatch"
	if _, err := other.AcceptWorkWithDetail(spec, detail); err == nil {
		t.Fatal("a mismatched detail was admitted")
	}
	if holder, ok := other.conversationStore().SuccessorOf("pred"); ok {
		t.Fatalf("a failed admission left the predecessor held by %s", holder)
	}
	if _, ok := other.conversationStore().ResumeOutcomeOf("succ-x"); ok {
		t.Error("a failed admission left its resume outcome behind")
	}
}

// TestResumeDirectiveRetentionOverride pins retentionDays: the successor's
// own conversation is retained for the directive's period, not the host's.
func TestResumeDirectiveRetentionOverride(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	days := 2
	if err := d.conversationStore().PutResumeOutcome("succ", conversation.ResumeOutcome{PredecessorSessionID: "pred", RetentionDays: &days}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conversationStore().Capture("succ", codexConversationFixture(t), time.Now()); err != nil {
		t.Fatal(err)
	}
	d.finalizeConversation("succ", conversation.EndStatusEnded, "")
	rec, _, err := d.conversationStore().Get("succ")
	if err != nil || rec.RetainUntil == nil {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if got := time.Until(*rec.RetainUntil); got > 49*time.Hour || got < 47*time.Hour {
		t.Fatalf("retained for %v, want the directive's 2 days", got)
	}
}

// TestHandlePollWorkItemReportsResumeRefusalTerminal pins the poll path: a
// claimed work item whose native resume is refused is reported as a
// terminal failure carrying the reason code, not NACKed back onto the
// queue (the retained state lives on this host only).
func TestHandlePollWorkItemReportsResumeRefusalTerminal(t *testing.T) {
	orchestrator := &recordingOrchestrator{}
	server := httptest.NewServer(orchestrator.handler(t))
	t.Cleanup(server.Close)
	d := startClaimGateDaemon(t, &stubClaimGateProvider{})
	d.opts.ConversationDir = t.TempDir()
	d.mu.Lock()
	d.workerID, d.jwt = "worker-rs", "runtime-rs"
	d.mu.Unlock()
	c := codexConversationFixture(t)
	c.Credential = hostCodexCredential()
	if _, err := d.conversationStore().Capture("pred", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.conversationStore().Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	item := PollWorkItem{
		SessionID: "rs-poll-refusal", IssueID: "issue-1", IssueIdentifier: "RS-1", Priority: 1, QueuedAt: 1,
		Env:    claimKeyEnv,
		Resume: &ResumeDirective{PredecessorSessionID: "pred", Mode: "native"},
	}
	err := d.handlePollWorkItem(item, server.URL)
	var refusal *ResumeRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("handlePollWorkItem err = %v, want a resume refusal", err)
	}
	orchestrator.mu.Lock()
	defer orchestrator.mu.Unlock()
	if len(orchestrator.statusBodies) == 0 {
		t.Fatal("no terminal status was reported for the refused session")
	}
	body := orchestrator.statusBodies[0]
	if string(body["status"]) != `"failed"` || string(body["failureMode"]) != `"`+FailureNativeResumeRefused+`"` ||
		!strings.Contains(string(body["error"]), "not delivered") || !strings.Contains(string(body["error"]), conversation.ReasonCredentialMismatch) {
		t.Fatalf("status body status=%s failureMode=%s error=%s", body["status"], body["failureMode"], body["error"])
	}
	if orchestrator.nacks != 0 {
		t.Fatalf("nacks = %d, want 0", orchestrator.nacks)
	}
}

// TestPollItemCarriesTheResumeDirective pins the wire: a work item's
// resume directive reaches the session spec the claim admits, as a copy.
func TestPollItemCarriesTheResumeDirective(t *testing.T) {
	t.Parallel()
	var item PollWorkItem
	raw := `{"sessionId":"s","targetWorkerHostId":"host-a","harnessStateRetentionDays":9,"resume":{"predecessorSessionId":"pred","mode":"native","conversationId":"thread-1","retentionDays":7,"prompt":"go on"}}`
	if err := json.Unmarshal([]byte(raw), &item); err != nil {
		t.Fatal(err)
	}
	spec := PollItemToSessionSpec(item, nil)
	if spec.Resume == nil || spec.Resume.PredecessorSessionID != "pred" || spec.Resume.Mode != "native" ||
		spec.Resume.ConversationID != "thread-1" || spec.Resume.RetentionDays == nil || *spec.Resume.RetentionDays != 7 || spec.Resume.Prompt != "go on" {
		t.Fatalf("spec resume = %+v", spec.Resume)
	}
	if item.TargetWorkerHostID != "host-a" || spec.HarnessStateRetentionDays == nil || *spec.HarnessStateRetentionDays != 9 {
		t.Errorf("target host %q, harness state retention %v; want host-a and 9", item.TargetWorkerHostID, spec.HarnessStateRetentionDays)
	}
	if spec.Resume == item.Resume || spec.Resume.RetentionDays == item.Resume.RetentionDays {
		t.Error("the spec aliases the work item's directive")
	}
}

// adoptableCodexHome writes a private per-session codex home that survived
// its session: the TUI's rollout of thread and a login link holding the
// test host's account.
func adoptableCodexHome(t *testing.T, thread, cwd string) string {
	t.Helper()
	return adoptableCodexHomeAs(t, "donmai-codex-home-legacy", thread, cwd, testHostAccount)
}

// adoptableCodexHomeAs writes a surviving codex home named name whose
// login link holds account ("" names none).
func adoptableCodexHomeAs(t *testing.T, name, thread, cwd, account string) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), name)
	rollout := filepath.Join(home, "sessions", "2026", "12", "01", "rollout-2026-12-01T00-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"type":"session_meta","payload":{"id":"` + thread + `","timestamp":"2026-12-01T00:00:00Z","cwd":"` + cwd + `","source":"cli"}}` + "\n"
	if err := os.WriteFile(rollout, []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), codexLogin(account), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// TestSessionResumeAdoptsSurvivingCodexState pins resume of a session that
// ended before this host captured conversations: a named (or inferred)
// thread in a CODEX_HOME that is still present and readable is adopted;
// anything else refuses with state_missing. A dry run writes nothing.
func TestSessionResumeAdoptsSurvivingCodexState(t *testing.T) {
	t.Parallel()
	// The adopted home's login link names the account it ran as, which the
	// preflight compares with the host's current account.
	tests := []struct {
		name     string
		home     func(t *testing.T) string // nil: the host account's private home
		adopt    func(home string) *AdoptCodexState
		mode     string
		wantCode int
		wantMode conversation.Mode
		wantID   string
		wantWhy  string
	}{
		{
			name: "recorded thread", mode: "native", wantCode: http.StatusOK, wantMode: conversation.ModeNative, wantID: "thread-legacy",
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			name: "inferred thread", mode: "native", wantCode: http.StatusOK, wantMode: conversation.ModeNative, wantID: "thread-legacy",
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, Cwd: "/w/legacy"}
			},
		},
		{
			name: "home gone", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonStateMissing,
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: filepath.Join(home, "missing"), ConversationID: "thread-legacy"}
			},
		},
		{
			name: "thread not in the home", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonStateMissing,
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-other"}
			},
		},
		{
			name: "relative home", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonStateMissing,
			adopt: func(string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: "relative/home", ConversationID: "thread-legacy"}
			},
		},
		{
			name: "another account in the login link refuses native", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonCredentialMismatch,
			home: func(t *testing.T) string {
				return adoptableCodexHomeAs(t, "donmai-codex-home-other", "thread-legacy", "/w/legacy", "acct-other")
			},
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			name: "another account in the login link, auto continues lossy", mode: "auto", wantCode: http.StatusOK, wantMode: conversation.ModeLossy, wantWhy: conversation.ReasonCredentialMismatch,
			home: func(t *testing.T) string {
				return adoptableCodexHomeAs(t, "donmai-codex-home-other", "thread-legacy", "/w/legacy", "acct-other")
			},
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			name: "a login naming no account refuses native", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonCredentialUnverified,
			home: func(t *testing.T) string {
				return adoptableCodexHomeAs(t, "donmai-codex-home-anon", "thread-legacy", "/w/legacy", "")
			},
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			name: "a deleted login link, auto continues lossy", mode: "auto", wantCode: http.StatusOK, wantMode: conversation.ModeLossy, wantWhy: conversation.ReasonCredentialUnverified,
			home: func(t *testing.T) string {
				home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
				if err := os.Remove(filepath.Join(home, "auth.json")); err != nil {
					t.Fatal(err)
				}
				return home
			},
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			// The operator's own home holds the host's CURRENT login, not
			// the account the session ran as.
			name: "the operator's own home is unverified", mode: "native", wantCode: http.StatusConflict, wantWhy: conversation.ReasonCredentialUnverified,
			home: func(t *testing.T) string {
				return adoptableCodexHomeAs(t, ".codex", "thread-legacy", "/w/legacy", testHostAccount)
			},
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
			},
		},
		{
			name: "home gone, auto falls back", mode: "auto", wantCode: http.StatusOK, wantMode: conversation.ModeLossy, wantWhy: conversation.ReasonStateMissing,
			adopt: func(home string) *AdoptCodexState {
				return &AdoptCodexState{CodexHome: filepath.Join(home, "missing"), ConversationID: "thread-legacy"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			home := ""
			if tc.home != nil {
				home = tc.home(t)
			} else {
				home = adoptableCodexHome(t, "thread-legacy", "/w/legacy")
			}
			_, loginErr := os.Stat(filepath.Join(home, "auth.json"))
			resp, status := d.ResumeSession("legacy", ResumeRequest{Mode: tc.mode, DryRun: true, Adopt: tc.adopt(home)})
			if status != tc.wantCode || resp.Mode != tc.wantMode {
				t.Fatalf("status=%d mode=%q reasons=%+v; want %d %q", status, resp.Mode, resp.Reasons, tc.wantCode, tc.wantMode)
			}
			if tc.wantID != "" && resp.ConversationID != tc.wantID {
				t.Errorf("conversationId = %q, want %q", resp.ConversationID, tc.wantID)
			}
			if tc.wantWhy != "" && !hasReason(resp.Reasons, tc.wantWhy) {
				t.Errorf("reasons = %+v, want %s", resp.Reasons, tc.wantWhy)
			}
			if _, found, _ := d.conversationStore().Get("legacy"); found {
				t.Error("a dry run wrote a conversation record")
			}
			if _, err := os.Stat(filepath.Join(home, "auth.json")); (err == nil) != (loginErr == nil) {
				t.Errorf("a dry run touched the adopted home's login: %v", err)
			}
		})
	}
}

func hasReason(reasons []conversation.Reason, code string) bool {
	for _, r := range reasons {
		if r.Code == code {
			return true
		}
	}
	return false
}

// TestAdoptCodexStateRetainsAndEndsTheSession pins a real adoption: the
// thread's rollout is retained under the store, the legacy home's login
// link is deleted, and the login never reaches the retained copy.
func TestAdoptCodexStateRetainsAndEndsTheSession(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
	store := d.conversationStore()
	rec, err := d.adoptCodexState(store, "legacy", AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Ended() || !rec.Retained || !store.RetainedReadable("legacy") {
		t.Fatalf("record = %+v, want an ended, retained conversation", rec)
	}
	// The account was read from the login link before it was deleted.
	if rec.Credential != testHostLogin {
		t.Errorf("adopted credential = %+v, want the login link's account %+v", rec.Credential, testHostLogin)
	}
	if _, err := os.Lstat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Errorf("the legacy home's login survived adoption: %v", err)
	}
	retained, err := store.RetainedPath("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(retained, "auth.json")); !os.IsNotExist(err) {
		t.Errorf("the login reached the retained copy: %v", err)
	}
}

// TestSessionResumeAdoptsTheShimResumeKey pins the legacy source the host
// already holds: the resume key a session shim recorded for an interactive
// codex session, read from the tombstone it left when the session ended.
func TestSessionResumeAdoptsTheShimResumeKey(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
	registry, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PutTombstone(sessionshim.Tombstone{
		SchemaVersion: sessionshim.RecordSchemaVersion,
		OrgID:         d.sessionShimConfig().orgID(), SessionID: "legacy",
		ShimID: "shim-legacy", ProcessEpoch: 1, ObservedAtUnixNano: time.Now().UnixNano(),
		ResumeKey: &sessionshim.ResumeKey{CodexHome: home, ThreadID: "thread-legacy"},
	}); err != nil {
		t.Fatal(err)
	}
	resp, status := d.ResumeSession("legacy", ResumeRequest{Mode: "auto", DryRun: true})
	if status != http.StatusOK || resp.ConversationID != "thread-legacy" || resp.Harness != conversation.HarnessCodex {
		t.Fatalf("status=%d resp=%+v; want the shim's thread adopted", status, resp)
	}
	if hasReason(resp.Reasons, conversation.ReasonStateMissing) {
		t.Errorf("reasons = %+v; the shim's surviving home reads as missing", resp.Reasons)
	}
	missing, status := d.ResumeSession("other", ResumeRequest{Mode: "native", DryRun: true})
	if status != http.StatusConflict || !hasReason(missing.Reasons, conversation.ReasonStateMissing) {
		t.Errorf("a session with no record and no shim key: status=%d reasons=%+v; want state_missing", status, missing.Reasons)
	}
}

// TestAdoptCodexStateRefusesAHomeOutsideTheRoots pins the confinement of a
// caller-named codex home: a present, readable home holding the thread is
// still refused when it lies outside the directories codex homes live in.
func TestAdoptCodexStateRefusesAHomeOutsideTheRoots(t *testing.T) {
	t.Parallel()
	d := New(Options{ConversationDir: t.TempDir(), SessionShim: SessionShimConfig{RegistryDir: privateRegistryDir(t)}, conversationAdoptRoots: []string{t.TempDir()}, conversationHostCredential: testHostCredential})
	home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
	resp, status := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}})
	if status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonStateMissing) {
		t.Fatalf("status=%d reasons=%+v; want a state_missing refusal", status, resp.Reasons)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); err != nil {
		t.Errorf("a refused adoption touched the home: %v", err)
	}
}

// TestWorkItemHarnessStateRetention pins harnessStateRetentionDays: a
// session with no resume directive keeps its conversation for the work
// item's period, and a directive's own retentionDays wins over it.
func TestWorkItemHarnessStateRetention(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	store := d.conversationStore()
	five, two := 5, 2
	if err := d.recordHarnessStateRetention(SessionSpec{SessionID: "plain", HarnessStateRetentionDays: &five}); err != nil {
		t.Fatal(err)
	}
	if err := d.recordHarnessStateRetention(SessionSpec{SessionID: "directed", HarnessStateRetentionDays: &five}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutResumeOutcome("directed", conversation.ResumeOutcome{PredecessorSessionID: "pred", RetentionDays: &two}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]time.Duration{"plain": 5 * 24 * time.Hour, "directed": 2 * 24 * time.Hour} {
		if _, err := store.Capture(id, codexConversationFixture(t), time.Now()); err != nil {
			t.Fatal(err)
		}
		d.finalizeConversation(id, conversation.EndStatusEnded, "")
		rec, _, err := store.Get(id)
		if err != nil || rec.RetainUntil == nil {
			t.Fatalf("%s: record = %+v, %v", id, rec, err)
		}
		if got := time.Until(*rec.RetainUntil); got > want+time.Hour || got < want-time.Hour {
			t.Errorf("%s: retained for %v, want %v", id, got, want)
		}
	}
}

// TestTargetWorkerHostAdmission pins targetWorkerHostId: a host that knows
// its own id releases a claim pinned to another; a matching or unknown host
// keeps it.
func TestTargetWorkerHostAdmission(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, self, target string
		wantRefused        bool
	}{
		{name: "pinned here", self: "host-a", target: "host-a"},
		{name: "pinned elsewhere", self: "host-a", target: "host-b", wantRefused: true},
		{name: "not pinned", self: "host-a"},
		{name: "host cannot name itself", target: "host-b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			self := tc.self
			d := New(Options{ConversationDir: t.TempDir(), workerHostID: func(string) string { return self }, conversationHostCredential: testHostCredential})
			err := d.targetHostAdmission(PollWorkItem{SessionID: "s", TargetWorkerHostID: tc.target})
			if refused := errors.Is(err, errClaimTargetsAnotherHost); refused != tc.wantRefused {
				t.Fatalf("err = %v, want refused %v", err, tc.wantRefused)
			}
		})
	}
}

// TestHandlePollWorkItemReleasesAClaimPinnedElsewhere pins the poll path:
// a work item pinned to another host is NACKed before anything starts.
func TestHandlePollWorkItemReleasesAClaimPinnedElsewhere(t *testing.T) {
	orchestrator := &recordingOrchestrator{}
	server := httptest.NewServer(orchestrator.handler(t))
	t.Cleanup(server.Close)
	d := startClaimGateDaemon(t, &stubClaimGateProvider{})
	d.opts.ConversationDir = t.TempDir()
	d.opts.workerHostID = func(string) string { return "host-a" }
	d.mu.Lock()
	d.workerID, d.jwt = "worker-pin", "runtime-pin"
	d.mu.Unlock()
	item := PollWorkItem{SessionID: "pinned-elsewhere", IssueID: "issue-1", IssueIdentifier: "PN-1", Priority: 1, QueuedAt: 1, TargetWorkerHostID: "host-b"}
	if err := d.handlePollWorkItem(item, server.URL); !errors.Is(err, errClaimTargetsAnotherHost) {
		t.Fatalf("handlePollWorkItem err = %v, want errClaimTargetsAnotherHost", err)
	}
	orchestrator.mu.Lock()
	defer orchestrator.mu.Unlock()
	if orchestrator.nacks != 1 {
		t.Fatalf("nacks = %d, want 1", orchestrator.nacks)
	}
	if len(d.ActiveSessions()) != 0 {
		t.Fatal("a claim pinned elsewhere started a session")
	}
}

func TestBackgroundConversationMissingAtExit(t *testing.T) {
	for _, harness := range []string{conversation.HarnessCodex, conversation.HarnessClaude, "claude"} {
		t.Run(harness, func(t *testing.T) {
			spec := PollItemToSessionSpec(PollWorkItem{SessionID: "background", Harness: harness}, nil)
			d := newConversationDaemon(t)
			logs, restore := captureSlog(t)
			defer restore()
			d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: spec})
			if s := string(logs.snapshot()); !strings.Contains(s, "WARN") || !strings.Contains(s, "no conversation capture received") || !strings.Contains(s, `"session_id":"background"`) {
				t.Fatal("missing warning for session ending without a capture")
			}
		})
	}
}

func TestLaunchCredentialAdmission(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "first")
	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = nil
	want := conversation.CredentialFor(conversation.HarnessClaude, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "first"}, nil, "")
	if d.hostCredential(conversation.HarnessClaude, "host-session", nil) != want {
		t.Error("process token missed")
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "second")
	if d.hostCredential(conversation.HarnessClaude, "host-session", nil) == want {
		t.Error("changed token matched")
	}
	d.opts.SpawnerOptions.OnPreSpawn = func(_ SessionSpec, env []string) ([]string, error) {
		return append(env, "CODEX_API_KEY="+claimKeyEnv["CODEX_API_KEY"]), nil
	}
	c := codexConversationFixture(t)
	c.Credential = claimKeyCredential()
	store := d.conversationStore()
	if _, err := store.Capture("pred", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	pre, _ := d.ResumeSession("pred", ResumeRequest{DryRun: true, Mode: "native", RequireSameAccount: true})
	diag, _ := d.DiagnoseConversation("pred", ConversationDiagnoseRequest{Mode: "native", RequireSameAccount: true})
	if pre.Refused || pre.CredentialSource != "runner" || diag.CurrentIdentity.Status != "pending" || !diag.EligibleNative {
		t.Fatal("missing conditional preflight")
	}
	spec, detail := resumeClaim("next", "native")
	spec.Env = nil
	spec.Resume.RequireSameAccount = true
	rollback, err := d.admitResume(spec, detail)
	if err != nil {
		t.Fatalf("late key refused at admission: %v", err)
	}
	defer rollback(true)
	if detail.Resume == nil || detail.Resume.RequiredCredential == nil || *detail.Resume.RequiredCredential != c.Credential || detail.NativeResume == nil || detail.NativeResume.ExpectedCredentialFingerprint != c.Credential.Fingerprint {
		t.Fatal("missing runner comparison")
	}
}

func TestLaunchCredentialSecondRun(t *testing.T) {
	d := newConversationDaemon(t)
	srv := newQuotaTestServer(t, d)
	store := d.conversationStore()
	for _, c := range []conversation.Capture{codexConversationFixture(t), codexConversationFixture(t)} {
		lease, ok := d.sessionDetails.Reserve("again", "", "")
		if !ok || !d.sessionDetails.Publish(lease, &SessionDetail{SessionID: "again"}) {
			t.Fatal("second reservation refused")
		}
		published, _ := d.SessionDetail("again")
		c.RunPublishedAt = published.RunPublishedAt
		resp, _ := postJSON(t, srv.URL+"/api/daemon/sessions/again/conversation", c)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("capture status %d", resp.StatusCode)
		}
		rec, found, err := store.Finalize("again", conversation.EndStatusEnded, "", time.Now(), time.Hour)
		if err != nil || !found || rec.StatePath != c.StatePath {
			t.Fatal("wrong conversation retained")
		}
		if _, found := store.SuccessorOf("again"); found {
			t.Fatal("stale successor")
		}
		if _, won, err := store.ClaimSuccessor("again", "other"); err != nil || !won {
			t.Fatal("claim refused")
		}
		d.sessionDetails.DeleteIfOwner(lease)
	}
}

func TestLaunchCredentialPreview(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "first")
	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = nil
	c := codexConversationFixture(t)
	c.Credential = d.launchCredential(c.Harness, "", nil, true, true)
	if !c.Credential.Known() || d.hostCredential(c.Harness, "", nil).Known() {
		t.Fatal("interactive login projection applied incorrectly")
	}
	store := d.conversationStore()
	if _, err := store.Capture("pred", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token  string
		accept bool
	}{{"first", true}, {"second", false}, {"", false}} {
		t.Setenv("CODEX_ACCESS_TOKEN", tc.token)
		pre, _ := d.ResumeSession("pred", ResumeRequest{DryRun: true, Mode: "native", Interactive: true, PlatformGateway: true, RequireSameAccount: true})
		diag, _ := d.DiagnoseConversation("pred", ConversationDiagnoseRequest{Mode: "native", Interactive: true, PlatformGateway: true, RequireSameAccount: true})
		spec, detail := resumeClaim("next", "lossy")
		spec.Env = nil
		spec.Mode = interactiveRunMode
		detail.PlatformURL = "https://example.invalid"
		detail.McpAuthToken = "fixture"
		spec.Resume.RequireSameAccount = true
		release, err := d.admitResume(spec, detail)
		release(true)
		if pre.Refused == tc.accept || diag.EligibleNative != tc.accept || (err == nil) != tc.accept {
			t.Fatal("preview and admission must follow the interactive credential")
		}
		if tc.accept && (detail.Resume == nil || detail.Resume.RequiredCredential == nil || *detail.Resume.RequiredCredential != c.Credential) {
			t.Fatal("briefing lacks account constraint")
		}
	}
	spec, detail := resumeClaim("gateway", "native")
	detail.ResolvedProfile = &SessionResolvedProfile{ServingHost: "gateway"}
	release, err := d.admitResume(spec, detail)
	defer release(true)
	if err != nil || detail.NativeResume == nil {
		t.Fatal("endpoint identity must be verified by the runner")
	}
}

func TestLaunchCredentialClaudeContinuation(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "first")
	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = nil
	store := d.conversationStore()
	c := conversation.Capture{Harness: conversation.HarnessClaude, LaunchCredentialVersion: conversation.LaunchCredentialVersion, StateKind: conversation.StateKindClaudeConfig, StatePath: config, ConversationID: "thread"}
	writeClaudeTranscript(t, config, c.ConversationID)
	c.Credential = d.hostCredential(c.Harness, "host-session", nil)
	if _, err := store.Capture("original", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("original", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"native", "lossy"} {
		for _, tc := range []struct {
			process, session string
			allow            bool
		}{{"first", "", true}, {"second", "", false}, {"second", "first", true}, {"first", "second", false}, {"", "", false}} {
			t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tc.process)
			spec := SessionSpec{SessionID: "next", Harness: c.Harness, AuthMode: "host-session", Resume: &ResumeDirective{Mode: mode, PredecessorSessionID: "original", RequireSameAccount: true}}
			if tc.session != "" {
				spec.Env = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": tc.session}
			}
			detail := &SessionDetail{}
			release, err := d.admitResume(spec, detail)
			release(true)
			if (err == nil) != tc.allow {
				t.Fatalf("%s admission did not follow token precedence", mode)
			}
			if tc.allow && (detail.Resume == nil || detail.Resume.RequiredCredential == nil || *detail.Resume.RequiredCredential != c.Credential) {
				t.Fatal("account constraint lost")
			}
		}
	}
}
