package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/provider/acp"
)

func TestHappyPath(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "", nil)
	ir, s := startSession(t, p)

	// Identity and capabilities are sent exactly as configured; with no
	// optional handlers, nothing optional is advertised.
	var meta struct {
		Meta struct {
			Seen struct {
				ProtocolVersion    int                `json:"protocolVersion"`
				ClientInfo         acp.Implementation `json:"clientInfo"`
				ClientCapabilities json.RawMessage    `json:"clientCapabilities"`
			} `json:"seen"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(ir.Raw, &meta); err != nil {
		t.Fatal(err)
	}
	seen := meta.Meta.Seen
	if seen.ProtocolVersion != acp.ProtocolVersion || seen.ClientInfo != testClientInfo {
		t.Fatalf("agent saw version %d, clientInfo %+v", seen.ProtocolVersion, seen.ClientInfo)
	}
	if got, want := string(seen.ClientCapabilities), `{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false,"auth":{"terminal":false}}`; got != want {
		t.Fatalf("capabilities sent %s, want %s", got, want)
	}
	if ir.AgentInfo == nil || ir.AgentInfo.Name != "stub-agent" || !ir.AgentCapabilities.LoadSession || !ir.AgentCapabilities.CanResume() {
		t.Fatalf("initialize answer not recorded: %+v", ir)
	}
	if ag, ok := p.Agent(); !ok || ag.ProtocolVersion != 1 {
		t.Fatalf("negotiated version not recorded: %+v %v", ag, ok)
	}

	if s.Modes == nil || s.Modes.CurrentModeID != "default" || len(s.ConfigOptions) != 1 {
		t.Fatalf("session/new state: %+v", s)
	}
	vals, err := s.ConfigOptions[0].Values()
	if err != nil || len(vals) != 2 || vals[1].Value != "deep" {
		t.Fatalf("grouped config values: %+v %v", vals, err)
	}

	resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("hello")})
	if err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("prompt: %+v %v", resp, err)
	}
	// Every update reached OnUpdate before Prompt returned, in order.
	var kinds []string
	for _, n := range rec.snapshot() {
		if n.SessionID != s.SessionID {
			t.Fatalf("update for session %q", n.SessionID)
		}
		if !n.Update.Known() {
			t.Fatalf("unexpected unknown update %s", n.Update.Raw)
		}
		kinds = append(kinds, n.Update.Kind)
	}
	want := []string{
		acp.UpdatePlan, acp.UpdateAgentThoughtChunk, acp.UpdateAgentMessageChunk, acp.UpdateToolCall,
		acp.UpdateToolCallUpdate, acp.UpdateAvailableCommands, acp.UpdateCurrentMode, acp.UpdateConfigOption,
		acp.UpdateSessionInfo, acp.UpdateUsage,
	}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("update kinds\n got %v\nwant %v", kinds, want)
	}
	u := rec.snapshot()
	if u[0].Update.Plan.Entries[0].Status != "in_progress" ||
		u[3].Update.ToolCall.Kind != "read" || *u[3].Update.ToolCall.Locations[0].Line != 3 ||
		*u[4].Update.ToolCallUpdate.Status != acp.ToolCompleted || u[4].Update.ToolCallUpdate.Content[1].NewText != "b" ||
		u[5].Update.AvailableCommands[0].Name != "review" || u[6].Update.CurrentModeID != "auto" ||
		*u[8].Update.SessionInfo.Title != "Greeting" || u[9].Update.Usage.Cost.Amount != 0.5 {
		t.Fatalf("typed update fields wrong: %+v", u)
	}

	if err := p.SetMode(ctxT(t), s.SessionID, "auto"); err != nil {
		t.Fatalf("set_mode: %v", err)
	}
	opts, err := p.SetConfigOption(ctxT(t), s.SessionID, "model", "deep")
	if cur, _ := opts[0].CurrentString(); err != nil || cur != "deep" {
		t.Fatalf("set_config_option: %+v %v", opts, err)
	}
	if _, err := p.SetBoolConfigOption(ctxT(t), s.SessionID, "fast_mode", true); err != nil {
		t.Fatalf("boolean set_config_option: %v", err)
	}
	list, err := p.ListSessions(ctxT(t), acp.ListSessionsRequest{})
	if err != nil || len(list.Sessions) != 1 || list.NextCursor != "c2" {
		t.Fatalf("session/list: %+v %v", list, err)
	}

	before := len(rec.snapshot())
	loaded, err := p.LoadSession(ctxT(t), acp.LoadSessionRequest{SessionID: "sess-old", Cwd: t.TempDir()})
	if err != nil || loaded.Modes == nil {
		t.Fatalf("session/load: %+v %v", loaded, err)
	}
	if replay := rec.snapshot()[before:]; len(replay) != 2 || replay[0].Update.Kind != acp.UpdateUserMessageChunk {
		t.Fatalf("history replay not delivered before session/load returned: %+v", replay)
	}
	if _, err := p.ResumeSession(ctxT(t), acp.LoadSessionRequest{SessionID: "sess-old", Cwd: t.TempDir()}); err != nil {
		t.Fatalf("session/resume: %v", err)
	}
	if err := p.CloseSession(ctxT(t), s.SessionID); err != nil {
		t.Fatalf("session/close: %v", err)
	}
	if err := p.CloseSession(ctxT(t), "gone"); err != nil {
		t.Fatalf("session/close of an unknown session must count as closed: %v", err)
	}
	if st := p.Stats(); st != (acp.Stats{}) {
		t.Fatalf("no protocol faults expected, got %+v", st)
	}
}

func TestPermissionRequestMidTurn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		handler   acp.PermissionFunc
		wantText  string
		wantFault bool
	}{
		{
			name:     "allow",
			handler:  allowFirst,
			wantText: `"outcome":{"outcome":"selected","optionId":"allow"}`,
		},
		{
			name: "deny",
			handler: func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
				if req.ToolCall.ToolCallID != "t2" || *req.ToolCall.Title != "Run tests" || len(req.Raw) == 0 {
					return acp.PermissionOutcome{}, errors.New("request not decoded")
				}
				return acp.Selected("deny"), nil
			},
			wantText: `"outcome":{"outcome":"selected","optionId":"deny"}`,
		},
		{
			name: "option not offered",
			handler: func(context.Context, acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
				return acp.Selected("forever"), nil
			},
			wantText:  `"code":-32603`,
			wantFault: true,
		},
		{
			name: "handler error",
			handler: func(context.Context, acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
				return acp.PermissionOutcome{}, errors.New("policy unavailable")
			},
			wantText: `"message":"policy unavailable"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, rec := startStub(t, "", func(o *acp.Options) { o.RequestPermission = tc.handler })
			_, s := startSession(t, p)
			resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("permission")})
			if err != nil || resp.StopReason != acp.StopEndTurn {
				t.Fatalf("prompt: %+v %v", resp, err)
			}
			rec.waitText(t, tc.wantText)
			rec.mu.Lock()
			faults := len(rec.protoErrs)
			rec.mu.Unlock()
			if (faults > 0) != tc.wantFault {
				t.Fatalf("protocol faults reported: %d, want any=%v", faults, tc.wantFault)
			}
		})
	}
}

