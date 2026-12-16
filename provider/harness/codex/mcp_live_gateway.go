package codex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/agent"
)

const (
	// mcpGatewayTokenFileEnv names the file a provisioning daemon atomically
	// refreshes with the current session bearer. The same rail drives the
	// Claude harness's headersHelper.
	mcpGatewayTokenFileEnv = "MCP_GATEWAY_TOKEN_FILE" //nolint:gosec // G101: variable name, never credential bytes.

	// codexMCPGatewayFallbackFile is the private file inside the isolated
	// CODEX_HOME that holds the launch bearer the helper falls back to while
	// the live file is absent or empty. codexConfigBoundary.remove deletes it.
	codexMCPGatewayFallbackFile = "mcp-gateway-fallback-bearer"
)

// liveGatewayBearerSessions records, by token-file path, each interactive
// spawn whose effective-config readback kept the live header helper. A path
// is unique to one session, and the runner consumes the record once after
// spawn through KeptLiveMCPGatewayBearer.
var liveGatewayBearerSessions sync.Map

// KeptLiveMCPGatewayBearer reports, and forgets, whether the session spawned
// with tokenFile kept the live http_headers_helper. A codex that predates the
// field keeps the static header, so its session reports false and the
// bearer-expiry advisory still applies to it.
func (p *Provider) KeptLiveMCPGatewayBearer(tokenFile string) bool {
	_, kept := liveGatewayBearerSessions.LoadAndDelete(tokenFile)
	return kept
}

// shellQuote single-quotes value for a POSIX shell.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// liveGatewayHeadersHelper returns the shell helper codex runs on each MCP
// connection. It prints the live bearer from tokenFile, falling back to the
// launch bearer in fallbackPath when the live file is absent or empty.
//
// The text carries paths only, never bearer bytes: codex runs it through a
// shell whose argv any local user can read, and printf is a shell builtin so
// the bearer never reaches an argv either. Paths are embedded rather than read
// from the environment because codex may not forward the session environment
// to the helper process.
func liveGatewayHeadersHelper(tokenFile, fallbackPath string) string {
	return `token=$(cat -- ` + shellQuote(tokenFile) + ` 2>/dev/null); if [ -z "$token" ]; then token=$(cat -- ` +
		shellQuote(fallbackPath) + ` 2>/dev/null); fi; printf '{"Authorization":"Bearer %s"}\n' "$token"`
}

// liveGatewayServers rewrites the runner-authored platform gateway entry, which
// always leads the list, so its Authorization comes from the live helper
// instead of a static header. It returns the rewritten list, the launch bearer
// the fallback file must hold, and the Authorization header key it removed.
// ok is false, and servers are unchanged, whenever the shape does not qualify.
func liveGatewayServers(servers []agent.MCPServerConfig, env map[string]string, fallbackPath, goos string) (out []agent.MCPServerConfig, bearer, authKey string, ok bool) {
	tokenFile := strings.TrimSpace(env[mcpGatewayTokenFileEnv])
	if goos == "windows" || tokenFile == "" || !filepath.IsAbs(tokenFile) || filepath.Clean(tokenFile) != tokenFile {
		return servers, "", "", false
	}
	if !hasPlatformSessionMCPAuthority(servers) {
		return servers, "", "", false
	}
	gateway := servers[0]
	if _, has := agent.ProtectedRuntimeMCPHeadersHelper(gateway); has {
		return servers, "", "", false
	}
	for key, value := range gateway.Headers {
		if strings.EqualFold(key, "Authorization") && strings.HasPrefix(value, "Bearer ") {
			authKey = key
			bearer = strings.TrimSpace(strings.TrimPrefix(value, "Bearer "))
			break
		}
	}
	if authKey == "" || bearer == "" {
		return servers, "", "", false
	}
	headers := make(map[string]string, len(gateway.Headers)-1)
	for key, value := range gateway.Headers {
		if key != authKey {
			headers[key] = value
		}
	}
	gateway.Headers = headers
	if len(headers) == 0 {
		gateway.Headers = nil
	}
	gateway, err := agent.WithProtectedRuntimeMCPHeadersHelper(gateway, liveGatewayHeadersHelper(tokenFile, fallbackPath))
	if err != nil {
		return servers, "", "", false
	}
	out = append([]agent.MCPServerConfig{gateway}, servers[1:]...)
	return out, bearer, authKey, true
}

