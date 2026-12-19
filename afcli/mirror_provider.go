package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/runtime/worktree"
)

const daemonMirrorReleaseTimeout = 5 * time.Second

// daemonMirrorProvider asks the local daemon's mirror-lease HTTP endpoints to
// acquire and release repository-keeper mirror leases on the runner's behalf,
// so the worker process never opens or locks the daemon's mirror store
// directly. Any transport, auth, or daemon error degrades silently to a plain
// clone.
type daemonMirrorProvider struct {
	baseURL       string
	authToken     string
	acquireClient *http.Client
	releaseClient *http.Client
	logger        *slog.Logger
}

func newDaemonMirrorProvider(baseURL, authToken string, logger *slog.Logger) *daemonMirrorProvider {
	if logger == nil {
		logger = slog.Default()
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return errors.New("daemon mirror redirect refused")
	}
	return &daemonMirrorProvider{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		authToken: strings.TrimSpace(authToken),
		// No short client-side Timeout on acquire: an initial bare mirror clone
		// on a slow host is bounded by the caller's provisioning ctx.
		acquireClient: &http.Client{CheckRedirect: noRedirect},
		releaseClient: &http.Client{Timeout: daemonMirrorReleaseTimeout, CheckRedirect: noRedirect},
		logger:        logger,
	}
}

type daemonMirrorAcquireReq struct {
	Remote string `json:"remote"`
}

type daemonMirrorAcquireResp struct {
	OK      bool   `json:"ok"`
	LeaseID string `json:"leaseId,omitempty"`
	Dir     string `json:"dir,omitempty"`
}

type daemonMirrorReleaseReq struct {
	LeaseID string `json:"leaseId"`
}

func (p *daemonMirrorProvider) Acquire(ctx context.Context, sessionID, remote string) (worktree.MirrorLease, bool) {
	if p == nil || p.baseURL == "" || sessionID == "" || strings.TrimSpace(remote) == "" {
		return worktree.MirrorLease{}, false
	}
	body, err := json.Marshal(daemonMirrorAcquireReq{Remote: remote})
	if err != nil {
		return worktree.MirrorLease{}, false
	}
	endpoint := p.baseURL + "/api/daemon/sessions/" + url.PathEscape(sessionID) + "/mirror/acquire"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return worktree.MirrorLease{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	if p.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.authToken)
	}
	resp, err := p.acquireClient.Do(req) //nolint:gosec // G704: loopback daemon URL resolved at worker startup
	if err != nil {
		p.logger.Debug("daemon mirror acquire degraded", "sessionId", sessionID, "err", err)
		return worktree.MirrorLease{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		p.logger.Debug("daemon mirror acquire refused; degrading to plain clone",
			"sessionId", sessionID, "status", resp.StatusCode)
		return worktree.MirrorLease{}, false
	}
	var out daemonMirrorAcquireResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || !out.OK || out.Dir == "" || out.LeaseID == "" {
		return worktree.MirrorLease{}, false
	}
	leaseID := out.LeaseID
	return worktree.MirrorLease{
		Dir: out.Dir,
		Release: func() {
			p.release(sessionID, leaseID)
		},
	}, true
}

func (p *daemonMirrorProvider) release(sessionID, leaseID string) {
	if p == nil || p.baseURL == "" || sessionID == "" || leaseID == "" {
		return
	}
	body, err := json.Marshal(daemonMirrorReleaseReq{LeaseID: leaseID})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemonMirrorReleaseTimeout)
	defer cancel()
	endpoint := p.baseURL + "/api/daemon/sessions/" + url.PathEscape(sessionID) + "/mirror/release"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if p.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.authToken)
	}
	resp, err := p.releaseClient.Do(req) //nolint:gosec // G704: loopback daemon URL resolved at worker startup
	if err != nil {
		p.logger.Debug("daemon mirror release failed", "sessionId", sessionID, "err", err)
		return
	}
	_ = resp.Body.Close()
}
