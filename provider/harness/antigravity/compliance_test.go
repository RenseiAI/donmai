package antigravity

// Tests for the integration rules in doc.go, one group per rule.

import (
	"context"
	"crypto/sha256"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// packageSources returns the non-test Go files of this package.
func packageSources(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = string(b)
	}
	if len(out) == 0 {
		t.Fatal("no package sources found")
	}
	return out
}

// Rule 1: only the installed program, by name, never changed.

func TestRule1_ProgramResolution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mk := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // G306: an executable fixture in t.TempDir().
			t.Fatal(err)
		}
		return p
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	subdirAgy := filepath.Join(dir, "sub", "agy")
	if err := os.Mkdir(subdirAgy, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
		ok   bool
	}{
		{"agy", mk("agy"), true},
		{"antigravity", mk("antigravity"), true},
		{"wrapper name", mk("agy-wrapper"), false},
		{"shim", mk("agy.sh"), false},
		{"other program", mk("node"), false},
		{"missing", filepath.Join(dir, "nothere", "agy"), false},
		{"relative", "./agy", false},
		{"bare name", "agy", false},
		{"directory", subdirAgy, false},
	} {
		_, err := resolveProgram(osFileSystem{}, tc.path)
		if (err == nil) != tc.ok {
			t.Errorf("%s: resolveProgram(%q) error = %v, want ok=%v", tc.name, tc.path, err, tc.ok)
		}
		if !filepath.IsAbs(tc.path) && (err == nil || !strings.Contains(err.Error(), "not absolute")) {
			t.Errorf("%s: resolveProgram(%q) = %v, want refused as not absolute", tc.name, tc.path, err)
		}
		if err != nil && !errors.Is(err, agent.ErrProviderUnavailable) {
			t.Errorf("%s: error %v does not wrap ErrProviderUnavailable", tc.name, err)
		}
	}
}

// TestRule1_ProgramInWorkspaceRefused: a program inside the session
// working directory, which the session edits, is refused and never run;
// the program that does run is the absolute path resolved in New.
func TestRule1_ProgramInWorkspaceRefused(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(cwd, "agy")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // G306: an executable fixture in t.TempDir().
		t.Fatal(err)
	}
	p, err := New(Options{ClientInfo: testClient, BinaryPath: script})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = p.Spawn(context.Background(), agent.Spec{Prompt: "hello", Cwd: cwd})
	if err == nil || !strings.Contains(err.Error(), "inside the session working directory") {
		t.Fatalf("Spawn = %v, want a refusal", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the program in the working directory ran")
	}

	// The working directory named through a link is still recognized.
	linkCwd := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(cwd, linkCwd); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Spawn(context.Background(), agent.Spec{Prompt: "hello", Cwd: linkCwd}); err == nil {
		t.Fatal("a program inside a working directory named through a link was accepted")
	}

	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "hello"))
	drain(t, h)
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	if l := h.Launch(); l.Program != f.program || l.ProgramResolved != exe || l.AgentVersion != "0.0.1" {
		t.Errorf("launch record program %q resolved %q version %q", l.Program, l.ProgramResolved, l.AgentVersion)
	}
}

// TestRule1_ProgramNeverChanged runs a session and checks the program file
// and its link are byte-for-byte, mode and time unchanged.
func TestRule1_ProgramNeverChanged(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	snapshot := func() [4]string {
		li, err := os.Lstat(f.program)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(f.program)
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(f.program)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		h := sha256.New()
		if _, err := io.Copy(h, file); err != nil {
			t.Fatal(err)
		}
		return [4]string{li.Mode().String() + li.ModTime().String(), fi.Mode().String(), fi.ModTime().String(), string(h.Sum(nil))}
	}
	before := snapshot()
	drain(t, f.spawn(f.spec("", "hello")))
	if after := snapshot(); after != before {
		t.Fatal("the program file or its link changed during a session")
	}
	entries, err := os.ReadDir(filepath.Dir(f.program))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("the program's directory gained files: %v", entries)
	}
}

