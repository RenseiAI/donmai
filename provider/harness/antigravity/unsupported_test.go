package antigravity

// Capability refusals (unsupported.go), against the stub agent: a session
// that needs a capability the program did not advertise ends with the typed
// delivery refusal, after the program has exited, for a new session and a
// resumed one alike.

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

var httpMCPServer = agent.MCPServerConfig{Name: "remote", Type: "http", URL: "https" + "://mcp.example.invalid/x"}

// wantAppendRefusal checks err is the typed refusal for appended
// instructions: delivery_unsupported on a prompt channel, naming the
// capability, still a spawn failure.
func wantAppendRefusal(t *testing.T, err error) {
	t.Helper()
	var denial *agent.PromptAdaptationError
	if !errors.As(err, &denial) || denial.Code != agent.PromptDenialDeliveryUnsupported ||
		denial.Channel != agent.PromptChannelHarnessProtocol || denial.Switch != "" ||
		!strings.Contains(denial.Detail, capabilitySystemPrompt) || !strings.Contains(denial.Detail, "system prompt append") {
		t.Fatalf("err = %v, want a delivery_unsupported prompt refusal naming %s", err, capabilitySystemPrompt)
	}
	if !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("err = %v, want it to wrap ErrSpawnFailed", err)
	}
}

// wantMCPRefusal checks err is the typed refusal for an MCP server:
// delivery_unsupported on the MCP server channel, its detail containing
// want.
func wantMCPRefusal(t *testing.T, err error, want string) {
	t.Helper()
	var denial *agent.ToolAdaptationError
	if !errors.As(err, &denial) || denial.Code != agent.ToolDenialDeliveryUnsupported ||
		denial.Channel != agent.ToolChannelMCPServer || !strings.Contains(denial.Detail, want) {
		t.Fatalf("err = %v, want a delivery_unsupported MCP server refusal containing %q", err, want)
	}
	if !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("err = %v, want it to wrap ErrSpawnFailed", err)
	}
}

// processGone reports whether the process pid no longer exists. The
// adapter reaps the program before it returns, so a refused session's pid
// is gone.
func processGone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

// TestUnsupported_TypedRefusalAfterACleanStop: appended instructions
// without the program's system prompt capability, and an HTTP MCP server
// without its HTTP capability, end a new or a resumed session with the
// typed delivery refusal; the program was started, answered initialize,
// was never asked to open or reopen a session, and has exited when the
// refusal is returned.
func TestUnsupported_TypedRefusalAfterACleanStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		resume string // the script of the stored session; "" for a new session
		script string
		mutate func(*agent.Spec)
		check  func(*testing.T, error)
	}{
		{"new session, appended instructions", "", "mcphttp", func(s *agent.Spec) {
			s.SystemPromptAppend = "Follow the house rules."
		}, wantAppendRefusal},
		{"new session, HTTP MCP server", "", "append", func(s *agent.Spec) {
			s.MCPServers = []agent.MCPServerConfig{httpMCPServer}
		}, func(t *testing.T, err error) { wantMCPRefusal(t, err, capabilityHTTPMCP) }},
		{"session/resume, appended instructions", "resume", "resume,mcphttp", func(s *agent.Spec) {
			s.SystemPromptAppend = "Follow the house rules."
		}, wantAppendRefusal},
		{"session/load, HTTP MCP server", "load", "load,append", func(s *agent.Spec) {
			s.MCPServers = []agent.MCPServerConfig{httpMCPServer}
		}, func(t *testing.T, err error) { wantMCPRefusal(t, err, capabilityHTTPMCP) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var f *fixture
			var sid string
			if tc.resume != "" {
				f, sid = resumeFixture(t, tc.resume, "say first")
			} else {
				f = newFixture(t, nil)
			}
			spec := f.spec(tc.script, "recall")
			tc.mutate(&spec)
			var pid atomic.Int64
			spec.OnProcessSpawned = func(p int) { pid.Store(int64(p)) }
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			var h agent.Handle
			var err error
			if sid != "" {
				h, err = f.provider.Resume(ctx, sid, spec)
			} else {
				h, err = f.provider.Spawn(ctx, spec)
			}
			if err == nil {
				_ = h.Stop(context.Background())
				t.Fatal("the session started without a capability it needs")
			}
			tc.check(t, err)
			if pid.Load() == 0 {
				t.Fatal("the program was never started: the refusal must come from initialize")
			}
			if !processGone(int(pid.Load())) {
				t.Fatalf("the program (pid %d) is still running after the refusal", pid.Load())
			}
			r := f.readReport()
			if last := r.Methods[len(r.Methods)-1]; last != "initialize" {
				t.Fatalf("methods = %v, want initialize last: no session opened or reopened", r.Methods)
			}
		})
	}
}

