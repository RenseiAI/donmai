package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/agent"
)

const (
	codexHomePrefix       = "donmai-codex-home-"
	codexConfigFileName   = "config.toml"
	codexConfigBaseline   = "mcp_servers = {}\n"
	codexFileAuthConfig   = "cli_auth_credentials_store = \"file\"\n"
	codexHomeMode         = 0o700
	codexConfigMode       = 0o600
	codexMCPConfigKeyPath = "mcp_servers"
	codexAuthFileName     = "auth.json"

	// codexGatewayProviderID is the neutral model-provider id the private
	// config names when a session's endpoint binding carries a base URL.
	// codexGatewayEnvKey is the only credential the provider block reads;
	// the session key is projected onto it at spawn time.
	codexGatewayProviderID = "donmai-gateway"
	codexGatewayEnvKey     = "AI_GATEWAY_API_KEY"
)

// codexConfigBoundary is a process-owned user-config layer. Codex app-server
// only permits config/batchWrite against its own user config.toml, so each
// Provider receives a private CODEX_HOME instead of ever targeting the
// operator's persistent config.
type codexConfigBoundary struct {
	home       string
	parent     string
	parentInfo os.FileInfo
	configPath string
	authPath   string
	// hostAuthPath/hostAuthInfo pin the regular host credential file that
	// authPath hard-links at the selected headless spawn boundary. In-place
	// file-backed refreshes remain coherent without copying the credential or
	// admitting the host's config.toml.
	hostAuthPath string
	hostAuthInfo os.FileInfo
	// pluginCacheDir is set only by enablePluginCacheReuse (plugin_cache.go).
	// Its zero value ("") means cache reuse was never opted into for this
	// boundary, and remove() skips the harvest step entirely — the default
	// for every construction path and test that predates this field.
	pluginCacheDir string
	// stopWriter joins the headless app-server before retention is decided or
	// any files are removed. Stream closure alone does not imply process exit.
	stopWriter func() error
	cleanup    sync.Once
	cleanupErr error
}

func newCodexConfigBoundary(tempDir string, fileAuth bool) (*codexConfigBoundary, error) {
	authMode := ""
	if fileAuth {
		authMode = "file"
	}
	return newCodexConfigBoundaryWithAuthMode(tempDir, authMode)
}

// newCodexConfigBoundaryWithAuthMode builds the private user layer while
// preserving the host's explicit credential-store selection. It copies only
// the one non-secret enum, never the host config or any credential bytes.
func newCodexConfigBoundaryWithAuthMode(tempDir, authMode string) (*codexConfigBoundary, error) {
	authMode = strings.ToLower(strings.TrimSpace(authMode))
	switch authMode {
	case "", "file", "keyring", "auto":
	default:
		return nil, fmt.Errorf("unsupported Codex credential store %q", authMode)
	}
	parent := tempDir
	if parent == "" {
		parent = os.TempDir()
	}
	parent, err := filepath.Abs(parent)
	if err != nil {
		return nil, fmt.Errorf("resolve isolated Codex parent: %w", err)
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, fmt.Errorf("resolve isolated Codex parent links: %w", err)
	}
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return nil, fmt.Errorf("inspect isolated Codex parent: %w", err)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return nil, errors.New("isolated Codex parent must be a non-symlink directory")
	}

	home, err := os.MkdirTemp(parent, codexHomePrefix)
	if err != nil {
		return nil, fmt.Errorf("create isolated Codex home: %w", err)
	}
	b := &codexConfigBoundary{
		home:       home,
		parent:     parent,
		parentInfo: parentInfo,
		configPath: filepath.Join(home, codexConfigFileName),
	}
	keep := false
	defer func() {
		if !keep {
			_ = b.remove()
		}
	}()

	if err := os.Chmod(home, codexHomeMode); err != nil {
		return nil, fmt.Errorf("secure isolated Codex home: %w", err)
	}
	if err := rejectSymlink(home, true); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(b.configPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, codexConfigMode)
	if err != nil {
		return nil, fmt.Errorf("create isolated Codex config: %w", err)
	}
	baseline := codexConfigBaseline
	if authMode != "" {
		// Pin the selected store before process initialization. File credential
		// bytes are linked separately, only on the selected Spawn/Resume path.
		baseline = "cli_auth_credentials_store = " + fmt.Sprintf("%q", authMode) + "\n" + baseline
	}
	if _, err := f.WriteString(baseline); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("initialize isolated Codex config: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close isolated Codex config: %w", err)
	}
	if err := os.Chmod(b.configPath, codexConfigMode); err != nil {
		return nil, fmt.Errorf("secure isolated Codex config: %w", err)
	}
	if err := rejectSymlink(b.configPath, false); err != nil {
		return nil, err
	}
	// Record this process as home's owner so a later orphan sweep (see
	// orphan_sweep.go), possibly running in a fresh daemon after this one is
	// long gone, can tell a live session apart from an orphan without
	// guessing from directory age alone. Best-effort — see
	// writeDonmaiOwnerManifest's doc comment.
	writeDonmaiOwnerManifest(home)
	keep = true
	return b, nil
}