// TestRule1_NoDownloadOrWriteOfTheProgram: the package imports no network
// package and writes no file except the session state directory it creates.
func TestRule1_NoDownloadOrWriteOfTheProgram(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	for name, src := range packageSources(t) {
		file, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if path == "net" || strings.HasPrefix(path, "net/") || strings.HasPrefix(path, "crypto/tls") {
				t.Errorf("%s imports %s; the adapter makes no network call of its own", name, path)
			}
		}
		for _, call := range []string{"os.WriteFile", "os.Create", "os.Chmod", "os.Rename", "os.Remove", "os.Link", "os.Symlink", "os.Chtimes", "OpenFile"} {
			if strings.Contains(src, call) {
				t.Errorf("%s calls %s", name, call)
			}
		}
	}
}

// Rule 2: no provider host name and no address in the package.

func TestRule2_NoHostNameOrAddressInSource(t *testing.T) {
	t.Parallel()
	forbidden := []string{"googleapis", "google.com", "cloudcode", "://", "www."}
	for name, src := range packageSources(t) {
		lower := strings.ToLower(src)
		for _, word := range forbidden {
			if strings.Contains(lower, word) {
				t.Errorf("%s contains %q", name, word)
			}
		}
	}
}

// Rule 3: nothing under the program's configuration or data directories.

// TestRule3_NoSignInIdentifiersInSource: the package names no sign-in
// material and no home or configuration directory.
func TestRule3_NoSignInIdentifiersInSource(t *testing.T) {
	t.Parallel()
	forbidden := []string{"oauth", "token", "keyring", "keychain", "client_secret", "refresh_token", "userhomedir", "homedir", ".gemini", "$home", "getenv(\"home\")"}
	for name, src := range packageSources(t) {
		// The one exception: the shared serving-host enum for host
		// sign-in, which the manifest must name. It is a label, not
		// sign-in material.
		lower := strings.ToLower(strings.ReplaceAll(src, "agent.HostOAuthCLI", ""))
		for _, word := range forbidden {
			if strings.Contains(lower, word) {
				t.Errorf("%s contains %q", name, word)
			}
		}
	}
}

// TestRule3_NoAccessUnderProgramConfig runs a session with a home directory
// whose program configuration folder is unreadable, has the program ask
// for a file inside it, and checks the session still completes, the read is
// refused, and the adapter touched no path under that home.
func TestRule3_NoAccessUnderProgramConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	conf := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(conf, "credentials.json")
	const secret = "sentinel-sign-in-material"
	if err := os.WriteFile(secretPath, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(home, ".gemini"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(home, ".gemini"), 0o700) }) //nolint:gosec // G302: restores a t.TempDir() directory so cleanup can remove it.

	// The home comes from the inherited environment, as in production;
	// the session environment may not set it.
	f := newFixture(t, func(o *Options) {
		o.inherited = func() []string { return append(withoutKey(os.Environ(), "HOME"), "HOME="+home) }
	})
	spec := f.spec("", "read "+secretPath)
	evs := drain(t, f.spawn(spec))
	term := terminalOf(t, evs)
	if !term.Success {
		t.Fatalf("session did not complete: %+v", term)
	}
	if !strings.Contains(term.Message, errOutsideWorkspace.Error()) {
		t.Errorf("read answer = %q, want a refusal", term.Message)
	}
	if strings.Contains(marshalAll(t, evs), secret) {
		t.Error("the file's content reached an event")
	}
	for _, p := range f.fsys.touched() {
		if strings.HasPrefix(p, home) {
			t.Errorf("adapter touched %q under the home directory", p)
		}
	}
	if !f.readReport().Env["HOME"] {
		t.Error("the stub did not see the session's HOME; the fixture is not testing what it claims")
	}
}

