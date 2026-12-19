package afcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/afclient"
)

// stubDataSource is a local afclient.DataSource stub for tests that need to
// control the GetSessions result (e.g., injecting errors, empty lists,
// or custom fixtures). All other methods are no-ops returning zero
// values. We do not modify afclient.MockClient for these cases.
type stubDataSource struct {
	sessions         []afclient.SessionResponse
	err              error
	filteredProjects []string // records each project passed to GetSessionsFiltered
	plainCalls       int      // records calls to GetSessions (no project)
}

func (s *stubDataSource) GetStats() (*afclient.StatsResponse, error) {
	return &afclient.StatsResponse{}, nil
}

func (s *stubDataSource) GetSessions() (*afclient.SessionsListResponse, error) {
	s.plainCalls++
	if s.err != nil {
		return nil, s.err
	}
	return &afclient.SessionsListResponse{
		Sessions:  s.sessions,
		Count:     len(s.sessions),
		Timestamp: "2026-04-17T00:00:00Z",
	}, nil
}

func (s *stubDataSource) GetSessionsFiltered(project string) (*afclient.SessionsListResponse, error) {
	s.filteredProjects = append(s.filteredProjects, project)
	if s.err != nil {
		return nil, s.err
	}
	return &afclient.SessionsListResponse{
		Sessions:  s.sessions,
		Count:     len(s.sessions),
		Timestamp: "2026-04-17T00:00:00Z",
	}, nil
}

func (s *stubDataSource) GetSessionDetail(_ string) (*afclient.SessionDetailResponse, error) {
	return nil, afclient.ErrNotFound
}

func (s *stubDataSource) GetActivities(_ string, _ *string) (*afclient.ActivityListResponse, error) {
	return &afclient.ActivityListResponse{}, nil
}

func (s *stubDataSource) StopSession(_ string) (*afclient.StopSessionResponse, error) {
	return nil, nil
}

func (s *stubDataSource) ChatSession(_ string, _ afclient.ChatSessionRequest) (*afclient.ChatSessionResponse, error) {
	return nil, nil
}

func (s *stubDataSource) ReconnectSession(_ string, _ afclient.ReconnectSessionRequest) (*afclient.ReconnectSessionResponse, error) {
	return nil, nil
}

func (s *stubDataSource) GetCostReport() (*afclient.CostReportResponse, error) {
	return &afclient.CostReportResponse{}, nil
}

func (s *stubDataSource) ListFleet() (*afclient.ListFleetResponse, error) {
	return &afclient.ListFleetResponse{}, nil
}

func (s *stubDataSource) SubmitTask(_ afclient.SubmitTaskRequest) (*afclient.SubmitTaskResponse, error) {
	return &afclient.SubmitTaskResponse{}, nil
}

func (s *stubDataSource) StopAgent(_ afclient.StopAgentRequest) (*afclient.StopAgentResponse, error) {
	return &afclient.StopAgentResponse{}, nil
}

// ForwardPrompt is required to satisfy afclient.DataSource. The method and its
// types are deprecated (use ChatSession), but the stub must keep implementing
// the interface for embed-surface compatibility, so the deprecation is muted.
//
//nolint:staticcheck // SA1019: interface-satisfying stub for deprecated method.
func (s *stubDataSource) ForwardPrompt(_ afclient.ForwardPromptRequest) (*afclient.ForwardPromptResponse, error) {
	return &afclient.ForwardPromptResponse{}, nil
}

// Architecture-aware stub methods. Return empty-but-non-nil values
// so callers can safely introspect length and structure in tests.

func (s *stubDataSource) GetStatsV2() (*afclient.StatsResponseV2, error) {
	return &afclient.StatsResponseV2{}, nil
}

func (s *stubDataSource) GetMachineStats() ([]afclient.MachineStats, error) {
	return []afclient.MachineStats{}, nil
}

func (s *stubDataSource) GetWorkareaPoolStats(_ afclient.MachineID) (*afclient.WorkareaPoolStats, error) {
	return &afclient.WorkareaPoolStats{Members: []afclient.WorkareaPoolMember{}}, nil
}

func (s *stubDataSource) GetSandboxProviderStats() ([]afclient.SandboxProviderStats, error) {
	return []afclient.SandboxProviderStats{}, nil
}

func (s *stubDataSource) GetKitDetections(_ string) ([]afclient.KitDetection, error) {
	return []afclient.KitDetection{}, nil
}

func (s *stubDataSource) GetKitContributions(_ string) ([]afclient.KitContribution, error) {
	return []afclient.KitContribution{}, nil
}

