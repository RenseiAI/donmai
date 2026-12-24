package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/tempown"
)

// UsageRead is one usage read of a login.
type UsageRead struct {
	// AccountID is the opaque account identity, empty when the login check
	// behind it did not name one.
	AccountID string
	Limits    agent.UsageLimits
	// LoginRefused is true when the usage was read but the login check
	// behind the identity answered that there is no usable login.
	LoginRefused bool
	// Names are the scoped-bucket names the response carried.
	Names ScopedLimitNames
	// Cause says why the usage or the account identity could not be read:
	// one or two fixed phrases without paths, CLI output or account data.
	// It is empty when both were read.
	Cause string
}

// The causes of a usage read without an answer; see causeStatusScratch.
const (
	causeUsageSetup     = "the usage read could not be set up"
	causeUsageHome      = "the login home could not be read"
	causeUsageStart     = "the usage command could not be started"
	causeUsageTimeLimit = "the usage read reached its time limit"
	causeUsageNoReply   = "the usage command ended without a usage reply"
)

// ReadUsage is ProbeUsage with the cause of a read that got no answer.
func ReadUsage(ctx context.Context, binary string) UsageRead {
	return probeUsage(ctx, binary, "", true)
}

// ReadUsageForConfigDir is ProbeUsageForConfigDir with the cause of a read
// that got no answer.
func ReadUsageForConfigDir(ctx context.Context, binary, configDir string) UsageRead {
	return probeUsage(ctx, binary, configDir, false)
}

// ProbeUsage runs one claude usage read: a short-lived CLI session in
// stream-json mode that answers a single `get_usage` control request.
// The control answer carries the same usage shape UsageResponseToLimits
// maps, so the rows carry the same window ids a streamed
// `rate_limit_event` lands on. It returns the opaque account identity
// the login check names, the mapped limits, and the scoped-bucket
// names the response carried for the event mapper to reuse.
//
// The probe sends no user message and performs no model turn: after
// the `initialize` line it sends one control request and closes stdin,
// so the child answers and exits without spending quota. The child runs
// detached from the operator's hooks, MCP servers and session store
// (safe mode, strict MCP config, no session persistence), so a probe
// leaves no hook side effect and no session file behind.
//
// The child inherits the operator's real home and config locators —
// the usage read is authenticated as the host login, and an isolated
// home would have no login to read. USER is inherited too: the login
// needs it to locate the keychain item on macOS.
//
// A read that never produced a usage response is a failed probe,
// never an error: the last good windows stay published and no login
// verdict is recorded. Only the login check's own refusal marks the
// failure as answered. The account identity never carries an address:
// a stable hash of the login response, so the platform can correlate
// the entry without ever seeing who signed in.
func ProbeUsage(ctx context.Context, binary string) (accountID string, probed agent.UsageLimits, names ScopedLimitNames) {
	read := ReadUsage(ctx, binary)
	return read.AccountID, read.Limits, read.Names
}

// ProbeUsageForConfigDir reads one caller-selected login's usage and
// identity under the caller's deadline: the usage child and the single
// owned `auth status --json` read behind it both run with exactly one
// CLAUDE_CONFIG_DIR, so the windows and digest answer for the selected home
// and never the ambient login. configDir must be absolute; an empty or
// relative selection fails unanswered before any child launches.
func ProbeUsageForConfigDir(ctx context.Context, binary, configDir string) (accountID string, probed agent.UsageLimits, names ScopedLimitNames) {
	read := ReadUsageForConfigDir(ctx, binary, configDir)
	return read.AccountID, read.Limits, read.Names
}

// DefaultProbeConfigDir reports the default config directory the usage
// probe reads: CLAUDE_CONFIG_DIR, or ~/.claude under the host home. Empty
// when no absolute default can be resolved.
func DefaultProbeConfigDir() string {
	return interactiveUsageConfigDir(nil)
}