// TestCancelMidTurn proves Cancel sends session/cancel and answers the
// open permission request "cancelled", and that the turn then ends with
// the cancelled stop reason.
func TestCancelMidTurn(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	handlerCtxDone := make(chan struct{})
	p, rec := startStub(t, "", func(o *acp.Options) {
		o.RequestPermission = func(ctx context.Context, _ acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			close(entered)
			<-ctx.Done()
			close(handlerCtxDone)
			return acp.Selected("allow"), nil // ignored: the client already answered
		}
	})
	_, s := startSession(t, p)

	type result struct {
		resp acp.PromptResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		r, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("wait-cancel")})
		done <- result{r, err}
	}()
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("permission request never reached the handler")
	}
	if err := p.Cancel(s.SessionID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(testTimeout):
		t.Fatal("prompt did not end after cancel")
	}
	if r.err != nil || r.resp.StopReason != acp.StopCancelled {
		t.Fatalf("prompt after cancel: %+v %v", r.resp, r.err)
	}
	rec.waitText(t, `"outcome":{"outcome":"cancelled"}`)
	select {
	case <-handlerCtxDone:
	case <-time.After(testTimeout):
		t.Fatal("permission handler context was not cancelled")
	}
	// The connection stays usable for the next turn.
	if resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("quota")}); err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("next turn: %+v %v", resp, err)
	}
}