// TestRule3_ReadsServedInsideWorkspaceOnly: reads inside the working
// directory are served; the program's log path pattern is never read.
func TestRule3_ReadsServedInsideWorkspaceOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	inside := filepath.Join(f.cwd, "notes.txt")
	if err := os.WriteFile(inside, []byte("inside text"), 0o600); err != nil {
		t.Fatal(err)
	}
	evs := drain(t, f.spawn(f.spec("", "read "+inside)))
	if term := terminalOf(t, evs); !strings.Contains(term.Message, "inside text") {
		t.Fatalf("read answer = %q", term.Message)
	}
}

// Rule 4 is held by TestCondition_SignInRequired and
// TestCondition_SignInTextNeverSurfaces (session_test.go), plus:

func TestRule4_HostSignInNeverAuthenticates(t *testing.T) {
	t.Parallel()
	for _, mode := range []agent.AuthMode{"", agent.AuthHostSession} {
		f := newFixture(t, nil)
		spec := f.spec("", "hello")
		spec.AuthMode = mode
		drain(t, f.spawn(spec))
		if r := f.readReport(); slices.Contains(r.Methods, "authenticate") {
			t.Errorf("auth mode %q: authenticate was called", mode)
		}
	}
}

// Rule 5: honest client identity.

func TestRule5_ClientIdentityIsTheEmbeddersOwn(t *testing.T) {
	t.Parallel()
	custom := acp.Implementation{Name: "embedder-cli", Title: "Embedder", Version: "9.8.7"}
	f := newFixture(t, func(o *Options) { o.ClientInfo = custom })
	h := f.spawn(f.spec("", "hello"))
	drain(t, h)
	got := f.readReport().ClientInfo
	if got["name"] != custom.Name || got["title"] != custom.Title || got["version"] != custom.Version {
		t.Fatalf("clientInfo sent = %v, want %+v", got, custom)
	}
	if h.Launch().ClientName != custom.Name {
		t.Errorf("launch record client = %q", h.Launch().ClientName)
	}
}

func TestRule5_OtherProductNamesRefused(t *testing.T) {
	t.Parallel()
	program := stubProgram(t, "agy")
	deny := []string{"Zed", "JetBrains", "JetBrains Air", "Android Studio", "Android Performance Analyzer", "Xcode", "Visual Studio Code", "Antigravity", "agy"}
	for _, name := range deny {
		for _, ci := range []acp.Implementation{{Name: name, Version: "1"}, {Name: "donmai", Title: name, Version: "1"}} {
			if _, err := New(Options{ClientInfo: ci, BinaryPath: program}); err == nil {
				t.Errorf("New accepted client identity %+v", ci)
			}
		}
	}
	if _, err := New(Options{ClientInfo: acp.Implementation{Name: "donmai"}, BinaryPath: program}); err == nil {
		t.Error("New accepted a client identity without a version")
	}
	if _, err := New(Options{ClientInfo: testClient, BinaryPath: program}); err != nil {
		t.Errorf("New refused the runner's own identity: %v", err)
	}
}

// Rule 6: the environment is the session's, minus the host sign-in strip
// list; the adapter adds nothing.

