package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

func TestConversationCaptureWithoutLoginStaysUnknown(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "private"})
	srv := newQuotaTestServer(t, d)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
		LaunchCredentialVersion: conversation.LaunchCredentialVersion, SessionID: "private", Harness: c.Harness, Credential: c.Credential, LaunchedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	c.Credential = conversation.Credential{}
	auth := []byte(`{"tokens":{"account_id":"acct-private"}}`)
	if err := os.WriteFile(filepath.Join(c.StatePath, "auth.json"), auth, 0o600); err != nil {
		t.Fatal(err)
	}
	want := conversation.Credential{}
	resp, body := postJSON(t, srv.URL+"/api/daemon/sessions/private/conversation", c)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capture status %d: %s", resp.StatusCode, body)
	}
	rec, ok, err := store.Get("private")
	if err != nil || !ok || rec.Credential != want {
		t.Fatalf("capture credential = %v, found = %v, err = %v, want %v", rec.Credential, ok, err, want)
	}
}

func TestConversationRefreshKeepsRecordedLogin(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "refresh"})
	srv := newQuotaTestServer(t, d)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	want := c.Credential
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "refresh", Harness: c.Harness, Credential: claimKeyCredential(), LaunchedAt: d.conversationNow()}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp, body := postJSON(t, srv.URL+"/api/daemon/sessions/refresh/conversation", c)
		if resp.StatusCode != 200 {
			t.Fatalf("capture: %s", body)
		}
		c.Credential = conversation.Credential{}
	}
	rec, ok, err := store.Get("refresh")
	if err != nil || !ok || rec.Credential != want {
		t.Fatalf("refresh replaced recorded login: %v %v", rec.Credential, err)
	}
}

func TestConversationCaptureScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, session, receipt string }{
		{"session", "a", ""}, {"receipt", "", "a"}, {"owners", "b", "a"}, {"invalid", "", "a"}, {"refresh", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newConversationDaemon(t)
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred", OrganizationID: tc.session})
			store := d.conversationStore()
			c := codexConversationFixture(t)
			if tc.receipt != "" {
				if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: c.Harness, OrganizationID: tc.receipt, Credential: c.Credential, LaunchedAt: d.conversationNow()}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "invalid" {
				path, err := store.LaunchReceiptPath("pred")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			refresh := tc.name == "refresh"
			if refresh {
				c.OrganizationID = "a"
				if _, err := store.Capture("pred", c, d.conversationNow()); err != nil {
					t.Fatal(err)
				}
			}
			c.OrganizationID = "b"
			if tc.name != "owners" {
				c.Credential = conversation.Credential{}
			}
			srv := newQuotaTestServer(t, d)
			resp, _ := postJSON(t, srv.URL+"/api/daemon/sessions/pred/conversation", c)
			rec, found, err := store.Get("pred")
			if resp.StatusCode != http.StatusBadRequest || err != nil || found != refresh || (found && rec.OrganizationID != "a") {
				t.Fatalf("capture status %d, stored %v, err %v", resp.StatusCode, found, err)
			}
		})
	}
}

func TestConversationDirectScope(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	store := d.conversationStore()
	now := d.conversationNow()
	c := codexConversationFixture(t)
	c.OrganizationID = "b"
	c.Credential = hostCodexCredential()
	if _, err := store.Capture("pred", c, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Finalize("pred", conversation.EndStatusEnded, "done", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: c.Harness, OrganizationID: "a", Credential: c.Credential, LaunchedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"b", "", "a"} {
		r, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, OrganizationID: org})
		diag, _ := d.DiagnoseConversation("pred", ConversationDiagnoseRequest{Mode: "native", OrganizationID: org})
		if status != http.StatusConflict || !r.Refused || r.ConversationLogin != nil || diag.EligibleNative || diag.HistoricalIdentity.Fingerprint != "" {
			t.Errorf("scope %q: resume %d, eligible %v", org, status, diag.EligibleNative)
		}
	}
}

func TestConversationEndLocks(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	for _, id := range []string{"one", "two"} {
		d.finalizeConversation(id, conversation.EndStatusEnded, "done")
		if _, ok := d.conversationLocks[id]; ok {
			t.Fatal("ended session retained lock")
		}
	}
}