func (s *stubDataSource) GetAuditChain(_ string) ([]afclient.AuditChainEntry, error) {
	return []afclient.AuditChainEntry{}, nil
}

// AgentCard stub methods (H — workType lane). Return empty-but-non-nil values.

func (s *stubDataSource) ListAgents(_ afclient.AgentScopeQuery) ([]afclient.AgentCard, error) {
	return []afclient.AgentCard{}, nil
}

func (s *stubDataSource) GetAgent(_ string) (*afclient.AgentCard, error) {
	return nil, nil
}

// newTestAgentCmd builds a fresh agent command tree wired to the given
// DataSource factory. Output/err are captured in the returned buffer.
// No project scoping is applied.
func newTestAgentCmd(ds func() afclient.DataSource, args []string) (*cobra.Command, *bytes.Buffer) {
	return newTestAgentCmdWithProject(ds, nil, args)
}

// newTestAgentCmdWithProject is like newTestAgentCmd but lets the caller
// inject a ProjectFunc to exercise project-scoping paths.
func newTestAgentCmdWithProject(ds func() afclient.DataSource, projectFunc func() string, args []string) (*cobra.Command, *bytes.Buffer) {
	cmd := newAgentCmd(ds, projectFunc, Config{})
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	return cmd, buf
}

// runListWithStub builds the list subcommand with a custom DataSource
// stub so we can exercise error paths and empty-result paths without
// touching MockClient.
func runListWithStub(t *testing.T, ds afclient.DataSource, args []string) (string, error) {
	t.Helper()

	var (
		allMode  bool
		jsonMode bool
	)
	cmd := &cobra.Command{
		Use: "list",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resp, err := ds.GetSessions()
			if err != nil {
				return fmt.Errorf("get sessions: %w", err)
			}
			filtered := filterSessions(resp.Sessions, allMode)
			out := cmd.OutOrStdout()
			if jsonMode {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				payload := afclient.SessionsListResponse{
					Sessions:  filtered,
					Count:     len(filtered),
					Timestamp: resp.Timestamp,
				}
				return enc.Encode(payload)
			}
			if len(filtered) == 0 {
				if allMode {
					_, _ = fmt.Fprintln(out, "No sessions.")
				} else {
					_, _ = fmt.Fprintln(out, "No active sessions.")
				}
				return nil
			}
			return writeSessionTable(out, filtered)
		},
	}
	cmd.Flags().BoolVar(&allMode, "all", false, "")
	cmd.Flags().BoolVar(&jsonMode, "json", false, "")
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestAgentListActiveOnlyDefault(t *testing.T) {
	t.Parallel()

	mock := afclient.NewMockClient()
	ds := func() afclient.DataSource { return mock }
	cmd, buf := newTestAgentCmd(ds, []string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	for _, want := range []string{"working", "queued", "parked"} {
		if !strings.Contains(out, want) {
			t.Errorf("active output missing status %q; got:\n%s", want, out)
		}
	}
	for _, reject := range []string{"completed", "failed", "stopped"} {
		if strings.Contains(out, reject) {
			t.Errorf("active-only output should not contain %q; got:\n%s", reject, out)
		}
	}
	for _, want := range []string{"SESSION ID", "IDENTIFIER", "STATUS", "DURATION", "WORK TYPE"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q; got:\n%s", want, out)
		}
	}
}