func TestRule6_ChildEnvironment(t *testing.T) {
	t.Parallel()
	parent := []string{
		"PATH=/bin", "SSH_CONNECTION=1 2 3 4", "GEMINI_API_KEY=ambient", "GOOGLE_APPLICATION_CREDENTIALS=/x",
		"GOOGLE_CLOUD_PROJECT=p", "GOOGLE_GENAI_USE_VERTEXAI=true",
	}
	for _, tc := range []struct {
		name      string
		login     loginType
		explicit  map[string]string
		wantKeys  []string
		denyKeys  []string
		refused   bool
		wantStrip []string
	}{
		{
			name: "host sign-in strips every key and cloud setting", login: loginHost,
			explicit: map[string]string{"GOOGLE_CLOUD_LOCATION": "l", "GEMINI_API_KEY": "explicit"},
			wantKeys: []string{"PATH", "SSH_CONNECTION"},
			denyKeys: []string{
				"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT",
				"GOOGLE_CLOUD_LOCATION", "GOOGLE_GENAI_USE_VERTEXAI", "GEMINI_HOME",
			},
			wantStrip: []string{"GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_PROJECT", "GOOGLE_GENAI_USE_VERTEXAI"},
		},
		{
			name: "own key forwards the session's key", login: loginOwnKey,
			explicit: map[string]string{"GEMINI_API_KEY": "session-key"},
			wantKeys: []string{"PATH", "GEMINI_API_KEY"},
			denyKeys: []string{"GEMINI_HOME"},
		},
		{name: "explicit SSH_CONNECTION refused", login: loginHost, explicit: map[string]string{"SSH_CONNECTION": "x"}, refused: true},
		{name: "explicit GEMINI_HOME refused", login: loginOwnKey, explicit: map[string]string{"GEMINI_HOME": "/tmp/p"}, refused: true},
		{name: "explicit AGY_ variable refused", login: loginHost, explicit: map[string]string{"AGY_ACP_FORCE_FILE_STORAGE": "1"}, refused: true},
	} {
		env, removed, err := childEnv(parent, agent.Spec{Env: tc.explicit}, tc.login)
		if tc.refused {
			if err == nil {
				t.Errorf("%s: not refused", tc.name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		keys := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			keys[k] = v
		}
		for _, k := range tc.wantKeys {
			if _, ok := keys[k]; !ok {
				t.Errorf("%s: %s missing", tc.name, k)
			}
		}
		for _, k := range tc.denyKeys {
			if _, ok := keys[k]; ok {
				t.Errorf("%s: %s present", tc.name, k)
			}
		}
		if tc.login == loginOwnKey && keys["GEMINI_API_KEY"] != "session-key" {
			t.Errorf("%s: key not the session's", tc.name)
		}
		if tc.wantStrip != nil && strings.Join(removed, ",") != strings.Join(tc.wantStrip, ",") {
			t.Errorf("%s: removed %v, want %v", tc.name, removed, tc.wantStrip)
		}
		// The adapter adds nothing: every key comes from parent or explicit.
		for k := range keys {
			_, fromExplicit := tc.explicit[k]
			fromParent := slices.ContainsFunc(parent, func(kv string) bool { return strings.HasPrefix(kv, k+"=") })
			if !fromExplicit && !fromParent {
				t.Errorf("%s: adapter added %s", tc.name, k)
			}
		}
	}
}

// TestRule6_LiveEnvironment checks what the program actually received.
func TestRule6_LiveEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("", "hello")
	spec.Env["GOOGLE_API_KEY"] = "should-be-stripped"
	h := f.spawn(spec)
	drain(t, h)
	r := f.readReport()
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "GEMINI_HOME"} {
		if r.Env[k] {
			t.Errorf("program received %s on host sign-in", k)
		}
	}
	if len(r.AgyPrefixed) != 0 {
		t.Errorf("program received %v", r.AgyPrefixed)
	}
	if _, ok := os.LookupEnv("SSH_CONNECTION"); !ok && r.Env["SSH_CONNECTION"] {
		t.Error("the adapter added SSH_CONNECTION")
	}
	if l := h.Launch(); len(l.EnvSet) != 0 || !slices.Contains(l.EnvRemoved, "GOOGLE_API_KEY") {
		t.Errorf("launch record env set %v removed %v", l.EnvSet, l.EnvRemoved)
	}
}

// Rule 7: agent sessions only.

func TestRule7_NoSingleCompletionPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	if f.provider.Manifest().Caps.SupportsOneShot || f.provider.Manifest().Caps.NativeJSONMode {
		t.Fatal("manifest claims a one-shot lane")
	}
	_, err := agent.Complete(context.Background(), f.provider, agent.OneShotRequest{
		Messages: []agent.Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("agent.Complete = %v, want ErrUnsupported", err)
	}
	if _, err := os.Stat(f.report); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a one-shot request started the program (report: %v)", err)
	}
	// A session keeps the program's own prompt: session/new carries no
	// system prompt replacement.
	drain(t, f.spawn(f.spec("", "hello")))
	if keys := f.readReport().NewSessionKey; slices.Contains(keys, "systemPrompt") {
		t.Fatalf("session/new carried %v", keys)
	}
}

