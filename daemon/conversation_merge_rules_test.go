package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

func TestMergeUnverifiedCaptureBeatsReceipt(t *testing.T) {
	d := newConversationDaemon(t)
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
	c := codexConversationFixture(t)
	known := testHostLogin
	c.Credential, c.CredentialUnverified, c.LaunchCredentialVersion = conversation.Credential{}, true, conversation.LaunchCredentialVersion
	if err := d.conversationStore().WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: c.Harness, LaunchCredentialVersion: conversation.LaunchCredentialVersion, Credential: known, LaunchedAt: d.conversationNow()}); err != nil {
		t.Fatal(err)
	}
	if resp, body := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation", c); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	d.sessionDetails.Delete("pred")
	d.finalizeConversation("pred", conversation.EndStatusEnded, "done")
	if view := getJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation"); view["loginStatus"] != LoginStatusUnknown || view["login"] != nil {
		t.Error("record reports a login for an unverified capture")
	}
	r, _ := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, RequireSameAccount: true})
	if !r.Refused || r.LoginStatus != LoginStatusUnknown {
		t.Errorf("refused=%v login=%s", r.Refused, r.LoginStatus)
	}
}

func TestMergeLegacyReceiptIsNoLogin(t *testing.T) {
	d := newConversationDaemon(t)
	if err := d.conversationStore().WriteLaunchReceipt(conversation.LaunchReceipt{SessionID: "pred", Harness: conversation.HarnessCodex, Credential: testHostLogin, LaunchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	r, _ := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true})
	if r.LoginStatus != LoginStatusUnknown || r.ConversationLogin != nil {
		t.Errorf("a receipt of the old rule names a login: %s %v", r.LoginStatus, r.ConversationLogin)
	}
}

func TestMergeInheritedAdoptionUsesTheSourceReceipt(t *testing.T) {
	d := newConversationDaemon(t)
	store := d.conversationStore()
	home := adoptableCodexHome(t, "thread-legacy", "/w")
	at := func(id, when string) {
		d.recordLaunchReceipt(SessionSpec{SessionID: id, Harness: conversation.HarnessCodex}, nil, &SessionHandle{AcceptedAt: when})
	}
	at("source", "2026-12-01T00:00:00Z")
	at("failed", "2026-12-02T00:00:00Z")
	if err := store.PutResumeOutcome("failed", conversation.ResumeOutcome{Mode: conversation.ModeNative, PredecessorSessionID: "source", EndStatus: conversation.EndStatusFailed}); err != nil {
		t.Fatal(err)
	}
	adopt := &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}
	direct, _ := d.ResumeSession("source", ResumeRequest{Mode: "native", DryRun: true, Adopt: adopt})
	again, _ := d.ResumeSession("failed", ResumeRequest{Mode: "native", DryRun: true, Adopt: adopt})
	if direct.Refused || again.InheritedFrom != "source" || again.Refused {
		t.Errorf("direct refused=%v; after a failed launch refused=%v inherited=%q %v", direct.Refused, again.Refused, again.InheritedFrom, again.Reasons)
	}
}

func TestMergeUnusedInheritedClaimIsReleased(t *testing.T) {
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	if err := store.PutResumeOutcome("failed", conversation.ResumeOutcome{Mode: conversation.ModeNative, PredecessorSessionID: "pred", EndStatus: conversation.EndStatusFailed}); err != nil {
		t.Fatal(err)
	}
	path, err := store.LaunchReceiptPath("unsaved")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(path), "resume.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	failedSpec, failedDetail := resumeClaim("unsaved", "native")
	failedSpec.Resume.PredecessorSessionID = "failed"
	if _, err := d.admitResume(failedSpec, failedDetail); err == nil || failedDetail.NativeResume == nil {
		t.Fatal("expected failure writing the staged resume outcome")
	}
	if _, ok := store.SuccessorOf("pred"); ok {
		t.Fatal("failed outcome write kept the inherited claim")
	}
	spec, detail := resumeClaim("next", "native")
	spec.Resume.PredecessorSessionID = "failed"
	if _, err := d.admitResume(spec, detail); err != nil {
		t.Fatal(err)
	}
	lease, _ := d.sessionDetails.Reserve("next", "", "")
	if !d.sessionDetails.Publish(lease, detail) {
		t.Fatal("publish")
	}
	published, _ := d.SessionDetail("next")
	postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/next/conversation", map[string]any{"resumeNotStarted": true, "runPublishedAt": published.RunPublishedAt})
	if holder, ok := store.SuccessorOf("pred"); ok {
		t.Errorf("the unused resume still blocks the conversation: %s", holder)
	}
}
