package antigravity

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
)

func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == ConsoleCommand && os.Args[2] == ConsoleSubcommandAntigravity {
		cfgR := os.NewFile(ConsoleConfigFD, "console-config")
		evW := os.NewFile(ConsoleEventsFD, "console-events")
		ctrlR := os.NewFile(ConsoleControlFD, "console-control")
		os.Exit(RunConsole(context.Background(), os.Stdin, os.Stdout, cfgR, evW, ctrlR))
	}
	if script, ok := os.LookupEnv(stubScriptEnv); ok {
		os.Exit(runStubAgent(script))
	}
	os.Exit(m.Run())
}

const testTimeout = testlimit.Hang

var testClient = acp.Implementation{Name: "donmai", Title: "Donmai", Version: "0.0.0-test"}

// recordingFS records every path the adapter touches.
type recordingFS struct {
	osFileSystem
	mu    sync.Mutex
	paths []string
}

func (r *recordingFS) note(p string) {
	r.mu.Lock()
	r.paths = append(r.paths, p)
	r.mu.Unlock()
}

func (r *recordingFS) LookPath(file string) (string, error) {
	r.note(file)
	return r.osFileSystem.LookPath(file)
}

func (r *recordingFS) EvalSymlinks(path string) (string, error) {
	r.note(path)
	return r.osFileSystem.EvalSymlinks(path)
}

func (r *recordingFS) Stat(name string) (fs.FileInfo, error) {
	r.note(name)
	return r.osFileSystem.Stat(name)
}

func (r *recordingFS) MkdirAll(path string, perm fs.FileMode) error {
	r.note(path)
	return r.osFileSystem.MkdirAll(path, perm)
}

func (r *recordingFS) Lstat(name string) (fs.FileInfo, error) {
	r.note(name)
	return r.osFileSystem.Lstat(name)
}

func (r *recordingFS) Open(root, rel string) (fs.File, error) {
	r.note(filepath.Join(root, rel))
	return r.osFileSystem.Open(root, rel)
}

func (r *recordingFS) touched() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

// stubProgram links the test binary into a fresh directory under name and
// returns the link's path.
func stubProgram(t *testing.T, name string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.Symlink(exe, path); err != nil {
		t.Fatal(err)
	}
	return path
}

type fixture struct {
	t        *testing.T
	provider *Provider
	fsys     *recordingFS
	cwd      string
	report   string
	program  string
}

func newFixture(t *testing.T, mutate func(*Options)) *fixture {
	t.Helper()
	f := &fixture{t: t, fsys: &recordingFS{}, cwd: t.TempDir()}
	f.report = filepath.Join(t.TempDir(), "report.json")
	f.program = stubProgram(t, "agy")
	opts := Options{ClientInfo: testClient, BinaryPath: f.program, StopGrace: 10 * testlimit.Hang, fsys: f.fsys}
	if mutate != nil {
		mutate(&opts)
	}
	p, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.provider = p
	return f
}

func (f *fixture) spec(script, prompt string) agent.Spec {
	return agent.Spec{
		Prompt: prompt,
		Cwd:    f.cwd,
		Env:    map[string]string{stubScriptEnv: script, stubReportEnv: f.report},
	}
}

func (f *fixture) spawn(spec agent.Spec) *Handle {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	h, err := f.provider.Spawn(ctx, spec)
	if err != nil {
		f.t.Fatalf("Spawn: %v", err)
	}
	ah := h.(*Handle)
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = ah.Stop(ctx)
	})
	return ah
}

func (f *fixture) readReport() stubReport {
	f.t.Helper()
	var r stubReport
	b, err := os.ReadFile(f.report)
	if err != nil {
		f.t.Fatalf("stub report: %v", err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		f.t.Fatalf("stub report: %v", err)
	}
	return r
}

func drain(t *testing.T, h agent.Handle) []agent.Event {
	t.Helper()
	var out []agent.Event
	timer := time.NewTimer(testTimeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			t.Fatalf("timed out; events so far: %v", kinds(out))
		}
	}
}

func kinds(evs []agent.Event) []agent.EventKind {
	out := make([]agent.EventKind, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Kind())
	}
	return out
}

func terminalOf(t *testing.T, evs []agent.Event) agent.ResultEvent {
	t.Helper()
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	r, ok := evs[len(evs)-1].(agent.ResultEvent)
	if !ok {
		t.Fatalf("last event is %T, want ResultEvent; kinds %v", evs[len(evs)-1], kinds(evs))
	}
	return r
}

// marshalAll renders every event as the runner would persist it.
func marshalAll(t *testing.T, evs []agent.Event) string {
	t.Helper()
	var b strings.Builder
	for _, ev := range evs {
		raw, err := agent.MarshalEvent(ev)
		if err != nil {
			t.Fatalf("MarshalEvent: %v", err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// bypassSecurity is the effective policy at the bypass level: index 0 on
// every dimension.
func bypassSecurity() *agent.ExecutionSecurity {
	return &agent.ExecutionSecurity{Version: 1, Levels: agent.ExecutionSecurityLevels{
		ToolApproval: agent.ToolApprovalBypass, FileRead: agent.FileReadHost, FileWrite: agent.FileWriteHost,
		Network: agent.NetworkOpen, Credentials: agent.CredentialsAmbientHostLogin, Isolation: agent.IsolationHostUser,
	}}
}