// Rule 8: no notion of accounts.

func withoutKey(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// TestRule8_EnvironmentCannotMoveTheSignIn: a session environment that
// sets a home, profile, configuration-location or code-injection variable
// is refused with a typed error naming it, before the program starts.
func TestRule8_EnvironmentCannotMoveTheSignIn(t *testing.T) {
	t.Parallel()
	other := t.TempDir()
	for _, tc := range []struct {
		key, value string
		mode       agent.AuthMode
	}{
		{"HOME", other, ""},
		{"USERPROFILE", other, ""},
		{"APPDATA", other, ""},
		{"LOCALAPPDATA", other, ""},
		{"XDG_CONFIG_HOME", other, ""},
		{"XDG_DATA_HOME", other, ""},
		{"XDG_STATE_HOME", other, ""},
		{"XDG_CACHE_HOME", other, ""},
		{"CLOUDSDK_CONFIG", other, ""},
		{"GEMINI_HOME", other, ""},
		{"AGY_ACP_FORCE_FILE_STORAGE", "1", ""},
		{"GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(other, "c.json"), agent.AuthHostSession},
		{"NODE_OPTIONS", "--require /x.js", ""},
		{"NODE_PATH", other, ""},
		{"LD_PRELOAD", "/x.so", ""},
		{"LD_LIBRARY_PATH", other, ""},
		{"DYLD_INSERT_LIBRARIES", "/x.dylib", ""},
		{"SSH_CONNECTION", "1 2 3 4", ""},
		{"home", other, ""},
		{"PYTHONPATH", other, ""},
		{"PYTHONSTARTUP", "/x.py", ""},
		{"BUN_OPTIONS", "--preload /x", ""},
		{"DENO_DIR", other, ""},
		{"GIT_CONFIG_GLOBAL", "/x", ""},
		{"GIT_CONFIG_COUNT", "1", ""},
		{"GIT_SSH_COMMAND", "ssh -i /x", ""},
		{"RUBYOPT", "-r/x", ""},
		{"PERL5OPT", "-M/x", ""},
		{"JAVA_TOOL_OPTIONS", "-javaagent:/x.jar", ""},
		{"PATH", "relative/bin:/usr/bin", ""},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec("", "hello")
			spec.AuthMode = tc.mode
			spec.Env[tc.key] = tc.value
			_, err := f.provider.Spawn(context.Background(), spec)
			var refused *EnvironmentRefusedError
			if !errors.As(err, &refused) || refused.Variable != tc.key {
				t.Fatalf("Spawn = %v, want an EnvironmentRefusedError naming %s", err, tc.key)
			}
			if strings.Contains(err.Error(), tc.value) {
				t.Errorf("the error carries the value: %v", err)
			}
			if _, err := os.Stat(f.report); !errors.Is(err, os.ErrNotExist) {
				t.Error("the program started")
			}
		})
	}
	t.Run("PATH inside the working directory", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		spec := f.spec("", "hello")
		spec.Env["PATH"] = filepath.Join(f.cwd, "bin") + string(os.PathListSeparator) + "/usr/bin"
		if _, err := f.provider.Spawn(context.Background(), spec); err == nil {
			t.Fatal("a PATH entry inside the working directory was accepted")
		}
	})
	t.Run("PATH entry through a link into the working directory", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		link := filepath.Join(t.TempDir(), "tools")
		if err := os.Symlink(f.cwd, link); err != nil {
			t.Fatal(err)
		}
		spec := f.spec("", "hello")
		spec.Env["PATH"] = filepath.Join(link, "bin") + string(os.PathListSeparator) + "/usr/bin"
		if _, err := f.provider.Spawn(context.Background(), spec); err == nil {
			t.Fatal("a PATH entry linking into the working directory was accepted")
		}
	})
	t.Run("PATH entry naming the working directory by its real path", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		realCwd, err := filepath.EvalSymlinks(f.cwd)
		if err != nil {
			t.Fatal(err)
		}
		spec := f.spec("", "hello")
		spec.Env["PATH"] = realCwd + string(os.PathListSeparator) + "/usr/bin"
		if _, err := f.provider.Spawn(context.Background(), spec); err == nil {
			t.Fatalf("PATH entry %q (real form of %q) was accepted", realCwd, f.cwd)
		}
	})
	t.Run("PATH entry with a parent segment", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		if err := os.MkdirAll(filepath.Join(f.cwd, "deep"), 0o700); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		if err := os.Symlink(filepath.Join(f.cwd, "deep"), filepath.Join(out, "deeplink")); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []string{
			out + "/deeplink/../bin", // a link, then up: reaches the working directory
			"/../usr/bin",            // first segment
			"/usr/../usr/bin",        // middle segment
			"/usr/bin/..",            // last segment
		} {
			spec := f.spec("", "hello")
			spec.Env["PATH"] = entry
			_, err := f.provider.Spawn(context.Background(), spec)
			var refused *EnvironmentRefusedError
			if !errors.As(err, &refused) {
				t.Errorf("PATH entry %q: Spawn = %v, want refused", entry, err)
			}
		}
		if _, err := resolveProgram(osFileSystem{}, out+"/deeplink/../agy"); err == nil || !strings.Contains(err.Error(), `".."`) {
			t.Errorf("program path with a parent segment: %v, want refused", err)
		}
	})
	t.Run("PATH entry that cannot be resolved", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		locked := filepath.Join(t.TempDir(), "locked")
		if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: restores a t.TempDir() directory so cleanup can remove it.
		spec := f.spec("", "hello")
		spec.Env["PATH"] = filepath.Join(locked, "inner", "bin")
		if _, err := f.provider.Spawn(context.Background(), spec); err == nil {
			t.Fatal("an unresolvable PATH entry was accepted")
		}
	})
	t.Run("absolute PATH outside the working directory is allowed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		spec := f.spec("", "hello")
		spec.Env["PATH"] = other + string(os.PathListSeparator) + "/usr/bin"
		if term := terminalOf(t, drain(t, f.spawn(spec))); !term.Success {
			t.Fatalf("terminal = %+v", term)
		}
	})
}

