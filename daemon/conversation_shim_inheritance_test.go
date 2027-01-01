package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

func TestConversationLiveSuccessorInheritance(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name, receiptOrg  string
		local, unreadable bool
		wantSource        string
	}{
		{name: "unreadable foreign shim", unreadable: true},
		{name: "known unrelated org", unreadable: true, receiptOrg: "org-default", wantSource: "pred"},
		{name: "live local session", local: true},
		{name: "live shim with unknown org"},
		{name: "live shim with matching receipt", receiptOrg: "org-other"},
		{name: "unrelated shim with same session ID", receiptOrg: "org-default", wantSource: "pred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newConversationDaemon(t)
			d.opts.SessionShim.OrgID = "org-default"
			d.opts.conversationProcessGone = func(int) bool { return false }
			store := d.conversationStore()
			if _, err := store.Capture("pred", codexConversationFixture(t), time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := store.PutResumeOutcome("succ", conversation.ResumeOutcome{
				EndStatus: conversation.EndStatusFailed, PredecessorSessionID: "pred", Mode: conversation.ModeNative,
				RequestedMode: conversation.ModeNative, Harness: conversation.HarnessCodex, ConversationID: "thread-1",
			}); err != nil {
				t.Fatal(err)
			}
			if tc.receiptOrg != "" {
				if err := store.WriteLaunchReceipt(conversation.LaunchReceipt{
					Version: conversation.LaunchReceiptVersion, SessionID: "succ",
					OrganizationID: tc.receiptOrg, Harness: conversation.HarnessCodex, LaunchedAt: time.Now(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.local {
				d.sessionDetails.Set(&SessionDetail{SessionID: "succ"})
			} else {
				registry, err := d.sessionShimRegistry()
				if err != nil {
					t.Fatal(err)
				}
				id := sessionshim.Identity{OrgID: "org-other", SessionID: "succ"}
				rec := validShimDiscoveryRecord(registry.Dir(), id, 1, sessionshim.ProcessIdentity{PID: 4242}, "shim-succ")
				if err := registry.Put(rec); err != nil {
					t.Fatal(err)
				}
				if tc.unreadable {
					path := filepath.Join(registry.Dir(), id.RecordName())
					mustChmod(t, path, 0)
					if os.Geteuid() == 0 {
						mustWrite(t, path, []byte("{"), 0o600)
					}
				}
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/daemon/sessions/succ/conversation", nil)
			(&Server{daemon: d}).handleConversationRecord(w, req, "succ")
			var view ConversationView
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK {
				t.Fatalf("GET conversation = %d %s, err=%v", w.Code, w.Body, err)
			}
			if view.InheritedFrom != tc.wantSource {
				t.Fatalf("inheritedFrom = %q, want %q", view.InheritedFrom, tc.wantSource)
			}
		})
	}
}

func TestConversationUnreadableRegistry(t *testing.T) {
	t.Parallel()
	d, _, _ := claimResumeDaemon(t, claimKeyCredential())
	store := d.conversationStore()
	recordResumeLink(t, store, "live", "pred", conversation.ModeNative)
	if _, won, err := store.ClaimSuccessor("pred", "live"); err != nil || !won {
		t.Fatal("claim", err)
	}
	reg, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatal(err)
	}
	proc, err := sessionshim.ProcessIdentityFor(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	id := sessionshim.Identity{OrgID: "org", SessionID: "live"}
	if err := reg.Put(validShimDiscoveryRecord(reg.Dir(), id, 1, proc, "shim-live")); err != nil {
		t.Fatal(err)
	}
	mustChmod(t, reg.Dir(), 0o755) // Deliberately unsafe so the registry refuses the scan.
	if _, err := reg.Scan(); err == nil {
		t.Fatal("expected registry scan error")
	}
	assertConversationRetryBlocked(t, d, "live")
	r, _ := d.ResumeSession("live", ResumeRequest{Mode: "native", DryRun: true, OrganizationID: "org"})
	if !r.Refused || r.InheritedFrom != "" {
		t.Fatalf("scoped lookup: %+v", r)
	}
}