// DefaultCodexHome reports the default Codex config directory the quota
// probe reads: the operator's CODEX_HOME, or ~/.codex under the host home.
// An empty value means the default login has no readable home; a non-empty
// value is always absolute.
func DefaultCodexHome() string {
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		codexHome = filepath.Join(userHome, ".codex")
	}
	if !filepath.IsAbs(codexHome) {
		return ""
	}
	return filepath.Clean(codexHome)
}

// resolveHostSessionAuthFile returns the auth.json used by a normal Codex CLI
// invocation on this host. It intentionally resolves only the path; credential
// contents never enter Donmai memory or logs.
func resolveHostSessionAuthFile() (string, error) {
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve host Codex home: %w", err)
		}
		codexHome = filepath.Join(userHome, ".codex")
	}
	if !filepath.IsAbs(codexHome) {
		return "", errors.New("host CODEX_HOME must be absolute")
	}
	return filepath.Join(codexHome, codexAuthFileName), nil
}

// explicitHostSessionAuthFile resolves an explicit source home's auth.json
// without consulting the default host home. The result must still be
// projected through linkHostSessionAuth so mode, inode and symlink checks
// apply. It carries no credential bytes and never names the default home.
func explicitHostSessionAuthFile(sourceHome string) (string, error) {
	if !filepath.IsAbs(sourceHome) {
		return "", errors.New("explicit Codex source home must be absolute")
	}
	// Filesystem-resolve the source directory before joining auth.json.
	// Cleaning first would drop a symlink component and ".." before
	// the kernel resolves them (for example a "current" symlink inside
	// "/profiles" pointing elsewhere), selecting a different home's
	// credential when both homes hold valid auth files. EvalSymlinks
	// follows the same resolution the kernel applies, so the probe
	// projects exactly the selected login. Only the directory is
	// resolved: the auth.json name itself stays lexical so a symlinked
	// credential file still reaches linkHostSessionAuth as a symlink and
	// is rejected there.
	resolvedDir, err := filepath.EvalSymlinks(sourceHome)
	if err != nil {
		return "", fmt.Errorf("resolve explicit Codex source home: %w", err)
	}
	resolvedDir = filepath.Clean(resolvedDir)
	if !filepath.IsAbs(resolvedDir) {
		return "", errors.New("explicit Codex source home must be absolute")
	}
	return filepath.Join(resolvedDir, codexAuthFileName), nil
}