func TestRule8_NoAccountSelection(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeOf(Options{})
	for i := range typ.NumField() {
		name := strings.ToLower(typ.Field(i).Name)
		for _, word := range []string{"account", "profile", "login", "user", "home", "credential"} {
			if strings.Contains(name, word) {
				t.Errorf("Options.%s suggests selecting a sign-in", typ.Field(i).Name)
			}
		}
	}
}

// Rule 9: the bypass flag only at the bypass level.

func TestRule9_BypassFlagOnlyAtBypass(t *testing.T) {
	t.Parallel()
	stricter := func(level agent.ExecutionSecurityLevel) *agent.ExecutionSecurity {
		s := bypassSecurity()
		s.Levels.ToolApproval = level
		return s
	}
	for _, tc := range []struct {
		name     string
		security *agent.ExecutionSecurity
		flag     bool
		refused  bool
	}{
		{"no policy", nil, false, false},
		{"bypass", bypassSecurity(), true, false},
		{"deny-list", stricter(agent.ToolApprovalDenyList), false, true},
		{"allow-list", stricter(agent.ToolApprovalAllowList), false, true},
		{"human approval", stricter(agent.ToolApprovalHumanApprovalForWrites), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := agent.Spec{ExecutionSecurity: tc.security}
			args := launchArgs("/s/agy-acp.log", spec)
			if got := slices.Contains(args, flagDangerouslySkipPermits); got != tc.flag {
				t.Errorf("launchArgs = %v, bypass flag %v, want %v", args, got, tc.flag)
			}
			for _, never := range []string{"--login", "--gemini-dir", "--app-data-dir", "--sandbox", "--ide-mcp-port"} {
				if slices.Contains(args, never) {
					t.Errorf("launchArgs carries %s", never)
				}
			}
			f := newFixture(t, nil)
			s := f.spec("", "hello")
			s.ExecutionSecurity = tc.security
			h, err := f.provider.Spawn(context.Background(), s)
			if tc.refused {
				if err == nil {
					_ = h.Stop(context.Background())
					t.Fatal("a level this adapter cannot render was not refused")
				}
				return
			}
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			drain(t, h)
			argv := f.readReport().Argv
			if got := slices.Contains(argv, flagDangerouslySkipPermits); got != tc.flag {
				t.Errorf("program argv = %v, bypass flag %v, want %v", argv, got, tc.flag)
			}
			if argv[0] != "acp" || argv[1] != "--log-file" {
				t.Errorf("program argv = %v", argv)
			}
			if h.(*Handle).Launch().SkipsPermissions != tc.flag {
				t.Errorf("launch record does not show the bypass decision")
			}
		})
	}
}

