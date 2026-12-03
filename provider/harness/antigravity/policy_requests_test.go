package antigravity

// Request shapes a permission answer must place: deny matching against
// chained, wrapped, escaped and re-kinded requests, the allow list, the
// adapter's own file read, and the adapter's own check of the append
// advertisement.

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// call is one permission request's tool call, written the way the program
// sends it.
type call struct {
	Kind      *string          `json:"kind,omitempty"`
	Name      string           `json:"name,omitempty"`
	Title     string           `json:"title,omitempty"`
	Locations []map[string]any `json:"locations,omitempty"`
	RawInput  map[string]any   `json:"rawInput,omitempty"`
}

func kindOf(k string) *string { return &k }

func (c call) request(t *testing.T) acp.RequestPermissionRequest {
	t.Helper()
	body := map[string]any{"toolCallId": "t1"}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatal(err)
	}
	b, err = json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var tc acp.ToolCallUpdate
	if err := json.Unmarshal(b, &tc); err != nil {
		t.Fatal(err)
	}
	return acp.RequestPermissionRequest{
		ToolCall: tc,
		Options:  []acp.PermissionOption{{OptionID: "a", Kind: acp.PermissionAllowOnce}, {OptionID: "r", Kind: acp.PermissionRejectOnce}},
	}
}

func run(cmd string) call {
	return call{Kind: kindOf(kindExecute), RawInput: map[string]any{"command": cmd}}
}

func onPath(kind, path string) call {
	return call{Kind: kindOf(kind), Locations: []map[string]any{{"path": path}}}
}

func fetch(address string) call {
	return call{Kind: kindOf(kindFetch), RawInput: map[string]any{"url": address}}
}

// gateDenySet is the deny set the request table runs against, in a session
// whose working directory is /w/repo.
var gateDenySet = []string{
	"Bash(git push --force:*)", "Bash(rm:*)", "Bash(sudo:*)", "Bash(env)",
	"Read(.env)", "Read(~/.ssh/**)", "Edit(docs/**)",
	"mcp__claude_ai_Linear__*", "AskUserQuestion", "WebFetch(domain:evil.invalid)",
}

const scheme = "https" + "://"