// selectedConfigDirReadable reports whether a selected config directory
// exists and can still be read. A home whose permissions were revoked
// still stats but answers no CLI read, and the status child may then
// report it logged out; such a home must stay an unanswered attempt,
// never an answered refusal. Permission bits are checked explicitly so a
// revoked home reads as unreadable even to a privileged reader.
func selectedConfigDirReadable(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o555 == 0 {
		return false
	}
	// nolint:gosec // dir is the caller-selected config home, already validated absolute.
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

// probeUsage is the shared implementation behind both entries: the
// default entry selects the host default locators, the selected entry
// pins one absolute config directory. The whole attempt derives from
// the caller under UsageProbeTimeout, and the status read behind the
// identity and the refusal is capped at hostLoginTimeout inside it.
func probeUsage(ctx context.Context, binary, configDir string, useDefault bool) UsageRead {
	now := time.Now()
	checkedAt := agent.ISOTime(now)
	failed := func(cause string) UsageRead {
		return UsageRead{Limits: agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableProbeFailed, "Claude did not answer the usage request."), Cause: cause}
	}
	if strings.TrimSpace(binary) == "" {
		return failed(causeUsageSetup)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A selected home that is not resolved and absolute is a caller bug,
	// not a login verdict: fail before launching any child.
	if !useDefault && (strings.TrimSpace(configDir) == "" || !filepath.IsAbs(configDir) || !filepath.IsAbs(binary)) {
		return failed(causeUsageSetup)
	}
	// A selected home that is missing or unreadable answers no read: the
	// status child would report it logged out, which is not a refusal of
	// the selected login. Fail unanswered before launching any child.
	if !useDefault && !selectedConfigDirReadable(configDir) {
		return failed(causeUsageHome)
	}
	baseEnv, err := loginBaseEnv(configDir, useDefault)
	if err != nil {
		return failed(causeUsageSetup)
	}
	probeCtx, cancel := context.WithTimeout(ctx, UsageProbeTimeout)
	defer cancel()
	raw, cause := readUsageControl(probeCtx, binary, baseEnv)
	if raw == nil {
		out := failed(cause)
		refused, statusCause := loginRefused(probeCtx, binary, baseEnv)
		out.Limits.Unavailable.Answered = refused
		if statusCause != "" {
			out.Cause += "; " + statusCause
		}
		return out
	}
	var out UsageRead
	out.Limits, out.Names = UsageResponseToLimits(raw, checkedAt)
	out.AccountID, out.LoginRefused, out.Cause = loginAccountID(probeCtx, binary, baseEnv)
	return out
}

// usageControlRequest is the single control request the probe sends
// after initialize. skip_behaviors keeps the answer to usage data.
const usageControlRequest = `{"type":"control_request","request":{"subtype":"get_usage","skip_behaviors":true}}`

// usageProbeStdin is the whole stdin the probe feeds the child: the
// initialize line, then the one control request, then EOF. No user
// message is ever sent, so no model turn runs.
func usageProbeStdin(cwd string) string {
	init, _ := json.Marshal(map[string]any{
		"type":     "initialize",
		"cwd":      cwd,
		"encoding": "utf-8",
	})
	return string(init) + "\n" + usageControlRequest + "\n"
}

// probeUsageArgv is the CLI invocation for a usage read. Every flag is
// load-bearing:
//
//   - -p with stream-json input/output frames the session so the child
//     accepts the initialize + control_request lines on stdin.
//   - --strict-mcp-config with no --mcp-config starts no MCP server.
//   - --no-session-persistence writes no session file for the probe.
//   - --safe-mode detaches the operator's hooks, plugins, CLAUDE.md
//     chain and custom settings, so a probe every 5 minutes fires no
//     SessionStart hook and reads no project state; auth, model
//     selection and built-ins keep working. --bare would instead refuse
//     to read the subscription login, so it must never be used here.
//
// No prompt, model or turn flag is passed: the answer comes from the
// control request, not from a turn.
var probeUsageArgv = []string{
	"-p",
	"--input-format", "stream-json",
	"--output-format", "stream-json",
	"--verbose",
	"--strict-mcp-config",
	"--no-session-persistence",
	"--safe-mode",
}

// usageProbeOutputMax bounds the stream-json output the probe reads.
// The control answer is a few kilobytes; anything past this is a
// runaway child, not a usage read.
const usageProbeOutputMax = 1 << 20

// boundedProbeOutput retains at most usageProbeOutputMax bytes of child
// output. Overflow is swallowed, never reported: the scan only needs
// the control answer, and a bound failure must not become a verdict.
type boundedProbeOutput struct{ buffer bytes.Buffer }

func (b *boundedProbeOutput) Write(data []byte) (int, error) {
	remaining := usageProbeOutputMax - b.buffer.Len()
	if remaining > 0 {
		if len(data) > remaining {
			data = data[:remaining]
		}
		b.buffer.Write(data)
	}
	return len(data), nil
}

// readUsageControl runs the usage child to its control answer and
// returns the inner usage body: the `response.response` object of the
// `control_response` line, which carries the rate_limits shape
// UsageResponseToLimits maps. The child inherits the given locator
// environment, so it answers as the same login the status read names.
// It returns no body and the fixed cause when the child never produced
// one — a missing binary, a timeout, an unreadable reply — which is never
// a login verdict by itself.
func readUsageControl(ctx context.Context, binary string, baseEnv []string) (raw json.RawMessage, cause string) {
	probeDir, err := tempown.MkdirTemp("", tempown.PrefixClaudeUsage)
	if err != nil {
		return nil, causeUsageSetup
	}
	defer func() { _ = os.RemoveAll(probeDir) }()
	// nolint:gosec // binary is the resolved CLI path the provider probed at construction.
	command := exec.CommandContext(ctx, binary, probeUsageArgv...)
	command.Dir = probeDir
	command.Env = baseEnv
	command.Stdin = strings.NewReader(usageProbeStdin(probeDir))
	// A hung child (a usage read that never answers) must not hold
	// the probe past the context: kill the process group on expiry so
	// Run returns instead of waiting out the child's own sleep.
	command.WaitDelay = 200 * time.Millisecond
	configureProbeProcessGroup(command)
	var stdout boundedProbeOutput
	command.Stdout = &stdout
	command.Stderr = &boundedProbeOutput{}
	_ = command.Run()
	if raw, ok := scanUsageControl(stdout.buffer.Bytes()); ok {
		return raw, ""
	}
	switch {
	case ctx.Err() != nil:
		return nil, causeUsageTimeLimit
	case command.Process == nil:
		return nil, causeUsageStart
	default:
		return nil, causeUsageNoReply
	}
}

// scanUsageControl returns the usage body of the first
// `control_response` line whose inner subtype is "success". Other
// lines — hook events, init, error answers — are skipped, and an
// error-subtype answer decodes to no response: a refused read is for
// the login check to classify, never for the scanner to upgrade.
func scanUsageControl(output []byte) (json.RawMessage, bool) {
	for _, line := range bytes.Split(output, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var envelope struct {
			Type     string `json:"type"`
			Response *struct {
				Subtype  string          `json:"subtype"`
				Response json.RawMessage `json:"response"`
			} `json:"response"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			continue
		}
		if envelope.Type != "control_response" || envelope.Response == nil {
			continue
		}
		if envelope.Response.Subtype != "success" || len(envelope.Response.Response) == 0 {
			continue
		}
		return json.RawMessage(append([]byte(nil), envelope.Response.Response...)), true
	}
	return nil, false
}

// loginRefused reports whether the selected login answers with a refusal:
// an explicit logged-out response or the CLI's own "not logged in". A
// check that never ran is not a refusal; its cause is returned instead.
func loginRefused(ctx context.Context, binary string, baseEnv []string) (refused bool, cause string) {
	if ctx == nil {
		ctx = context.Background()
	}
	// A probe context that already expired (a usage read that timed
	// out) never ran a check: fail fast instead of spending another
	// login timeout proving it, and never mistake the expiry for a
	// refusal.
	if ctx.Err() != nil {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, hostLoginTimeout)
	defer cancel()
	_, refused, err := runLoginStatus(checkCtx, binary, baseEnv)
	return refused && checkCtx.Err() == nil, statusCause(err)
}

// loginAccountID names the probed account opaquely: see statusAccountID. Only
// the hash leaves this function. A refused
// status names no account, so logged-out hosts never merge into one entry.
// Without a name it returns the fixed cause, and whether the login check
// answered with a refusal.
func loginAccountID(ctx context.Context, binary string, baseEnv []string) (accountID string, refused bool, cause string) {
	if ctx == nil {
		ctx = context.Background()
	}
	statusCtx, cancel := context.WithTimeout(ctx, hostLoginTimeout)
	defer cancel()
	raw, refused, err := runLoginStatus(statusCtx, binary, baseEnv)
	switch {
	case refused:
		return "", true, causeStatusRefused
	case err != nil:
		return "", false, statusCause(err)
	}
	if accountID = statusAccountID(raw); accountID == "" {
		return "", false, causeStatusNoAccount
	}
	return accountID, false, ""
}

// statusAccountID hashes the organization and the address of a login status.
// Its other fields change without a change of the account: the expiry with each
// login, the paths with the host, the rest with the plan or the CLI version.
// It is empty when one of the two is missing: members of an organization have
// usage of their own, and one address can belong to several organizations.
//
// The version belongs to this rule. Raise it with every change of the rule.
func statusAccountID(raw []byte) string {
	var status struct {
		OrgID string `json:"orgId"`
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &status) != nil {
		return ""
	}
	org, email := strings.ToLower(strings.TrimSpace(status.OrgID)), strings.ToLower(strings.TrimSpace(status.Email))
	if org == "" || email == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"claude-account-v2", org, email}, "\x00")))
	return "claude-v2-" + hex.EncodeToString(sum[:])
}
