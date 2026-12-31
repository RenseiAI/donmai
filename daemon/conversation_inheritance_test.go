package daemon

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

func recordResumeLink(t *testing.T, store *conversation.Store, id, pred string, mode conversation.Mode) {
	t.Helper()
	if err := store.PutResumeOutcome(id, conversation.ResumeOutcome{
		EndStatus: conversation.EndStatusFailed, PredecessorSessionID: pred, Mode: mode,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConversationInheritanceStops(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	pred := "pred"
	for i := 1; i <= 17; i++ {
		id := fmt.Sprintf("succ-%d", i)
		recordResumeLink(t, store, id, pred, conversation.ModeNative)
		pred = id
	}
	if source, chain, exhausted := d.effectiveConversationSource(store, "succ-16", ""); source != "pred" || exhausted || len(chain) != 16 {
		t.Fatalf("at depth limit got (%q, %v, %v), want pred after 16 hops", source, exhausted, chain)
	}
	recordResumeLink(t, store, "lossy", "pred", conversation.ModeLossy)
	recordResumeLink(t, store, "cycle-a", "cycle-b", conversation.ModeNative)
	recordResumeLink(t, store, "cycle-b", "cycle-c", conversation.ModeNative)
	recordResumeLink(t, store, "cycle-c", "cycle-a", conversation.ModeNative)
	// Even with a receipt, a cycle does not identify an owning predecessor.
	if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
		Version: conversation.LaunchReceiptVersion, SessionID: "cycle-b",
		Harness: conversation.HarnessCodex, LaunchedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"succ-17", "lossy", "cycle-a", "cycle-b", "cycle-c"} {
		if source, chain, exhausted := d.effectiveConversationSource(store, id, ""); source != id || exhausted != (id == "succ-17") || chain != nil {
			t.Errorf("%s got (%q, %v, %v), want no inheritance", id, source, exhausted, chain)
		}
	}
}

func TestConversationSpawnFailureClaims(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	if err := store.PutResumeOutcome("failed", conversation.ResumeOutcome{Mode: conversation.ModeNative, PredecessorSessionID: "pred"}); err != nil {
		t.Fatal(err)
	}
	claim := func() {
		t.Helper()
		if holder, won, err := store.ClaimSuccessor("pred", "failed"); err != nil || !won {
			t.Fatalf("initial claim = (%q, %v, %v)", holder, won, err)
		}
	}
	claim()
	d.finalizeConversation("failed", conversation.EndStatusFailed, "spawn failed")
	if holder, ok := store.SuccessorOf("pred"); ok {
		t.Fatalf("failed successor still holds claim: %q", holder)
	}

	// Simulate a daemon exit before the end hook could release the claim.
	claim()
	spec, detail := resumeClaim("retry", string(conversation.ModeNative))
	spec.Resume.PredecessorSessionID = "failed"
	rollback, err := d.admitResume(spec, detail)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rollback(true) })
	if holder, ok := store.SuccessorOf("pred"); !ok || holder != "retry" {
		t.Fatalf("claim after recovery = (%q, %v), want retry", holder, ok)
	}
}

func TestConversationCleanExitMissingCapture(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	d.spawner.On(d.onSessionEndedConversation)
	ended := sessionEnds(d.spawner)
	spec, detail := resumeClaim("clean", "native")
	if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended)
	waitForActiveCount(t, d.spawner, 0)
	// A duplicate event cannot change the recorded clean exit.
	d.finalizeConversation("clean", conversation.EndStatusFailed, "duplicate")
	assertConversationRetryBlocked(t, d, "clean")
	if out, ok := d.conversationStore().ResumeOutcomeOf("clean"); !ok || out.EndStatus != conversation.EndStatusEnded {
		t.Fatalf("terminal outcome = %+v", out)
	}
}

func assertConversationRetryBlocked(t *testing.T, d *Daemon, id string) {
	t.Helper()
	spec, detail := resumeClaim("retry", "native")
	spec.Resume.PredecessorSessionID = id
	if _, err := d.AcceptWorkWithDetail(spec, detail); err == nil {
		t.Error("native retry admitted")
	}
	if holder, ok := d.conversationStore().SuccessorOf("pred"); !ok || holder != id {
		t.Fatalf("claim holder = %q, want %q", holder, id)
	}
}

func TestConversationConfiguredDepth(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	d.config = DefaultConfig()
	for _, n := range []int{-1, 129} {
		d.config.SessionConversation.MaxInheritanceDepth = n
		if err := validateConfig(d.config); err == nil || !strings.Contains(err.Error(), "maxInheritanceDepth") {
			t.Fatalf("invalid depth %d: %v", n, err)
		}
	}
	d.config.SessionConversation.MaxInheritanceDepth = 1
	recordResumeLink(t, d.conversationStore(), "one", "pred", conversation.ModeNative)
	recordResumeLink(t, d.conversationStore(), "two", "one", conversation.ModeNative)
	r, _ := d.ResumeSession("two", ResumeRequest{Mode: "native", DryRun: true})
	if !r.Refused || len(r.Reasons) == 0 || r.Reasons[0].Code != "inheritance_depth_exhausted" {
		t.Fatalf("depth refusal: %+v", r)
	}
	diag, _ := d.DiagnoseConversation("two", ConversationDiagnoseRequest{Mode: "native"})
	if diag.Discovery.Reason != "inheritance_depth_exhausted" {
		t.Fatalf("discovery: %+v", diag.Discovery)
	}
	w := httptest.NewRecorder()
	(&Server{daemon: d}).handleConversationRecord(w, httptest.NewRequest("GET", "/", nil), "two")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "inheritance_depth_exhausted") {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	d.config.SessionConversation.MaxInheritanceDepth = 2
	r, _ = d.ResumeSession("two", ResumeRequest{Mode: "native", DryRun: true})
	if r.InheritedFrom != "pred" {
		t.Fatalf("at limit: %+v", r)
	}
}

func TestConversationMissingTerminalEvidence(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	if err := store.PutResumeOutcome("unknown", conversation.ResumeOutcome{Mode: conversation.ModeNative, PredecessorSessionID: "pred"}); err != nil {
		t.Fatal(err)
	}
	if _, won, err := store.ClaimSuccessor("pred", "unknown"); err != nil || !won {
		t.Fatal("claim", err)
	}
	assertConversationRetryBlocked(t, d, "unknown")
}
