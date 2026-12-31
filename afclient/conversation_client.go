package afclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// DiagnoseConversation queries the local daemon's non-mutating conversation
// resume diagnostic endpoint for sessionID.
func (c *DaemonClient) DiagnoseConversation(sessionID string, opts ConversationDiagnoseOptions) (*ConversationDiagnoseResponse, error) {
	return c.DiagnoseConversationContext(context.Background(), sessionID, opts)
}

// DiagnoseConversationContext queries
// GET /api/daemon/sessions/<id>/conversation/diagnose with ctx.
func (c *DaemonClient) DiagnoseConversationContext(ctx context.Context, sessionID string, opts ConversationDiagnoseOptions) (*ConversationDiagnoseResponse, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil, errors.New("daemon conversation diagnose: session id is required")
	}
	path := "/api/daemon/sessions/" + url.PathEscape(id) + "/conversation/diagnose"
	params := url.Values{}
	if opts.Interactive {
		params.Set("interactive", "true")
	}
	if opts.EndpointBound {
		params.Set("endpointBound", "true")
	}
	if opts.PlatformGateway {
		params.Set("platformGateway", "true")
	}
	if opts.RequireSameAccount {
		params.Set("requireSameAccount", "true")
	}

	if v := strings.TrimSpace(opts.OrganizationID); v != "" {
		params.Set("organizationId", v)
	}
	if v := strings.TrimSpace(opts.Mode); v != "" {
		params.Set("mode", v)
	}
	if v := strings.TrimSpace(opts.Harness); v != "" {
		params.Set("harness", v)
	}
	if v := strings.TrimSpace(opts.ConversationID); v != "" {
		params.Set("conversationId", v)
	}
	if v := strings.TrimSpace(opts.Cwd); v != "" {
		params.Set("cwd", v)
	}
	if v := strings.TrimSpace(opts.Branch); v != "" {
		params.Set("branch", v)
	}
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("daemon conversation diagnose: create request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("daemon conversation diagnose: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := daemonStatusToError(resp, path); err != nil {
		return nil, fmt.Errorf("daemon conversation diagnose: %w", err)
	}
	var out ConversationDiagnoseResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("daemon conversation diagnose: decode response: %w", err)
	}
	return &out, nil
}