// linkHostSessionAuth projects exactly the host login into the private Codex
// home. A hard link is deliberate: unlike a copy it keeps refresh-token writes
// coherent, and unlike reusing the host CODEX_HOME it does not expose ambient
// MCP/project configuration. Cleanup removes only the private directory entry.
func (b *codexConfigBoundary) linkHostSessionAuth(hostAuthFile string) error {
	hostAuthFile = filepath.Clean(hostAuthFile)
	if !filepath.IsAbs(hostAuthFile) {
		return errors.New("host Codex auth file must be absolute")
	}
	if b.authPath != "" {
		if hostAuthFile != b.hostAuthPath {
			return errors.New("host Codex auth path changed")
		}
		return b.validate()
	}
	originalInfo, err := os.Lstat(hostAuthFile)
	if err != nil {
		return fmt.Errorf("inspect host Codex auth file: %w", err)
	}
	if originalInfo.Mode()&os.ModeSymlink != 0 || !originalInfo.Mode().IsRegular() {
		return errors.New("host Codex auth file must be a regular non-symlink file")
	}
	if originalInfo.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("host Codex auth file mode is %04o, must not grant group or other access", originalInfo.Mode().Perm())
	}
	resolved, err := filepath.EvalSymlinks(hostAuthFile)
	if err != nil {
		return fmt.Errorf("resolve host Codex auth file: %w", err)
	}
	resolvedInfo, err := os.Lstat(resolved)
	if err != nil {
		return fmt.Errorf("inspect resolved host Codex auth file: %w", err)
	}
	if resolvedInfo.Mode()&os.ModeSymlink != 0 || !resolvedInfo.Mode().IsRegular() {
		return errors.New("resolved host Codex auth file must be a regular file")
	}
	if resolvedInfo.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("resolved host Codex auth file mode is %04o, must not grant group or other access", resolvedInfo.Mode().Perm())
	}

	authPath := filepath.Join(b.home, codexAuthFileName)
	if err := os.Link(resolved, authPath); err != nil {
		return fmt.Errorf("link host Codex auth into isolated home (paths must share a filesystem): %w", err)
	}
	linkedInfo, err := os.Lstat(authPath)
	if err != nil {
		return errors.Join(fmt.Errorf("inspect isolated Codex auth link: %w", err), removeAuthLink(authPath))
	}
	if linkedInfo.Mode()&os.ModeSymlink != 0 || !linkedInfo.Mode().IsRegular() || !os.SameFile(resolvedInfo, linkedInfo) {
		return errors.Join(errors.New("isolated Codex auth is not the pinned host credential file"), removeAuthLink(authPath))
	}
	b.authPath = authPath
	b.hostAuthPath = resolved
	b.hostAuthInfo = resolvedInfo
	return nil
}

func removeAuthLink(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove incomplete isolated Codex auth link: %w", err)
	}
	return nil
}

// gatewayBinding resolves the session's gateway route from its endpoint
// binding: a non-empty base URL on the Responses wire protocol. It returns
// the base URL with the session key selected for the gateway env name — the
// binding's own cell key beats the session layer — or ok=false when the
// binding carries no base URL and today's config applies. A base URL on any
// other protocol, or a routed cell without a key, fails loudly rather than
// silently spawning against the default endpoint. The model still travels
// through thread/start (resolveModel); the provider id here only names the
// block.
//
// A malformed provider-header declaration (agent.ProviderHTTPHeadersEnv)
// refuses every session here, routed or not, before any side effect.
func gatewayBinding(spec agent.Spec) (baseURL, key string, ok bool, err error) {
	if _, err := agent.ProviderHTTPHeadersFromEnv(spec.Env); err != nil {
		return "", "", false, fmt.Errorf("codex: %w", err)
	}
	ep := spec.Endpoint
	if ep == nil || strings.TrimSpace(ep.BaseURL) == "" {
		return "", "", false, nil
	}
	if ep.Protocol != agent.ProtoOpenAIResponses {
		return "", "", false, fmt.Errorf("codex: endpoint base URL requires the Responses wire protocol, got %q", ep.Protocol)
	}
	if err := agent.ValidateEndpointBindingBaseURL(ep.BaseURL); err != nil {
		return "", "", false, fmt.Errorf("codex: invalid endpoint base URL: %w", err)
	}
	key = ""
	if ep.Env != nil {
		key = strings.TrimSpace(ep.Env[codexGatewayEnvKey])
	}
	if key == "" && spec.Env != nil {
		key = strings.TrimSpace(spec.Env[codexGatewayEnvKey])
	}
	if key == "" {
		return "", "", false, fmt.Errorf("codex: endpoint base URL requires a key on %s", codexGatewayEnvKey)
	}
	return strings.TrimSpace(ep.BaseURL), key, true, nil
}