func TestConversationCaptureUnknownLogin(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"receipt unknown", "no receipt"} {
		t.Run(name, func(t *testing.T) {
			d := newConversationDaemon(t)
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
			c := claudeConversationFixture(t, conversation.Credential{})
			if name == "receipt unknown" {
				if err := d.conversationStore().WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: c.Harness, LaunchedAt: d.conversationNow()}); err != nil {
					t.Fatal(err)
				}
			}
			resp, _ := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation", c)
			if resp.StatusCode != http.StatusOK {
				t.Fatal(resp.StatusCode)
			}
			d.sessionDetails.Delete("pred")
			d.finalizeConversation("pred", conversation.EndStatusEnded, "done")
			r, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, RequireSameAccount: true})
			if status != http.StatusConflict || !r.Refused || r.LoginStatus != LoginStatusUnknown || !r.SavedStateAvailable || r.CurrentLogin == nil || !hasReason(r.Reasons, conversation.ReasonCredentialUnverified) {
				t.Fatalf("resume %d login %q reasons %v", status, r.LoginStatus, r.Reasons)
			}
		})
	}
}

func TestConversationMixedReceiptChain(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"receipt", "record"} {
		t.Run(source, func(t *testing.T) {
			d := newConversationDaemon(t)
			store := d.conversationStore()
			recordResumeLink(t, store, "top", "middle", conversation.ModeNative)
			recordResumeLink(t, store, "middle", "pred", conversation.ModeNative)
			writeReceipt := func(id, org string) {
				t.Helper()
				if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: id, Harness: conversation.HarnessCodex, OrganizationID: org, LaunchedAt: d.conversationNow()}); err != nil {
					t.Fatal(err)
				}
			}
			writeReceipt("middle", "a")
			c := codexConversationFixture(t)
			if source == "receipt" {
				writeReceipt("pred", "b")
			} else {
				c.OrganizationID = "b"
			}
			if _, err := store.Capture("pred", c, d.conversationNow()); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			(&Server{daemon: d}).handleConversationRecord(w, httptest.NewRequest("GET", "/", nil), "top")
			if w.Code != http.StatusNotFound {
				t.Fatalf("mixed chain GET %d", w.Code)
			}
		})
	}
}

func TestConversationMismatchedSession(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
	d.sessionDetails.details["pred"].SessionID = "other"
	url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/pred/conversation"
	if resp, _ := postJSON(t, url, c); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong detail accepted: %d", resp.StatusCode)
	}
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
	if _, err := store.Capture("other", c, d.conversationNow()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(store.Root(), "pred"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(store.Root(), "other", "record.json"), filepath.Join(store.Root(), "pred", "record.json")); err != nil {
		t.Fatal(err)
	}
	r, _ := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true})
	if !r.Refused || r.ConversationLogin != nil {
		t.Error("resolver exposed another session's login")
	}
	if resp, _ := postJSON(t, url, c); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong record refreshed: %d", resp.StatusCode)
	}
}

func TestConversationEndLockWaiter(t *testing.T) {
	t.Parallel()
	d := newConversationDaemon(t)
	release := d.lockPredecessor("pred")
	lock := d.conversationLocks["pred"]
	acquired := make(chan func(), 1)
	go func() { acquired <- d.lockPredecessor("pred") }()
	waitForCondition(t, testlimit.Hang, "queued predecessor waiter", func() bool {
		d.conversationLocksMu.Lock()
		defer d.conversationLocksMu.Unlock()
		return lock.users == 2
	})
	release()
	unlock := <-acquired
	defer unlock()
	if d.conversationLocks["pred"] != lock {
		t.Fatal("waiter lost its predecessor lock")
	}
}

func TestConversationLateFailure(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	spec, detail := resumeClaim("retry", "native")
	rollback, err := d.admitResume(spec, detail)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(true)
	d.spawner.sessions["retry"] = &spawnedSession{handle: SessionHandle{SessionID: "retry", State: SessionRunning}}
	d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: spec, ExitErr: os.ErrInvalid})
	out, ok := store.ResumeOutcomeOf("retry")
	holder, _ := store.SuccessorOf("pred")
	if !ok || out.EndStatus != "" || holder != "retry" {
		t.Fatalf("running successor status %q holder %q", out.EndStatus, holder)
	}
}

func TestConversationCaptureOwner(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"receipt", "refresh", "trim"} {
		t.Run(source, func(t *testing.T) {
			d := newConversationDaemon(t)
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
			store := d.conversationStore()
			c := codexConversationFixture(t)
			switch source {
			case "receipt":
				if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: c.Harness, OrganizationID: "a", LaunchedAt: d.conversationNow()}); err != nil {
					t.Fatal(err)
				}
			case "refresh":
				c.OrganizationID = "a"
				if _, err := store.Capture("pred", c, d.conversationNow()); err != nil {
					t.Fatal(err)
				}
				c.OrganizationID = ""
			case "trim":
				c.OrganizationID = " a "
			}
			resp, _ := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation", c)
			rec, ok, err := store.Get("pred")
			if resp.StatusCode != http.StatusOK || !ok || err != nil || rec.OrganizationID != "a" {
				t.Fatalf("capture %d owner %q err %v", resp.StatusCode, rec.OrganizationID, err)
			}
		})
	}
}
