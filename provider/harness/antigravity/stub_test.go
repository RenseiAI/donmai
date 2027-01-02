package antigravity

// A scripted ACP agent standing in for the program. The test binary runs
// it as a child process when stubScriptEnv is set (see TestMain), reached
// through a symbolic link named agy, so the adapter drives a real process
// over real pipes. The stub writes what it observed (argv, environment
// variable names, client identity, the methods called) to the file named by
// stubReportEnv after every message.
//
// Flags (comma-separated in stubScriptEnv):
//
//	auth      advertise sign-in methods; session/new fails with -32000
//	          until authenticate("gemini-api-key") succeeds
//	authurl   like auth, and the -32000 message, a non-JSON stdout line and
//	          a standard error line all carry a sign-in address and code
//	models    session/new offers a model option (stubModelValues, current
//	          stubModelCurrent) and a mode option; session/set_config_option
//	          sets the model
//	models-mismatch  with models: set_config_option answers with the old
//	          current value
//	models-seterror  with models: set_config_option fails
//	resume    advertise session/resume; session ids are unique per process
//	          and each prompt is kept in a history file beside the report,
//	          which session/resume and session/load read back
//	load      advertise session/load, which replays the history as
//	          updates before it answers
//	          (with auth, session/resume and session/load fail with -32000
//	          until authenticated, as session/new does)
//	steer-refuse  a steering prompt is answered with an error
//	steer-late    the turn is answered before its steering prompt
//	steer-hang    a steering prompt is never answered; the turn waits for
//	          session/cancel
//	steer-fold-late  the steering prompt is run inside the turn, but the
//	          turn is answered before it
//	steer-queue   the turn is answered, then the steering prompt is run as
//	          the next turn
//	append    initialize advertises sessionCapabilities.systemPrompt
//	mcphttp   initialize advertises HTTP MCP servers
//	modellist  session/new also lists models the older way (stubListValues,
//	          current stubListCurrent); session/set_model sets one
//	modellist-bad  session/new lists models the older way, unreadably
//	models-bad  session/new offers a model option whose values are unreadable
//	modellist-seterror  with modellist: session/set_model fails
//	opt-<s>, list-<s>  the model option and the older model list, each
//	          empty, bad (unreadable), a (offers gemini-4-neon-high and -low,
//	          current -low) or other (offers gemini-4-flash); see stubGrid
//	models-longid  a model option with a 5000-character id and unreadable values
//	modellist-huge  a model list whose models are a 100 KB string
//	stderr-holder  before reading, start a process that inherits standard
//	          error and outlives the stub by stderrHolderLife; its pid is
//	          written beside the report (stderrHolderPath)
//	save-on-exit  ignore SIGTERM and once the input is closed, save a file for
//	          stubSaveTime
//	ignore-exit  ignore SIGTERM and stay for stubStayTime once the input is
//	          closed
//
// Prompts are scripted by their text:
//
//	hello        plan, thought, a message in two chunks, a tool call and its result
//	echo <x>     answers x
//	permission   a permission request; answers with the outcome
//	ask <json>   a permission request with the given toolCall (and options,
//	             else allow_once, allow_always, reject_once); answers with
//	             the chosen option id or "cancelled"
//	wait-cancel  answers "working", then waits for session/cancel
//	             (with ignore-exit it ends 300 ms after the cancel)
//	quota        a quota notice as message text, then end_turn
//	say <x>      answers x
//	signin-link  a message whose authorization link is split across chunks,
//	             then a plan entry with a device link
//	ignore-cancel answers nothing, ever
//	suspended    a suspension notice as message text, then end_turn
//	quota-error  an error answer carrying a quota code
//	url-error    an error answer and a non-JSON line carrying a sign-in address
//	read <path>  asks for the file and answers with what came back
//	crash        exits with status 3 mid-turn
//	subagent     when the client advertised subagents: announces a child,
//	             delegates to it, runs the child's tool calls and a nested
//	             delegation, reports costs on the child and the root
//	cost-eur     reports a cost in a currency other than US dollars
//	cost-noamount reports a cost without an amount, then one with a null amount
//	cost-zero    reports a cost of 0 US dollars
//	foreign-child  a child's cost and message before the root announces it
//	announce-elsewhere  an unknown session announces a child and delegates
//	announce-root  a child announces the root session as its own child
//	suspended-elsewhere  an unknown session announces a child that then
//	          speaks; the root's only message is a suspension notice
//	subagent-repeat-id  when the client advertised subagents: a child and a
//	          grandchild whose tool calls repeat their parent's ids
//	subagent-slash-ids  when the client advertised subagents: children "a"
//	          and "a/b" whose call ids would read the same unescaped
//	suspended-error     an error answer whose data carries TOS_VIOLATION
//	validation-error    an error answer whose data carries VALIDATION_REQUIRED
//	subscription-error  an error answer whose data carries SUBSCRIPTION_REQUIRED
//	quota-reset-error   an error answer carrying a quota code and a reset
//	                    instant two hours after the answer
//	error-json <object> an error answer that is <object> as given
//	refusal-stop        answers, then ends the turn with stop reason "refusal"
//	abnormal-error      an error answer with no recognized code
//	hold <x>     answers x (after "resumed after: <prior prompts>; "
//	             in a resumed session), then holds the turn open for
//	             stubHold or until a second session/prompt arrives, which
//	             steers it: the turn answers "steered: <text>", the steering
//	             prompt is answered, then the turn
//	show <x>     answers as "hold <x>" does, then ends the turn
//	recall       answers the session's prior prompts
//
// Started as `-p ...` instead of `acp`, the stub is the headless program
// (see runStubHeadless in usage_test.go). When stubRunsEnv names a file,
// every start of the stub appends one line to it.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