// appendGatewayProviderBlock writes the neutral model-provider block into
// the boundary's private config.toml and returns the session env with the
// binding-selected key projected onto the gateway env name, so the
// app-server/PTY child authenticates to the routed endpoint with the cell's
// own credential. Idempotent: a boundary already carrying the provider id
// leaves the config untouched (the env projection still applies).
func (b *codexConfigBoundary) appendGatewayProviderBlock(baseURL, key string, specEnv map[string]string) (map[string]string, error) {
	if b == nil {
		return nil, errors.New("isolated Codex config boundary is missing")
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("codex: gateway provider block requires a key on %s", codexGatewayEnvKey)
	}
	body, err := os.ReadFile(b.configPath) //nolint:gosec // provider-owned isolated config path
	if err != nil {
		return nil, fmt.Errorf("read isolated Codex config: %w", err)
	}
	if strings.Contains(string(body), codexGatewayProviderID) {
		return projectGatewayKey(specEnv, key), b.validate()
	}
	headers, err := gatewayHTTPHeadersLine(specEnv)
	if err != nil {
		return nil, err
	}
	block := "model_provider = " + tomlBasicString(codexGatewayProviderID) + "\n" +
		"[model_providers." + codexGatewayProviderID + "]\n" +
		"name = " + tomlBasicString(codexGatewayProviderID) + "\n" +
		"base_url = " + tomlBasicString(baseURL) + "\n" +
		"env_key = " + tomlBasicString(codexGatewayEnvKey) + "\n" +
		"wire_api = \"responses\"\n" + headers
	f, err := os.OpenFile(b.configPath, os.O_WRONLY|os.O_APPEND, codexConfigMode)
	if err != nil {
		return nil, fmt.Errorf("append gateway provider block: %w", err)
	}
	if _, err := f.WriteString(block); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("append gateway provider block: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close isolated Codex config: %w", err)
	}
	if err := os.Chmod(b.configPath, codexConfigMode); err != nil {
		return nil, fmt.Errorf("secure isolated Codex config: %w", err)
	}
	return projectGatewayKey(specEnv, key), b.validate()
}

// gatewayHTTPHeadersLine renders the session's declared provider headers
// (agent.ProviderHTTPHeadersEnv) as the provider block's http_headers inline
// table: codex sends those literal values on every request to the provider.
// No declaration renders nothing, so the block stays byte-identical.
func gatewayHTTPHeadersLine(specEnv map[string]string) (string, error) {
	headers, err := agent.ProviderHTTPHeadersFromEnv(specEnv)
	if err != nil || len(headers) == 0 {
		return "", err
	}
	pairs := make([]string, 0, len(headers))
	for _, h := range headers {
		pairs = append(pairs, tomlBasicString(h.Name)+" = "+tomlBasicString(h.Value))
	}
	return "http_headers = { " + strings.Join(pairs, ", ") + " }\n", nil
}

// appendUntrustedProjects records each dir as an untrusted project in the
// boundary's private config.toml, in the table form codex itself writes when
// a project's trust is decided:
//
//	[projects."<dir>"]
//	trust_level = "untrusted"
//
// A dir that already has a table keeps it, so a Resume on the same working
// directory writes nothing. Codex reads the user config again for each
// request, and its own config/batchWrite keeps these tables (both measured
// against codex-cli 0.164.0). The tables go at the end of the file, after the
// one top-level-key block this boundary appends (the gateway provider
// block, written earlier in the same spawn).
func (b *codexConfigBoundary) appendUntrustedProjects(dirs []string) error {
	if b == nil {
		return errors.New("isolated Codex config boundary is missing")
	}
	body, err := os.ReadFile(b.configPath) //nolint:gosec // provider-owned isolated config path
	if err != nil {
		return fmt.Errorf("read isolated Codex config: %w", err)
	}
	present := string(body)
	var block strings.Builder
	for _, dir := range dirs {
		header := "[projects." + tomlBasicString(dir) + "]\n"
		if strings.Contains(present, header) || strings.Contains(block.String(), header) {
			continue
		}
		block.WriteString("\n" + header + "trust_level = " + tomlBasicString(codexTrustLevelUntrusted) + "\n")
	}
	if block.Len() == 0 {
		return b.validate()
	}
	f, err := os.OpenFile(b.configPath, os.O_WRONLY|os.O_APPEND, codexConfigMode)
	if err != nil {
		return fmt.Errorf("record untrusted project: %w", err)
	}
	if _, err := f.WriteString(block.String()); err != nil {
		_ = f.Close()
		return fmt.Errorf("record untrusted project: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close isolated Codex config: %w", err)
	}
	if err := os.Chmod(b.configPath, codexConfigMode); err != nil {
		return fmt.Errorf("secure isolated Codex config: %w", err)
	}
	return b.validate()
}

