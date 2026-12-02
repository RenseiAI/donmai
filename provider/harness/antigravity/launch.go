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

// refusedExplicitEnv are variables a session's explicit environment may
// not carry to this program: each changes where the program keeps its
// sign-in or makes it believe it runs somewhere it does not. Inherited
// values pass through unchanged (a person working over a remote shell
// really is remote); the refusal is for the runner's own layer, which is
// where an environment trick would come from.
var refusedExplicitEnv = []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "GEMINI_HOME"}

// refusedExplicitEnvPrefixes are refused like refusedExplicitEnv.
var refusedExplicitEnvPrefixes = []string{"AGY_"}

// fileSystem is every file-system operation the adapter performs. It exists
// so tests can record each path the adapter touches; production uses
// osFileSystem.
type fileSystem interface {
	LookPath(file string) (string, error)
	Stat(name string) (fs.FileInfo, error)
	MkdirAll(path string, perm fs.FileMode) error
	ReadFile(root, rel string) ([]byte, error)
}

// maxReadBytes bounds one file read served to the program, so the answer
// fits in one protocol message.
const maxReadBytes = acp.DefaultMaxMessageBytes / 2

type osFileSystem struct{}

func (osFileSystem) LookPath(file string) (string, error) { return exec.LookPath(file) }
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

// resolveProgram finds the user's installed program: the configured path,
// else DefaultProgram on PATH. It checks only the name and that the path
// is a regular file; it never runs, copies or changes the program.
func resolveProgram(fsys fileSystem, configured string) (string, error) {
	path := configured
	if path == "" {
		found, err := fsys.LookPath(DefaultProgram)
		if err != nil {
			return "", fmt.Errorf("%w: %q not found on PATH (install the program and sign in by running it once): %w",
				agent.ErrProviderUnavailable, DefaultProgram, err)
		}
		path = found
	}
	if !allowedProgramName(path) {
		return "", fmt.Errorf("%w: program %q is not named %s; only the installed program is launched, never a wrapper or a renamed copy",
			agent.ErrProviderUnavailable, path, strings.Join(allowedProgramNames, " or "))
	}
	info, err := fsys.Stat(path)
	if err != nil {
		return "", fmt.Errorf("%w: program %q: %w", agent.ErrProviderUnavailable, path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: program %q is not a regular file", agent.ErrProviderUnavailable, path)
	}
	return path, nil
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
	for key := range spec.Env {
		if refusedExplicitKey(key) {
			return nil, nil, fmt.Errorf("session environment sets %s, which changes where the program keeps its sign-in or where it believes it runs; refused", key)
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

func refusedExplicitKey(key string) bool {
	for _, k := range refusedExplicitEnv {
		if key == k {
			return true
		}
	}
	for _, p := range refusedExplicitEnvPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// errOutsideWorkspace is the answer to a file read outside the session's
// working directory.
var errOutsideWorkspace = errors.New("path is outside the session workspace")
