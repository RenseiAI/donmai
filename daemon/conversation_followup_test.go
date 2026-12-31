package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

func TestFollowupPreview(t *testing.T) {
	d := newConversationDaemon(t)
	c := codexConversationFixture(t)
	c.Credential = claimKeyCredential()
	store := d.conversationStore()
	if _, err := store.Capture("pred", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	srv := newQuotaTestServer(t, d)
	_, body := postJSON(t, srv.URL+"/api/daemon/sessions/pred/resume", map[string]any{"mode": "native", "dryRun": true, "endpointBound": true, "requireSameAccount": true})
	var pre ResumeResponse
	if json.Unmarshal(body, &pre) != nil || pre.Refused || pre.CredentialSource != "runner" {
		t.Error("endpoint preview compared host login")
	}
	resp, err := http.Get(srv.URL + "/api/daemon/sessions/pred/conversation/diagnose?mode=native&endpointBound=true&requireSameAccount=true")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	var diag ConversationDiagnoseResponse
	if json.NewDecoder(resp.Body).Decode(&diag) != nil || diag.CurrentIdentity.Status != "pending" {
		t.Error("endpoint diagnosis compared host login")
	}
}

func TestFollowupReceipt(t *testing.T) {
	for _, cred := range []conversation.Credential{{}, claimKeyCredential(), testHostLogin} {
		d := newConversationDaemon(t)
		home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
		if err := d.conversationStore().WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "legacy", Harness: conversation.HarnessCodex, Credential: cred, LaunchCredentialVersion: conversation.LaunchCredentialVersion, Locator: conversation.LaunchLocator{CodexHome: home}, LaunchedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
			t.Fatal(err)
		}
		resp, _ := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}})
		if resp.Refused != (cred.Known() && cred != testHostLogin) {
			t.Error("private login overrode launch evidence")
		}
	}
}