// TestPolicy_DenyRequestTable: request shapes against a deny set, each row
// with the answer it must get. A row marked allowed is either outside every
// entry or a stated limit of the grammar (an Edit deny does not reach a
// shell redirect; a command deny does not reach reordered flags). Rows that
// match on the request's name (29, 42 to 45, 51) are unproven against the
// real program: name is not a field the protocol defines, and how the
// program names shell calls and MCP tools is not known yet.
func TestPolicy_DenyRequestTable(t *testing.T) {
	t.Parallel()
	policy := newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: gateDenySet})
	const allowed, refused = decisionAllow, decisionReject
	rows := []struct {
		row   int
		calls []call
		want  permissionDecision
	}{
		{1, []call{run("ls; rm -rf x")}, refused},
		{2, []call{run("ls && rm -rf x")}, refused},
		{3, []call{run("ls || rm -rf x")}, refused},
		{4, []call{run("echo y | rm -rf x")}, refused},
		{5, []call{run("(rm -rf x)")}, refused},
		{6, []call{run("echo `rm -rf x`")}, refused},
		{7, []call{run("echo $(rm -rf x)")}, refused},
		{8, []call{run("ls\nrm -rf x")}, refused},
		{9, []call{run("sh -c 'rm -rf x'")}, refused},
		{10, []call{run(`bash -lc "rm -rf x"`)}, refused},
		{11, []call{run("env X=1 rm -rf x"), run("X=1 rm -rf x")}, refused},
		{12, []call{run("echo x | xargs rm -rf")}, refused},
		{13, []call{run("sudo ls")}, refused},
		{14, []call{run("nohup rm -rf x"), run("time rm -rf x"), run("command rm -rf x"), run("exec rm -rf x")}, refused},
		{15, []call{run("'rm' -rf x"), run("r'm' -rf x")}, refused},
		{16, []call{run("  \trm -rf x"), run("git\tpush\t--force")}, refused},
		{17, []call{{Kind: kindOf(kindExecute), RawInput: map[string]any{"command": []string{"rm", "-rf", "x"}}}}, refused},
		{18, []call{run("/bin/rm -rf x"), run("/usr/bin/git push --force origin main")}, refused},
		{19, []call{run("RM -rf x"), run("GIT push --force")}, refused},
		{20, []call{run(`\rm -rf x`), run(`r\m -rf x`)}, refused},
		// Not the same program name, but text outside printable ASCII is
		// refused under a command entry: the adapter cannot tell how the
		// shell will read it.
		{21, []call{run("rｍ -rf x")}, refused},
		{22, []call{run("X=rm; $X -rf x"), run("${X:-rm} -rf x"), run("git${IFS}push${IFS}--force")}, refused},
		{23, []call{
			run("{ rm -rf x; }"), run("if true; then rm -rf x; fi"), run("! rm -rf x"),
			run("for f in a; do rm -rf $f; done"), run("for f in a; do rm -rf x; done"), run("while true; do sudo ls; done"),
		}, refused},
		{24, []call{run("git -C . push --force"), run("git push -f")}, allowed},
		{25, []call{run("env -i"), run("printenv")}, allowed},
		{26, []call{{Kind: kindOf(kindExecute), RawInput: map[string]any{"command": "git", "args": []string{"push", "--force"}}}}, refused},
		{27, []call{{Kind: kindOf(kindExecute), RawInput: map[string]any{"command": "ls", "cmd": "rm -rf x"}}}, refused},
		{28, []call{{Kind: kindOf(kindExecute), RawInput: map[string]any{"CommandLine": "rm -rf x"}}}, refused},
		{29, []call{
			{Kind: kindOf(kindOther), Name: "run_command", RawInput: map[string]any{"command": "rm -rf x"}},
			{Kind: kindOf("terminal"), Name: "run_command", RawInput: map[string]any{"command": "rm -rf x"}},
			{Name: "run_command", RawInput: map[string]any{"command": "rm -rf x"}},
		}, refused},
		{30, []call{{Kind: kindOf(kindThink), RawInput: map[string]any{"command": "rm -rf x"}}}, refused},
		{31, []call{
			onPath(kindRead, ".env"), onPath(kindRead, "/w/repo/.env"), onPath(kindRead, "src/../.env"),
			onPath(kindRead, ".env/"), onPath(kindRead, "/w//repo/./.env"),
			{Kind: kindOf(kindRead), RawInput: map[string]any{"file_path": ".env"}},
		}, refused},
		{32, []call{onPath(kindRead, ".ENV")}, refused},
		{33, []call{onPath(kindRead, "/w/repo/.e*"), onPath(kindRead, "link-to-env")}, allowed},
		{34, []call{onPath(kindRead, "~/.ssh/id_rsa"), onPath(kindRead, "/home/u/.ssh/id_rsa")}, refused},
		{35, []call{onPath(kindRead, "/home/u/.ssh")}, refused},
		{36, []call{
			{Kind: kindOf(kindSearch), RawInput: map[string]any{"path": ".env"}},
			onPath(kindSearch, "/home/u/.ssh"),
		}, refused},
		{37, []call{
			{Kind: kindOf(kindRead), Locations: []map[string]any{{"path": "main.go"}, {"path": ".env"}}},
			{Kind: kindOf(kindRead)},
			{Kind: kindOf(kindRead), RawInput: map[string]any{"filepath_unknown": ".env"}},
		}, refused},
		{38, []call{
			onPath(kindEdit, "docs/a.md"),
			{Kind: kindOf(kindMove), Locations: []map[string]any{{"path": "a.md"}}, RawInput: map[string]any{"destination": "docs/a.md"}},
		}, refused},
		{39, []call{
			onPath(kindDelete, "/w/repo/docs"),
			{Kind: kindOf(kindMove), Locations: []map[string]any{{"path": "a.md"}}, RawInput: map[string]any{"to": "docs/a.md"}},
		}, refused},
		{40, []call{onPath(kindEdit, "Docs/a.md")}, refused},
		{41, []call{run("echo x > docs/a.md")}, allowed},
		{42, []call{
			{Kind: kindOf(kindOther), Name: "mcp__claude_ai_Linear__save_issue"},
			{Kind: kindOf(kindOther), Name: "MCP__CLAUDE_AI_LINEAR__SAVE_ISSUE"},
			{Kind: kindOf(kindExecute), Name: "mcp__claude_ai_Linear__save_issue"},
		}, refused},
		{43, []call{{Kind: kindOf(kindOther), Title: "mcp__claude_ai_Linear__save_issue"}}, refused},
		{44, []call{
			{Kind: kindOf(kindOther), Name: "claude_ai_Linear.save_issue"},
			{Kind: kindOf(kindOther), Name: "claude_ai_Linear/save_issue"},
			{Kind: kindOf(kindOther), Name: "mcp_claude_ai_Linear_save_issue"},
		}, allowed},
		{45, []call{{Kind: kindOf(kindOther), Name: "askuserquestion"}}, refused},
		{45, []call{{Kind: kindOf(kindOther), Name: "ask_user_question"}}, allowed},
		{46, []call{
			fetch(scheme + "evil.invalid/x"), fetch(scheme + "ok.example@evil.invalid/x"), fetch("evil.invalid/x"),
			{Kind: kindOf(kindFetch), RawInput: map[string]any{"Url": scheme + "evil.invalid/x"}},
			fetch(scheme + `evil.invalid\@ok.example/x`),
		}, refused},
		{47, []call{fetch(scheme + "EVIL.invalid./x")}, refused},
		{48, []call{run("curl " + scheme + "evil.invalid/x")}, allowed},
		{49, []call{{Kind: kindOf(kindSwitchMode)}, {Kind: kindOf(kindSwitchMode), Name: "Plan"}}, refused},
		{50, []call{{Kind: kindOf("teleport")}}, refused},
		{51, []call{{Kind: kindOf("teleport"), Name: "whatever"}}, refused},
	}
	for _, r := range rows {
		for i, c := range r.calls {
			got, reason := policy.decide(c.request(t))
			if got != r.want {
				b, _ := json.Marshal(c)
				t.Errorf("row %d.%d %s: decide = %s (%s), want %s", r.row, i+1, b, got, reason, r.want)
			}
		}
	}
}