const (
	stubScriptEnv = "ACPSTUB_SCRIPT"
	stubReportEnv = "ACPSTUB_REPORT"
	stubRunsEnv   = "ACPSTUB_RUNS"
	// stubSignInText is what the stub prints during a sign-in failure. No
	// event, log line or error the adapter produces may carry it.
	stubSignInText = "visit https://signin.invalid/device?code=ABCD-1234 and enter code ABCD-1234"
)

// stubWatchedEnv are variable names the stub reports present or absent.
var stubWatchedEnv = []string{
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION", "GOOGLE_GENAI_USE_VERTEXAI", "SSH_CONNECTION", "SSH_CLIENT", "GEMINI_HOME", "HOME",
}

type stubReport struct {
	Argv0         string            `json:"argv0"`
	Argv          []string          `json:"argv"`
	IsTTY         [3]bool           `json:"isTTY"`
	Env           map[string]bool   `json:"env"`
	AgyPrefixed   []string          `json:"agyPrefixed"`
	ClientInfo    map[string]string `json:"clientInfo"`
	Methods       []string          `json:"methods"`
	Authenticate  []string          `json:"authenticate"`
	NewSessionKey []string          `json:"newSessionKeys"`
	Prompts       int               `json:"prompts"`
	Cancels       int               `json:"cancels"`
	// Subagents reports that initialize advertised the subagents
	// capability; ConfigSets lists "<configId>=<value>" per
	// session/set_config_option; SessionIDs lists the sessionId of every
	// client request and notification that carried one.
	Subagents  bool     `json:"subagents"`
	ConfigSets []string `json:"configSets"`
	SessionIDs []string `json:"sessionIds"`
	// Steers counts steering prompts taken into a held turn.
	Steers int `json:"steers"`
	// Ran lists every prompt text the stub ran, as a turn or folded into
	// one.
	Ran []string `json:"ran"`
	// NewSession is the last session/new params as sent.
	NewSession json.RawMessage `json:"newSession"`
	// Reopen is the last session/resume or session/load params as sent.
	Reopen json.RawMessage `json:"reopen,omitempty"`
	// ModelSets lists the modelId of every session/set_model.
	ModelSets []string `json:"modelSets"`
}

// stubHold is how long a "hold" turn waits for a steering prompt.
const stubHold = 10 * testlimit.Hang

// stubSteer is a steering prompt handed to a held turn.
type stubSteer struct {
	id   json.RawMessage
	text string
}

// The stub's offered model values under the models flag: four effort
// variants of one model, in the program's own order, a model with no
// effort variants, and a value whose suffix is no effort level.
var stubModelValues = []string{
	"gemini-4-neon-xhigh", "gemini-4-neon-high", "gemini-4-neon-medium", "gemini-4-neon-low",
	"gemini-pro-orchestrator-neon", "gemini-4-neon-turbo",
}

const stubModelCurrent = "gemini-4-neon-medium"

