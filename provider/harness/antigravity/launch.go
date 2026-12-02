package antigravity

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
)

// DefaultProgram is the program name looked up on PATH when no path is
// configured.
const DefaultProgram = "agy"

// allowedProgramNames are the only basenames the adapter launches. The
// program is the user's own install, run as found: a different name means
// something other than the program (a wrapper, a shim, a renamed copy).
var allowedProgramNames = []string{"agy", "antigravity"}

// LogFileName is the name of the program's protocol log inside the session
// state directory. The adapter passes it with --log-file so the program's
// log lands beside the session and the adapter never needs the program's
// own log folder.
const LogFileName = "agy-acp.log"

// Documented flags of `agy acp` that this adapter passes. It passes no
// other flag.
const (
	subcommandACP              = "acp"
	flagLogFile                = "--log-file"
	flagDangerouslySkipPermits = "--dangerously-skip-permissions"
)

// hostSignInStrippedEnv are removed from the child environment on host
// sign-in, so an ambient key or cloud setting never silently replaces the
// sign-in the user made with the program.
var hostSignInStrippedEnv = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION",
	"GOOGLE_GENAI_USE_VERTEXAI",
}

// The explicit session environment (agent.Spec.Env) is checked against a
// refusal list rather than an allow-list: it carries runner-owned and
// work-item variables this package cannot enumerate, while the variables
// that move a sign-in, relocate the program's configuration or inject code
// into it form a small set of known names and families. Inherited values
// pass through unchanged: the process the runner runs in supplies the home
// and configuration locations, and a person working over a remote shell
// really is remote. The refusal is for the runner's own layer, which is
// where an environment trick would come from.

// refusedExplicitEnv are refused by exact name.
var refusedExplicitEnv = []string{
	// home and profile locations: pointing one elsewhere selects another
	// cached sign-in.
	"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "HOMEDRIVE", "HOMEPATH",
	// configuration locations of the program and of cloud tooling.
	"CLOUDSDK_CONFIG", "GEMINI_HOME",
	// code injection into the program or its runtime.
	"NODE_OPTIONS", "NODE_PATH",
	// where the program believes it runs.
	"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY",
}

// refusedExplicitEnvPrefixes are refused by family.
var refusedExplicitEnvPrefixes = []string{
	"XDG_",  // configuration, data, state and cache locations
	"LD_",   // dynamic loader injection
	"DYLD_", // dynamic loader injection
	"AGY_",  // the program's own variables
	"CLOUDSDK_",
}

// refusedOnHostSignIn are refused only on host sign-in, where a credential
// file would replace the user's own sign-in.
var refusedOnHostSignIn = []string{"GOOGLE_APPLICATION_CREDENTIALS"}

// EnvironmentRefusedError reports a session environment variable this
// adapter refuses to pass to the program. It names the variable, never its
// value.
type EnvironmentRefusedError struct {
	Variable string
	Reason   string
}

func (e *EnvironmentRefusedError) Error() string {
	return fmt.Sprintf("antigravity: the session environment sets %s, which %s; refused", e.Variable, e.Reason)
}

// fileSystem is every file-system operation the adapter performs. It exists
// so tests can record each path the adapter touches; production uses
// osFileSystem.
type fileSystem interface {
	LookPath(file string) (string, error)
	EvalSymlinks(path string) (string, error)
	Stat(name string) (fs.FileInfo, error)
	MkdirAll(path string, perm fs.FileMode) error
	ReadFile(root, rel string) ([]byte, error)
}

// maxReadBytes bounds one file read served to the program, so the answer
// fits in one protocol message.
const maxReadBytes = acp.DefaultMaxMessageBytes / 2

type osFileSystem struct{}

func (osFileSystem) LookPath(file string) (string, error)     { return exec.LookPath(file) }
func (osFileSystem) EvalSymlinks(path string) (string, error) { return filepath.EvalSymlinks(path) }
func (osFileSystem) Stat(name string) (fs.FileInfo, error) {
	return os.Stat(name)
}
func (osFileSystem) MkdirAll(path string, perm fs.FileMode) error { return os.MkdirAll(path, perm) }

// ReadFile reads at most maxReadBytes+1 bytes of rel inside root through
// os.Root, so a symbolic link cannot lead outside root.
func (osFileSystem) ReadFile(root, rel string) ([]byte, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxReadBytes+1))
}

// program is the installed program, resolved once at construction.
type program struct {
	// path is where it was found: the configured absolute path or the
	// PATH entry. Its basename is checked and passed as argv[0].
	path string
	// resolved is path with every symbolic link evaluated: the file that is
	// executed. A link or wrapper named agy elsewhere is the user's own
	// installation choice; it is accepted and its target recorded.
	resolved string
}

// resolveProgram finds the user's installed program: the configured path,
// which must be absolute, else DefaultProgram on PATH, which must land in an
// absolute directory. It checks the name and that the target is a regular
// file; it never runs, copies or changes the program.
func resolveProgram(fsys fileSystem, configured string) (program, error) {
	path := configured
	if path == "" {
		found, err := fsys.LookPath(DefaultProgram)
		if err != nil {
			return program{}, fmt.Errorf("%w: %q not found on PATH in an absolute directory (install the program and sign in by running it once): %w",
				agent.ErrProviderUnavailable, DefaultProgram, err)
		}
		path = found
	}
	if !filepath.IsAbs(path) {
		return program{}, fmt.Errorf("%w: program path %q is not absolute; a relative path would resolve against the session's working directory",
			agent.ErrProviderUnavailable, path)
	}
	path = filepath.Clean(path)
	if !allowedProgramName(path) {
		return program{}, fmt.Errorf("%w: program %q is not named %s; only the installed program is launched, never a renamed copy",
			agent.ErrProviderUnavailable, path, strings.Join(allowedProgramNames, " or "))
	}
	resolved, err := fsys.EvalSymlinks(path)
	if err != nil {
		return program{}, fmt.Errorf("%w: program %q: %w", agent.ErrProviderUnavailable, path, err)
	}
	info, err := fsys.Stat(resolved)
	if err != nil {
		return program{}, fmt.Errorf("%w: program %q: %w", agent.ErrProviderUnavailable, path, err)
	}
	if !info.Mode().IsRegular() {
		return program{}, fmt.Errorf("%w: program %q is not a regular file", agent.ErrProviderUnavailable, path)
	}
	return program{path: path, resolved: resolved}, nil
}