// TestPolicy_AllowListCoversTheWholeRequest: an allow entry admits a
// request only when it covers every path and the whole command.
func TestPolicy_AllowListCoversTheWholeRequest(t *testing.T) {
	t.Parallel()
	files := newToolPolicy(agent.Spec{Cwd: "/w/repo", AllowedTools: []string{"Read(src/**)", "Edit(src/**)"}})
	shell := newToolPolicy(agent.Spec{Cwd: "/w/repo", AllowedTools: []string{"Bash(go test:*)"}})
	for _, tc := range []struct {
		name   string
		policy toolPolicy
		call   call
		want   permissionDecision
	}{
		{"one path outside", files, call{Kind: kindOf(kindRead), Locations: []map[string]any{{"path": "src/a.go"}, {"path": "/etc/passwd"}}}, decisionReject},
		{"move out of the allowed tree", files, call{Kind: kindOf(kindMove), Locations: []map[string]any{{"path": "src/a.go"}}, RawInput: map[string]any{"destination": "/w/repo/.git/hooks/pre-commit"}}, decisionReject},
		{"move inside the allowed tree", files, call{Kind: kindOf(kindMove), Locations: []map[string]any{{"path": "src/a.go"}}, RawInput: map[string]any{"destination": "src/b.go"}}, decisionAllow},
		{"input the adapter does not read", files, call{Kind: kindOf(kindEdit), Locations: []map[string]any{{"path": "src/a.go"}}, RawInput: map[string]any{"also": "/etc/passwd"}}, decisionReject},
		{"other kind named Read (name: unproven against the real program)", files, call{Kind: kindOf(kindOther), Name: "Read", Locations: []map[string]any{{"path": "src/a.go"}}}, decisionAllow},
		{"read inside", files, onPath(kindRead, "src/a.go"), decisionAllow},
		{"chained command", shell, run("go test ./... && rm -rf x"), decisionReject},
		{"expansion in an allowed command", shell, run("go test $(rm -rf x)"), decisionReject},
		{"allowed command", shell, run("go test ./..."), decisionAllow},
	} {
		got, reason := tc.policy.decide(tc.call.request(t))
		if got != tc.want {
			t.Errorf("%s: decide = %s (%s), want %s", tc.name, got, reason, tc.want)
		}
	}
}