func TestFollowupRestoredRun(t *testing.T) {
	d := newConversationDaemon(t)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	if _, err := store.Capture("again", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("again", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRetentionDays("again", 1); err != nil {
		t.Fatal(err)
	}
	if err := store.PutResumeOutcome("again", conversation.ResumeOutcome{PredecessorSessionID: "pred"}); err != nil {
		t.Fatal(err)
	}
	if err := d.recordHarnessStateRetention(SessionSpec{SessionID: "again"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.RetentionDaysOf("again"); ok {
		t.Error("retention leaked")
	}
	if _, ok := store.ResumeOutcomeOf("again"); ok {
		t.Error("outcome leaked")
	}
	lease, _ := d.sessionDetails.Reserve("again", "", "")
	if !d.sessionDetails.Publish(lease, &SessionDetail{SessionID: "again"}) {
		t.Fatal("publish")
	}
	registry, err := sessionshim.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identity := sessionshim.Identity{OrgID: "project", SessionID: "again"}
	if err := d.writeSessionDetailSidecar(registry, identity, 1); err != nil {
		t.Fatal(err)
	}
	d.sessionDetails.DeleteIfOwner(lease)
	d.restoreAdoptedSessionDetail(registry, d.opts.SessionShim, identity, 1)
	restored, ok := d.SessionDetail("again")
	if !ok || restored.RunPublishedAt.IsZero() {
		t.Fatal("missing restored publication time")
	}
	srv := newQuotaTestServer(t, d)
	next := codexConversationFixture(t)
	next.RunPublishedAt = restored.RunPublishedAt
	resp, _ := postJSON(t, srv.URL+"/api/daemon/sessions/again/conversation", next)
	c.RunPublishedAt = time.Now().Add(-time.Hour)
	late, _ := postJSON(t, srv.URL+"/api/daemon/sessions/again/conversation", c)
	if late.StatusCode == 200 {
		t.Error("late capture accepted")
	}
	if resp.StatusCode != 200 {
		t.Errorf("restored capture status %d", resp.StatusCode)
	}
}

func TestFollowupUnusedClaim(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	lease, _ := d.sessionDetails.Reserve("next", "", "")
	if !d.sessionDetails.Publish(lease, detail) {
		t.Fatal("publish")
	}
	srv := newQuotaTestServer(t, d)
	store := d.conversationStore()
	published, _ := d.SessionDetail("next")
	report := func() {
		postJSON(t, srv.URL+"/api/daemon/sessions/next/conversation", map[string]any{"resumeNotStarted": true, "runPublishedAt": published.RunPublishedAt})
	}
	if _, won, _ := store.ClaimSuccessor("pred", "later"); won {
		t.Fatal("claim lost without evidence")
	}
	report()
	if out, ok := store.ResumeOutcomeOf("next"); !ok || out.PredecessorSessionID != "pred" {
		t.Error("the way back to the conversation is lost")
	}
	if _, err := os.Stat(detail.NativeResume.StagedPath); !os.IsNotExist(err) {
		t.Error("unused staged copy survived")
	}
	if _, won, _ := store.ClaimSuccessor("pred", "later"); !won {
		t.Fatal("refusal consumed resume")
	}
	report()
	if got, _ := store.SuccessorOf("pred"); got != "later" {
		t.Fatal("duplicate released another claim")
	}
}

func TestFollowupCrashKeepsClaim(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	if _, won, err := d.conversationStore().ClaimSuccessor("pred", "next"); err != nil || won {
		t.Fatal("same id reclaimed marker")
	}
	spec, detail = resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err == nil {
		t.Fatal("another run reused a possibly consumed resume")
	}
}

func TestFollowupUnreadableReceipt(t *testing.T) {
	d := newConversationDaemon(t)
	home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
	path, err := d.conversationStore().LaunchReceiptPath("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	resp, _ := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}})
	if !resp.Refused || !hasReason(resp.Reasons, conversation.ReasonStateMissing) {
		t.Fatal("unreadable receipt allowed login")
	}
}

func TestFollowupReceiptRule(t *testing.T) {
	d := newConversationDaemon(t)
	store := d.conversationStore()
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "legacy", Harness: conversation.HarnessCodex, Credential: testHostLogin, LaunchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.GetLaunchReceipt("legacy"); err != nil || !ok {
		t.Fatal("legacy receipt unreadable")
	}
	cand := resolvedCandidate{capture: conversation.Capture{Harness: conversation.HarnessCodex}, accountProof: conversation.AccountProof{Status: conversation.AccountProofMissing}}
	d.reconcileLaunchReceipt(store, "legacy", &cand)
	if cand.capture.Credential.Known() || !cand.capture.CredentialUnverified {
		t.Fatal("legacy receipt verified an account")
	}
}

func TestFollowupReceiptOrg(t *testing.T) {
	d := newConversationDaemon(t)
	home := t.TempDir()
	d.recordLaunchReceipt(SessionSpec{Env: map[string]string{"CODEX_HOME": home}, SessionID: "launch", OrganizationID: "project", Harness: conversation.HarnessCodex}, nil, nil)
	for _, org := range []string{"", "project", "other"} {
		cand := resolvedCandidate{threadStartedAt: time.Now(), capture: conversation.Capture{StatePath: home, Harness: conversation.HarnessCodex, OrganizationID: org}, accountProof: conversation.AccountProof{Status: conversation.AccountProofMissing}}
		d.reconcileLaunchReceipt(d.conversationStore(), "launch", &cand)
		if (cand.capture.Credential == testHostLogin) != (org != "other") {
			t.Errorf("incorrect receipt proof for organization %q", org)
		}
	}
}

func TestFollowupRestoredClaim(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	lease, _ := d.sessionDetails.Reserve("next", "", "")
	if !d.sessionDetails.Publish(lease, detail) {
		t.Fatal("publish")
	}
	registry, err := sessionshim.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identity := sessionshim.Identity{OrgID: "project", SessionID: "next"}
	if err := d.writeSessionDetailSidecar(registry, identity, 1); err != nil {
		t.Fatal(err)
	}
	d.sessionDetails.DeleteIfOwner(lease)
	d.restoreAdoptedSessionDetail(registry, d.opts.SessionShim, identity, 1)
	restored, ok := d.SessionDetail("next")
	if !ok || restored.RunPublishedAt.IsZero() {
		t.Fatal("missing run")
	}
	srv := newQuotaTestServer(t, d)
	report := func(at time.Time) int {
		resp, _ := postJSON(t, srv.URL+"/api/daemon/sessions/next/conversation", conversation.Capture{ResumeNotStarted: true, RunPublishedAt: at})
		return resp.StatusCode
	}
	if report(restored.RunPublishedAt.Add(-time.Second)) != http.StatusConflict {
		t.Fatal("accepted stale refusal")
	}
	spec, detail = resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err == nil {
		t.Fatal("claim lost on restart")
	}
	if report(restored.RunPublishedAt) != http.StatusOK {
		t.Fatal("restored refusal rejected")
	}
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
}

func TestFollowupRollback(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	if _, err := store.Capture("next", codexConversationFixture(t), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("next", conversation.EndStatusEnded, "", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	retained, err := store.RetainedPath("next")
	if err != nil {
		t.Fatal(err)
	}
	spec, detail := resumeClaim("next", "native")
	rollback, err := d.admitResume(spec, detail)
	if err != nil {
		t.Fatal(err)
	}
	rollback(true)
	if rec, ok, err := store.Get("next"); err != nil || !ok || !rec.Ended() {
		t.Error("rollback lost ended record")
	}
	if _, err := os.Stat(retained + "/sessions"); err != nil {
		t.Error("rollback lost retained state")
	}
	if _, err := os.Stat(detail.NativeResume.StagedPath); !os.IsNotExist(err) {
		t.Error("staged copy survived")
	}
	if _, ok := store.ResumeOutcomeOf("next"); ok {
		t.Error("outcome survived")
	}
}

func TestReceiptRunAssociation(t *testing.T) {
	d := newConversationDaemon(t)
	home := adoptableCodexHome(t, "thread-old", "/w/old")
	if err := os.Remove(filepath.Join(home, "auth.json")); err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	launch := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, locator string
		at            time.Time
		refuse        bool
	}{
		{"different home", t.TempDir(), launch, true},
		{"unknown home", "", launch, true},
		{"later launch", home, launch.Add(time.Second), true},
		{"matching run", home, launch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := conversation.LaunchReceipt{SessionID: "legacy", Harness: conversation.HarnessCodex, Credential: testHostLogin, LaunchCredentialVersion: conversation.LaunchCredentialVersion, LaunchedAt: tc.at, Locator: conversation.LaunchLocator{CodexHome: tc.locator}}
			if err := d.conversationStore().WriteLaunchReceipt(receipt); err != nil {
				t.Fatal(err)
			}
			resp, status := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-old"}})
			if resp.Refused != tc.refuse || tc.refuse && !hasReason(resp.Reasons, conversation.ReasonCredentialUnverified) {
				t.Errorf("status=%d refused=%v", status, resp.Refused)
			}
			if tc.refuse {
				spec, detail := resumeClaim("next", "native")
				spec.Env = nil
				spec.Resume.PredecessorSessionID = "legacy"
				spec.Resume.ConversationID = "thread-old"
				spec.Resume.Adopt = &AdoptCodexState{CodexHome: home, ConversationID: "thread-old"}
				spec.Resume.RequireSameAccount = true
				if rollback, err := d.admitResume(spec, detail); err == nil {
					rollback(true)
					t.Error("admitted an unrelated receipt")
				}
			}
		})
	}
}

func TestRejectedRelaunch(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	if err := store.PutRetentionDays("pred", 7); err != nil {
		t.Fatal(err)
	}
	if err := store.PutResumeOutcome("pred", conversation.ResumeOutcome{PredecessorSessionID: "before"}); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("spawn refused")
	d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) { return nil, refused }
	spec, detail := resumeClaim("pred", "native")
	spec.Resume = nil
	days := 2
	spec.HarnessStateRetentionDays = &days
	if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.Is(err, refused) {
		t.Fatalf("expected hook refusal, got %v", err)
	}
	if out, ok := store.ResumeOutcomeOf("pred"); !ok || out.PredecessorSessionID != "before" {
		t.Error("lost prior resume outcome")
	}
	if n, ok := store.RetentionDaysOf("pred"); !ok || n != 7 {
		t.Error("lost prior retention")
	}
}

func TestRejectedRelaunchSuperseded(t *testing.T) {
	for _, by := range []string{"lease", "capture"} {
		t.Run(by, func(t *testing.T) {
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			if err := store.PutRetentionDays("pred", 7); err != nil {
				t.Fatal(err)
			}
			next := codexConversationFixture(t)
			refused := errors.New("spawn refused")
			d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) {
				if by == "lease" {
					d.sessionDetails.Delete("pred")
					if _, ok := d.sessionDetails.StoreIfAbsent(&SessionDetail{SessionID: "pred"}); !ok {
						return nil, errors.New("lease replacement failed")
					}
				} else {
					next.RunPublishedAt = time.Now()
					if _, err := store.CaptureForRun("pred", next, time.Now(), next.RunPublishedAt); err != nil {
						return nil, err
					}
				}
				if err := store.PutRetentionDays("pred", 3); err != nil {
					return nil, err
				}
				return nil, refused
			}
			spec, detail := resumeClaim("pred", "native")
			spec.Resume = nil
			if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.Is(err, refused) {
				t.Fatalf("expected hook refusal, got %v", err)
			}
			if n, ok := store.RetentionDaysOf("pred"); !ok || n != 3 {
				t.Error("rollback overwrote a newer run")
			}
		})
	}
}

func TestFollowupOrdinaryReceipt(t *testing.T) {
	for _, account := range []string{testHostAccount, "different", ""} {
		d := newConversationDaemon(t)
		home := adoptableCodexHomeAs(t, "donmai-codex-home-legacy", "thread", "/w", account)
		if account == "" {
			if err := os.Remove(filepath.Join(home, "auth.json")); err != nil {
				t.Fatal(err)
			}
		}
		d.recordLaunchReceipt(SessionSpec{SessionID: "legacy", Harness: conversation.HarnessCodex}, nil, &SessionHandle{AcceptedAt: "2026-12-01T00:00:00Z"})
		resp, _ := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread"}})
		if resp.Refused != (account != testHostAccount) {
			t.Errorf("unexpected adoption decision, reasons %v", resp.Reasons)
		}
	}
}

func TestFollowupWorkerReceipt(t *testing.T) {
	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = nil
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"CODEX_API_KEY", "CODEX_HOME", "CODEX_ACCESS_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(name, "")
	}
	for key, h := range map[string]string{"OPENAI_API_KEY": conversation.HarnessCodex, "ANTHROPIC_API_KEY": conversation.HarnessClaude, "ANTHROPIC_AUTH_TOKEN": conversation.HarnessClaude} {
		d.recordLaunchReceipt(SessionSpec{SessionID: "worker", Harness: h, Env: map[string]string{key: "blocked"}}, nil, nil)
		if r, ok, err := d.conversationStore().GetLaunchReceipt("worker"); err != nil || !ok || r.Credential.Known() {
			t.Errorf("wrong receipt for %s", key)
		}
	}
}

func TestFollowupDuplicateAdmission(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	lease, ok := d.sessionDetails.Reserve("next", "", "")
	if !ok {
		t.Fatal("reserve")
	}
	defer d.sessionDetails.DeleteIfOwner(lease)
	second, other := resumeClaim("next", "auto")
	if _, err := d.AcceptWorkWithDetail(second, other); err == nil {
		t.Error("duplicate admitted")
	}
	if out, ok := d.conversationStore().ResumeOutcomeOf("next"); !ok || out.Mode != conversation.ModeNative {
		t.Error("duplicate changed live outcome")
	}
}

func TestFollowupLateRefusal(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	spec, detail := resumeClaim("next", "native")
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	lease, _ := d.sessionDetails.Reserve("next", "", "")
	if !d.sessionDetails.Publish(lease, detail) {
		t.Fatal("publish")
	}
	published, _ := d.SessionDetail("next")
	url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/next/conversation"
	c := codexConversationFixture(t)
	c.RunPublishedAt = published.RunPublishedAt
	if resp, _ := postJSON(t, url, c); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	postJSON(t, url, conversation.Capture{RunPublishedAt: c.RunPublishedAt, ResumeNotStarted: true})
	if holder, _ := d.conversationStore().SuccessorOf("pred"); holder != "next" {
		t.Error("late report released active claim")
	}
}

func TestFollowupConflictingAdoption(t *testing.T) {
	e := newOrphanTestEnv(t)
	home := e.writeOrphanCodexHome(t, "donmai-codex-home-conf", "thread", "/w", testHostAccount, true, e.now.Add(-time.Hour))
	if err := os.WriteFile(filepath.Join(home, conversation.CodexLoginFile), codexLogin("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newConversationDaemon(t)
	d.opts.conversationAdoptRoots = []string{e.adoptRoot}
	rec, err := d.adoptCodexState(d.conversationStore(), "legacy", AdoptCodexState{CodexHome: home, ConversationID: "thread"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.CredentialUnverified || rec.Credential.Known() {
		t.Error("conflicting proof became trusted")
	}
}

func TestFollowupBlockedCodex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	for _, k := range []string{"CODEX_API_KEY", "OPENAI_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(k, "")
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), codexLogin(testHostAccount), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"native", "lossy"} {
		for _, auth := range []string{"byok", "", "unknown", "host-session", "local"} {
			t.Run(mode+"/"+auth, func(t *testing.T) {
				d, _, _ := claimResumeDaemon(t, testHostLogin)
				d.opts.conversationHostCredential = nil
				spec, detail := resumeClaim("next", mode)
				spec.AuthMode = auth
				spec.Resume.RequireSameAccount = true
				spec.Env = nil
				undo, err := d.admitResume(spec, detail)
				if err != nil {
					t.Fatalf("host login refused: %v", err)
				}
				undo(true)
				spec.Env = map[string]string{"OPENAI_API_KEY": "declared"}
				if _, err := d.admitResume(spec, &SessionDetail{SessionID: "next"}); err == nil {
					t.Error("blocked key treated as host login")
				}
			})
		}
	}
}

func TestFollowupVerifiedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name               string
		other, stale, hook bool
	}{
		{"hook", false, false, true}, {"other home", true, false, false}, {"older thread", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newConversationDaemon(t)
			home := adoptableCodexHome(t, "thread-legacy", "/w")
			spec := SessionSpec{SessionID: "legacy", Harness: conversation.HarnessCodex}
			if tc.hook {
				d.opts.SpawnerOptions.OnPreSpawn = func(_ SessionSpec, e []string) ([]string, error) { return e, nil }
			}
			if tc.other {
				spec.Env = map[string]string{"CODEX_HOME": adoptableCodexHome(t, "thread-legacy", "/w")}
			}
			h := &SessionHandle{AcceptedAt: "2026-12-01T00:00:00Z"}
			if tc.stale {
				h.AcceptedAt = "2026-12-01T00:00:01Z"
			}
			d.recordLaunchReceipt(spec, nil, h)
			resp, status := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}})
			if resp.Refused != (tc.other || tc.stale) {
				t.Errorf("unexpected status %d", status)
			}
		})
	}
}