// projectGatewayKey returns the session env with the binding-selected key
// projected onto the gateway env name, so the child authenticates to the
// routed endpoint with the cell's own credential even when the session
// layer carries a different value under the same name.
func projectGatewayKey(specEnv map[string]string, key string) map[string]string {
	env := map[string]string{}
	for k, v := range specEnv {
		env[k] = v
	}
	env[codexGatewayEnvKey] = key
	return env
}

func rejectSymlink(path string, wantDir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect isolated Codex path: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("isolated Codex path must not be a symlink")
	}
	if wantDir && !info.IsDir() {
		return errors.New("isolated Codex home is not a directory")
	}
	if !wantDir && !info.Mode().IsRegular() {
		return errors.New("isolated Codex config is not a regular file")
	}
	return nil
}

func (b *codexConfigBoundary) validate() error {
	if b == nil {
		return errors.New("isolated Codex config boundary is missing")
	}
	if err := b.validateParent(); err != nil {
		return err
	}
	if err := rejectSymlink(b.home, true); err != nil {
		return err
	}
	if err := rejectSymlink(b.configPath, false); err != nil {
		return err
	}
	homeInfo, err := os.Stat(b.home)
	if err != nil {
		return fmt.Errorf("stat isolated Codex home: %w", err)
	}
	if homeInfo.Mode().Perm() != codexHomeMode {
		return fmt.Errorf("isolated Codex home mode is %04o, want %04o", homeInfo.Mode().Perm(), codexHomeMode)
	}
	configInfo, err := os.Stat(b.configPath)
	if err != nil {
		return fmt.Errorf("stat isolated Codex config: %w", err)
	}
	if configInfo.Mode().Perm() != codexConfigMode {
		return fmt.Errorf("isolated Codex config mode is %04o, want %04o", configInfo.Mode().Perm(), codexConfigMode)
	}
	if b.authPath != "" {
		if b.hostAuthPath == "" || b.hostAuthInfo == nil {
			return errors.New("isolated Codex host auth identity is missing")
		}
		linkedInfo, err := os.Lstat(b.authPath)
		if err != nil {
			return fmt.Errorf("inspect isolated Codex auth: %w", err)
		}
		if linkedInfo.Mode()&os.ModeSymlink != 0 || !linkedInfo.Mode().IsRegular() {
			return errors.New("isolated Codex auth must remain a regular non-symlink file")
		}
		if linkedInfo.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("isolated Codex auth mode is %04o, must not grant group or other access", linkedInfo.Mode().Perm())
		}
		currentHostInfo, err := os.Lstat(b.hostAuthPath)
		if err != nil {
			return fmt.Errorf("inspect pinned host Codex auth: %w", err)
		}
		if currentHostInfo.Mode()&os.ModeSymlink != 0 || !currentHostInfo.Mode().IsRegular() ||
			!os.SameFile(b.hostAuthInfo, currentHostInfo) || !os.SameFile(currentHostInfo, linkedInfo) {
			return errors.New("host Codex auth identity changed")
		}
	}
	return nil
}