// TestPromptContextCancelled proves that abandoning a Prompt through its
// context sends session/cancel, returns at once, and that the agent's late
// answer is absorbed rather than reported as a fault.
func TestPromptContextCancelled(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	p, _ := startStub(t, "", func(o *acp.Options) {
		o.RequestPermission = func(ctx context.Context, _ acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			close(entered)
			<-ctx.Done()
			return acp.Cancelled(), nil
		}
	})
	_, s := startSession(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Prompt(ctx, acp.PromptRequest{SessionID: s.SessionID, Prompt: text("wait-cancel")})
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("prompt error %v, want context.Canceled", err)
	}
	deadline := time.Now().Add(testTimeout)
	for p.Stats().LateResponses != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the agent's cancelled answer never arrived: %+v", p.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := p.Stats(); st.UnmatchedResponses != 0 {
		t.Fatalf("late answer reported as unmatched: %+v", st)
	}
}

// TestAgentExitsMidTurn proves a turn in flight fails with ErrClosed when
// the agent dies, after the updates it sent first were delivered.
func TestAgentExitsMidTurn(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "", nil)
	_, s := startSession(t, p)

	done := make(chan error, 1)
	go func() {
		_, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("exit")})
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(testTimeout):
		t.Fatal("prompt did not return after the agent exited")
	}
	if !errors.Is(err, acp.ErrClosed) || !errors.Is(err, io.EOF) {
		t.Fatalf("prompt error %v, want ErrClosed wrapping io.EOF", err)
	}
	rec.waitText(t, "about to exit")
	select {
	case <-p.Exited():
	case <-time.After(testTimeout):
		t.Fatal("process exit not observed")
	}
	var exitErr *exec.ExitError
	if !errors.As(p.ExitErr(), &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("exit error %v, want status 3", p.ExitErr())
	}
	if err := p.SetMode(ctxT(t), s.SessionID, "auto"); !errors.Is(err, acp.ErrClosed) {
		t.Fatalf("call after exit: %v, want ErrClosed", err)
	}
}

func TestRequestTimeout(t *testing.T) {
	t.Parallel()
	p, _ := startStub(t, "", nil)
	_, s := startSession(t, p)

	cases := []struct {
		mode     string
		wantLate int64
	}{
		{mode: "never", wantLate: 0},
		{mode: "late", wantLate: 1},
	}
	for _, tc := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := p.SetMode(ctx, s.SessionID, tc.mode)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: error %v, want DeadlineExceeded", tc.mode, err)
		}
	}
	if err := p.SetMode(ctxT(t), s.SessionID, "answer-late"); err != nil {
		t.Fatalf("answer-late: %v", err)
	}
	deadline := time.Now().Add(testTimeout)
	for p.Stats().LateResponses != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("late answer not absorbed: %+v", p.Stats())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A timed-out call leaves the connection usable.
	if resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("quota")}); err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("prompt after timeout: %+v %v", resp, err)
	}
}

func TestUnknownMessagesTolerated(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "unknown", nil)
	_, s := startSession(t, p)
	rec.waitText(t, "unknown request answer")
	if got := rec.waitText(t, "unknown request answer"); !strings.Contains(got, `"code":-32601`) {
		t.Fatalf("unknown request not answered method-not-found: %s", got)
	}
	var unknownUpdate *acp.SessionNotification
	for _, n := range rec.snapshot() {
		if !n.Update.Known() {
			n := n
			unknownUpdate = &n
		}
	}
	if unknownUpdate == nil || unknownUpdate.Update.Kind != "future_kind" || !strings.Contains(string(unknownUpdate.Update.Raw), `"payload"`) {
		t.Fatalf("unknown update not preserved: %+v", unknownUpdate)
	}
	rec.mu.Lock()
	unknown := append([]acp.UnknownMessage(nil), rec.unknown...)
	rec.mu.Unlock()
	if len(unknown) != 2 {
		t.Fatalf("unknown messages surfaced: %+v", unknown)
	}
	st := p.Stats()
	if st.UnknownUpdates != 1 || st.UnknownNotifications != 1 || st.UnknownRequests != 1 {
		t.Fatalf("stats %+v", st)
	}
	if resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("quota")}); err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("prompt after unknown traffic: %+v %v", resp, err)
	}
}

