package codex

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// loginRefreshFixture answers initialize normally. When FAKE_REFRESH_FAIL
// is set it logs the app-server's token-refresh failure to stderr at start,
// the way a login with an invalid stored refresh token does. The quota read
// answers with FAKE_READ: "backend" fails it as a backend fetch error
// (-32603, which says nothing about the login on its own) and "ok" serves
// windows.
const loginRefreshFixture = `#!/usr/bin/env python3
import json, os, sys
home = os.environ.get("CODEX_HOME", "")
if os.environ.get("FAKE_REFRESH_FAIL"):
    sys.stderr.write("ERROR codex_login::auth: Failed to refresh token: access token could not be refreshed because the refresh token was rejected\n")
    sys.stderr.flush()
mode = os.environ.get("FAKE_READ", "backend")
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        msg = json.loads(line)
    except Exception:
        continue
    mid, method = msg.get("id"), msg.get("method")
    if mid is None:
        continue
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"codexHome": home}})
    elif method == "account/rateLimits/read":
        if mode == "ok":
            send({"jsonrpc": "2.0", "id": mid, "result": {"accountId": "acct-1", "rateLimits": {"limitId": "codex", "planType": "promax", "primary": {"usedPercent": 1, "windowDurationMins": 10080}}}})
        else:
            send({"jsonrpc": "2.0", "id": mid, "error": {"code": -32603, "message": "failed to fetch codex rate limits"}})
    else:
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
`

// TestProbeQuotaForLoginReportsTokenRefreshFailure pins the login verdict
// for a host whose stored login token can no longer be refreshed: the CLI's
// login status still reports the login as present, so the probe's own
// app-server log is the evidence. A failed read from such an app-server is
// an answered refusal with a bounded reason, so the daemon records a
// not-ok login instead of silently keeping a stale ok. Without the log
// line, the same failed read stays unanswered and carries no verdict; a
// read that succeeds is never downgraded.
func TestProbeQuotaForLoginReportsTokenRefreshFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires POSIX")
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("no env launcher for fixture")
	}
	fixture := filepath.Join(t.TempDir(), "codex-login-refresh-fixture")
	if err := testexec.WriteFile(fixture, []byte(loginRefreshFixture), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatalf("write fixture: %v", err)
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	tests := []struct {
		name         string
		refreshFails bool
		read         string
		wantAnswered bool
		wantWindows  bool
		wantMessage  string
		wantAuthOK   *bool
	}{
		{name: "refresh failure with a failed read is a not-ok login", refreshFails: true, read: "backend", wantAnswered: true, wantMessage: LoginRefreshFailedMessage, wantAuthOK: new(bool)},
		{name: "failed read without the refresh failure stays unanswered", read: "backend", wantMessage: "Codex could not read usage (JSON-RPC -32603)."},
		{name: "successful read is never downgraded", refreshFails: true, read: "ok", wantWindows: true, wantAuthOK: func() *bool { v := true; return &v }()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, _ := writeQuotaSourceHome(t, "acct-1")
			root := t.TempDir()
			opts := quotaOwnedOpts(fixture, root, "", "", "", "")
			opts.Env["FAKE_READ"] = tt.read
			if tt.refreshFails {
				opts.Env["FAKE_REFRESH_FAIL"] = "1"
			}
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			_, _, probed := ProbeQuotaForLogin(ctx, opts, home)
			if tt.wantWindows {
				if probed.Unavailable != nil || len(probed.Windows) == 0 {
					t.Fatalf("probed = %+v, want windows", probed)
				}
			} else {
				if probed.Unavailable == nil || probed.Unavailable.Reason != agent.UsageUnavailableProbeFailed {
					t.Fatalf("probed = %+v, want a probe-failed read", probed)
				}
				if probed.Unavailable.Answered != tt.wantAnswered {
					t.Errorf("answered = %v, want %v", probed.Unavailable.Answered, tt.wantAnswered)
				}
				if probed.Unavailable.Message != tt.wantMessage {
					t.Errorf("message = %q, want %q", probed.Unavailable.Message, tt.wantMessage)
				}
				if strings.Contains(strings.ToLower(probed.Unavailable.Message), "refresh token was rejected") {
					t.Errorf("message %q leaks the app-server log", probed.Unavailable.Message)
				}
			}
			auth := agent.UsageAuthCheckAfterProbe(agent.UsageHarnessCodex, &probed, time.Now())
			switch {
			case tt.wantAuthOK == nil && auth != nil:
				t.Errorf("authCheck = %+v, want no verdict", auth)
			case tt.wantAuthOK != nil && (auth == nil || auth.OK != *tt.wantAuthOK):
				t.Errorf("authCheck = %+v, want ok=%v", auth, *tt.wantAuthOK)
			}
			assertProbeRootClean(t, root)
		})
	}
}

func TestLoginRefreshFailed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		stderr string
		want   bool
	}{
		{"ERROR codex_login::auth: Failed to refresh token: access token could not be refreshed because x", true},
		{"access token could not be refreshed", true},
		{"INFO codex_core: started", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := loginRefreshFailed(tt.stderr); got != tt.want {
			t.Errorf("loginRefreshFailed(%q) = %v, want %v", tt.stderr, got, tt.want)
		}
	}
}