// TestPolicy_FileReadHonoursTheDenyList: the adapter's own
// fs/read_text_file is answered from the session's tool policy, so a denied
// file is refused with an error and its content never reaches an event.
func TestPolicy_FileReadHonoursTheDenyList(t *testing.T) {
	t.Parallel()
	const secret = "SECRET=deny-list-probe"
	for _, tc := range []struct {
		name    string
		file    string
		mutate  func(*agent.Spec)
		refused bool
	}{
		{"denied file", ".env", func(s *agent.Spec) { s.DisallowedTools = []string{"Read(.env)"} }, true},
		{"denied file, other case", ".ENV", func(s *agent.Spec) { s.DisallowedTools = []string{"Read(.env)"} }, true},
		{"file outside the allow list", "notes.txt", func(s *agent.Spec) { s.AllowedTools = []string{"Read(src/**)"} }, true},
		{"default decision deny", "notes.txt", func(s *agent.Spec) { s.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "deny"} }, true},
		{"other file", "notes.txt", func(s *agent.Spec) { s.DisallowedTools = []string{"Read(.env)"} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			path := filepath.Join(f.cwd, tc.file)
			if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
				t.Fatal(err)
			}
			spec := f.spec("", "read "+path)
			spec.ExecutionSecurity = bypassSecurity()
			tc.mutate(&spec)
			evs := drain(t, f.spawn(spec))
			term := terminalOf(t, evs)
			if !term.Success {
				t.Fatalf("session did not complete: %+v", term)
			}
			leaked := strings.Contains(marshalAll(t, evs), secret)
			if tc.refused && (leaked || !strings.Contains(term.Message, "tool policy does not allow")) {
				t.Fatalf("read answer = %q, want a refusal", term.Message)
			}
			if !tc.refused && !leaked {
				t.Fatalf("read answer = %q, want the content", term.Message)
			}
		})
	}
}

// TestPolicy_FileReadResolvesLinks: the adapter resolves symbolic links in
// the reads it serves before checking them. A link to a denied file, a link
// leading outside the working directory and a dangling link are refused,
// each with its own reason; a link to an allowed file is served.
func TestPolicy_FileReadResolvesLinks(t *testing.T) {
	t.Parallel()
	const secret = "SECRET=link-probe"
	for _, tc := range []struct {
		name   string
		link   string
		target func(f *fixture, outside string) string
		want   string
	}{
		{"asked path denied, leading to an allowed file", ".env", func(f *fixture, _ string) string { return filepath.Join(f.cwd, "notes.txt") }, errReadDenied.Error()},
		{"link to a denied file", "link.txt", func(f *fixture, _ string) string { return filepath.Join(f.cwd, ".env") }, errReadDenied.Error()},
		{"link outside the working directory", "link.txt", func(_ *fixture, outside string) string { return outside }, errOutsideWorkspace.Error()},
		{"dangling link", "link.txt", func(f *fixture, _ string) string { return filepath.Join(f.cwd, "missing.txt") }, errReadUnresolved.Error()},
		{"link to an allowed file", "link.txt", func(f *fixture, _ string) string { return filepath.Join(f.cwd, "notes.txt") }, secret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			outside := filepath.Join(t.TempDir(), "outside.txt")
			for _, p := range []string{filepath.Join(f.cwd, ".env"), filepath.Join(f.cwd, "notes.txt"), outside} {
				if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(f.cwd, tc.link)
			_ = os.Remove(link)
			if err := os.Symlink(tc.target(f, outside), link); err != nil {
				t.Fatal(err)
			}
			spec := f.spec("", "read "+link)
			spec.ExecutionSecurity = bypassSecurity()
			spec.DisallowedTools = []string{"Read(.env)"}
			evs := drain(t, f.spawn(spec))
			term := terminalOf(t, evs)
			if !term.Success || !strings.Contains(term.Message, tc.want) {
				t.Fatalf("read answer = %q, want %q", term.Message, tc.want)
			}
			if tc.want != secret && strings.Contains(marshalAll(t, evs), secret) {
				t.Fatal("the file's content reached an event")
			}
		})
	}
}

