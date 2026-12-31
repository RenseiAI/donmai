package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

func claudeConversationFixture(t *testing.T, cred conversation.Credential) conversation.Capture {
	t.Helper()
	cfgDir := filepath.Join(t.TempDir(), "claude-config")
	transcript := filepath.Join(cfgDir, "projects", "-tmp-work", "claude-conv-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{\"type\":\"user\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return conversation.Capture{
		LaunchCredentialVersion: conversation.LaunchCredentialVersion,
		Harness:                 conversation.HarnessClaude,
		ConversationID:          "claude-conv-1",
		StateKind:               conversation.StateKindClaudeConfig,
		StatePath:               cfgDir,
		Branch:                  "feat/claude-session",
		Credential:              cred,
		HarnessPID:              424243,
	}
}

// TestInteractiveLaunchRecordsProviderLoginAndReportsAvailability verifies:
//  1. Launching an interactive Codex or Claude session (direct or shim-owned)
//     records the non-secret provider login identity at launch without leaking
//     any raw tokens or account identifiers.
//  2. GET /api/daemon/sessions/<id>/conversation reports that launch login
//     before capture (savedStateAvailable=false) and after retention
//     (savedStateAvailable=true), alongside loginStatus.
//  3. If the host switches provider login while the session is running and a
//     capture arrives without a credential (or refreshes without one), the
//     daemon preserves the original launch-recorded login rather than adopting
//     the switched host login.
func TestInteractiveLaunchRecordsProviderLoginAndReportsAvailability(t *testing.T) {
	t.Parallel()

	const (
		codexSecretToken  = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLW9yaWdpbmFsIiwiaHR0cHM6Ly9hcGkub3BlbmFpLmNvbS9hdXRoIjp7ImNoYXRncHRfYWNjb3VudF9pZCI6ImFjY3QtY29kZXgtYSJ9fQ.sig-codex-secret-token"
		claudeSecretEmail = "operator-alpha@example.test"
	)

	codexAuthA := []byte(`{"tokens":{"account_id":"acct-codex-a","id_token":"` + codexSecretToken + `","access_token":"secret-access-codex-a"}}`)
	codexAuthB := []byte(`{"tokens":{"account_id":"acct-codex-b","access_token":"secret-access-codex-b"}}`)
	claudeAuthA := []byte(`{"oauthAccount":{"accountUuid":"uuid-claude-a","organizationUuid":"org-claude-a","emailAddress":"` + claudeSecretEmail + `"}}`)
	claudeAuthB := []byte(`{"oauthAccount":{"accountUuid":"uuid-claude-b","organizationUuid":"org-claude-b"}}`)

	tests := []struct {
		name           string
		harness        string
		wantHarness    string
		shimOwned      bool
		loginA         conversation.Credential
		loginB         conversation.Credential
		secretToRedact string
		fixture        func(*testing.T) conversation.Capture
	}{
		{
			name:           "interactive codex direct records launch login and keeps it across host switch",
			harness:        conversation.HarnessCodex,
			wantHarness:    conversation.HarnessCodex,
			loginA:         conversation.AccountCredential(conversation.HarnessCodex, codexAuthA),
			loginB:         conversation.AccountCredential(conversation.HarnessCodex, codexAuthB),
			secretToRedact: "secret-access-codex-a",
			fixture: func(t *testing.T) conversation.Capture {
				c := codexConversationFixture(t)
				c.Credential = conversation.Credential{}
				return c
			},
		},
		{
			name:           "interactive claude shim-owned records launch login and keeps it across host switch",
			harness:        "claude",
			wantHarness:    conversation.HarnessClaude,
			shimOwned:      true,
			loginA:         conversation.AccountCredential(conversation.HarnessClaude, claudeAuthA),
			loginB:         conversation.AccountCredential(conversation.HarnessClaude, claudeAuthB),
			secretToRedact: claudeSecretEmail,
			fixture: func(t *testing.T) conversation.Capture {
				return claudeConversationFixture(t, conversation.Credential{})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !tc.loginA.Known() || !tc.loginB.Known() || tc.loginA == tc.loginB {
				t.Fatalf("expected distinct known logins: A=%+v B=%+v", tc.loginA, tc.loginB)
			}

			var credMu sync.RWMutex
			currentHostLogin := tc.loginA
			setHostLogin := func(c conversation.Credential) {
				credMu.Lock()
				currentHostLogin = c
				credMu.Unlock()
			}
			getHostLogin := func(string, map[string]string) conversation.Credential {
				credMu.RLock()
				defer credMu.RUnlock()
				return currentHostLogin
			}

			fixedNow := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
			worktreeParent := t.TempDir()
			convDir := t.TempDir()
			sessionID := "sess-launch-login-" + tc.wantHarness

			opts := SpawnerOptions{
				Projects:              []ProjectConfig{{ID: "p1", Repository: "github.com/a/b"}},
				MaxConcurrentSessions: 4,
				WorktreeParentDir:     worktreeParent,
				WorkerCommand:         []string{"/bin/sh", "-c", "exit 0"},
				StdoutPrefixWriter:    discardPrefixWriter{},
				StderrPrefixWriter:    discardPrefixWriter{},
				Now:                   func() time.Time { return fixedNow },
			}
			if tc.shimOwned {
				opts.ShimOwns = func(SessionSpec) bool { return true }
				opts.ShimSpawn = func(spec SessionSpec, project ProjectConfig, _ []string) (*SessionHandle, error) {
					return &SessionHandle{
						SessionID:    spec.SessionID,
						PID:          4343,
						AcceptedAt:   fixedNow.UTC().Format(time.RFC3339),
						State:        SessionRunning,
						Ownership:    afclient.SessionOwnershipShim,
						ProjectName:  project.ID,
						Repository:   spec.Repository,
						Harness:      spec.Harness,
						WorktreePath: filepath.Join(worktreeParent, spec.SessionID),
						WorkareaRoot: filepath.Join(worktreeParent, spec.SessionID),
					}, nil
				}
			}

			d := newSessionDetailLifecycleDaemon(opts)
			d.opts.conversationNow = func() time.Time { return fixedNow }
			d.opts.ConversationDir = convDir
			d.opts.SessionShim = SessionShimConfig{RegistryDir: t.TempDir()}
			d.opts.conversationHostCredential = getHostLogin
			ended := sessionEnds(d.spawner)

			spec := SessionSpec{
				SessionID:      sessionID,
				OrganizationID: "org-login",
				Repository:     "github.com/a/b",
				Ref:            "main",
				Mode:           interactiveRunMode,
				Harness:        tc.harness,
			}
			detail := &SessionDetail{
				SessionID:      sessionID,
				OrganizationID: "org-login",
				Mode:           interactiveRunMode,
				Branch:         "feat/interactive-login",
			}
			if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
				t.Fatalf("AcceptWorkWithDetail: %v", err)
			}
			if !tc.shimOwned {
				waitSessionEnd(t, ended)
			}

			// 1. Launch receipt recorded loginA with no secrets.
			store := d.conversationStore()
			receipt, found, err := store.GetLaunchReceipt(sessionID)
			if err != nil || !found {
				t.Fatalf("GetLaunchReceipt = (%+v, %v, %v), want found", receipt, found, err)
			}
			if receipt.Credential != tc.loginA || receipt.Harness != tc.wantHarness {
				t.Fatalf("launch receipt = %+v, want harness=%q credential=%+v", receipt, tc.wantHarness, tc.loginA)
			}
			receiptPath, err := store.LaunchReceiptPath(sessionID)
			if err != nil {
				t.Fatalf("LaunchReceiptPath: %v", err)
			}
			rawReceipt, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatalf("read launch receipt: %v", err)
			}
			if strings.Contains(string(rawReceipt), tc.secretToRedact) {
				t.Fatalf("launch receipt leaked secret %q", tc.secretToRedact)
			}

			srv := newQuotaTestServer(t, d)

			// 2. Before capture, GET /conversation reports launch login and savedStateAvailable=false.
			resp, err := http.Get(srv.URL + "/api/daemon/sessions/" + sessionID + "/conversation") //nolint:noctx // test server URL
			if err != nil {
				t.Fatalf("GET conversation before capture: %v", err)
			}
			rawBefore, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET before capture status = %d (%s), want 200", resp.StatusCode, rawBefore)
			}
			if strings.Contains(string(rawBefore), tc.secretToRedact) {
				t.Fatalf("conversation response leaked secret %q", tc.secretToRedact)
			}
			var beforeView ConversationView
			if err := json.Unmarshal(rawBefore, &beforeView); err != nil {
				t.Fatalf("decode beforeView: %v", err)
			}
			if beforeView.Login == nil || *beforeView.Login != tc.loginA {
				t.Fatalf("beforeView.Login = %+v, want %+v", beforeView.Login, tc.loginA)
			}
			if beforeView.LoginStatus != LoginStatusMatch {
				t.Fatalf("beforeView.LoginStatus = %q, want %q", beforeView.LoginStatus, LoginStatusMatch)
			}
			if beforeView.SavedStateAvailable || beforeView.Retained || beforeView.RetainedReadable {
				t.Fatalf("before capture saved state should be unavailable: %+v", beforeView)
			}

			// 3. Switch the host login to loginB before capture arrives with empty credential.
			setHostLogin(tc.loginB)
			d.sessionDetails.Set(&SessionDetail{SessionID: sessionID, OrganizationID: "org-login"})
			capture := tc.fixture(t)
			capResp, capBody := postJSON(t, srv.URL+"/api/daemon/sessions/"+sessionID+"/conversation", capture)
			if capResp.StatusCode != http.StatusOK {
				t.Fatalf("POST capture status = %d (%s), want 200", capResp.StatusCode, capBody)
			}
			// A subsequent refresh capture without credential must also preserve loginA.
			capResp2, capBody2 := postJSON(t, srv.URL+"/api/daemon/sessions/"+sessionID+"/conversation", capture)
			if capResp2.StatusCode != http.StatusOK {
				t.Fatalf("POST refresh capture status = %d (%s), want 200", capResp2.StatusCode, capBody2)
			}
			d.sessionDetails.Delete(sessionID)

			// 4. End the session and verify GET /conversation reports saved state + original loginA
			//    compared against current host loginB ("different").
			d.onSessionEndedConversation(SessionEvent{
				Kind: SessionEventEnded,
				Spec: SessionSpec{SessionID: sessionID},
			})

			afterResp, err := http.Get(srv.URL + "/api/daemon/sessions/" + sessionID + "/conversation") //nolint:noctx // test server URL
			if err != nil {
				t.Fatalf("GET conversation after end: %v", err)
			}
			defer func() { _ = afterResp.Body.Close() }()
			if afterResp.StatusCode != http.StatusOK {
				t.Fatalf("GET after end status = %d, want 200", afterResp.StatusCode)
			}
			var afterView ConversationView
			if err := json.NewDecoder(afterResp.Body).Decode(&afterView); err != nil {
				t.Fatalf("decode afterView: %v", err)
			}
			if !afterView.SavedStateAvailable || !afterView.Retained || !afterView.RetainedReadable {
				t.Fatalf("afterView saved state unavailable: %+v", afterView)
			}
			if afterView.Login == nil || *afterView.Login != tc.loginA || afterView.Credential != tc.loginA {
				t.Fatalf("afterView login = %+v / %+v, want original launch login %+v", afterView.Login, afterView.Credential, tc.loginA)
			}
			if afterView.CurrentLogin == nil || *afterView.CurrentLogin != tc.loginB {
				t.Fatalf("afterView.CurrentLogin = %+v, want %+v", afterView.CurrentLogin, tc.loginB)
			}
			if afterView.LoginStatus != LoginStatusDifferent {
				t.Fatalf("afterView.LoginStatus = %q, want %q", afterView.LoginStatus, LoginStatusDifferent)
			}
		})
	}
}

