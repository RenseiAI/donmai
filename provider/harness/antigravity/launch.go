package antigravity

import (
	"errors"
	"fmt"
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
	flagSandbox                = "--sandbox"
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

// envClass is why a session variable is refused.
type envClass string

const (
	envHome      envClass = "moves the home or profile location, which selects a cached sign-in"
	envConfig    envClass = "moves where the program or its tooling keeps configuration"
	envInjection envClass = "injects code or options into the program, its runtime or a tool it starts"
	envPlace     envClass = "changes where the program believes it runs"
)

// refusedExplicitEnv is the one list of session variables this adapter
// refuses: an entry ending in "*" is a family (a prefix).
var refusedExplicitEnv = []struct {
	name  string
	class envClass
}{
	{"HOME", envHome},
	{"USERPROFILE", envHome},
	{"APPDATA", envHome},
	{"LOCALAPPDATA", envHome},
	{"HOMEDRIVE", envHome},
	{"HOMEPATH", envHome},

	{"XDG_*", envConfig},
	{"CLOUDSDK_*", envConfig},
	{"GEMINI_HOME", envConfig},
	{"AGY_*", envConfig},
	{"GIT_CONFIG*", envConfig},

	{"NODE_OPTIONS", envInjection},
	{"NODE_PATH", envInjection},
	{"BUN_OPTIONS", envInjection},
	{"DENO_*", envInjection},
	{"PYTHONPATH", envInjection},
	{"PYTHONSTARTUP", envInjection},
	{"RUBYOPT", envInjection},
	{"PERL5OPT", envInjection},
	{"JAVA_TOOL_OPTIONS", envInjection},
	{"LD_*", envInjection},
	{"DYLD_*", envInjection},
	{"GIT_SSH*", envInjection},

	{"SSH_CONNECTION", envPlace},
	{"SSH_CLIENT", envPlace},
	{"SSH_TTY", envPlace},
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
	// Lstat describes name itself, never the target of a link.
	Lstat(name string) (fs.FileInfo, error)
	// Open opens rel inside root for reading, through os.Root so a link
	// cannot lead outside root.
	Open(root, rel string) (fs.File, error)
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

func (osFileSystem) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }

func (osFileSystem) Open(root, rel string) (fs.File, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.Open(rel)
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
	if hasParentSegment(path) {
		return program{}, fmt.Errorf("%w: program path %q contains a \"..\" segment", agent.ErrProviderUnavailable, path)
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

// hasParentSegment reports whether the uncleaned path has a ".." segment.
// Cleaning removes ".." by text alone, while the operating system follows a
// link before applying it, so such a path can lead somewhere its cleaned
// form does not; it is refused rather than resolved.
func hasParentSegment(path string) bool {
	for _, seg := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// realPath returns path cleaned and absolute with every symbolic link
// evaluated. A path that does not exist resolves through its nearest
// existing parent. Any other failure is an error.
func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rest := ""
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// within reports whether path is dir or inside it, comparing real paths so
// a link cannot hide either. An unresolvable path is an error.
func within(dir, path string) (bool, error) {
	d, err := realPath(dir)
	if err != nil {
		return false, err
	}
	p, err := realPath(path)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false, err
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel), nil
}

// checkOutsideWorkspace refuses a program that lives in the session's
// working directory, which the session itself edits.
func (p program) checkOutsideWorkspace(cwd string) error {
	for _, path := range []string{p.path, p.resolved} {
		inside, err := within(cwd, path)
		if err != nil {
			return fmt.Errorf("cannot compare the program %q with the session working directory: %w", path, err)
		}
		if inside {
			return fmt.Errorf("the program %q is inside the session working directory; only the installed program outside it is launched", path)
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
// is added only when the session's effective tool approval level is bypass
// and its tool policy has nothing for a permission answer to enforce; the
// sandbox flag only when the session asks for confinement (sandboxed).
func launchArgs(logFile string, spec agent.Spec) []string {
	args := []string{subcommandACP, flagLogFile, logFile}
	if skipsPermissions(spec) {
		args = append(args, flagDangerouslySkipPermits)
	}
	if sandboxed(spec) {
		args = append(args, flagSandbox)
	}
	return args
}

// skipsPermissions reports whether the program may run without asking: the
// session's resolved policy is the bypass level and carries no allow, deny
// or permission entry. An absent policy is not bypass. With entries the
// program asks and the adapter answers from them (see permissions.go), so
// the deny baseline is never switched off by the bypass flag.
func skipsPermissions(spec agent.Spec) bool {
	return spec.ExecutionSecurity != nil && spec.ExecutionSecurity.Levels.ToolApproval == agent.ToolApprovalBypass &&
		!hasEntries(spec)
}

// sandboxed reports whether the session asks for confinement: a sandbox
// tier other than full access. The program's own sandbox is passed, and is
// reported approximated: what it enforces is not proven by a fixture, so it
// meets no execution-security level above index 0.
func sandboxed(spec agent.Spec) bool {
	return spec.SandboxEnabled && spec.SandboxLevel != agent.SandboxFullAccess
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
	for _, e := range refusedExplicitEnv {
		prefix, family := strings.CutSuffix(e.name, "*")
		if (family && strings.HasPrefix(upper, prefix)) || (!family && upper == e.name) {
			return &EnvironmentRefusedError{Variable: key, Reason: string(e.class)}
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
			if dir == "" || !filepath.IsAbs(dir) {
				return &EnvironmentRefusedError{Variable: key, Reason: "has an entry that is relative"}
			}
			if hasParentSegment(dir) {
				return &EnvironmentRefusedError{Variable: key, Reason: "has an entry with a \"..\" segment"}
			}
			if cwd == "" {
				continue
			}
			inside, err := within(cwd, dir)
			if err != nil || inside {
				return &EnvironmentRefusedError{Variable: key, Reason: "has an entry inside the session working directory or one that cannot be resolved"}
			}
		}
	}
	return nil
}

// errOutsideWorkspace is the answer to a file read outside the session's
// working directory.
var errOutsideWorkspace = errors.New("path is outside the session workspace")