// writeGatewayFallbackBearer creates path owner-only and writes bearer to it.
// O_EXCL refuses a file that already exists at the path.
func writeGatewayFallbackBearer(path, bearer string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: path is inside the provider-owned isolated home
	if err != nil {
		return fmt.Errorf("codex: create MCP gateway fallback file: %w", err)
	}
	if _, err := f.WriteString(bearer); err != nil {
		_ = f.Close()
		return fmt.Errorf("codex: write MCP gateway fallback file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("codex: close MCP gateway fallback file: %w", err)
	}
	// The umask cannot widen 0600; Chmod keeps the contract exact anyway.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("codex: secure MCP gateway fallback file: %w", err)
	}
	return nil
}

// liveInteractiveLaunch re-renders launch's MCP override for servers and
// drops the static Authorization header variable of the gateway entry.
func liveInteractiveLaunch(launch interactiveLaunch, servers []agent.MCPServerConfig, authKey string) (interactiveLaunch, error) {
	if launch.mcpOverrideIndex <= 0 || launch.mcpOverrideIndex >= len(launch.argv) {
		return interactiveLaunch{}, errors.New("codex: interactive launch has no MCP override")
	}
	env := cloneInteractiveEnv(launch.env)
	delete(env, codexHTTPHeaderEnvName(servers[0].Name, authKey))
	override, env, err := codexCLIMCPOverride(servers, env, launch.mcpToolsApprovalMode)
	if err != nil {
		return interactiveLaunch{}, err
	}
	next := launch
	next.argv = append([]string(nil), launch.argv...)
	next.argv[launch.mcpOverrideIndex] = override
	next.env = env
	return next, nil
}

// preferLiveInteractiveGatewayHeader switches the platform gateway entry to a
// codex http_headers_helper that re-reads MCP_GATEWAY_TOKEN_FILE on each
// connection, so a session that outlives its launch bearer keeps working
// after the host refreshes the file.
//
// The switch is proved with the same effective-config readback the static
// launch must pass. A codex that predates http_headers_helper refuses or drops
// the field, the readback fails, and the caller keeps the static launch. ok is
// true only when the returned spec and launch passed that readback.
func preferLiveInteractiveGatewayHeader(
	ctx context.Context,
	opts Options,
	bin string,
	spec agent.Spec,
	launch interactiveLaunch,
	config *codexConfigBoundary,
	goos string,
) (agent.Spec, interactiveLaunch, bool) {
	fallbackPath := filepath.Join(config.home, codexMCPGatewayFallbackFile)
	servers, bearer, authKey, qualifies := liveGatewayServers(spec.MCPServers, launch.env, fallbackPath, goos)
	if !qualifies {
		return spec, launch, false
	}
	keepStatic := func(reason string) (agent.Spec, interactiveLaunch, bool) {
		_ = os.Remove(fallbackPath)
		slog.Info("codex: MCP gateway bearer stays static for this session and will not refresh", "reason", reason)
		return spec, launch, false
	}
	if err := pinProtectedMCPFileStore(config.configPath, servers); err != nil {
		return keepStatic("pin MCP OAuth store")
	}
	if err := refuseProtectedMCPStoredOAuth(config.home, servers); err != nil {
		return keepStatic("saved MCP OAuth authority")
	}
	live, err := liveInteractiveLaunch(launch, servers, authKey)
	if err != nil {
		return keepStatic("render live MCP override")
	}
	if err := writeGatewayFallbackBearer(fallbackPath, bearer); err != nil {
		return keepStatic("write fallback bearer")
	}
	liveSpec := spec
	liveSpec.MCPServers = servers
	liveSpec.Env = live.env
	if err := verifyExclusiveInteractiveMCP(ctx, opts.interactiveMCPInventoryRunner, bin, liveSpec, live, config.home); err != nil {
		return keepStatic("installed codex did not accept http_headers_helper")
	}
	liveGatewayBearerSessions.Store(strings.TrimSpace(launch.env[mcpGatewayTokenFileEnv]), struct{}{})
	return liveSpec, live, true
}
