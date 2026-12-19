package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/afclient"
)

type fakeSessionDiagnoseClient struct {
	gotSessionID string
	gotOpts      afclient.ConversationDiagnoseOptions
	resp         *afclient.ConversationDiagnoseResponse
	err          error
}

func (f *fakeSessionDiagnoseClient) DiagnoseConversationContext(_ context.Context, sessionID string, opts afclient.ConversationDiagnoseOptions) (*afclient.ConversationDiagnoseResponse, error) {
	f.gotSessionID = sessionID
	f.gotOpts = opts
	return f.resp, f.err
}

func TestSessionDiagnoseCommand(t *testing.T) {
	t.Parallel()
	matches := true
	sample := &afclient.ConversationDiagnoseResponse{
		SessionID:      "sess-1",
		OrganizationID: "org-from-cfg",
		Mode:           "native",
		EligibleNative: true,
		Discovery: afclient.ConversationDiagnosticDiscovery{
			Status:         "orphan_codex",
			Source:         "codex_orphan",
			Harness:        "codex",
			ConversationID: "thread-1",
		},
		HistoricalIdentity: afclient.ConversationDiagnosticIdentity{
			Status:      "verified",
			Source:      "account_marker",
			Kind:        "host-login",
			Fingerprint: "abcd1234",
		},
		CurrentIdentity: afclient.ConversationDiagnosticIdentity{
			Status:            "verified",
			Source:            "host",
			Kind:              "host-login",
			Fingerprint:       "abcd1234",
			MatchesHistorical: &matches,
		},
		Liveness: afclient.ConversationDiagnosticLiveness{
			Status:       "ended",
			Evidence:     "shim_reaped",
			ProvablyDead: true,
		},
		Retention: afclient.ConversationDiagnosticRetention{
			RecordStatus: "absent",
			Readable:     true,
		},
		Workspace: afclient.ConversationDiagnosticWorkspace{
			Status:      "worktree_missing",
			OriginalCwd: "/tmp/worktrees/sess-1",
			Branch:      "feat/x",
		},
	}

	t.Run("human_output_renders_all_six_outcomes", func(t *testing.T) {
		t.Parallel()
		fake := &fakeSessionDiagnoseClient{resp: sample}
		cmd := newSessionDiagnoseCmdWithFactory(
			func(afclient.DaemonConfig) sessionDiagnoseDaemonClient { return fake },
			func() string { return "org-from-cfg" },
		)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs([]string{"sess-1", "--mode", "native", "--harness", "codex"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}
		if fake.gotSessionID != "sess-1" || fake.gotOpts.OrganizationID != "org-from-cfg" || fake.gotOpts.Mode != "native" {
			t.Fatalf("client called with id=%q opts=%+v", fake.gotSessionID, fake.gotOpts)
		}
		out := buf.String()
		for _, want := range []string{
			"Discovery:", "Historical Identity:", "Current Identity:",
			"Liveness:", "Retention:", "Workspace:",
			"orphan_codex", "shim_reaped", "worktree_missing",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("json_output_includes_all_six_sections", func(t *testing.T) {
		t.Parallel()
		fake := &fakeSessionDiagnoseClient{resp: sample}
		cmd := newSessionDiagnoseCmdWithFactory(
			func(afclient.DaemonConfig) sessionDiagnoseDaemonClient { return fake },
			nil,
		)
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs([]string{"sess-1", "--org", "org-explicit", "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}
		if fake.gotOpts.OrganizationID != "org-explicit" {
			t.Errorf("OrganizationID = %q, want org-explicit", fake.gotOpts.OrganizationID)
		}
		var decoded map[string]any
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, buf.String())
		}
		for _, key := range []string{"discovery", "historicalIdentity", "currentIdentity", "liveness", "retention", "workspace"} {
			if _, ok := decoded[key]; !ok {
				t.Errorf("json missing key %q: %v", key, decoded)
			}
		}
	})

	t.Run("session_help_lists_diagnose", func(t *testing.T) {
		t.Parallel()
		mock := afclient.NewMockClient()
		cmd, buf := newTestSessionCmd(func() afclient.DataSource { return mock }, []string{"--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}
		if !strings.Contains(buf.String(), "diagnose") {
			t.Errorf("session --help missing diagnose:\n%s", buf.String())
		}
	})
}
