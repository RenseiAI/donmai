package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
)

func TestMain(m *testing.M) {
	if spec, ok := os.LookupEnv(stubAgentEnv); ok {
		os.Exit(runStubAgent(spec, os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

// testTimeout bounds every wait in these tests, so a broken client fails a
// test instead of hanging the suite.
const testTimeout = testlimit.Hang

var testClientInfo = acp.Implementation{Name: "contract-test-client", Title: "Contract Test Client", Version: "1.2.3"}

// recorder collects what the client surfaces.
type recorder struct {
	mu        sync.Mutex
	updates   []acp.SessionNotification
	unknown   []acp.UnknownMessage
	protoErrs []error
	changed   chan struct{}
}

func newRecorder() *recorder { return &recorder{changed: make(chan struct{}, 1)} }

func (r *recorder) poke() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

func (r *recorder) onUpdate(n acp.SessionNotification) {
	r.mu.Lock()
	r.updates = append(r.updates, n)
	r.mu.Unlock()
	r.poke()
}

func (r *recorder) onUnknown(u acp.UnknownMessage) {
	r.mu.Lock()
	r.unknown = append(r.unknown, u)
	r.mu.Unlock()
	r.poke()
}

func (r *recorder) onProtocolError(err error) {
	r.mu.Lock()
	r.protoErrs = append(r.protoErrs, err)
	r.mu.Unlock()
	r.poke()
}

func (r *recorder) snapshot() []acp.SessionNotification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]acp.SessionNotification(nil), r.updates...)
}

// texts returns the agent message chunk texts so far.
func (r *recorder) texts() []string {
	var out []string
	for _, n := range r.snapshot() {
		if n.Update.Kind == acp.UpdateAgentMessageChunk {
			out = append(out, n.Update.Chunk.Content.Text)
		}
	}
	return out
}

// waitText waits until an agent message chunk contains sub.
func (r *recorder) waitText(t *testing.T, sub string) string {
	t.Helper()
	deadline := time.After(testTimeout)
	for {
		for _, s := range r.texts() {
			if strings.Contains(s, sub) {
				return s
			}
		}
		select {
		case <-r.changed:
		case <-deadline:
			t.Fatalf("no agent message containing %q; got %q", sub, r.texts())
		}
	}
}

func allowFirst(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
	return acp.Selected(req.Options[0].OptionID), nil
}

func baseOptions(r *recorder) acp.Options {
	return acp.Options{
		ClientInfo:        testClientInfo,
		RequestPermission: allowFirst,
		OnUpdate:          r.onUpdate,
		OnUnknown:         r.onUnknown,
		OnProtocolError:   r.onProtocolError,
	}
}

// startStub runs the scripted agent as a child process.
func startStub(t *testing.T, flags string, mutate func(*acp.Options)) (*acp.Process, *recorder) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$") //nolint:gosec // re-executes this test binary as the stub agent
	cmd.Env = append(os.Environ(), stubAgentEnv+"="+flags)
	cmd.Stderr = os.Stderr
	rec := newRecorder()
	opts := baseOptions(rec)
	if mutate != nil {
		mutate(&opts)
	}
	p, err := acp.Start(cmd, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return p, rec
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// startSession initializes the stub and opens a session in a temp dir.
func startSession(t *testing.T, p *acp.Process) (acp.InitializeResponse, acp.NewSessionResponse) {
	t.Helper()
	ir, err := p.Initialize(ctxT(t))
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	s, err := p.NewSession(ctxT(t), acp.NewSessionRequest{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	return ir, s
}

func text(s string) []acp.ContentBlock { return []acp.ContentBlock{acp.TextBlock(s)} }

// pipeAgent is an in-process agent end: the test reads what the client
// writes and writes what the agent would send, frame by frame.
type pipeAgent struct {
	t      *testing.T
	client *acp.Client
	rec    *recorder
	toCl   *io.PipeWriter
	frames chan map[string]json.RawMessage
}

func newPipeAgent(t *testing.T, mutate func(*acp.Options)) *pipeAgent {
	t.Helper()
	agentOutR, agentOutW := io.Pipe()
	clientOutR, clientOutW := io.Pipe()
	rec := newRecorder()
	opts := baseOptions(rec)
	if mutate != nil {
		mutate(&opts)
	}
	c, err := acp.NewClient(agentOutR, clientOutW, opts)
	if err != nil {
		t.Fatal(err)
	}
	pa := &pipeAgent{t: t, client: c, rec: rec, toCl: agentOutW, frames: make(chan map[string]json.RawMessage, 64)}
	go func() {
		defer close(pa.frames)
		sc := bufio.NewScanner(clientOutR)
		for sc.Scan() {
			line := sc.Bytes()
			var m map[string]json.RawMessage
			if err := json.Unmarshal(line, &m); err != nil {
				t.Errorf("client wrote a non-JSON frame %q", line)
				continue
			}
			pa.frames <- m
		}
	}()
	t.Cleanup(func() {
		_ = c.Close()
		_ = agentOutW.Close()
		_ = clientOutR.Close()
	})
	return pa
}

func (p *pipeAgent) trySend(line string) error {
	_, err := io.WriteString(p.toCl, line+"\n")
	return err
}

func (p *pipeAgent) send(line string) {
	p.t.Helper()
	if err := p.trySend(line); err != nil {
		p.t.Fatalf("agent write: %v", err)
	}
}

func (p *pipeAgent) recv() map[string]json.RawMessage {
	p.t.Helper()
	select {
	case m, ok := <-p.frames:
		if !ok {
			p.t.Fatal("client output closed")
		}
		return m
	case <-time.After(testTimeout):
		p.t.Fatal("no frame from the client")
	}
	return nil
}

// expectSilence fails if the client writes anything within d.
func (p *pipeAgent) expectSilence(d time.Duration) {
	p.t.Helper()
	select {
	case m := <-p.frames:
		p.t.Fatalf("client sent an unexpected frame: %v", m)
	case <-time.After(d):
	}
}

func str(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// initialize completes initialize with the given agent capabilities JSON.
func (p *pipeAgent) initialize(caps string) {
	p.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := p.client.Initialize(context.Background())
		done <- err
	}()
	m := p.recv()
	if str(m["method"]) != acp.MethodInitialize {
		p.t.Fatalf("first frame is %v", m)
	}
	p.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"protocolVersion":1,"agentCapabilities":` + caps + `}}`)
	if err := <-done; err != nil {
		p.t.Fatalf("initialize: %v", err)
	}
}

// waitNoClientGoroutines waits until no goroutine is running code of this
// package's client.
func waitNoClientGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		var leaked []string
		for _, g := range strings.Split(string(buf), "\n\n") {
			if strings.Contains(g, "provider/acp.(*Client)") || strings.Contains(g, "provider/acp.(*Process)") ||
				strings.Contains(g, "provider/acp.Start") {
				leaked = append(leaked, g)
			}
		}
		if len(leaked) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d client goroutines still running:\n%s", len(leaked), strings.Join(leaked, "\n\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