// TestSpawnFailedSuccessorInheritsPredecessorConversationAndLogin verifies:
//  1. A native successor that failed at spawn without creating a conversation
//     of its own inherits its predecessor's record, saved-state availability,
//     and original provider login (single-hop and multi-hop).
//  2. Later resume preflight, diagnostics, and admission targeting the
//     spawn-failed successor compare against the ORIGINAL conversation's login
//     rather than the spawn-failed successor's launch login.
//  3. A successor that did capture its own conversation does NOT inherit the
//     predecessor's record.
func TestSpawnFailedSuccessorInheritsPredecessorConversationAndLogin(t *testing.T) {
	t.Parallel()

	loginA := conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "acct-original-a"}
	loginB := conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "acct-successor-b"}
	loginC := conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "acct-successor-c"}

	var credMu sync.RWMutex
	currentLogin := loginA
	setLogin := func(c conversation.Credential) {
		credMu.Lock()
		currentLogin = c
		credMu.Unlock()
	}

	d := newConversationDaemon(t)
	d.opts.conversationHostCredential = func(string, map[string]string) conversation.Credential {
		credMu.RLock()
		defer credMu.RUnlock()
		return currentLogin
	}
	store := d.conversationStore()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	d.opts.conversationNow = func() time.Time { return now.Add(time.Hour) }

	// 1. Predecessor ran under loginA, captured its conversation, and ended.
	capture := codexConversationFixture(t)
	capture.Credential = loginA
	if _, err := store.Capture("pred-1", capture, now); err != nil {
		t.Fatalf("Capture(pred-1): %v", err)
	}
	if _, _, err := store.Finalize("pred-1", conversation.EndStatusEnded, "done", now.Add(time.Minute), 30*24*time.Hour); err != nil {
		t.Fatalf("Finalize(pred-1): %v", err)
	}

	// 2. First successor claimed pred-1, launched under loginB, and failed at spawn.
	if _, _, err := store.ClaimSuccessor("pred-1", "succ-failed-1"); err != nil {
		t.Fatalf("ClaimSuccessor: %v", err)
	}
	if err := store.PutResumeOutcome("succ-failed-1", conversation.ResumeOutcome{
		PredecessorSessionID: "pred-1",
		RequestedMode:        conversation.ModeNative,
		Mode:                 conversation.ModeNative,
		Harness:              conversation.HarnessCodex,
		ConversationID:       "thread-1",
	}); err != nil {
		t.Fatalf("PutResumeOutcome(succ-failed-1): %v", err)
	}
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
		Version:              conversation.LaunchReceiptVersion,
		SessionID:            "succ-failed-1",
		PredecessorSessionID: "pred-1",
		Harness:              conversation.HarnessCodex,
		Credential:           loginB,
		LaunchedAt:           now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("WriteLaunchReceipt(succ-failed-1): %v", err)
	}
	d.onSessionEndedConversation(SessionEvent{
		Kind:    SessionEventEnded,
		Spec:    SessionSpec{SessionID: "succ-failed-1"},
		ExitErr: errors.New("harness spawn failed"),
	})

	// Second successor targeted succ-failed-1 under loginC and also failed at spawn.
	if err := store.PutResumeOutcome("succ-failed-2", conversation.ResumeOutcome{
		PredecessorSessionID: "succ-failed-1",
		RequestedMode:        conversation.ModeNative,
		Mode:                 conversation.ModeNative,
		Harness:              conversation.HarnessCodex,
		ConversationID:       "thread-1",
	}); err != nil {
		t.Fatalf("PutResumeOutcome(succ-failed-2): %v", err)
	}
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
		Version:              conversation.LaunchReceiptVersion,
		SessionID:            "succ-failed-2",
		PredecessorSessionID: "succ-failed-1",
		Harness:              conversation.HarnessCodex,
		Credential:           loginC,
		LaunchedAt:           now.Add(3 * time.Minute),
	}); err != nil {
		t.Fatalf("WriteLaunchReceipt(succ-failed-2): %v", err)
	}
	d.onSessionEndedConversation(SessionEvent{
		Kind:    SessionEventEnded,
		Spec:    SessionSpec{SessionID: "succ-failed-2"},
		ExitErr: errors.New("harness spawn failed again"),
	})

	srv := newQuotaTestServer(t, d)

	// 3. Both single-hop and multi-hop spawn-failed successors report pred-1's
	//    saved state and original loginA.
	for _, id := range []string{"succ-failed-1", "succ-failed-2"} {
		resp, err := http.Get(srv.URL + "/api/daemon/sessions/" + id + "/conversation") //nolint:noctx // test server URL
		if err != nil {
			t.Fatalf("GET %s conversation: %v", id, err)
		}
		var view ConversationView
		decodeErr := json.NewDecoder(resp.Body).Decode(&view)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decodeErr != nil {
			t.Fatalf("GET %s conversation = (%d, err=%v), want 200", id, resp.StatusCode, decodeErr)
		}
		if view.SessionID != id || view.InheritedFrom != "pred-1" {
			t.Fatalf("%s view identity = (sessionId=%q inheritedFrom=%q), want (%q, pred-1)", id, view.SessionID, view.InheritedFrom, id)
		}
		if !view.SavedStateAvailable || !view.Retained || !view.RetainedReadable {
			t.Fatalf("%s view lost saved-state availability: saved=%v retained=%v readable=%v", id, view.SavedStateAvailable, view.Retained, view.RetainedReadable)
		}
		if view.Credential != loginA || view.Login == nil || *view.Login != loginA {
			t.Fatalf("%s view login = (%+v, %+v), want predecessor's original login %+v", id, view.Credential, view.Login, loginA)
		}
		if view.LoginStatus != LoginStatusMatch {
			t.Fatalf("%s view LoginStatus = %q, want %q", id, view.LoginStatus, LoginStatusMatch)
		}
		if view.ResumedBy != "" {
			t.Fatalf("%s view ResumedBy = %q, want empty", id, view.ResumedBy)
		}
	}

	// 4. Resume preflight & diagnostics against succ-failed-2 compare against loginA.
	rResp, status := d.ResumeSession("succ-failed-2", ResumeRequest{
		Mode:   string(conversation.ModeNative),
		DryRun: true,
	})
	if status != http.StatusOK || rResp.Refused || rResp.Mode != conversation.ModeNative {
		t.Fatalf("ResumeSession(succ-failed-2) under loginA = (%d, %+v), want eligible native", status, rResp)
	}
	if rResp.InheritedFrom != "pred-1" || !rResp.SavedStateAvailable || rResp.LoginStatus != LoginStatusMatch {
		t.Fatalf("ResumeSession metadata = %+v, want inheritedFrom=pred-1 savedStateAvailable=true loginStatus=match", rResp)
	}
	if rResp.ConversationLogin == nil || *rResp.ConversationLogin != loginA {
		t.Fatalf("ResumeSession ConversationLogin = %+v, want %+v", rResp.ConversationLogin, loginA)
	}

	diagOK, diagStatus := d.DiagnoseConversation("succ-failed-2", ConversationDiagnoseRequest{Mode: string(conversation.ModeNative)})
	if diagStatus != http.StatusOK || !diagOK.EligibleNative || diagOK.InheritedFrom != "pred-1" || diagOK.LoginStatus != LoginStatusMatch {
		t.Fatalf("DiagnoseConversation under loginA = (%d, %+v), want eligible inherited from pred-1", diagStatus, diagOK)
	}

	// 5. Switching host to loginB (succ-failed-1's own launch login!) must refuse
	//    both preflight and real admission with credential_mismatch against loginA.
	setLogin(loginB)
	rRespDiff, statusDiff := d.ResumeSession("succ-failed-2", ResumeRequest{
		Mode:   string(conversation.ModeNative),
		DryRun: true,
	})
	if statusDiff != http.StatusConflict || !rRespDiff.Refused || !hasReason(rRespDiff.Reasons, conversation.ReasonCredentialMismatch) {
		t.Fatalf("ResumeSession(succ-failed-2) under loginB = (%d, %+v), want refused credential_mismatch", statusDiff, rRespDiff)
	}
	if rRespDiff.LoginStatus != LoginStatusDifferent || rRespDiff.ConversationLogin == nil || *rRespDiff.ConversationLogin != loginA {
		t.Fatalf("ResumeSession diff metadata = %+v, want loginStatus=different conversationLogin=%+v", rRespDiff, loginA)
	}

	var refusal *ResumeRefusal
	_, err := d.admitResume(
		SessionSpec{
			SessionID: "succ-recovery-wrong-login",
			Harness:   conversation.HarnessCodex,
			Resume:    &ResumeDirective{PredecessorSessionID: "succ-failed-2", Mode: string(conversation.ModeNative)},
		},
		&SessionDetail{SessionID: "succ-recovery-wrong-login"},
	)
	if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonCredentialMismatch) {
		t.Fatalf("admitResume under loginB err = %v, want ResumeRefusal(credential_mismatch)", err)
	}

	// 6. Switching back to loginA admits the recovery successor and stages pred-1's state.
	setLogin(loginA)
	recDetail := &SessionDetail{SessionID: "succ-recovery-ok"}
	rollback, err := d.admitResume(
		SessionSpec{
			SessionID: "succ-recovery-ok",
			Harness:   conversation.HarnessCodex,
			Resume:    &ResumeDirective{PredecessorSessionID: "succ-failed-2", Mode: string(conversation.ModeNative)},
		},
		recDetail,
	)
	if err != nil {
		t.Fatalf("admitResume under loginA: %v", err)
	}
	t.Cleanup(func() { rollback(true) })
	if recDetail.NativeResume == nil || recDetail.NativeResume.PredecessorSessionID != "pred-1" ||
		recDetail.NativeResume.ExpectedCredentialFingerprint != loginA.Fingerprint {
		t.Fatalf("recovery NativeResume = %+v, want predecessor pred-1 with loginA", recDetail.NativeResume)
	}
	if _, err := os.Stat(recDetail.NativeResume.StagedPath); err != nil {
		t.Fatalf("staged copy missing: %v", err)
	}
	if holder, ok := store.SuccessorOf("pred-1"); !ok || holder != "succ-recovery-ok" {
		t.Fatalf("pred-1 successor = (%q, %v), want succ-recovery-ok", holder, ok)
	}

	// 7. Contrast: a successor that DID capture its own conversation does NOT inherit pred-1.
	t.Run("successor with own conversation does not inherit predecessor", func(t *testing.T) {
		ownCapture := codexConversationFixture(t)
		ownCapture.ConversationID = "thread-own-2"
		ownCapture.Credential = loginB
		if err := store.PutResumeOutcome("succ-own", conversation.ResumeOutcome{
			PredecessorSessionID: "pred-1",
			RequestedMode:        conversation.ModeNative,
			Mode:                 conversation.ModeNative,
			Harness:              conversation.HarnessCodex,
			ConversationID:       "thread-1",
		}); err != nil {
			t.Fatalf("PutResumeOutcome(succ-own): %v", err)
		}
		if _, err := store.Capture("succ-own", ownCapture, now.Add(4*time.Minute)); err != nil {
			t.Fatalf("Capture(succ-own): %v", err)
		}
		if _, _, err := store.Finalize("succ-own", conversation.EndStatusEnded, "done", now.Add(5*time.Minute), 30*24*time.Hour); err != nil {
			t.Fatalf("Finalize(succ-own): %v", err)
		}
		resp, err := http.Get(srv.URL + "/api/daemon/sessions/succ-own/conversation") //nolint:noctx // test server URL
		if err != nil {
			t.Fatalf("GET succ-own conversation: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var view ConversationView
		if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
			t.Fatalf("decode succ-own view: %v", err)
		}
		if view.InheritedFrom != "" {
			t.Fatalf("succ-own InheritedFrom = %q, want empty", view.InheritedFrom)
		}
		if view.ConversationID != "thread-own-2" || view.Login == nil || *view.Login != loginB {
			t.Fatalf("succ-own view = (conv=%q login=%+v), want thread-own-2 with loginB", view.ConversationID, view.Login)
		}
	})
}