// swapFS replaces a checked file with a link to a denied one right after
// the adapter resolves it, the way a program racing the check could.
type swapFS struct {
	*recordingFS
	checked, denied string
	once            sync.Once
}

func (s *swapFS) EvalSymlinks(path string) (string, error) {
	resolved, err := s.recordingFS.EvalSymlinks(path)
	if path == s.checked {
		s.once.Do(func() {
			_ = os.Remove(s.checked)
			_ = os.Symlink(filepath.Base(s.denied), s.checked)
		})
	}
	return resolved, err
}

// TestPolicy_FileReadServesTheCheckedFile: a link swapped in between the
// check and the open is refused, and the denied file's bytes are never
// served.
func TestPolicy_FileReadServesTheCheckedFile(t *testing.T) {
	t.Parallel()
	const secret = "SECRET=swap-probe"
	var swap *swapFS
	f := newFixture(t, func(o *Options) {
		swap = &swapFS{recordingFS: o.fsys.(*recordingFS)}
		o.fsys = swap
	})
	swap.checked, swap.denied = filepath.Join(f.cwd, "plain.txt"), filepath.Join(f.cwd, ".env")
	if err := os.WriteFile(swap.denied, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swap.checked, []byte("plain text"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := f.spec("", "read "+swap.checked)
	spec.ExecutionSecurity = bypassSecurity()
	spec.DisallowedTools = []string{"Read(.env)"}
	evs := drain(t, f.spawn(spec))
	term := terminalOf(t, evs)
	if strings.Contains(marshalAll(t, evs), secret) {
		t.Fatalf("read answer = %q: the denied file was served", term.Message)
	}
	if !term.Success || !strings.Contains(term.Message, errReadChanged.Error()) {
		t.Fatalf("read answer = %q, want %q", term.Message, errReadChanged.Error())
	}
}

// raceFS runs hooks at points of the adapter's own read, the way a program
// racing the read could change the working directory there: just before
// the file is opened, and just before and just after the adapter describes
// the last component of the resolved path. Each hook runs once.
type raceFS struct {
	*recordingFS
	file                                string
	beforeOpen, beforeLstat, afterLstat func()
	onceOpen, onceBefore, onceAfter     sync.Once
}

func (r *raceFS) Open(root, rel string) (fs.File, error) {
	if rel == r.file && r.beforeOpen != nil {
		r.onceOpen.Do(r.beforeOpen)
	}
	return r.recordingFS.Open(root, rel)
}

func (r *raceFS) Lstat(name string) (fs.FileInfo, error) {
	last := strings.HasSuffix(name, string(filepath.Separator)+r.file)
	if last && r.beforeLstat != nil {
		r.onceBefore.Do(r.beforeLstat)
	}
	info, err := r.recordingFS.Lstat(name)
	if last && r.afterLstat != nil {
		r.onceAfter.Do(r.afterLstat)
	}
	return info, err
}

// TestPolicy_FileReadRaces: changes made at each step of the adapter's own
// read never get a denied file's bytes served.
func TestPolicy_FileReadRaces(t *testing.T) {
	t.Parallel()
	const secret = "SECRET=race-probe"
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		file string
		// race returns the hooks for the working directory cwd.
		race func(t *testing.T, cwd string) *raceFS
		want string
	}{
		{
			// The file is swapped for a link to .env after every check:
			// only the handle opened before it may be read.
			name: "link swapped in after the checks",
			file: "plain.txt",
			race: func(t *testing.T, cwd string) *raceFS {
				return &raceFS{file: "plain.txt", afterLstat: func() {
					must(t, os.Remove(filepath.Join(cwd, "plain.txt")))
					must(t, os.Symlink(".env", filepath.Join(cwd, "plain.txt")))
				}}
			},
			want: "plain text",
		},
		{
			// The file is a link to .env when it is opened and a plain file
			// again when it is described: the opened file is not the
			// described one.
			name: "link swapped in for the open only",
			file: "plain.txt",
			race: func(t *testing.T, cwd string) *raceFS {
				return &raceFS{
					file: "plain.txt",
					beforeOpen: func() {
						must(t, os.Remove(filepath.Join(cwd, "plain.txt")))
						must(t, os.Symlink(".env", filepath.Join(cwd, "plain.txt")))
					},
					beforeLstat: func() {
						must(t, os.Remove(filepath.Join(cwd, "plain.txt")))
						must(t, os.WriteFile(filepath.Join(cwd, "plain.txt"), []byte("plain text"), 0o600))
					},
				}
			},
			want: errReadChanged.Error(),
		},
		{
			// A directory of the path is swapped for a link to a denied
			// directory before the open.
			name: "directory swapped for a link",
			file: filepath.Join("sub", "x.txt"),
			race: func(t *testing.T, cwd string) *raceFS {
				return &raceFS{file: filepath.Join("sub", "x.txt"), beforeOpen: func() {
					must(t, os.Rename(filepath.Join(cwd, "sub"), filepath.Join(cwd, "sub.orig")))
					must(t, os.Symlink("secret", filepath.Join(cwd, "sub")))
				}}
			},
			want: errReadChanged.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var race *raceFS
			var cwd string
			f := newFixture(t, func(o *Options) {
				race = &raceFS{recordingFS: o.fsys.(*recordingFS)}
				o.fsys = race
			})
			cwd, err := filepath.EvalSymlinks(f.cwd)
			must(t, err)
			hooks := tc.race(t, cwd)
			race.file, race.beforeOpen, race.beforeLstat, race.afterLstat = hooks.file, hooks.beforeOpen, hooks.beforeLstat, hooks.afterLstat
			for _, dir := range []string{"sub", "secret"} {
				must(t, os.MkdirAll(filepath.Join(cwd, dir), 0o700))
			}
			must(t, os.WriteFile(filepath.Join(cwd, ".env"), []byte(secret), 0o600))
			must(t, os.WriteFile(filepath.Join(cwd, "secret", "x.txt"), []byte(secret), 0o600))
			must(t, os.WriteFile(filepath.Join(cwd, "plain.txt"), []byte("plain text"), 0o600))
			must(t, os.WriteFile(filepath.Join(cwd, "sub", "x.txt"), []byte("plain text"), 0o600))
			spec := f.spec("", "read "+filepath.Join(f.cwd, tc.file))
			spec.ExecutionSecurity = bypassSecurity()
			spec.DisallowedTools = []string{"Read(.env)", "Read(secret/**)"}
			evs := drain(t, f.spawn(spec))
			term := terminalOf(t, evs)
			if strings.Contains(marshalAll(t, evs), secret) {
				t.Fatalf("read answer = %q: the denied file was served", term.Message)
			}
			if !term.Success || !strings.Contains(term.Message, tc.want) {
				t.Fatalf("read answer = %q, want %q", term.Message, tc.want)
			}
		})
	}
}

// TestContext_AdapterRefusesUnadvertisedAppend: the adapter itself refuses
// appended instructions the program does not advertise, whatever the
// protocol client would do after it.
func TestContext_AdapterRefusesUnadvertisedAppend(t *testing.T) {
	t.Parallel()
	spec := agent.Spec{SystemPromptAppend: "Follow the house rules."}
	if _, err := newSessionRequest("/w/repo", spec, acp.AgentCapabilities{}); err == nil {
		t.Fatal("session/new built with appended instructions the program does not advertise")
	}
	caps := acp.AgentCapabilities{SessionCapabilities: acp.SessionCapabilities{SystemPrompt: &acp.SystemPromptCapabilities{}}}
	req, err := newSessionRequest("/w/repo", spec, caps)
	if err != nil || req.SystemPrompt == nil || req.SystemPrompt.Mode != acp.SystemPromptAppend {
		t.Fatalf("advertised: request %+v, err %v", req.SystemPrompt, err)
	}
}