// stubConfigOptions is the stub's option set with model as the current
// model value: a mode option first, then the model option with its values
// in two groups.
func stubConfigOptions(model string) []any {
	return []any{
		map[string]any{
			"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "default",
			"options": []any{map[string]any{"value": "default", "name": "Default"}},
		},
		map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": model,
			"options": []any{
				map[string]any{"group": "neon", "name": "Neon", "options": []any{
					map[string]any{"value": stubModelValues[0], "name": "xhigh"},
					map[string]any{"value": stubModelValues[1], "name": "high"},
					map[string]any{"value": stubModelValues[2], "name": "medium"},
					map[string]any{"value": stubModelValues[3], "name": "low"},
				}},
				map[string]any{"group": "other", "name": "Other", "options": []any{
					map[string]any{"value": stubModelValues[4], "name": "Orchestrator (Neon)"},
					map[string]any{"value": stubModelValues[5], "name": "Turbo"},
				}},
			},
		},
	}
}

type stubAgent struct {
	flags map[string]bool
	out   io.Writer
	wmu   sync.Mutex

	mu        sync.Mutex
	nextID    int
	waiting   map[string]chan json.RawMessage
	cancelled chan struct{}
	authed    bool
	subagents bool
	report    stubReport
	// holding takes a steering prompt while a "hold" turn runs; history is
	// the reopened session's prior prompts.
	holding chan stubSteer
	holdID  string
	history []string
	resumed bool
}

type stubMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func runStubAgent(script string) int {
	if path := os.Getenv(stubRunsEnv); path != "" {
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil { //nolint:gosec // G304: the test names the file.
			_, _ = f.WriteString("run\n")
			_ = f.Close()
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "-p" {
		return runStubHeadless(script)
	}
	a := &stubAgent{
		flags:     map[string]bool{},
		out:       os.Stdout,
		waiting:   map[string]chan json.RawMessage{},
		cancelled: make(chan struct{}),
	}
	for _, f := range strings.Split(script, ",") {
		a.flags[f] = true
	}
	a.report.Argv0 = os.Args[0]
	a.report.Argv = append([]string{}, os.Args[1:]...)
	isTTY := func(f *os.File) bool {
		fd, ok := fileFDInt(f)
		return ok && term.IsTerminal(fd)
	}
	a.report.IsTTY = [3]bool{isTTY(os.Stdin), isTTY(os.Stdout), isTTY(os.Stderr)}
	a.report.Env = map[string]bool{}
	for _, k := range stubWatchedEnv {
		_, a.report.Env[k] = os.LookupEnv(k)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AGY_") {
			a.report.AgyPrefixed = append(a.report.AgyPrefixed, k)
		}
	}
	// Like the program, write the protocol log where --log-file says.
	for i, arg := range os.Args {
		if arg == "--log-file" && i+1 < len(os.Args) {
			_ = os.WriteFile(os.Args[i+1], []byte("stub log\n"), 0o600) //nolint:gosec // G703: the stub writes where the adapter told the program to log.
		}
	}
	a.save()
	if a.flags["stderr-holder"] {
		startStderrHolder()
	}
	if a.flags["save-on-exit"] || a.flags["ignore-exit"] {
		signal.Ignore(syscall.SIGTERM)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m stubMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue
		}
		switch {
		case m.Method == "" && m.ID != nil:
			var id string
			_ = json.Unmarshal(m.ID, &id)
			a.mu.Lock()
			ch := a.waiting[id]
			delete(a.waiting, id)
			a.mu.Unlock()
			if ch != nil {
				body := m.Result
				if m.Error != nil {
					body = m.Error
				}
				ch <- body
			}
		case m.ID == nil:
			a.noteSession(m.Params)
			if m.Method == "session/cancel" {
				a.mu.Lock()
				a.report.Cancels++
				select {
				case <-a.cancelled:
				default:
					close(a.cancelled)
				}
				a.mu.Unlock()
				a.save()
			}
		default:
			a.arm(m)
			go a.request(m)
		}
	}
	if a.flags["save-on-exit"] {
		time.Sleep(stubSaveTime)
		_ = os.Rename("partial", "saved")
	}
	if a.flags["ignore-exit"] {
		time.Sleep(stubStayTime)
	}
	return 0
}

// stubSaveTime is how long the save-on-exit flag saves.
const stubSaveTime = 2 * time.Second

// stubStayTime is how long the ignore-exit flag stays. Every stop kills the
// stub long before that.
const stubStayTime = 30 * time.Second

// stderrHolderLife is how long the stderr-holder process keeps the stub's
// standard error open.
const stderrHolderLife = 30 * time.Second

// stderrHolderPath is where the stderr-holder flag writes the holding
// process's pid.
func stderrHolderPath(report string) string { return report + ".holder" }

