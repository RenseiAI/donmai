package afclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SessionResumeReason describes one failed precondition or refusal cause
// reported by POST /api/daemon/sessions/<id>/resume.
type SessionResumeReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SessionResumeWorkspaceOutcome describes how a resumed session's isolated
// worktree resolves the predecessor's branch on the remote.
type SessionResumeWorkspaceOutcome struct {
	Policy      string `json:"policy"`
	Status      string `json:"status"`
	Branch      string `json:"branch,omitempty"`
	Remote      string `json:"remote,omitempty"`
	VerifiedTip string `json:"verifiedTip,omitempty"`
	BaseBranch  string `json:"baseBranch,omitempty"`
	Note        string `json:"note,omitempty"`
}

// SessionResumeRequest is the request payload for
// POST /api/daemon/sessions/<id>/resume.
type SessionResumeRequest struct {
	Interactive        bool   `json:"interactive,omitempty"`
	EndpointBound      bool   `json:"endpointBound,omitempty"`
	PlatformGateway    bool   `json:"platformGateway,omitempty"`
	OrganizationID     string `json:"organizationId,omitempty"`
	Mode               string `json:"mode,omitempty"`
	DryRun             bool   `json:"dryRun"`
	Harness            string `json:"harness,omitempty"`
	ConversationID     string `json:"conversationId,omitempty"`
	RequireSameAccount bool   `json:"requireSameAccount,omitempty"`
	WorkspacePolicy    string `json:"workspacePolicy,omitempty"`
	Repository         string `json:"repository,omitempty"`
}

// SessionResumeCredential identifies which provider account or API key a
// conversation or host runs under, without carrying any secret.
type SessionResumeCredential struct {
	Kind        string `json:"kind,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// SessionResumeResponse is the response payload from
// POST /api/daemon/sessions/<id>/resume.
type SessionResumeResponse struct {
	LaunchAssumption     string                         `json:"launchAssumption,omitempty"`
	PredecessorSessionID string                         `json:"predecessorSessionId"`
	InheritedFrom        string                         `json:"inheritedFrom,omitempty"`
	RequestedMode        string                         `json:"requestedMode"`
	Mode                 string                         `json:"mode,omitempty"`
	Refused              bool                           `json:"refused"`
	Reasons              []SessionResumeReason          `json:"reasons,omitempty"`
	Harness              string                         `json:"harness,omitempty"`
	ConversationID       string                         `json:"conversationId,omitempty"`
	Branch               string                         `json:"branch,omitempty"`
	DryRun               bool                           `json:"dryRun"`
	CredentialSource     string                         `json:"credentialSource,omitempty"`
	ConversationLogin    *SessionResumeCredential       `json:"conversationLogin,omitempty"`
	CurrentLogin         *SessionResumeCredential       `json:"currentLogin,omitempty"`
	LoginStatus          string                         `json:"loginStatus,omitempty"`
	SavedStateAvailable  bool                           `json:"savedStateAvailable"`
	ResumedBy            string                         `json:"resumedBy,omitempty"`
	Predecessor          string                         `json:"predecessor"`
	PredecessorEvidence  string                         `json:"predecessorEvidence"`
	Workspace            *SessionResumeWorkspaceOutcome `json:"workspace,omitempty"`
}

// ResumeSessionPreflight runs the daemon's read-only resume preflight for
// sessionID via POST /api/daemon/sessions/<id>/resume. Both 200 (eligible) and
// 409 (refused) decode and return *SessionResumeResponse so callers can inspect
// Refused, Reasons, and Workspace. Malformed requests (400) return an error
// wrapping ErrBadRequest.
func (c *DaemonClient) ResumeSessionPreflight(ctx context.Context, sessionID string, req SessionResumeRequest) (*SessionResumeResponse, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil, fmt.Errorf("daemon resume preflight: %w: empty session id", ErrBadRequest)
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(req); err != nil {
		return nil, fmt.Errorf("daemon resume preflight: encode body: %w", err)
	}
	path := "/api/daemon/sessions/" + url.PathEscape(id) + "/resume"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &body)
	if err != nil {
		return nil, fmt.Errorf("daemon resume preflight: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.controlToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.controlToken)
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("daemon resume preflight: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		var out SessionResumeResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
			return nil, fmt.Errorf("daemon resume preflight: decode response: %w", err)
		}
		return &out, nil
	}
	if resp.StatusCode == http.StatusBadRequest {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var bad SessionResumeResponse
		if json.Unmarshal(raw, &bad) == nil && len(bad.Reasons) > 0 {
			parts := make([]string, 0, len(bad.Reasons))
			for _, r := range bad.Reasons {
				parts = append(parts, r.Code+": "+r.Message)
			}
			return nil, fmt.Errorf("daemon resume preflight: %w: %s", ErrBadRequest, strings.Join(parts, "; "))
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if err := daemonStatusToError(resp, path); err != nil {
		return nil, fmt.Errorf("daemon resume preflight: %w", err)
	}
	return nil, fmt.Errorf("daemon resume preflight: unexpected status %d", resp.StatusCode)
}