func TestMalformedFramesSkipped(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "garbage", nil)
	startSession(t, p)
	if st := p.Stats(); st.MalformedFrames != 2 {
		t.Fatalf("malformed frames %d, want 2", st.MalformedFrames)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, err := range rec.protoErrs {
		var fe *acp.FrameError
		if !errors.As(err, &fe) {
			t.Fatalf("protocol error %T %v, want *FrameError", err, err)
		}
	}
}

func TestOversizedMessageEndsConnection(t *testing.T) {
	t.Parallel()
	p, _ := startStub(t, "", func(o *acp.Options) { o.MaxMessageBytes = 4096 })
	_, s := startSession(t, p)
	_, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("oversize")})
	var tooLarge *acp.MessageTooLargeError
	if !errors.Is(err, acp.ErrClosed) || !errors.As(err, &tooLarge) || tooLarge.Limit != 4096 {
		t.Fatalf("error %v, want ErrClosed with *MessageTooLargeError", err)
	}
}

func TestUnsupportedVersion(t *testing.T) {
	t.Parallel()
	for _, v := range []int{0, 2} {
		t.Run(fmt.Sprintf("answers %d", v), func(t *testing.T) {
			t.Parallel()
			p, _ := startStub(t, fmt.Sprintf("version=%d", v), nil)
			_, err := p.Initialize(ctxT(t))
			var ve *acp.VersionError
			if !errors.As(err, &ve) || ve.Offered != 1 || ve.Answered != v || !errors.Is(err, acp.ErrUnsupportedProtocolVersion) {
				t.Fatalf("error %v, want *VersionError{1,%d}", err, v)
			}
			select {
			case <-p.Done():
			case <-time.After(testTimeout):
				t.Fatal("connection left open after a version mismatch")
			}
			if _, err := p.NewSession(ctxT(t), acp.NewSessionRequest{Cwd: t.TempDir()}); err == nil {
				t.Fatal("session/new succeeded after a version mismatch")
			}
		})
	}
}

func TestAuthRequired(t *testing.T) {
	t.Parallel()
	p, _ := startStub(t, "auth", nil)
	ir, err := p.Initialize(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(ir.AuthMethods) != 1 || ir.AuthMethods[0].ID != "test-key" || len(ir.AuthMethods[0].Raw) == 0 {
		t.Fatalf("auth methods: %+v", ir.AuthMethods)
	}
	_, err = p.NewSession(ctxT(t), acp.NewSessionRequest{Cwd: t.TempDir()})
	if !acp.IsAuthRequired(err) {
		t.Fatalf("session/new error %v, want auth required", err)
	}
	if err := p.Authenticate(ctxT(t), "not-advertised"); !errors.Is(err, acp.ErrUnknownAuthMethod) {
		t.Fatalf("authenticate with an unadvertised method: %v", err)
	}
	if err := p.Authenticate(ctxT(t), "test-key"); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if _, err := p.NewSession(ctxT(t), acp.NewSessionRequest{Cwd: t.TempDir()}); err != nil {
		t.Fatalf("session/new after authenticate: %v", err)
	}
}

// TestSecondPromptDuringTurn: Prompt refuses a second turn on a busy
// session and sends nothing; a steering prompt for an agent that documents
// steering goes through Call deliberately.
func TestSecondPromptDuringTurn(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "", nil)
	_, s := startSession(t, p)
	first := make(chan error, 1)
	go func() {
		resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("steer")})
		if err == nil && resp.StopReason != acp.StopEndTurn {
			err = errors.New("first turn stop reason " + resp.StopReason)
		}
		first <- err
	}()
	rec.waitText(t, "working")
	if _, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("go right")}); !errors.Is(err, acp.ErrPromptInProgress) {
		t.Fatalf("second Prompt error %v, want ErrPromptInProgress", err)
	}
	var resp acp.PromptResponse
	if err := p.Call(ctxT(t), acp.MethodSessionPrompt, acp.PromptRequest{SessionID: s.SessionID, Prompt: text("go left")}, &resp); err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("steering prompt: %+v %v", resp, err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	// The refused prompt never reached the agent: it steered with "go left".
	rec.waitText(t, "steered by: go left")
	// The session takes a new turn once the first has ended.
	if resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("quota")}); err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("next turn: %+v %v", resp, err)
	}
}