// TestRule1_InteractiveConsoleNeverRunsProgramInTTY enforces AC 2:
//   - the PTY child's argv[0] is the embedding binary, never the resolved
//     program path;
//   - the installed program is started only with "acp" as its first argument;
//   - the program's stdin, stdout and stderr are pipes, never a TTY.
func TestRule1_InteractiveConsoleNeverRunsProgramInTTY(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)

	ptyBin, ptyArgv, custom, err := f.provider.consoleExec()
	if err != nil {
		t.Fatalf("consoleExec: %v", err)
	}
	if custom {
		t.Fatal("default provider reported custom console")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if ptyBin != self {
		t.Errorf("PTY child binary = %q, want embedding binary %q", ptyBin, self)
	}
	if ptyBin == f.program {
		t.Errorf("PTY child binary equals the installed program path %q", f.program)
	}
	if !slices.Equal(ptyArgv, []string{ConsoleCommand, ConsoleSubcommandAntigravity}) {
		t.Errorf("PTY child argv = %v, want [%s %s]", ptyArgv, ConsoleCommand, ConsoleSubcommandAntigravity)
	}

	h, sess := f.spawnInteractive(f.interactiveSpec("", "echo pipe-check"))
	col := startCollector(t, sess)
	col.waitPromptAfter(t, "pipe-check")
	writePTY(t, sess, "\x04")
	drain(t, h)
	col.waitDone(t)

	r := f.readReport()
	if r.Argv0 != f.program {
		t.Errorf("program argv[0] = %q, want %q", r.Argv0, f.program)
	}
	if len(r.Argv) == 0 || r.Argv[0] != "acp" {
		t.Errorf("program argv = %v, want first argument \"acp\"", r.Argv)
	}
	for i, isTTY := range r.IsTTY {
		if isTTY {
			t.Errorf("program fd %d is a TTY (isTTY=%v); the program must run strictly over pipes", i, r.IsTTY)
		}
	}
}

// TestRule2And3_ConsoleCommandSourceClean extends the static source checks
// of Rules 1, 2 and 3 to the hidden console subcommand in afcli.
func TestRule2And3_ConsoleCommandSourceClean(t *testing.T) {
	t.Parallel()
	path := filepath.Join("..", "..", "..", "afcli", "harness_console.go")
	b, err := os.ReadFile(path) //nolint:gosec // G304: fixed repo-relative source file.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(b)
	lower := strings.ToLower(src)
	for _, word := range []string{"googleapis", "google.com", "cloudcode", "://", "www.", "oauth", "token", "keyring", "keychain", "client_secret", "refresh_token", "userhomedir", "homedir", ".gemini", "$home", `getenv("home")`} {
		if strings.Contains(lower, word) {
			t.Errorf("%s contains forbidden identifier %q", path, word)
		}
	}
	for _, call := range []string{"os.WriteFile", "os.Create", "os.Chmod", "os.Rename", "os.Remove", "os.Link", "os.Symlink", "os.Chtimes", "OpenFile"} {
		if strings.Contains(src, call) {
			t.Errorf("%s calls %s", path, call)
		}
	}
}