func (b *codexConfigBoundary) validateParent() error {
	if b.parent == "" || b.parentInfo == nil {
		return errors.New("isolated Codex parent identity is missing")
	}
	current, err := os.Lstat(b.parent)
	if err != nil {
		return fmt.Errorf("inspect isolated Codex parent: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(b.parentInfo, current) {
		return errors.New("isolated Codex parent identity changed")
	}
	return nil
}

func (b *codexConfigBoundary) remove() error {
	if b == nil || b.home == "" {
		return nil
	}
	b.cleanup.Do(func() {
		clean := filepath.Clean(b.home)
		parent := filepath.Clean(filepath.Dir(clean))
		if parent != b.parent || !strings.HasPrefix(filepath.Base(clean), codexHomePrefix) {
			b.cleanupErr = errors.New("refusing to remove unowned Codex home")
			return
		}
		if err := b.validateParent(); err != nil {
			b.cleanupErr = fmt.Errorf("refusing to remove Codex home: %w", err)
			return
		}
		if b.stopWriter != nil {
			if err := b.stopWriter(); err != nil {
				b.cleanupErr = fmt.Errorf("stop isolated Codex writers: %w", err)
				return
			}
		}
		// The live MCP gateway fallback bearer is never resume state: drop it
		// before the retention decision so a retained home keeps no copy.
		if err := os.Remove(filepath.Join(clean, codexMCPGatewayFallbackFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			b.cleanupErr = fmt.Errorf("remove MCP gateway fallback bearer: %w", err)
			return
		}
		// A persisted rollout is Codex's resume key. This cleanup path is the
		// normal lifecycle owner, so it must enforce the same retention rule as
		// the post-crash orphan sweep: process termination is never authority to
		// delete resumable conversation state.
		//
		// Retention takes the sweep's ACTION as well as its predicate. For a
		// home holding session state, declaredDeletableEntries names exactly one
		// deletable entry — cache/, donmai's own staging copy — and the sweep
		// harvests it and then removes it. Doing anything else here would leave
		// a resumable home in a shape no sweep ever produces, and would strand
		// the one subtree that is reclaimable by construction.
		if hasResumableSessionState(clean) {
			b.harvestPluginCache()
			if err := os.RemoveAll(filepath.Join(clean, codexPluginCacheSubdir)); err != nil {
				b.cleanupErr = fmt.Errorf("remove isolated Codex plugin cache: %w", err)
			}
			// Credentials are deleted at session end and never retained
			// (ADR-2026-11-23, 2026-12-17 amendment): the auth link is the
			// host login's own file, so removing this directory entry costs
			// the host nothing, and a later native resume links the login
			// again into its own fresh home.
			if err := os.Remove(filepath.Join(clean, codexAuthFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
				b.cleanupErr = errors.Join(b.cleanupErr, fmt.Errorf("remove isolated Codex auth link: %w", err))
			}
			return
		}
		// Harvest whatever this session's own cache/ subtree fetched that the
		// host-level cache did not already have, so the NEXT session skips
		// that fetch too. Best-effort and skipped entirely when
		// enablePluginCacheReuse was never called (pluginCacheDir == "").
		b.harvestPluginCache()
		// os.RemoveAll removes a symlink itself rather than following it. The
		// path is nevertheless Lstat-validated before process start, and its
		// 0700 mode prevents other users from replacing children.
		if err := os.RemoveAll(clean); err != nil {
			b.cleanupErr = fmt.Errorf("remove isolated Codex home: %w", err)
		}
	})
	return b.cleanupErr
}

// hasResumableSessionState reports whether home holds native Codex session
// state — the sessions/ subtree that carries rollout files, and with them the
// only thing a `codex resume` can be pointed at.
//
// It is deliberately the orphan sweep's own predicate rather than a narrower
// "is there a rollout-*.jsonl" test: a lifecycle cleanup must never be less
// protective than a post-crash sweep, and the sweep is conservative on purpose
// (see declaredDeletableEntries). An unreadable directory answers TRUE for the
// same reason: "I could not tell" and "there is nothing to keep" are different
// facts, and only one of them may authorize a delete.
func hasResumableSessionState(home string) bool {
	hasState, err := dirHasEntries(filepath.Join(home, codexSessionStateSubdir))
	return err != nil || hasState
}

func sameResolvedPath(a, b string) bool {
	resolvedA, errA := filepath.EvalSymlinks(a)
	resolvedB, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return filepath.Clean(resolvedA) == filepath.Clean(resolvedB)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}