func TestQuotaNoticePassesThroughAsText(t *testing.T) {
	t.Parallel()
	p, rec := startStub(t, "", nil)
	_, s := startSession(t, p)
	resp, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("quota")})
	if err != nil || resp.StopReason != acp.StopEndTurn {
		t.Fatalf("prompt: %+v %v", resp, err)
	}
	rec.waitText(t, "Quota exhausted for this model. Resets in 3h 10m.")
}

func TestReadTextFileHandler(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	inside := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(inside, []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := acp.NewRootedReader(root)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		handler  bool
		path     string
		wantCaps string
		wantText string
	}{
		{name: "served", handler: true, path: inside, wantCaps: `"readTextFile":true`, wantText: `"content":"two\n"`},
		{name: "outside root", handler: true, path: filepath.Join(filepath.Dir(root), "elsewhere.txt"), wantCaps: `"readTextFile":true`, wantText: `"code":-32602`},
		{name: "missing", handler: true, path: filepath.Join(root, "absent.txt"), wantCaps: `"readTextFile":true`, wantText: `"code":-32002`},
		{name: "not offered", handler: false, path: inside, wantCaps: `"readTextFile":false`, wantText: `"code":-32601`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, rec := startStub(t, "", func(o *acp.Options) {
				if tc.handler {
					o.ReadTextFile = reader.ReadTextFile
				}
			})
			ir, s := startSession(t, p)
			if !strings.Contains(string(ir.Raw), tc.wantCaps) || !strings.Contains(string(ir.Raw), `"writeTextFile":false`) {
				t.Fatalf("advertised capabilities: %s", ir.Raw)
			}
			if _, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("read " + tc.path)}); err != nil {
				t.Fatal(err)
			}
			got := rec.waitText(t, "read answer")
			want := strings.ReplaceAll(tc.wantText, "\n", `\n`)
			if !strings.Contains(got, want) {
				t.Fatalf("read answer %s, want %s", got, want)
			}
		})
	}
}

// TestShutdownLeavesNoGoroutines runs without t.Parallel so no other
// client is alive while it counts.
func TestShutdownLeavesNoGoroutines(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, p *acp.Process, sessionID string)
	}{
		{name: "after a turn", run: func(t *testing.T, p *acp.Process, sid string) {
			if _, err := p.Prompt(ctxT(t), acp.PromptRequest{SessionID: sid, Prompt: text("hello")}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "agent exited mid-turn", run: func(t *testing.T, p *acp.Process, sid string) {
			_, _ = p.Prompt(ctxT(t), acp.PromptRequest{SessionID: sid, Prompt: text("exit")})
		}},
		{name: "with a permission handler blocked", run: func(_ *testing.T, p *acp.Process, sid string) {
			go func() {
				_, _ = p.Prompt(context.Background(), acp.PromptRequest{SessionID: sid, Prompt: text("wait-cancel")})
			}()
			time.Sleep(100 * time.Millisecond)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blocking := func(ctx context.Context, _ acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
				<-ctx.Done()
				return acp.Cancelled(), nil
			}
			p, _ := startStub(t, "", func(o *acp.Options) { o.RequestPermission = blocking })
			_, s := startSession(t, p)
			tc.run(t, p, s.SessionID)
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			_ = p.Shutdown(ctx)
			waitNoClientGoroutines(t)
		})
	}
}
