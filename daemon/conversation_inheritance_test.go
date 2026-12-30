package daemon

import (
	"fmt"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

func recordResumeLink(t *testing.T, store *conversation.Store, id, pred string, mode conversation.Mode) {
	t.Helper()
	if err := store.PutResumeOutcome(id, conversation.ResumeOutcome{
		PredecessorSessionID: pred, Mode: mode,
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
	if source, inherited, chain := d.effectiveConversationSource(store, "succ-16", ""); source != "pred" || !inherited || len(chain) != 16 {
		t.Fatalf("at depth limit got (%q, %v, %v), want pred after 16 hops", source, inherited, chain)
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
		if source, inherited, chain := d.effectiveConversationSource(store, id, ""); source != id || inherited || chain != nil {
			t.Errorf("%s got (%q, %v, %v), want no inheritance", id, source, inherited, chain)
		}
	}
}

func TestConversationSpawnFailureClaims(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	recordResumeLink(t, store, "failed", "pred", conversation.ModeNative)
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
	t.Cleanup(rollback)
	if holder, ok := store.SuccessorOf("pred"); !ok || holder != "retry" {
		t.Fatalf("claim after recovery = (%q, %v), want retry", holder, ok)
	}
}
