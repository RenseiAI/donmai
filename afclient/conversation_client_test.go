package afclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDaemonClientDiagnoseConversation(t *testing.T) {
	t.Parallel()

	t.Run("success_with_query_params", func(t *testing.T) {
		t.Parallel()
		var gotMethod, gotPath string
		var gotQuery map[string]string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = map[string]string{
				"organizationId": r.URL.Query().Get("organizationId"),
				"mode":           r.URL.Query().Get("mode"),
				"harness":        r.URL.Query().Get("harness"),
				"conversationId": r.URL.Query().Get("conversationId"),
				"cwd":            r.URL.Query().Get("cwd"),
				"branch":         r.URL.Query().Get("branch"),
			}
			matches := true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ConversationDiagnoseResponse{
				SessionID:      "sess-123",
				OrganizationID: "org-1",
				Mode:           "native",
				EligibleNative: true,
				Discovery: ConversationDiagnosticDiscovery{
					Status:         "orphan_codex",
					Source:         "codex_orphan",
					Harness:        "codex",
					ConversationID: "thread-1",
				},
				HistoricalIdentity: ConversationDiagnosticIdentity{
					Status:      "verified",
					Source:      "account_marker",
					Kind:        "host-login",
					Fingerprint: "0123456789abcdef",
				},
				CurrentIdentity: ConversationDiagnosticIdentity{
					Status:            "verified",
					Source:            "host",
					Kind:              "host-login",
					Fingerprint:       "0123456789abcdef",
					MatchesHistorical: &matches,
				},
				Liveness: ConversationDiagnosticLiveness{
					Status:       "ended",
					Evidence:     "shim_reaped",
					ProvablyDead: true,
				},
				Retention: ConversationDiagnosticRetention{
					RecordStatus: "absent",
					Readable:     true,
				},
				Workspace: ConversationDiagnosticWorkspace{
					Status:      "worktree_missing",
					OriginalCwd: "/tmp/worktrees/sess-123",
					Branch:      "feat/resume",
				},
			})
		}))
		t.Cleanup(srv.Close)

		client := NewDaemonClientFromURL(srv.URL)
		got, err := client.DiagnoseConversationContext(context.Background(), "sess-123", ConversationDiagnoseOptions{
			OrganizationID: "org-1",
			Mode:           "native",
			Harness:        "codex",
			ConversationID: "thread-1",
			Cwd:            "/tmp/worktrees/sess-123",
			Branch:         "feat/resume",
		})
		if err != nil {
			t.Fatalf("DiagnoseConversationContext: %v", err)
		}
		if gotMethod != http.MethodGet {
			t.Errorf("method = %q, want GET", gotMethod)
		}
		if gotPath != "/api/daemon/sessions/sess-123/conversation/diagnose" {
			t.Errorf("path = %q", gotPath)
		}
		for k, want := range map[string]string{
			"organizationId": "org-1",
			"mode":           "native",
			"harness":        "codex",
			"conversationId": "thread-1",
			"cwd":            "/tmp/worktrees/sess-123",
			"branch":         "feat/resume",
		} {
			if gotQuery[k] != want {
				t.Errorf("query[%s] = %q, want %q", k, gotQuery[k], want)
			}
		}
		if !got.EligibleNative || got.Discovery.Status != "orphan_codex" || got.Liveness.Evidence != "shim_reaped" || got.Workspace.Status != "worktree_missing" {
			t.Fatalf("unexpected decoded response: %+v", got)
		}
	})

	t.Run("empty_session_id_rejected", func(t *testing.T) {
		t.Parallel()
		client := NewDaemonClientFromURL("http://127.0.0.1:1")
		if _, err := client.DiagnoseConversation("", ConversationDiagnoseOptions{}); err == nil {
			t.Fatal("expected error for empty session id")
		}
	})
}