// TestUnsupported_NewSessionRequest: every MCP server or appended
// instruction session/new cannot carry is the typed refusal, never a plain
// error; with both capabilities advertised the request carries both.
func TestUnsupported_NewSessionRequest(t *testing.T) {
	t.Parallel()
	helper, err := agent.WithProtectedRuntimeMCPHeadersHelper(httpMCPServer, "/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	both := acp.AgentCapabilities{
		MCPCapabilities:     acp.MCPCapabilities{HTTP: true},
		SessionCapabilities: acp.SessionCapabilities{SystemPrompt: &acp.SystemPromptCapabilities{}},
	}
	for _, tc := range []struct {
		name string
		spec agent.Spec
		caps acp.AgentCapabilities
		want string
	}{
		{"HTTP server without the capability", agent.Spec{MCPServers: []agent.MCPServerConfig{httpMCPServer}}, acp.AgentCapabilities{}, capabilityHTTPMCP},
		{"headers from a helper command", agent.Spec{MCPServers: []agent.MCPServerConfig{helper}}, both, "helper command"},
		{"a transport the adapter does not pass", agent.Spec{MCPServers: []agent.MCPServerConfig{{Name: "events", Type: "sse", URL: httpMCPServer.URL}}}, both, `transport "sse"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := newSessionRequest("/w/repo", tc.spec, tc.caps)
			var denial *agent.ToolAdaptationError
			if !errors.As(err, &denial) || denial.Code != agent.ToolDenialDeliveryUnsupported ||
				denial.Channel != agent.ToolChannelMCPServer || !strings.Contains(denial.Detail, tc.want) {
				t.Fatalf("err = %v, want a delivery_unsupported MCP server refusal containing %q", err, tc.want)
			}
		})
	}
	t.Run("appended instructions name their channel", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			plan agent.PromptPlan
			want agent.PromptChannel
		}{
			{"harness protocol", agent.PromptPlan{HarnessProtocol: &agent.PromptContent{Text: "p"}, RoleIntent: &agent.PromptContent{Text: "r"}}, agent.PromptChannelHarnessProtocol},
			{"appended base instructions", agent.PromptPlan{BaseInstructions: agent.BaseInstructionPlan{Strategy: agent.BaseInstructionsAppend, Content: &agent.PromptContent{Text: "b"}}}, agent.PromptChannelBaseInstructions},
			{"role intent", agent.PromptPlan{RoleIntent: &agent.PromptContent{Text: "r"}}, agent.PromptChannelRoleIntent},
		} {
			plan := tc.plan
			_, err := newSessionRequest("/w/repo", agent.Spec{SystemPromptAppend: "x", PromptPlan: &plan}, acp.AgentCapabilities{})
			var denial *agent.PromptAdaptationError
			if !errors.As(err, &denial) || denial.Code != agent.PromptDenialDeliveryUnsupported || denial.Channel != tc.want {
				t.Fatalf("%s: err = %v, want a delivery_unsupported refusal on %s", tc.name, err, tc.want)
			}
		}
	})
	t.Run("both advertised", func(t *testing.T) {
		t.Parallel()
		req, err := newSessionRequest("/w/repo", agent.Spec{SystemPromptAppend: "x", MCPServers: []agent.MCPServerConfig{httpMCPServer}}, both)
		if err != nil || req.SystemPrompt == nil || len(req.MCPServers) != 1 || req.MCPServers[0].Type != acp.MCPTransportHTTP {
			t.Fatalf("request %+v, err %v", req, err)
		}
	})
}

// TestUnsupported_SignInRefusalComesFirst: an own-key session whose
// sign-in method the program does not offer is refused for that, not for
// the missing capability it also has.
func TestUnsupported_SignInRefusalComesFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("", "hello")
	spec.AuthMode = agent.AuthBYOK
	spec.Env["GEMINI_API_KEY"] = "test-key-value"
	spec.SystemPromptAppend = "Follow the house rules."
	_, err := f.provider.Spawn(context.Background(), spec)
	var denial *agent.PromptAdaptationError
	if err == nil || errors.As(err, &denial) || !strings.Contains(err.Error(), ownKeyMethod) {
		t.Fatalf("err = %v, want the sign-in method refusal first", err)
	}
}

// TestUnsupported_ReceiptSaysNoMoreThanHappened: adaptation records the
// instructions as delivered and the MCP servers as admitted before the
// program starts; after the refusal at initialize no session started, so
// the last receipt each callback saw is denied. On the refused channel's
// receipt its entries are denied as delivery_unsupported and the others
// are as they were; the other channel's receipt keeps every entry.
func TestUnsupported_ReceiptSaysNoMoreThanHappened(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		script string
		mutate func(*agent.Spec)
		prompt bool // the refused channel is the prompt's; else the MCP server's
	}{
		{"appended instructions", "mcphttp", func(s *agent.Spec) { s.SystemPromptAppend = "Follow the house rules." }, true},
		{"HTTP MCP server", "append", func(s *agent.Spec) { s.MCPServers = []agent.MCPServerConfig{httpMCPServer} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec(tc.script, "hello")
			tc.mutate(&spec)
			var prompts []agent.PromptDeliveryReceipt
			var tools []agent.ToolLifecycleReceipt
			spec.OnPromptAdapted = func(r agent.PromptDeliveryReceipt) error { prompts = append(prompts, r); return nil }
			spec.OnToolLifecycleAdapted = func(r agent.ToolLifecycleReceipt) error { tools = append(tools, r); return nil }
			if h, err := f.provider.Spawn(context.Background(), spec); err == nil {
				_ = h.Stop(context.Background())
				t.Fatal("spawned")
			}
			if len(prompts) != 2 || prompts[0].Decision != "ready" || len(tools) != 2 || tools[0].Decision != "ready" {
				t.Fatalf("prompt receipts %+v, tool receipts %+v; want each ready then denied", prompts, tools)
			}
			if tc.prompt {
				if other := tools[1]; other.Decision != "denied" || !reflect.DeepEqual(other.Entries, tools[0].Entries) {
					t.Fatalf("tool receipt %+v after a prompt refusal; want decision denied with its entries as planned %+v", other, tools[0].Entries)
				}
				last := prompts[1]
				var refused int
				for _, e := range last.Entries {
					switch e.Channel {
					case agent.PromptChannelHarnessProtocol:
						refused++
						if e.Outcome != agent.PromptOutcomeDenied || e.DenialCode != agent.PromptDenialDeliveryUnsupported || e.Delivery != "" || e.ContentDigest == "" {
							t.Fatalf("instructions entry %+v, want denied delivery_unsupported", e)
						}
					case agent.PromptChannelUserPrompt:
						if e.Outcome != agent.PromptOutcomeDelivered {
							t.Fatalf("user prompt entry %+v changed", e)
						}
					}
				}
				if last.Decision != "denied" || refused != 1 {
					t.Fatalf("receipt %+v, want decision denied with the instructions entry denied", last)
				}
				return
			}
			if other := prompts[1]; other.Decision != "denied" || !reflect.DeepEqual(other.Entries, prompts[0].Entries) {
				t.Fatalf("prompt receipt %+v after an MCP refusal; want decision denied with its entries as planned %+v", other, prompts[0].Entries)
			}
			last := tools[1]
			var refused int
			for _, e := range last.Entries {
				if e.Channel == agent.ToolChannelMCPServer {
					refused++
					if e.Outcome != agent.ToolOutcomeDenied || e.DenialCode != agent.ToolDenialDeliveryUnsupported || e.Delivery != "" {
						t.Fatalf("MCP server entry %+v, want denied delivery_unsupported", e)
					}
				} else if e.Outcome == agent.ToolOutcomeDenied {
					t.Fatalf("entry %+v denied, want only the MCP server's", e)
				}
			}
			if last.Decision != "denied" || refused == 0 {
				t.Fatalf("receipt %+v, want decision denied with the MCP server entry denied", last)
			}
		})
	}
}

// TestUnsupported_RefusalReturnsWhileAChildHoldsStandardError: the program
// started a process that inherited its standard error and outlives it.
// The typed refusal still returns within programOutputWait of the
// program's exit, long before that process lets go of the pipe, with the
// program reaped.
func TestUnsupported_RefusalReturnsWhileAChildHoldsStandardError(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	holder := func() int {
		b, err := os.ReadFile(stderrHolderPath(f.report))
		if err != nil {
			return 0
		}
		pid, _ := strconv.Atoi(string(b))
		return pid
	}
	t.Cleanup(func() {
		if pid := holder(); pid > 0 {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
	spec := f.spec("mcphttp,stderr-holder", "hello")
	spec.SystemPromptAppend = "Follow the house rules."
	var pid atomic.Int64
	spec.OnProcessSpawned = func(p int) { pid.Store(int64(p)) }
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	started := time.Now()
	h, err := f.provider.Spawn(ctx, spec)
	elapsed := time.Since(started)
	if err == nil {
		_ = h.Stop(context.Background())
		t.Fatal("the session started without a capability it needs")
	}
	wantAppendRefusal(t, err)
	if bound := stderrHolderLife / 3; elapsed > bound {
		t.Fatalf("the refusal took %v, want under %v: reaping the program waited on the process holding its standard error", elapsed, bound)
	}
	if pid.Load() == 0 || !processGone(int(pid.Load())) {
		t.Fatalf("program pid %d still exists after the refusal", pid.Load())
	}
	if held := holder(); held == 0 || processGone(held) {
		t.Fatalf("holder pid %d is not running: the test held nothing open", held)
	}
}