// TestConversationLoginUnknownVersusDifferent pins the distinction between an
// unknown login (either conversation or current host login cannot be
// identified) and a known different login across GET /conversation,
// POST /resume, and GET /conversation/diagnose.
func TestConversationLoginUnknownVersusDifferent(t *testing.T) {
	t.Parallel()

	loginA := conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "fp-acct-a"}
	loginB := conversation.Credential{Kind: conversation.CredentialKindHostLogin, Fingerprint: "fp-acct-b"}
	apiKeyA := conversation.Credential{Kind: conversation.CredentialKindAPIKey, Fingerprint: "fp-acct-a"}

	tests := []struct {
		name               string
		convCred           conversation.Credential
		hostCred           conversation.Credential
		wantLoginStatus    string
		wantResumeStatus   int
		wantRefused        bool
		wantReasonCode     string
		wantNotReasonCode  string
		wantHistDiagStatus string
		wantCurrDiagStatus string
	}{
		{
			name:               "conversation login unknown, host login known",
			convCred:           conversation.Credential{},
			hostCred:           loginA,
			wantLoginStatus:    LoginStatusUnknown,
			wantResumeStatus:   http.StatusConflict,
			wantRefused:        true,
			wantReasonCode:     conversation.ReasonCredentialUnverified,
			wantNotReasonCode:  conversation.ReasonCredentialMismatch,
			wantHistDiagStatus: "unverified",
			wantCurrDiagStatus: "verified",
		},
		{
			name:               "conversation login known, host login unknown",
			convCred:           loginA,
			hostCred:           conversation.Credential{},
			wantLoginStatus:    LoginStatusUnknown,
			wantResumeStatus:   http.StatusConflict,
			wantRefused:        true,
			wantReasonCode:     conversation.ReasonCredentialUnverified,
			wantNotReasonCode:  conversation.ReasonCredentialMismatch,
			wantHistDiagStatus: "verified",
			wantCurrDiagStatus: "unverified",
		},
		{
			name:               "both conversation and host logins unknown",
			convCred:           conversation.Credential{},
			hostCred:           conversation.Credential{},
			wantLoginStatus:    LoginStatusUnknown,
			wantResumeStatus:   http.StatusConflict,
			wantRefused:        true,
			wantReasonCode:     conversation.ReasonCredentialUnverified,
			wantNotReasonCode:  conversation.ReasonCredentialMismatch,
			wantHistDiagStatus: "unverified",
			wantCurrDiagStatus: "unverified",
		},
		{
			name:               "both logins known and different account",
			convCred:           loginA,
			hostCred:           loginB,
			wantLoginStatus:    LoginStatusDifferent,
			wantResumeStatus:   http.StatusConflict,
			wantRefused:        true,
			wantReasonCode:     conversation.ReasonCredentialMismatch,
			wantNotReasonCode:  conversation.ReasonCredentialUnverified,
			wantHistDiagStatus: "verified",
			wantCurrDiagStatus: "mismatch",
		},
		{
			name:               "both logins known and different credential kind",
			convCred:           loginA,
			hostCred:           apiKeyA,
			wantLoginStatus:    LoginStatusDifferent,
			wantResumeStatus:   http.StatusConflict,
			wantRefused:        true,
			wantReasonCode:     conversation.ReasonCredentialMismatch,
			wantNotReasonCode:  conversation.ReasonCredentialUnverified,
			wantHistDiagStatus: "verified",
			wantCurrDiagStatus: "mismatch",
		},
		{
			name:               "both logins known and equal",
			convCred:           loginA,
			hostCred:           loginA,
			wantLoginStatus:    LoginStatusMatch,
			wantResumeStatus:   http.StatusOK,
			wantRefused:        false,
			wantHistDiagStatus: "verified",
			wantCurrDiagStatus: "verified",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			d.opts.conversationHostCredential = func(string, map[string]string) conversation.Credential {
				return tc.hostCred
			}
			store := d.conversationStore()
			now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
			d.opts.conversationNow = func() time.Time { return now.Add(time.Hour) }

			capture := claudeConversationFixture(t, tc.convCred)
			if _, err := store.Capture("sess-cmp", capture, now); err != nil {
				t.Fatalf("Capture: %v", err)
			}
			if _, _, err := store.Finalize("sess-cmp", conversation.EndStatusEnded, "done", now.Add(time.Minute), 30*24*time.Hour); err != nil {
				t.Fatalf("Finalize: %v", err)
			}

			srv := newQuotaTestServer(t, d)

			// 1. GET /conversation reports saved-state availability and loginStatus.
			resp, err := http.Get(srv.URL + "/api/daemon/sessions/sess-cmp/conversation") //nolint:noctx // test server URL
			if err != nil {
				t.Fatalf("GET conversation: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			var view ConversationView
			if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
				t.Fatalf("decode view: %v", err)
			}
			if !view.SavedStateAvailable {
				t.Fatalf("view.SavedStateAvailable = false, want true")
			}
			if view.LoginStatus != tc.wantLoginStatus {
				t.Fatalf("view.LoginStatus = %q, want %q", view.LoginStatus, tc.wantLoginStatus)
			}

			// 2. POST /resume preflight reports loginStatus and the exact refusal code.
			rResp, status := d.ResumeSession("sess-cmp", ResumeRequest{
				Mode:   string(conversation.ModeNative),
				DryRun: true,
			})
			if status != tc.wantResumeStatus || rResp.Refused != tc.wantRefused {
				t.Fatalf("ResumeSession = (%d, refused=%v, reasons=%+v), want (%d, refused=%v)",
					status, rResp.Refused, rResp.Reasons, tc.wantResumeStatus, tc.wantRefused)
			}
			if !rResp.SavedStateAvailable {
				t.Fatalf("ResumeSession SavedStateAvailable = false, want true")
			}
			if rResp.LoginStatus != tc.wantLoginStatus {
				t.Fatalf("ResumeSession LoginStatus = %q, want %q", rResp.LoginStatus, tc.wantLoginStatus)
			}
			if tc.wantReasonCode != "" && !hasReason(rResp.Reasons, tc.wantReasonCode) {
				t.Fatalf("ResumeSession reasons = %+v, want %q", rResp.Reasons, tc.wantReasonCode)
			}
			if tc.wantNotReasonCode != "" && hasReason(rResp.Reasons, tc.wantNotReasonCode) {
				t.Fatalf("ResumeSession reasons = %+v, must not include %q", rResp.Reasons, tc.wantNotReasonCode)
			}

			// 3. GET /conversation/diagnose reports matching status and identity breakdown.
			diag, diagStatus := d.DiagnoseConversation("sess-cmp", ConversationDiagnoseRequest{
				Mode: string(conversation.ModeNative),
			})
			if diagStatus != http.StatusOK {
				t.Fatalf("DiagnoseConversation status = %d, want 200", diagStatus)
			}
			if diag.LoginStatus != tc.wantLoginStatus {
				t.Fatalf("diag.LoginStatus = %q, want %q", diag.LoginStatus, tc.wantLoginStatus)
			}
			if diag.HistoricalIdentity.Status != tc.wantHistDiagStatus {
				t.Fatalf("diag.HistoricalIdentity.Status = %q, want %q", diag.HistoricalIdentity.Status, tc.wantHistDiagStatus)
			}
			if diag.CurrentIdentity.Status != tc.wantCurrDiagStatus {
				t.Fatalf("diag.CurrentIdentity.Status = %q, want %q", diag.CurrentIdentity.Status, tc.wantCurrDiagStatus)
			}
		})
	}
}