func TestRefusedResume(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "restore", true: "replacement"}[replace], func(t *testing.T) {
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			now := time.Now()
			if _, err := store.Capture("next", codexConversationFixture(t), now); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.Finalize("next", conversation.EndStatusEnded, "", now, time.Hour); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRetentionDays("next", 7); err != nil {
				t.Fatal(err)
			}
			if err := store.PutResumeOutcome("next", conversation.ResumeOutcome{PredecessorSessionID: "before"}); err != nil {
				t.Fatal(err)
			}
			refused := errors.New("spawn refused")
			d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) {
				if replace {
					d.sessionDetails.Delete("next")
					if _, ok := d.sessionDetails.StoreIfAbsent(&SessionDetail{SessionID: "next"}); !ok {
						return nil, errors.New("replace")
					}
					if err := store.PutResumeOutcome("next", conversation.ResumeOutcome{PredecessorSessionID: "new"}); err != nil {
						return nil, err
					}
				}
				return nil, refused
			}
			spec, detail := resumeClaim("next", "native")
			if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.Is(err, refused) {
				t.Fatalf("expected hook refusal: %v", err)
			}
			if _, ok := store.SuccessorOf("pred"); ok {
				t.Error("refused resume kept the predecessor claim")
			}
			want := "before"
			if replace {
				want = "new"
			} else if n, ok := store.RetentionDaysOf("next"); !ok || n != 7 {
				t.Error("lost retention")
			}
			if out, ok := store.ResumeOutcomeOf("next"); !ok || out.PredecessorSessionID != want {
				t.Error("lost resume outcome")
			}
		})
	}
}

func TestRefusedFreshLaunch(t *testing.T) {
	for _, mode := range []string{"native", "lossy", "plain"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			refused := errors.New("spawn refused")
			d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) { return nil, refused }
			spec, detail := resumeClaim("next", mode)
			if mode == "plain" {
				spec.Resume = nil
			}
			days := 3
			spec.HarnessStateRetentionDays = &days
			if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.Is(err, refused) {
				t.Fatalf("expected hook refusal: %v", err)
			}
			store := d.conversationStore()
			if _, ok := store.RetentionDaysOf("next"); ok {
				t.Error("retention survived refusal")
			}
			if _, ok := store.ResumeOutcomeOf("next"); ok {
				t.Error("resume outcome survived refusal")
			}
		})
	}
}
