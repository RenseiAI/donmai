//go:build unix

package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/runtime/mcp"
)

// The processes of a gemini session are a running tool and the MCP servers. They
// get no TERM. An ordinary stop kills the tool at once, and a server some time
// after it closed the input.
func TestMoveClock(t *testing.T) {
	t.Parallel()
	t.Run("tool", func(t *testing.T) {
		t.Parallel()
		movetest.Adapter{Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
			command := "touch ready; sleep 2; mv partial saved"
			if s.Helper {
				command = "(" + command + ") & exit 0" // it keeps the output open
			}
			return startMoving(t, s, `{"functionCall":{"id":"call-1","name":"Bash","args":{"command":"`+command+`"}}}`, agent.Spec{})
		}}.Check(t)
	})
	t.Run("server", func(t *testing.T) {
		t.Parallel()
		const server = `while read -r line; do
	id=${line##*'"id":'}; id=${id%%[!0-9]*}
	case "$line" in
	*'"initialize"'*) echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"s","version":"1"}}}' ;;
	*'"tools/list"'*) echo '{"jsonrpc":"2.0","id":'"$id"',"result":{"tools":[{"name":"t","inputSchema":{"type":"object"}}]}}'; touch "$0/ready" ;;
	esac
done
sleep 4; mv "$0/partial" "$0/saved"`
		movetest.Adapter{Own: 3 * time.Second, NoGroup: true, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
			return startMoving(t, s, `{"text":"done"}`, agent.Spec{
				MCPServers: []agent.MCPServerConfig{{Name: "slow", Command: "sh", Args: []string{"-c", server, s.Dir}}},
			})
		}}.Check(t)
	})
}

// startMoving starts a session whose model answers every turn with part. Its
// stop waits for the events, because Stop alone returns before all is gone.
func startMoving(t *testing.T, s movetest.Session, part string, spec agent.Spec) func(context.Context) error {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"candidates":[{"content":{"parts":[`+part+`]},"finishReason":"STOP"}]}`)
	}))
	t.Cleanup(srv.Close)
	spec.Prompt, spec.Cwd, spec.Autonomous, spec.AllowedTools = "save", s.Dir, true, []string{"Bash"}
	h, err := mustNew(t, srv.URL).Spawn(s.Run, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return func(ctx context.Context) error {
		err := h.Stop(ctx)
		for range h.Events() { //nolint:revive // drain until the session has ended
		}
		return err
	}
}

type slowMCPClient struct {
	mcp.Client
	closing *atomic.Int32
	both    chan struct{}
}

func (c slowMCPClient) Close() error {
	if c.closing.Add(1) == 2 {
		close(c.both)
	}
	select {
	case <-c.both:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// Servers closed one after the other would not share the grace: the first
// could spend all of it. That also holds if the move joins later.
func TestMoveClosesServersTogether(t *testing.T) {
	t.Parallel()
	closing, both := &atomic.Int32{}, make(chan struct{})
	b := &mcpBridge{clients: map[string]mcp.Client{"a": slowMCPClient{closing: closing, both: both}, "b": slowMCPClient{closing: closing, both: both}}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ctx, _ = movebudget.WithExit(ctx, new(int64(1000)), 0)
	var clock movebudget.Clock
	time.AfterFunc(100*time.Millisecond, func() { clock.Join(ctx) })
	start := time.Now()
	b.closeOn(&clock)
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("servers closed one after the other: %v", took)
	}
}

// A call that arrives after the run ended must not start a process.
func TestMoveStartsNoFurtherTool(t *testing.T) {
	t.Parallel()
	run, end := context.WithCancel(t.Context())
	end()
	if res := newToolExecutor(t.TempDir(), nil, nil).execute(run, candidateFuncCall{Name: "Bash", Args: map[string]any{"command": "true"}}); !res.isError {
		t.Fatal("a tool started after the end of the run")
	}
}