func TestConversationAvailabilityBeforeExpirySweep(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	store := d.conversationStore()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	d.opts.conversationNow = func() time.Time { return now }
	if _, err := store.Capture("pred", codexConversationFixture(t), now); err != nil {
		t.Fatal(err)
	}
	rec, _, err := store.Finalize("pred", conversation.EndStatusEnded, "done", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	d.opts.conversationNow = func() time.Time { return rec.RetainUntil.Add(time.Second) }
	srv := newQuotaTestServer(t, d)
	url := srv.URL + "/api/daemon/sessions/pred"
	resp, err := http.Get(url + "/conversation") //nolint:noctx // test server URL
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var view ConversationView
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !view.Retained || !view.RetainedReadable {
		t.Fatalf("expected readable state before sweep, got %d %+v", resp.StatusCode, view)
	}
	post, body := postJSON(t, url+"/resume", ResumeRequest{Mode: "native", DryRun: true})
	var preview ResumeResponse
	if err := json.Unmarshal(body, &preview); err != nil {
		t.Fatal(err)
	}
	if !preview.Refused || view.SavedStateAvailable || preview.SavedStateAvailable {
		t.Fatalf("expired state available on GET=%v or POST=%v (status %d, refused=%v)", view.SavedStateAvailable, preview.SavedStateAvailable, post.StatusCode, preview.Refused)
	}
}

func TestConversationOrgIsolation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, recordOrg, receiptID string
	}{
		{"foreign record", "org-a", ""},
		{"foreign receipt only", "", "pred"},
		{"foreign successor receipt", "org-b", "succ"},
		{"foreign credential fallback", "org-b", "pred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			store := d.conversationStore()
			now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
			d.opts.conversationNow = func() time.Time { return now }
			if tc.recordOrg != "" {
				c := codexConversationFixture(t)
				c.OrganizationID = tc.recordOrg
				if tc.receiptID == "pred" {
					c.Credential = conversation.Credential{}
				}
				if _, err := store.Capture("pred", c, now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.receiptID != "" {
				if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
					Version: conversation.LaunchReceiptVersion, SessionID: tc.receiptID, OrganizationID: "org-a",
					Harness: conversation.HarnessCodex, Credential: hostCodexCredential(), LaunchedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.PutResumeOutcome("succ", conversation.ResumeOutcome{
				EndStatus: conversation.EndStatusFailed, PredecessorSessionID: "pred", Mode: conversation.ModeNative, RequestedMode: conversation.ModeNative, Harness: conversation.HarnessCodex,
			}); err != nil {
				t.Fatal(err)
			}
			id := "succ"
			if tc.recordOrg == "org-b" && tc.receiptID == "pred" {
				id = "pred"
			}
			r, status := d.ResumeSession(id, ResumeRequest{Mode: "native", DryRun: true, OrganizationID: "org-b"})
			diag, ds := d.DiagnoseConversation(id, ConversationDiagnoseRequest{Mode: "native", OrganizationID: "org-b"})
			if status == http.StatusBadRequest || ds != http.StatusOK || r.InheritedFrom != "" || diag.InheritedFrom != "" || r.ConversationLogin != nil {
				t.Fatalf("resume %d inherited %q login %+v, diagnose %d inherited %q", status, r.InheritedFrom, r.ConversationLogin, ds, diag.InheritedFrom)
			}
		})
	}
}

func TestConversationScopedEndpoints(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	d.opts.conversationNow = func() time.Time { return now.Add(time.Minute) }
	store := d.conversationStore()
	c := codexConversationFixture(t)
	c.OrganizationID = "a"
	c.Credential = hostCodexCredential()
	if _, err := store.Capture("pred", c, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "done", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	recordResumeLink(t, store, "failed", "pred", conversation.ModeNative)
	for _, id := range []string{"receipt", "failed"} {
		if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{LaunchCredentialVersion: conversation.LaunchCredentialVersion, SessionID: id, Harness: c.Harness, OrganizationID: "a", Credential: c.Credential, LaunchedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	srv := newQuotaTestServer(t, d)
	for _, id := range []string{"receipt", "pred", "failed"} {
		for _, org := range []string{"a", "", "b"} {
			t.Run(id+"/"+org, func(t *testing.T) {
				base := srv.URL + "/api/daemon/sessions/" + id
				get := func(path string, dst any) int {
					t.Helper()
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path+"?organizationId="+org, nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := srv.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = resp.Body.Close() }()
					if resp.StatusCode == 200 {
						if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
							t.Fatal(err)
						}
					}
					return resp.StatusCode
				}
				var v ConversationView
				var diag ConversationDiagnoseResponse
				var r ResumeResponse
				code := get("/conversation", &v)
				if status := get("/conversation/diagnose", &diag); status != 200 {
					t.Fatalf("diagnose %d", status)
				}
				resp, body := postJSON(t, base+"/resume", ResumeRequest{Mode: "native", DryRun: true, OrganizationID: org})
				if err := json.Unmarshal(body, &r); err != nil {
					t.Fatal(err)
				}
				if org == "b" {
					if code != 404 || !r.Refused || r.ConversationLogin != nil || r.InheritedFrom != "" || diag.InheritedFrom != "" || diag.LoginStatus != LoginStatusUnknown {
						t.Fatalf("foreign scope GET %d resume %q diagnose %q", code, r.LoginStatus, diag.LoginStatus)
					}
					return
				}
				if code != 200 || v.LoginStatus != LoginStatusMatch || r.LoginStatus != v.LoginStatus || diag.LoginStatus != v.LoginStatus || r.ConversationLogin == nil || diag.HistoricalIdentity.Fingerprint != c.Credential.Fingerprint {
					t.Fatalf("login GET %d %q resume %d %q diagnose %q", code, v.LoginStatus, resp.StatusCode, r.LoginStatus, diag.LoginStatus)
				}
				saved := id != "receipt"
				if v.SavedStateAvailable != saved || r.SavedStateAvailable != saved || diag.EligibleNative != saved || r.Refused == saved {
					t.Fatalf("availability GET %v resume %v diagnose %v", v.SavedStateAvailable, r.SavedStateAvailable, diag.EligibleNative)
				}
				if id == "failed" && (v.InheritedFrom != "pred" || r.InheritedFrom != "pred" || diag.InheritedFrom != "pred") {
					t.Fatal("expected inherited state")
				}
			})
		}
	}
}