// within reports whether path is dir or inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// checkOutsideWorkspace refuses a program that lives in the session's
// working directory, which the session itself edits.
func (p program) checkOutsideWorkspace(cwd string) error {
	realCwd := cwd
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		realCwd = r
	}
	for _, path := range []string{p.path, p.resolved} {
		for _, dir := range []string{cwd, realCwd} {
			if within(dir, path) {
				return fmt.Errorf("the program %q is inside the session working directory; only the installed program outside it is launched", path)
			}
		}
	}
	return nil
}

func allowedProgramName(path string) bool {
	base := filepath.Base(path)
	if runtime.GOOS == "windows" {
		base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	}
	for _, name := range allowedProgramNames {
		if base == name {
			return true
		}
	}
	return false
}

// launchArgs returns the program arguments for one session. The bypass flag
// is added only when the session's effective tool approval level is bypass;
// nothing else in the spec can add it.
func launchArgs(logFile string, spec agent.Spec) []string {
	args := []string{subcommandACP, flagLogFile, logFile}
	if skipsPermissions(spec) {
		args = append(args, flagDangerouslySkipPermits)
	}
	return args
}

// skipsPermissions reports whether the session's resolved policy is the
// bypass level. An absent policy is not bypass.
func skipsPermissions(spec agent.Spec) bool {
	return spec.ExecutionSecurity != nil && spec.ExecutionSecurity.Levels.ToolApproval == agent.ToolApprovalBypass
}

// sessionLogFile is the program's log path for the session: the runner's
// state directory inside the session's working directory.
func sessionLogFile(cwd string) string {
	return filepath.Join(cwd, harnessstate.RunnerStateDir, LogFileName)
}

// loginType is how the program is signed in for a session.
type loginType string

const (
	// loginHost is the user's own sign-in, made by running the program.
	loginHost loginType = "host"
	// loginOwnKey is a key the session's credential environment carries.
	loginOwnKey loginType = "own-key"
)

func loginTypeFor(mode agent.AuthMode) (loginType, error) {
	switch mode {
	case "", agent.AuthHostSession:
		return loginHost, nil
	case agent.AuthBYOK, agent.AuthMetered:
		return loginOwnKey, nil
	default:
		return "", fmt.Errorf("auth mode %q is not offered by this harness", mode)
	}
}

// childEnv composes the program's environment: the session's environment
// as given (inherited environment filtered as for every harness, then the
// spec's explicit layer), minus the host sign-in strip list on host sign-in.
// The adapter sets no variable of its own. It returns the names it removed.
func childEnv(parent []string, spec agent.Spec, login loginType) (env, removed []string, err error) {
	keys := make([]string, 0, len(spec.Env))
	for key := range spec.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if refusal := refuseExplicit(key, spec.Env[key], spec.Cwd, login); refusal != nil {
			return nil, nil, refusal
		}
	}
	composed := runtimeenv.ComposeChildEnv(parent, spec.Env)
	if login != loginHost {
		return composed, nil, nil
	}
	strip := map[string]bool{}
	for _, key := range hostSignInStrippedEnv {
		strip[key] = true
	}
	seen := map[string]bool{}
	out := composed[:0:0]
	for _, entry := range composed {
		key, _, _ := strings.Cut(entry, "=")
		if strip[key] {
			seen[key] = true
			continue
		}
		out = append(out, entry)
	}
	for key := range seen {
		removed = append(removed, key)
	}
	sort.Strings(removed)
	return out, removed, nil
}

// refuseExplicit checks one explicit session variable. PATH is allowed,
// because it carries the toolchains the session's own tools need and the
// program itself is already resolved to an absolute path; but every entry
// must be absolute and outside the session working directory, so a file the
// session writes can never stand in for the program's runtime or helpers.
func refuseExplicit(key, value, cwd string, login loginType) *EnvironmentRefusedError {
	upper := strings.ToUpper(key)
	for _, k := range refusedExplicitEnv {
		if upper == k {
			return &EnvironmentRefusedError{Variable: key, Reason: "moves where the program keeps its sign-in or configuration, injects code, or changes where it believes it runs"}
		}
	}
	for _, p := range refusedExplicitEnvPrefixes {
		if strings.HasPrefix(upper, p) {
			return &EnvironmentRefusedError{Variable: key, Reason: "moves the program's configuration or injects code into it"}
		}
	}
	if login == loginHost {
		for _, k := range refusedOnHostSignIn {
			if upper == k {
				return &EnvironmentRefusedError{Variable: key, Reason: "would replace the user's own sign-in"}
			}
		}
	}
	if upper == "PATH" {
		for _, dir := range filepath.SplitList(value) {
			if dir == "" || !filepath.IsAbs(dir) || (cwd != "" && within(cwd, dir)) {
				return &EnvironmentRefusedError{Variable: key, Reason: "has an entry that is relative or inside the session working directory"}
			}
		}
	}
	return nil
}

// errOutsideWorkspace is the answer to a file read outside the session's
// working directory.
var errOutsideWorkspace = errors.New("path is outside the session workspace")