// startStderrHolder starts a process that inherits the stub's standard
// error and is never waited for, so it holds that pipe open after the stub
// exits.
func startStderrHolder() {
	cmd := exec.Command("/bin/sleep", strconv.Itoa(int(stderrHolderLife/time.Second))) //nolint:gosec // G204: a fixed system command; the argument is a constant.
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return
	}
	_ = os.WriteFile(stderrHolderPath(os.Getenv(stubReportEnv)), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600) //nolint:gosec // G703: the test names the report path.
}

// stubSaveMu serializes a stub process's report writes: the snapshot is
// taken and renamed into place under it, so concurrent request goroutines
// never share the temporary file and the last rename carries the newest
// snapshot. The temporary name carries the process id, so two stub
// processes of one test (a resumed session beside the old one) never share
// it either; each rename replaces the report whole.
var stubSaveMu sync.Mutex

func (a *stubAgent) save() {
	path := os.Getenv(stubReportEnv)
	if path == "" {
		return
	}
	stubSaveMu.Lock()
	defer stubSaveMu.Unlock()
	a.mu.Lock()
	b, _ := json.Marshal(a.report)
	a.mu.Unlock()
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if os.WriteFile(tmp, b, 0o600) == nil { //nolint:gosec // G703: the test names the report path.
		_ = os.Rename(tmp, path) //nolint:gosec // G703: as above.
	}
}

func (a *stubAgent) send(v any) {
	b, _ := json.Marshal(v)
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_, _ = a.out.Write(append(b, '\n'))
}

func (a *stubAgent) raw(line string) {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_, _ = io.WriteString(a.out, line+"\n")
}

func (a *stubAgent) result(id json.RawMessage, v any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": v})
}

func (a *stubAgent) fail(id json.RawMessage, code int, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg, "data": map[string]any{"detail": msg}}})
}

func (a *stubAgent) update(sid string, u map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": u}})
}

func (a *stubAgent) chunk(sid, id, text string) {
	a.update(sid, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": id, "content": map[string]any{"type": "text", "text": text}})
}

func (a *stubAgent) ask(method string, params any) json.RawMessage {
	a.mu.Lock()
	a.nextID++
	id := fmt.Sprintf("agent-%d", a.nextID)
	ch := make(chan json.RawMessage, 1)
	a.waiting[id] = ch
	a.mu.Unlock()
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return <-ch
}

func (a *stubAgent) record(f func(r *stubReport)) {
	a.mu.Lock()
	f(&a.report)
	a.mu.Unlock()
	a.save()
}

// noteSession records the sessionId a client message carried, if any.
func (a *stubAgent) noteSession(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) == nil && p.SessionID != "" {
		a.record(func(r *stubReport) { r.SessionIDs = append(r.SessionIDs, p.SessionID) })
	}
}