func TestAgentListAllFlag(t *testing.T) {
	t.Parallel()

	mock := afclient.NewMockClient()
	ds := func() afclient.DataSource { return mock }
	cmd, buf := newTestAgentCmd(ds, []string{"list", "--all"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	for _, want := range []string{"working", "queued", "parked", "completed", "failed", "stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("--all output missing status %q; got:\n%s", want, out)
		}
	}
}

func TestAgentListJSONDefault(t *testing.T) {
	t.Parallel()

	mock := afclient.NewMockClient()
	ds := func() afclient.DataSource { return mock }
	cmd, buf := newTestAgentCmd(ds, []string{"list", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	var resp afclient.SessionsListResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, out)
	}
	if resp.Count != len(resp.Sessions) {
		t.Errorf("count %d != len(sessions) %d", resp.Count, len(resp.Sessions))
	}
	if len(resp.Sessions) == 0 {
		t.Fatal("expected some active sessions in mock data")
	}
	for _, s := range resp.Sessions {
		if !isActive(s.Status) {
			t.Errorf("json default included non-active session %q with status %q", s.ID, s.Status)
		}
	}
	if !strings.Contains(out, "\n  \"sessions\"") && !strings.Contains(out, "\n  \"count\"") {
		t.Errorf("expected indented JSON output, got:\n%s", out)
	}
}

func TestAgentListJSONAll(t *testing.T) {
	t.Parallel()

	mock := afclient.NewMockClient()
	ds := func() afclient.DataSource { return mock }
	cmd, buf := newTestAgentCmd(ds, []string{"list", "--json", "--all"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	var resp afclient.SessionsListResponse
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v", err)
	}
	seen := map[afclient.SessionStatus]bool{}
	for _, s := range resp.Sessions {
		seen[s.Status] = true
	}
	if !seen[afclient.StatusCompleted] && !seen[afclient.StatusFailed] && !seen[afclient.StatusStopped] {
		t.Errorf("--all JSON missing terminal statuses; seen: %v", seen)
	}
}

func TestAgentListEmptyActive(t *testing.T) {
	t.Parallel()

	ds := &stubDataSource{sessions: []afclient.SessionResponse{
		{ID: "a", Identifier: "X-1", Status: afclient.StatusCompleted, WorkType: "dev", Duration: 10},
		{ID: "b", Identifier: "X-2", Status: afclient.StatusFailed, WorkType: "qa", Duration: 20},
	}}

	out, err := runListWithStub(t, ds, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(out, "No active sessions.") {
		t.Errorf("expected 'No active sessions.' line, got:\n%s", out)
	}
}

func TestAgentListErrorPropagation(t *testing.T) {
	t.Parallel()

	sentinel := afclient.ErrServerError
	ds := &stubDataSource{err: fmt.Errorf("api call: %w", sentinel)}

	_, err := runListWithStub(t, ds, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("errors.Is(err, ErrServerError) = false; err: %v", err)
	}
	if !strings.Contains(err.Error(), "get sessions") {
		t.Errorf("expected wrapped error to contain 'get sessions'; got: %v", err)
	}
}

func TestIsActive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		status afclient.SessionStatus
		want   bool
	}{
		{afclient.StatusQueued, true},
		{afclient.StatusParked, true},
		{afclient.StatusStarting, true},
		{afclient.StatusWorking, true},
		{afclient.StatusCompleted, false},
		{afclient.StatusFailed, false},
		{afclient.StatusStopped, false},
		{afclient.StatusTimedOut, false},
		{afclient.SessionStatus("unknown"), false},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			t.Parallel()
			if got := isActive(tc.status); got != tc.want {
				t.Errorf("isActive(%q) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

func TestAgentListStartingActiveTimedOutTerminal(t *testing.T) {
	t.Parallel()

	sessions := []afclient.SessionResponse{
		{ID: "starting", Identifier: "OSS-1", Status: afclient.StatusStarting, WorkType: "development"},
		{ID: "timed-out", Identifier: "OSS-2", Status: afclient.StatusTimedOut, WorkType: "qa"},
	}

	t.Run("human", func(t *testing.T) {
		t.Parallel()
		out, err := runListWithStub(t, &stubDataSource{sessions: sessions}, nil)
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		if !strings.Contains(out, "starting") {
			t.Errorf("active output missing starting status; got:\n%s", out)
		}
		if strings.Contains(out, "timed_out") {
			t.Errorf("active output contains terminal timed_out status; got:\n%s", out)
		}
	})

	t.Run("json", func(t *testing.T) {
		t.Parallel()
		out, err := runListWithStub(t, &stubDataSource{sessions: sessions}, []string{"--json"})
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		var resp afclient.SessionsListResponse
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("decode output: %v", err)
		}
		if got, want := resp.Count, 1; got != want {
			t.Fatalf("count = %d, want %d: %s", got, want, out)
		}
		if got := resp.Sessions[0].Status; got != afclient.StatusStarting {
			t.Errorf("status = %q, want %q", got, afclient.StatusStarting)
		}
	})

	t.Run("all formats retain both statuses", func(t *testing.T) {
		t.Parallel()
		ds := &stubDataSource{sessions: sessions}
		human, err := runListWithStub(t, ds, []string{"--all"})
		if err != nil {
			t.Fatalf("execute human --all: %v", err)
		}
		for _, want := range []string{"starting", "timed_out"} {
			if !strings.Contains(human, want) {
				t.Errorf("human --all output missing %q; got:\n%s", want, human)
			}
		}

		raw, err := runListWithStub(t, &stubDataSource{sessions: sessions}, []string{"--all", "--json"})
		if err != nil {
			t.Fatalf("execute JSON --all: %v", err)
		}
		var resp afclient.SessionsListResponse
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			t.Fatalf("decode --all output: %v", err)
		}
		if got, want := resp.Count, 2; got != want {
			t.Errorf("--all count = %d, want %d: %s", got, want, raw)
		}
	})
}

func TestAgentListEmptyAll(t *testing.T) {
	t.Parallel()

	ds := &stubDataSource{sessions: nil}

	out, err := runListWithStub(t, ds, []string{"--all"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(out, "No sessions.") {
		t.Errorf("expected 'No sessions.' line with --all, got:\n%s", out)
	}
}

func TestAgentParentHelp(t *testing.T) {
	t.Parallel()

	mock := afclient.NewMockClient()
	ds := func() afclient.DataSource { return mock }
	cmd, buf := newTestAgentCmd(ds, []string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "list") {
		t.Errorf("agent --help missing 'list' subcommand; got:\n%s", buf.String())
	}
}

func TestAgentListProjectScoping(t *testing.T) {
	t.Parallel()

	sessions := []afclient.SessionResponse{
		{ID: "a", Identifier: "X-1", Status: afclient.StatusWorking, WorkType: "dev", Duration: 10},
	}

	tests := []struct {
		name             string
		projectFunc      func() string
		wantFilteredArgs []string
		wantPlainCalls   int
	}{
		{
			name:             "nil_project_func_uses_plain_get_sessions",
			projectFunc:      nil,
			wantFilteredArgs: nil,
			wantPlainCalls:   1,
		},
		{
			name:             "empty_project_uses_plain_get_sessions",
			projectFunc:      func() string { return "" },
			wantFilteredArgs: nil,
			wantPlainCalls:   1,
		},
		{
			name:             "non_empty_project_uses_filtered_get_sessions",
			projectFunc:      func() string { return "my-project" },
			wantFilteredArgs: []string{"my-project"},
			wantPlainCalls:   0,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stub := &stubDataSource{sessions: sessions}
			ds := func() afclient.DataSource { return stub }

			cmd, _ := newTestAgentCmdWithProject(ds, tc.projectFunc, []string{"list"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute: %v", err)
			}

			if got, want := stub.plainCalls, tc.wantPlainCalls; got != want {
				t.Errorf("GetSessions calls = %d, want %d", got, want)
			}
			if got, want := len(stub.filteredProjects), len(tc.wantFilteredArgs); got != want {
				t.Fatalf("GetSessionsFiltered call count = %d, want %d (args=%v)", got, want, stub.filteredProjects)
			}
			for i, want := range tc.wantFilteredArgs {
				if stub.filteredProjects[i] != want {
					t.Errorf("GetSessionsFiltered call %d arg = %q, want %q", i, stub.filteredProjects[i], want)
				}
			}
		})
	}
}

func TestFormatDuration(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   int
		want string
	}{
		{0, "0s"},
		{-5, "0s"},
		{45, "45s"},
		{60, "1m"},
		{125, "2m5s"},
		{3600, "1h"},
		{3725, "1h2m5s"},
		{3660, "1h1m"},
		{3605, "1h5s"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("%d", tc.in), func(t *testing.T) {
			t.Parallel()
			if got := formatDuration(tc.in); got != tc.want {
				t.Errorf("formatDuration(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFilterSessionsBySandbox(t *testing.T) {
	t.Parallel()

	e2b := "e2b"
	docker := "docker"

	sessions := []afclient.SessionResponse{
		{ID: "s1", Identifier: "test-1", Status: afclient.StatusQueued, WorkType: "agent", Duration: 60, Provider: &e2b},
		{ID: "s2", Identifier: "test-2", Status: afclient.StatusWorking, WorkType: "task", Duration: 120, Provider: &docker},
		{ID: "s3", Identifier: "test-3", Status: afclient.StatusCompleted, WorkType: "agent", Duration: 300, Provider: nil},
		{ID: "s4", Identifier: "test-4", Status: afclient.StatusQueued, WorkType: "task", Duration: 45, Provider: &e2b},
	}

	tests := []struct {
		name       string
		providerID string
		wantLen    int
		wantIDs    []string
	}{
		{
			name:       "filter by e2b",
			providerID: "e2b",
			wantLen:    2,
			wantIDs:    []string{"s1", "s4"},
		},
		{
			name:       "filter by docker",
			providerID: "docker",
			wantLen:    1,
			wantIDs:    []string{"s2"},
		},
		{
			name:       "filter by nonexistent provider",
			providerID: "local",
			wantLen:    0,
			wantIDs:    []string{},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := filterSessionsBySandbox(sessions, tc.providerID)
			if len(got) != tc.wantLen {
				t.Errorf("filterSessionsBySandbox() returned %d results, want %d", len(got), tc.wantLen)
			}
			for i, session := range got {
				if i < len(tc.wantIDs) && session.ID != tc.wantIDs[i] {
					t.Errorf("filterSessionsBySandbox() result[%d].ID = %q, want %q", i, session.ID, tc.wantIDs[i])
				}
			}
		})
	}
}

func TestAgentListSandboxFlag(t *testing.T) {
	t.Parallel()

	e2b := "e2b"
	docker := "docker"

	stub := &stubDataSource{
		sessions: []afclient.SessionResponse{
			{ID: "s1", Identifier: "test-1", Status: afclient.StatusQueued, WorkType: "agent", Duration: 60, Provider: &e2b},
			{ID: "s2", Identifier: "test-2", Status: afclient.StatusWorking, WorkType: "task", Duration: 120, Provider: &docker},
			{ID: "s3", Identifier: "test-3", Status: afclient.StatusCompleted, WorkType: "agent", Duration: 300, Provider: nil},
		},
	}

	ds := func() afclient.DataSource { return stub }
	cmd, buf := newTestAgentCmd(ds, []string{"list", "--sandbox", "e2b"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	out := buf.String()

	// Should contain e2b session
	if !strings.Contains(out, "test-1") {
		t.Errorf("output should contain 'test-1' (e2b session); got:\n%s", out)
	}

	// Should not contain docker session
	if strings.Contains(out, "test-2") {
		t.Errorf("output should not contain 'test-2' (docker session); got:\n%s", out)
	}

	// Should not contain nil provider session
	if strings.Contains(out, "test-3") {
		t.Errorf("output should not contain 'test-3' (no provider session); got:\n%s", out)
	}
}

func TestAgentListActivityLivenessRendering(t *testing.T) {
	t.Parallel()

	t.Run("absent fields produce byte-identical output", func(t *testing.T) {
		t.Parallel()
		sessions := []afclient.SessionResponse{
			{ID: "sess-1", Identifier: "ENG-101", Status: afclient.StatusWorking, Duration: 125, WorkType: "development"},
			{ID: "sess-2", Identifier: "ENG-102", Status: afclient.StatusQueued, Duration: 45, WorkType: "qa"},
		}
		out, err := runListWithStub(t, &stubDataSource{sessions: sessions}, nil)
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		const want = "SESSION ID  IDENTIFIER  STATUS   DURATION  WORK TYPE\n" +
			"sess-1      ENG-101     working  2m5s      development\n" +
			"sess-2      ENG-102     queued   45s       qa\n"
		if out != want {
			t.Fatalf("output mismatch when liveness fields are absent:\ngot:\n%q\nwant:\n%q", out, want)
		}
	})

	t.Run("present inputState and stale activityCapture render clearly", func(t *testing.T) {
		t.Parallel()
		staleSince := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
		sessions := []afclient.SessionResponse{
			{
				ID:         "sess-work",
				Identifier: "ENG-201",
				Status:     afclient.StatusWorking,
				Duration:   300,
				WorkType:   "interactive",
				InputState: "working",
			},
			{
				ID:         "sess-wait",
				Identifier: "ENG-202",
				Status:     afclient.StatusWorking,
				Duration:   600,
				WorkType:   "interactive",
				InputState: "awaiting_input",
			},
			{
				ID:         "sess-approve",
				Identifier: "ENG-203",
				Status:     afclient.StatusWorking,
				Duration:   900,
				WorkType:   "interactive",
				InputState: "awaiting_approval",
			},
			{
				ID:             "sess-stale",
				Identifier:     "ENG-204",
				Status:         afclient.StatusWorking,
				Duration:       7200,
				WorkType:       "interactive",
				LastActivityAt: staleSince,
				InputState:     "unknown",
				ActivityCapture: &afclient.SessionActivityCapture{
					State:  "stale",
					Since:  staleSince,
					Reason: "relay_missing",
				},
			},
		}
		out, err := runListWithStub(t, &stubDataSource{sessions: sessions}, nil)
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		for _, want := range []string{
			"ACTIVITY",
			"working",
			"waiting for input",
			"waiting for approval",
			"stale 2h (relay_missing)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered table missing %q; got:\n%s", want, out)
			}
		}
	})
}
