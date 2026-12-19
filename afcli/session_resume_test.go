package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

type stubSessionResumeClient struct {
	called bool
	gotID  string
	gotReq afclient.SessionResumeRequest
	resp   *afclient.SessionResumeResponse
	err    error
}

func (s *stubSessionResumeClient) ResumeSessionPreflight(_ context.Context, sessionID string, req afclient.SessionResumeRequest) (*afclient.SessionResumeResponse, error) {
	s.called = true
	s.gotID = sessionID
	s.gotReq = req
	return s.resp, s.err
}

func TestSessionResumeCommandWorkspacePolicies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		args           []string
		stubResp       *afclient.SessionResumeResponse
		wantCalled     bool
		wantPolicy     string
		wantMode       string
		wantErr        bool
		wantErrSubstrs []string
		wantOutSubstrs []string
	}{
		{
			name: "pushed branch verified succeeds",
			args: []string{"pred-1", "--native"},
			stubResp: &afclient.SessionResumeResponse{
				PredecessorSessionID: "pred-1",
				RequestedMode:        "native",
				Mode:                 "native",
				DryRun:               true,
				Harness:              "codex",
				ConversationID:       "thread-1",
				Branch:               "agent/pred-1",
				Predecessor:          "ended",
				PredecessorEvidence:  "recorded_end",
				Workspace: &afclient.SessionResumeWorkspaceOutcome{
					Policy:      "branch",
					Status:      "branch_verified",
					Branch:      "agent/pred-1",
					Remote:      "origin",
					VerifiedTip: "0123456789abcdef0123456789abcdef01234567",
					Note:        conversation.VerifiedBranchWorkspaceNote("agent/pred-1", "origin", "0123456789abcdef0123456789abcdef01234567"),
				},
			},
			wantCalled: true,
			wantPolicy: "branch",
			wantMode:   "native",
			wantOutSubstrs: []string{
				"eligible",
				"branch_verified",
				"0123456789abcdef0123456789abcdef01234567",
			},
		},
		{
			name: "missing branch without clean-base refuses",
			args: []string{"pred-2", "--native"},
			stubResp: &afclient.SessionResumeResponse{
				PredecessorSessionID: "pred-2",
				RequestedMode:        "native",
				Refused:              true,
				DryRun:               true,
				Branch:               "agent/pred-2",
				Predecessor:          "ended",
				PredecessorEvidence:  "recorded_end",
				Reasons: []afclient.SessionResumeReason{{
					Code:    conversation.ReasonWorkspaceBranchMissing,
					Message: conversation.MissingBranchMessage("agent/pred-2", "origin"),
				}},
				Workspace: &afclient.SessionResumeWorkspaceOutcome{
					Policy: "branch",
					Status: "branch_missing",
					Branch: "agent/pred-2",
					Remote: "origin",
					Note:   conversation.MissingBranchMessage("agent/pred-2", "origin"),
				},
			},
			wantCalled: true,
			wantPolicy: "branch",
			wantMode:   "native",
			wantErr:    true,
			wantErrSubstrs: []string{
				conversation.ReasonWorkspaceBranchMissing,
				"agent/pred-2",
				"unpushed local edits cannot be recovered",
				"--workspace=clean-base",
			},
			wantOutSubstrs: []string{
				"refused",
				"branch_missing",
			},
		},
		{
			name: "missing branch with --workspace=clean-base succeeds",
			args: []string{"pred-3", "--native", "--workspace=clean-base"},
			stubResp: &afclient.SessionResumeResponse{
				PredecessorSessionID: "pred-3",
				RequestedMode:        "native",
				Mode:                 "native",
				DryRun:               true,
				Branch:               "agent/pred-3",
				Predecessor:          "ended",
				PredecessorEvidence:  "recorded_end",
				Workspace: &afclient.SessionResumeWorkspaceOutcome{
					Policy:     "clean-base",
					Status:     "clean_base",
					Branch:     "agent/pred-3",
					Remote:     "origin",
					BaseBranch: "main",
					Note:       conversation.CleanBaseWorkspaceNote("agent/pred-3", "origin", "main"),
				},
			},
			wantCalled: true,
			wantPolicy: "clean-base",
			wantMode:   "native",
			wantOutSubstrs: []string{
				"eligible",
				"clean_base",
				"not recovered",
			},
		},
		{
			name: "clean_base alias normalized to clean-base",
			args: []string{"pred-4", "--workspace=clean_base", "--json"},
			stubResp: &afclient.SessionResumeResponse{
				PredecessorSessionID: "pred-4",
				RequestedMode:        "auto",
				Mode:                 "native",
				DryRun:               true,
				Workspace: &afclient.SessionResumeWorkspaceOutcome{
					Policy: "clean-base",
					Status: "clean_base",
					Branch: "agent/pred-4",
					Remote: "origin",
					Note:   conversation.CleanBaseWorkspaceNote("agent/pred-4", "origin", "main"),
				},
			},
			wantCalled: true,
			wantPolicy: "clean-base",
			wantMode:   "auto",
			wantOutSubstrs: []string{
				`"status": "clean_base"`,
				`"policy": "clean-base"`,
			},
		},
		{
			name:       "invalid --workspace value refused before calling daemon",
			args:       []string{"pred-5", "--workspace=invalid-mode"},
			wantCalled: false,
			wantErr:    true,
			wantErrSubstrs: []string{
				"invalid --workspace value",
				"invalid-mode",
				"clean-base",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubSessionResumeClient{resp: tc.stubResp}
			cmd := newSessionResumeCmd(func(afclient.DaemonConfig) sessionResumeDoer { return stub })
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			if stub.called != tc.wantCalled {
				t.Fatalf("daemon called = %v, want %v", stub.called, tc.wantCalled)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v\nout:\n%s", err, tc.wantErr, out.String())
			}
			if tc.wantErr {
				for _, sub := range tc.wantErrSubstrs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("err %q missing %q", err.Error(), sub)
					}
				}
			}
			if tc.wantCalled {
				if stub.gotReq.WorkspacePolicy != tc.wantPolicy {
					t.Errorf("sent WorkspacePolicy = %q, want %q", stub.gotReq.WorkspacePolicy, tc.wantPolicy)
				}
				if stub.gotReq.Mode != tc.wantMode {
					t.Errorf("sent Mode = %q, want %q", stub.gotReq.Mode, tc.wantMode)
				}
			}
			for _, sub := range tc.wantOutSubstrs {
				if !strings.Contains(out.String(), sub) {
					t.Errorf("output missing %q:\n%s", sub, out.String())
				}
			}
			if strings.Contains(strings.Join(tc.args, " "), "--json") && err == nil {
				var decoded afclient.SessionResumeResponse
				if uerr := json.Unmarshal(out.Bytes(), &decoded); uerr != nil {
					t.Errorf("invalid JSON output: %v\n%s", uerr, out.String())
				}
			}
		})
	}
}