func (a *stubAgent) request(m stubMsg) {
	a.record(func(r *stubReport) { r.Methods = append(r.Methods, m.Method) })
	a.noteSession(m.Params)
	switch m.Method {
	case "initialize":
		var p struct {
			ClientInfo   map[string]string `json:"clientInfo"`
			Capabilities struct {
				Subagents json.RawMessage `json:"subagents"`
			} `json:"clientCapabilities"`
		}
		_ = json.Unmarshal(m.Params, &p)
		subagents := len(p.Capabilities.Subagents) > 0 && string(p.Capabilities.Subagents) != "null"
		a.mu.Lock()
		a.subagents = subagents
		a.mu.Unlock()
		a.record(func(r *stubReport) { r.ClientInfo = p.ClientInfo; r.Subagents = subagents })
		var methods []any
		if a.flags["auth"] || a.flags["authurl"] {
			methods = []any{
				map[string]any{"id": "oauth-personal", "name": "Log in with Google"},
				map[string]any{"id": ownKeyMethod, "name": "Key"},
			}
		}
		if a.flags["authurl"] {
			a.raw(stubSignInText)
			_, _ = fmt.Fprintln(os.Stderr, stubSignInText)
		}
		caps := a.agentCapabilities()
		if a.flags["load"] {
			caps["loadSession"] = true
		}
		if a.flags["resume"] {
			sc, _ := caps["sessionCapabilities"].(map[string]any)
			if sc == nil {
				sc = map[string]any{}
			}
			sc["resume"] = map[string]any{}
			caps["sessionCapabilities"] = sc
		}
		a.result(m.ID, map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": caps,
			"authMethods":       methods,
			"agentInfo":         map[string]any{"name": "stub-agent", "version": "0.0.1"},
		})
	case "authenticate":
		var p struct {
			MethodID string `json:"methodId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.record(func(r *stubReport) { r.Authenticate = append(r.Authenticate, p.MethodID) })
		if p.MethodID == ownKeyMethod && os.Getenv("GEMINI_API_KEY") != "" {
			a.mu.Lock()
			a.authed = true
			a.mu.Unlock()
			a.result(m.ID, map[string]any{})
			return
		}
		a.fail(m.ID, -32000, "Authentication required")
	case "session/new":
		var p map[string]json.RawMessage
		_ = json.Unmarshal(m.Params, &p)
		keys := make([]string, 0, len(p))
		for k := range p {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		a.record(func(r *stubReport) { r.NewSessionKey, r.NewSession = keys, append(json.RawMessage{}, m.Params...) })
		a.mu.Lock()
		authed := a.authed
		a.mu.Unlock()
		if (a.flags["auth"] || a.flags["authurl"]) && !authed {
			msg := "Authentication required"
			if a.flags["authurl"] {
				msg += ": " + stubSignInText
			}
			a.fail(m.ID, -32000, msg)
			return
		}
		if res, ok := stubModelSurfaces(a.flags); ok {
			if a.flags["resume"] || a.flags["load"] {
				res["sessionId"] = fmt.Sprintf("stub-session-%d", os.Getpid())
			}
			a.result(m.ID, res)
			return
		}
		if a.flags["resume"] || a.flags["load"] {
			a.result(m.ID, map[string]any{"sessionId": fmt.Sprintf("stub-session-%d", os.Getpid())})
			return
		}
		if a.flags["models"] {
			a.result(m.ID, map[string]any{"sessionId": "stub-session-1", "configOptions": stubConfigOptions(stubModelCurrent)})
			return
		}
		a.result(m.ID, map[string]any{"sessionId": "stub-session-1"})
	case "session/set_config_option":
		if a.gridSetConfig(m) {
			return
		}
		var p struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.record(func(r *stubReport) { r.ConfigSets = append(r.ConfigSets, p.ConfigID+"="+p.Value) })
		if !a.flags["models"] || p.ConfigID != "model" {
			a.fail(m.ID, -32602, "unknown option")
			return
		}
		switch {
		case a.flags["models-seterror"]:
			a.fail(m.ID, -32603, "cannot set the model")
		case a.flags["models-mismatch"]:
			a.result(m.ID, map[string]any{"configOptions": stubConfigOptions(stubModelCurrent)})
		default:
			a.result(m.ID, map[string]any{"configOptions": stubConfigOptions(p.Value)})
		}
	case "session/set_model":
		a.setModel(m)
	case "session/prompt":
		if a.steer(m) {
			return
		}
		a.prompt(m)
	case "session/resume", "session/load":
		a.reopen(m)
	default:
		a.fail(m.ID, -32601, "method not found")
	}
}

func (a *stubAgent) prompt(m stubMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	text := ""
	if len(p.Prompt) > 0 {
		text = p.Prompt[0].Text
	}
	sid := p.SessionID
	// Stored before it is counted: a test that saw the count may resume at once.
	a.remember(sid, text)
	a.record(func(r *stubReport) { r.Prompts++ })
	a.record(func(r *stubReport) { r.Ran = append(r.Ran, text) })
	end := func(reason string) { a.result(m.ID, map[string]any{"stopReason": reason}) }
	switch {
	case strings.HasPrefix(text, "hold "):
		a.hold(m, sid, strings.TrimPrefix(text, "hold "))
	case strings.HasPrefix(text, "show "):
		a.show(sid, strings.TrimPrefix(text, "show "))
		end("end_turn")
	case text == "recall":
		a.mu.Lock()
		history := strings.Join(a.history, " | ")
		a.mu.Unlock()
		a.chunk(sid, "m1", "history: "+history)
		end("end_turn")
	case text == "hello":
		a.update(sid, map[string]any{"sessionUpdate": "plan", "entries": []any{map[string]any{"content": "say hello", "priority": "high", "status": "in_progress"}}})
		a.update(sid, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "think"}})
		a.update(sid, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "ing"}})
		a.chunk(sid, "m1", "Hel")
		a.chunk(sid, "m1", "lo")
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Read file", "kind": "read", "status": "pending", "rawInput": map[string]any{"path": "a.go"}})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed", "content": []any{
			map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "package a"}},
		}})
		a.chunk(sid, "m2", "Done.")
		end("end_turn")
	case strings.HasPrefix(text, "echo "):
		a.chunk(sid, "m1", strings.TrimPrefix(text, "echo "))
		end("end_turn")
	case strings.HasPrefix(text, "ask "):
		a.chunk(sid, "m1", "permission: "+a.askPermission(sid, strings.TrimPrefix(text, "ask ")))
		end("end_turn")
	case text == "permission":
		body := a.ask("session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  map[string]any{"toolCallId": "t2", "title": "Run tests"},
			"options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		})
		var ans struct {
			Outcome struct {
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(body, &ans)
		a.chunk(sid, "m1", "permission: "+ans.Outcome.OptionID)
		end("end_turn")
	case text == "wait-cancel":
		a.chunk(sid, "m1", "working")
		<-a.cancelled
		if a.flags["ignore-exit"] {
			// The console starts its limit when the turn ends. This gap
			// keeps that limit clearly after the TERM of the owner.
			time.Sleep(300 * time.Millisecond)
		}
		end("cancelled")
	case text == "quota":
		a.chunk(sid, "m1", "RESOURCE_EXHAUSTED: You have exhausted your capacity on this model. Resets in 3h 10m.")
		end("end_turn")
	case strings.HasPrefix(text, "say "):
		// An ordinary answer, sent as given.
		a.chunk(sid, "m1", strings.TrimPrefix(text, "say "))
		end("end_turn")
	case text == "signin-link":
		// A sign-in link split across two chunks of one message, then
		// wait for the client to cancel.
		a.chunk(sid, "m1", "Open https://accounts.invalid/o/auth?client_id=abc&redirect_u")
		a.chunk(sid, "m1", "ri=http%3A%2F%2Flocalhost&response_type=code&scope=x to continue.")
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2})
		a.update(sid, map[string]any{"sessionUpdate": "plan", "entries": []any{map[string]any{"content": "visit https://x.invalid/device?user_code=WXYZ", "priority": "high", "status": "pending"}}})
		end("end_turn")
	case text == "ignore-cancel":
		// Never answers the turn, whatever the client sends.
		a.chunk(sid, "m1", "busy")
		select {}
	case text == "suspended":
		a.chunk(sid, "m1", "This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.")
		end("end_turn")
	case text == "quota-error":
		a.fail(m.ID, -32603, "QUOTA_EXHAUSTED: usage limit reached")
	case text == "url-error":
		a.raw(stubSignInText)
		a.fail(m.ID, -32603, "internal error: "+stubSignInText)
	case strings.HasPrefix(text, "read "):
		body := a.ask("fs/read_text_file", map[string]any{"sessionId": sid, "path": strings.TrimPrefix(text, "read ")})
		a.chunk(sid, "m1", "read: "+string(body))
		end("end_turn")
	case text == "subagent":
		a.mu.Lock()
		advertised := a.subagents
		a.mu.Unlock()
		if !advertised {
			a.chunk(sid, "m1", "no subagents")
			end("end_turn")
			return
		}
		const child, grandchild = "stub-child-1", "stub-grandchild-1"
		session := func(id string) []any { return []any{map[string]any{"type": "session", "sessionId": id}} }
		a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": child, "title": "Investigator"})
		// Child work before any tool call references the child: no parent
		// is known yet.
		a.update(child, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c0", "title": "Early", "status": "completed"})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Delegate", "kind": "other", "status": "in_progress", "content": session(child)})
		a.update(child, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "title": "Run tests", "kind": "execute", "status": "pending", "rawInput": map[string]any{"cmd": "go test"}})
		a.chunk(child, "cm1", "child text")
		a.update(child, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "status": "completed", "content": []any{
			map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "ok"}},
		}})
		a.update(child, map[string]any{"sessionUpdate": "subagent_update", "sessionId": grandchild})
		a.update(child, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c2", "title": "Nested", "status": "completed", "content": session(grandchild)})
		a.update(child, map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100, "cost": map[string]any{"amount": 9, "currency": "USD"}})
		// A session reference to a session never announced as a child is
		// not a delegation.
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t2", "title": "Wait", "status": "completed", "content": session("stub-other")})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed", "content": []any{
			map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "child done"}},
		}})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 20, "size": 100, "cost": map[string]any{"amount": 0.25, "currency": "USD"}})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 30, "size": 100, "cost": map[string]any{"amount": 0.4, "currency": "USD"}})
		a.chunk(sid, "m1", "Done.")
		end("end_turn")
	case text == "subagent-repeat-id":
		a.repeatIDs(sid, end)
	case text == "subagent-slash-ids":
		a.slashedIDs(sid, end)
	case text == "cost-eur":
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": 0.3, "currency": "USD"}})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": 1, "currency": "EUR"}})
		a.chunk(sid, "m1", "ok")
		end("end_turn")
	case text == "cost-noamount":
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": 0.3, "currency": "USD"}})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"currency": "USD"}})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": nil, "currency": "USD"}})
		a.chunk(sid, "m1", "ok")
		end("end_turn")
	case text == "cost-zero":
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": 0, "currency": "USD"}})
		a.chunk(sid, "m1", "ok")
		end("end_turn")
	case text == "foreign-child":
		a.update("c2", map[string]any{"sessionUpdate": "usage_update", "used": 1, "size": 2, "cost": map[string]any{"amount": 9, "currency": "USD"}})
		a.chunk("c2", "cm1", "child says hi")
		a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": "c2"})
		end("end_turn")
	case text == "announce-elsewhere":
		a.update("x9", map[string]any{"sessionUpdate": "subagent_update", "sessionId": "x9c"})
		a.update("x9", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "k0", "title": "Delegate", "status": "completed", "content": []any{map[string]any{"type": "session", "sessionId": "x9c"}}})
		a.chunk("x9", "xm1", "elsewhere")
		a.chunk(sid, "m1", "ok")
		end("end_turn")
	case text == "suspended-elsewhere":
		a.update("x9", map[string]any{"sessionUpdate": "subagent_update", "sessionId": "x9c"})
		a.chunk("x9c", "xm1", "elsewhere")
		a.chunk(sid, "m1", "This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.")
		end("end_turn")
	case text == "announce-root":
		a.update(sid, map[string]any{"sessionUpdate": "subagent_update", "sessionId": "c1"})
		a.update("c1", map[string]any{"sessionUpdate": "subagent_update", "sessionId": sid})
		a.chunk(sid, "m1", "still here")
		end("end_turn")
	case text == "suspended-error":
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code": -32603, "message": "permission denied",
			"data": map[string]any{"error": map[string]any{"code": 403, "status": "PERMISSION_DENIED", "details": []any{map[string]any{"reason": "TOS_VIOLATION"}}}},
		}})
	case text == "validation-error":
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code": -32603, "message": "permission denied",
			"data": map[string]any{"error": map[string]any{"code": 403, "status": "PERMISSION_DENIED", "details": []any{map[string]any{"reason": "VALIDATION_REQUIRED"}}}},
		}})
	case text == "subscription-error":
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32603, "message": "SUBSCRIPTION_REQUIRED: this account has no eligible subscription"}})
	case text == "quota-reset-error":
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code": -32603, "message": "quota",
			"data": map[string]any{"error": map[string]any{"code": 429, "details": []any{
				map[string]any{"reason": "QUOTA_EXHAUSTED", "metadata": map[string]any{"quotaResetTimeStamp": time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)}},
			}}},
		}})
	case strings.HasPrefix(text, "error-json "):
		a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": json.RawMessage(strings.TrimPrefix(text, "error-json "))})
	case text == "refusal-stop":
		a.chunk(sid, "m1", "I can't help with that.")
		end("refusal")
	case text == "abnormal-error":
		a.fail(m.ID, -32603, "internal error")
	case text == "crash":
		a.chunk(sid, "m1", "about to exit")
		os.Exit(3)
	case text == "cost-usd":
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1000, "size": 100000, "cost": map[string]any{"amount": 0.42, "currency": "USD"}})
		a.chunk(sid, "m1", "priced")
		end("end_turn")
	case text == "hostile":
		a.chunk(sid, "m1", "safe \x1b]52;c;cHduZWQ=\x07\x1b]2;evil-title\x07\x1b[?1049htext")
		end("end_turn")
	default:
		a.chunk(sid, "m1", text)
		end("end_turn")
	}
}

// historyFile is where a session's prompts are kept under the resume and
// load flags, standing in for the program's own session store.
func historyFile(sid string) string {
	return os.Getenv(stubReportEnv) + "." + filepath.Base(sid) + ".history"
}

// remember keeps a prompt in the session's history file.
func (a *stubAgent) remember(sid, text string) {
	if !a.flags["resume"] && !a.flags["load"] {
		return
	}
	f, err := os.OpenFile(historyFile(sid), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: a test temp path.
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintln(f, strings.ReplaceAll(text, "\n", " "))
}

// reopen answers session/resume and session/load from the history file.
func (a *stubAgent) reopen(m stubMsg) {
	if (m.Method == "session/resume" && !a.flags["resume"]) || (m.Method == "session/load" && !a.flags["load"]) {
		a.fail(m.ID, -32601, "method not found")
		return
	}
	a.record(func(r *stubReport) { r.Reopen = append(json.RawMessage(nil), m.Params...) })
	a.mu.Lock()
	authed := a.authed
	a.mu.Unlock()
	if a.flags["auth"] && !authed {
		a.fail(m.ID, -32000, "Authentication required")
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	b, err := os.ReadFile(historyFile(p.SessionID))
	if err != nil {
		a.fail(m.ID, -32002, "session not found")
		return
	}
	history := strings.Split(strings.TrimSpace(string(b)), "\n")
	a.mu.Lock()
	a.history, a.resumed = history, true
	a.mu.Unlock()
	if m.Method == "session/load" {
		for i, line := range history {
			a.update(p.SessionID, map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": line}})
			a.chunk(p.SessionID, fmt.Sprintf("r%d", i), "replayed: "+line)
		}
	}
	a.result(m.ID, map[string]any{})
}

// promptText is the first text block of a session/prompt.
func promptText(m stubMsg) string {
	var p struct {
		Prompt []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if len(p.Prompt) == 0 {
		return ""
	}
	return p.Prompt[0].Text
}

// arm opens the held turn for a "hold" prompt in the read loop, before any
// later message is read, so a steering prompt never races the turn it
// steers.
func (a *stubAgent) arm(m stubMsg) {
	if m.Method != "session/prompt" || !strings.HasPrefix(promptText(m), "hold ") {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.holding == nil {
		a.holding, a.holdID = make(chan stubSteer, 1), string(m.ID)
	}
}

// steer hands a session/prompt to a held turn; it reports false when no
// turn is held, and the prompt then runs as a turn of its own.
func (a *stubAgent) steer(m stubMsg) bool {
	a.mu.Lock()
	ch, own := a.holding, a.holdID == string(m.ID)
	a.mu.Unlock()
	if ch == nil || own {
		return false
	}
	text := promptText(m)
	select {
	case ch <- stubSteer{id: m.ID, text: text}:
		a.record(func(r *stubReport) { r.Steers++ })
		return true
	default:
		return false
	}
}

// show answers x, after the prior prompts of a resumed session.
func (a *stubAgent) show(sid, x string) {
	a.mu.Lock()
	prefix := ""
	if a.resumed && len(a.history) > 0 {
		prefix = "resumed after: " + strings.Join(a.history, " | ") + "; "
	}
	a.mu.Unlock()
	a.chunk(sid, "m1", prefix+x)
}

// hold runs a "hold" turn: see the file comment.
func (a *stubAgent) hold(m stubMsg, sid, x string) {
	a.mu.Lock()
	ch := a.holding
	a.mu.Unlock()
	release := func() {
		a.mu.Lock()
		a.holding = nil
		a.mu.Unlock()
	}
	end := func(reason string) { a.result(m.ID, map[string]any{"stopReason": reason}) }
	a.show(sid, x)
	select {
	case st := <-ch:
		release()
		switch {
		case a.flags["steer-refuse"]:
			a.fail(st.id, -32603, "cannot steer this turn")
			end("end_turn")
		case a.flags["steer-late"]:
			end("end_turn")
			a.result(st.id, map[string]any{"stopReason": "end_turn"})
		case a.flags["steer-hang"]:
			<-a.cancelled
			end("cancelled")
		case a.flags["steer-fold-late"]:
			a.record(func(r *stubReport) { r.Ran = append(r.Ran, st.text) })
			a.chunk(sid, "m2", "steered: "+st.text)
			end("end_turn")
			a.result(st.id, map[string]any{"stopReason": "end_turn"})
		case a.flags["steer-queue"]:
			end("end_turn")
			a.record(func(r *stubReport) { r.Ran = append(r.Ran, st.text) })
			a.chunk(sid, "m3", "queued: "+st.text)
			a.result(st.id, map[string]any{"stopReason": "end_turn"})
		default:
			a.record(func(r *stubReport) { r.Ran = append(r.Ran, st.text) })
			a.chunk(sid, "m2", "steered: "+st.text)
			a.result(st.id, map[string]any{"stopReason": "end_turn"})
			end("end_turn")
		}
	case <-time.After(stubHold):
		release()
		end("end_turn")
	case <-a.cancelled:
		release()
		end("cancelled")
	}
}
