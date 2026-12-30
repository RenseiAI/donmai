package afclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDaemonClientResumeSessionPreflight(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		sessionID      string
		req            SessionResumeRequest
		status         int
		respBody       any
		wantErr        error
		wantRefused    bool
		wantStatus     string
		wantReasonCode string
	}{
		{
			name:      "branch verified eligible",
			sessionID: "pred-1",
			req:       SessionResumeRequest{OrganizationID: "org-a", Mode: "native", DryRun: true, WorkspacePolicy: "branch"},
			status:    http.StatusOK,
			respBody: SessionResumeResponse{
				PredecessorSessionID: "pred-1",
				RequestedMode:        "native",
				Mode:                 "native",
				DryRun:               true,
				Branch:               "agent/pred-1",
				InheritedFrom:        "pred-0",
				ConversationLogin:    &SessionResumeCredential{Kind: "host-login", Fingerprint: "fp-a"},
				CurrentLogin:         &SessionResumeCredential{Kind: "host-login", Fingerprint: "fp-a"},
				LoginStatus:          "match",
				SavedStateAvailable:  true,
				Predecessor:          "ended",
				PredecessorEvidence:  "recorded_end",
				Workspace: &SessionResumeWorkspaceOutcome{
					Policy:      "branch",
					Status:      "branch_verified",
					Branch:      "agent/pred-1",
					Remote:      "origin",
					VerifiedTip: "0123456789abcdef0123456789abcdef01234567",
				},
			},
			wantStatus: "branch_verified",
		},
		{
			name:      "missing branch refused 409 decoded",
			sessionID: "pred-2",
			req:       SessionResumeRequest{Mode: "native", DryRun: true, WorkspacePolicy: "branch"},
			status:    http.StatusConflict,
			respBody: SessionResumeResponse{
				PredecessorSessionID: "pred-2",
				RequestedMode:        "native",
				Refused:              true,
				DryRun:               true,
				Reasons: []SessionResumeReason{{
					Code:    "workspace_branch_missing",
					Message: `predecessor branch "agent/pred-2" is missing on remote origin; unpushed local edits cannot be recovered`,
				}},
				Workspace: &SessionResumeWorkspaceOutcome{
					Policy: "branch",
					Status: "branch_missing",
					Branch: "agent/pred-2",
					Remote: "origin",
				},
			},
			wantRefused:    true,
			wantStatus:     "branch_missing",
			wantReasonCode: "workspace_branch_missing",
		},
		{
			name:      "invalid workspace policy 400 returns ErrBadRequest",
			sessionID: "pred-3",
			req:       SessionResumeRequest{Mode: "native", DryRun: true, WorkspacePolicy: "bogus"},
			status:    http.StatusBadRequest,
			respBody: SessionResumeResponse{
				PredecessorSessionID: "pred-3",
				Refused:              true,
				Reasons: []SessionResumeReason{{
					Code:    "invalid_request",
					Message: `unknown workspace policy "bogus"`,
				}},
			},
			wantErr: ErrBadRequest,
		},
		{
			name:      "empty session id rejected client-side",
			sessionID: " ",
			req:       SessionResumeRequest{DryRun: true},
			wantErr:   ErrBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotReq SessionResumeRequest
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
					t.Errorf("decode request: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.respBody)
			}))
			defer srv.Close()

			client := NewDaemonClientWithHTTPClient(DaemonConfig{ControlToken: "tok-1"}, srv.Client())
			client.baseURL = srv.URL

			resp, err := client.ResumeSessionPreflight(context.Background(), tc.sessionID, tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResumeSessionPreflight: %v", err)
			}
			if gotAuth != "Bearer tok-1" {
				t.Errorf("auth header = %q, want Bearer tok-1", gotAuth)
			}
			if gotReq.OrganizationID != tc.req.OrganizationID {
				t.Errorf("sent organization = %q, want %q", gotReq.OrganizationID, tc.req.OrganizationID)
			}
			if gotReq.WorkspacePolicy != tc.req.WorkspacePolicy {
				t.Errorf("sent WorkspacePolicy = %q, want %q", gotReq.WorkspacePolicy, tc.req.WorkspacePolicy)
			}
			if resp.Refused != tc.wantRefused {
				t.Errorf("Refused = %v, want %v", resp.Refused, tc.wantRefused)
			}
			if resp.Workspace == nil || resp.Workspace.Status != tc.wantStatus {
				t.Fatalf("Workspace = %+v, want status %q", resp.Workspace, tc.wantStatus)
			}
			if tc.sessionID == "pred-1" {
				if resp.InheritedFrom != "pred-0" || !resp.SavedStateAvailable || resp.LoginStatus != "match" ||
					resp.ConversationLogin == nil || resp.ConversationLogin.Fingerprint != "fp-a" ||
					resp.CurrentLogin == nil || resp.CurrentLogin.Fingerprint != "fp-a" {
					t.Fatalf("decoded login/inheritance fields = %+v, want inheritedFrom=pred-0 savedStateAvailable=true loginStatus=match fp-a", resp)
				}
			}
			if tc.wantReasonCode != "" {
				if len(resp.Reasons) == 0 || resp.Reasons[0].Code != tc.wantReasonCode {
					t.Errorf("Reasons = %+v, want %q", resp.Reasons, tc.wantReasonCode)
				}
				if !strings.Contains(resp.Reasons[0].Message, "unpushed local edits cannot be recovered") {
					t.Errorf("reason message = %q, want unpushed edits notice", resp.Reasons[0].Message)
				}
			}
		})
	}
}
