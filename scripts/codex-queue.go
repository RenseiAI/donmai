//go:build ignore

// Manual experiment only. See docs/agents/codex-queue.md.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func screen(t *ptyhost.Session) string {
	s, _, err := t.Snapshot()
	if err != nil {
		return ""
	}
	cells := s.Primary
	if s.ActiveBuffer == attachwire.BufferAlt {
		cells = s.Alt
	}
	var b strings.Builder
	for i, c := range cells {
		if i%int(s.Cols) == 0 {
			b.WriteByte('\n')
		}
		if len(c.RuneBytes) == 0 {
			b.WriteByte(' ')
		} else {
			b.Write(c.RuneBytes)
		}
	}
	return b.String()
}

func stop(pid int, done <-chan struct{}) {
	select {
	case <-done:
		return
	default:
	}
	syscall.Kill(pid, syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(4 * time.Second):
		syscall.Kill(pid, syscall.SIGKILL)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		fmt.Println("cleanup timeout")
	}
}

func main() {
	_, ci := os.LookupEnv("CI")
	if ci || len(os.Args) != 2 || os.Args[1] != "--live" {
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 10*time.Minute)
	defer timeout()
	dir, e := os.MkdirTemp("/tmp", "queue-")
	if e != nil {
		fmt.Println("temporary directory failed")
		return
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s")
	url := "unix://" + path
	cmd := exec.Command("codex", "app-server", "-c", "sandbox_mode=read-only", "-c", "approval_policy=on-request", "--listen", url)
	if cmd.Start() != nil {
		fmt.Println("server start failed")
		return
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	defer stop(cmd.Process.Pid, done)
	for i := 0; i < 100 && ctx.Err() == nil; i++ {
		if _, e := os.Stat(path); e == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, e := os.Stat(path); e != nil {
		fmt.Println("no socket")
		return
	}
	t, e := ptyhost.Spawn(ptyhost.Spec{Command: []string{"codex", "--config", "check_for_update_on_startup=false", "-c", "sandbox_mode=read-only", "-c", "approval_policy=on-request", "--remote", url}, Cols: 120, Rows: 40})
	if e != nil {
		fmt.Println("PTY failed")
		return
	}
	defer stop(t.PID(), t.Done())
	time.Sleep(6 * time.Second)
	p := probe{t: t, path: path, ctx: ctx}
	p.ui()
	if !p.ready() {
		fmt.Println("composer unavailable, stopping")
		return
	}
	var loaded struct{ Data []string }
	if !p.call("thread/loaded/list", obj{}, &loaded) || len(loaded.Data) != 1 || loaded.Data[0] == "" {
		fmt.Println("expected one loaded thread", len(loaded.Data))
		return
	}
	p.id = loaded.Data[0]
	keys := make(chan string)
	go func() {
		defer close(keys)
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			select {
			case keys <- in.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		var key string
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-t.Done():
			return
		case k, ok := <-keys:
			if !ok {
				return
			}
			key = k
		}
		switch key {
		case "exit":
			return
		case "draft", "clear", "esc", "sleep", "permission":
			if !p.input(key) {
				return
			}
		case "new":
			if !p.call("watch", obj{}, nil) {
				return
			}
		case "idle", "busy", "pending", "before", "after", "old", "lost":
			params := obj{"threadId": p.id, "clientUserMessageId": "probe-" + key, "input": []obj{{"type": "text", "text": "Reply only with " + key + "stone. No tools."}}}
			var result struct {
				QueuedSubmission struct{ ClientUserMessageId string }
			}
			if p.call("thread/queue/add", params, &result) {
				fmt.Println("accepted", result.QueuedSubmission.ClientUserMessageId == "probe-"+key)
			}
		case "start":
			p.call("thread/queue/start", obj{"threadId": p.id}, &obj{})
		case "status":
		default:
			continue
		}
		time.Sleep(time.Second)
		p.ui()
		p.status()
	}
}

type (
	obj   map[string]any
	probe struct {
		ctx      context.Context
		t        *ptyhost.Session
		path, id string
	}
)

func (p probe) ready() bool {
	s := strings.ToLower(screen(p.t))
	for _, prompt := range []string{"trust", "sign in", "log in", "term=dumb", "press enter", "proceed?", "continue?"} {
		if strings.Contains(s, prompt) {
			return false
		}
	}
	return strings.Contains(s, "›") && (strings.Contains(s, "shortcuts") || strings.Contains(s, "violetdraft"))
}

func (p probe) input(key string) bool {
	text := map[string]string{
		"draft":      "violetdraft",
		"clear":      "\x15",
		"esc":        "\x1b",
		"sleep":      "Run only sleep 60 in the shell, then reply DONE.",
		"permission": "Request escalated shell permission for only echo amber to demonstrate the approval prompt.",
		"new":        "/new",
	}[key]
	if !p.ready() {
		fmt.Println("input refused")
		return false
	}
	if _, err := p.t.WriteInput([]byte(text)); err != nil {
		return false
	}
	if key == "sleep" || key == "permission" || key == "new" {
		time.Sleep(500 * time.Millisecond)
		if !strings.Contains(screen(p.t), "› "+text) {
			fmt.Println("draft not visible")
			return false
		}
		_, err := p.t.WriteInput([]byte("\r"))
		return err == nil
	}
	return true
}

func (p probe) ui() {
	s := strings.ToLower(screen(p.t))
	fmt.Print(time.Now().Format("15:04:05"), " UI ")
	for _, k := range strings.Fields("trust sign login continue term=dumb permissions error context shortcuts update welcome failed enter press sandbox approval connect › violetdraft idlestone busystone pendingstone beforestone afterstone oldstone loststone working queued interrupted retrying reconnecting limit rejected invalid unavailable proceed command yes amber sleep allow request") {
		if strings.Contains(s, k) {
			fmt.Print(k, " ")
		}
	}
	fmt.Println()
}

func (p probe) call(method string, params obj, out any) bool {
	ctx, cancel := context.WithTimeout(p.ctx, 6*time.Second)
	defer cancel()
	// The HTTP authority is never resolved.
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", p.path)
	}}
	defer tr.CloseIdleConnections()
	c, _, err := websocket.Dial(ctx, "ws://localhost", &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}})
	if err != nil {
		fmt.Println("dial failed")
		return false
	}
	defer c.CloseNow()
	c.SetReadLimit(16 << 20)
	// Each operation starts on a fresh connection.
	for i, m := range []string{"initialize", method} {
		if m == "watch" {
			return p.watch(ctx, c, true)
		}
		v := params
		if i == 0 {
			v = obj{"clientInfo": obj{"name": "queue_probe", "version": "1"}, "capabilities": obj{"experimentalApi": true}}
		}
		if wsjson.Write(ctx, c, obj{"id": i + 1, "method": m, "params": v}) != nil {
			fmt.Println(m, "write failed")
			return false
		}
		if m == "thread/queue/add" && params["clientUserMessageId"] == "probe-lost" {
			c.CloseNow()
			fmt.Println("disconnect")
			return false
		}
		for {
			var r struct {
				ID     any
				Method string
				Result json.RawMessage
				Error  *struct {
					Code    int
					Message string
				}
			}
			if wsjson.Read(ctx, c, &r) != nil {
				fmt.Println(m, "read failed")
				return false
			}
			if r.Method != "" {
				if r.ID != nil {
					fmt.Println("server request", r.Method)
				}
				continue
			}
			if r.ID != float64(i+1) {
				fmt.Println("unexpected reply")
				return false
			}
			if r.Error != nil {
				fmt.Println(m, r.Error.Code, "RPC error")
				return false
			}
			if i == 1 {
				if params["clientUserMessageId"] == "probe-pending" {
					p.watch(ctx, c, false)
				}
				if json.Unmarshal(r.Result, out) != nil {
					fmt.Println(m, "invalid reply")
					return false
				}
				return true
			}
			if wsjson.Write(ctx, c, obj{"method": "initialized"}) != nil {
				return false
			}
			break
		}
	}
	return false
}

// Never reply to server requests. Keep the original id even after /new.
func (p probe) watch(ctx context.Context, c *websocket.Conn, switchThread bool) bool {
	if switchThread && !p.input("new") {
		return false
	}
	for ctx.Err() == nil {
		var msg struct {
			ID     any
			Method string
			Params struct{ Thread struct{ ID string } }
		}
		if wsjson.Read(ctx, c, &msg) != nil {
			break
		}
		if msg.ID != nil {
			fmt.Println("server request", msg.Method)
		}
		if msg.Method == "thread/started" {
			id := msg.Params.Thread.ID
			fmt.Println("thread/started different thread", id != "" && id != p.id)
		}
	}
	fmt.Println("full observation window", ctx.Err() == context.DeadlineExceeded)
	return ctx.Err() == context.DeadlineExceeded
}

func (p probe) status() {
	var q struct {
		Data []struct{ ClientUserMessageId string }
	}
	if p.call("thread/queue/list", obj{"threadId": p.id}, &q) {
		fmt.Print("waiting ")
		for _, a := range q.Data {
			if strings.HasPrefix(a.ClientUserMessageId, "probe-") {
				fmt.Print(a.ClientUserMessageId, " ")
			}
		}
		fmt.Println()
	}
	var r struct {
		Thread struct {
			Path  string
			Turns []struct {
				Status string
				Items  []struct {
					Type, ClientId, Status, Command string
					DurationMs                      *int64
				}
			}
		}
	}
	if p.call("thread/read", obj{"threadId": p.id, "includeTurns": true}, &r) {
		rollout(r.Thread.Path, p.id)
		for _, a := range r.Thread.Turns {
			fmt.Print(a.Status)
			for _, b := range a.Items {
				fmt.Print(" ", b.Type, " ", b.Status)
				if strings.Contains(b.Command, "sleep 60") && b.DurationMs != nil {
					fmt.Print(" sleep ms ", *b.DurationMs)
				}
				if strings.HasPrefix(b.ClientId, "probe-") {
					fmt.Print(" ", b.ClientId)
				}
			}
			fmt.Println()
		}
	}
}

// Only examine the rollout returned for this UI's original thread.
func rollout(path, id string) {
	if id == "" || !strings.HasSuffix(path, "-"+id+".jsonl") {
		fmt.Println("no rollout")
		return
	}
	f, e := os.Open(path)
	if e != nil {
		fmt.Println("rollout unavailable")
		return
	}
	defer f.Close()
	scan := bufio.NewScanner(io.LimitReader(f, 32<<20))
	scan.Buffer(nil, 16<<20)
	for scan.Scan() {
		if !strings.Contains(scan.Text(), "probe-lost") {
			continue
		}
		var row struct {
			Type    string
			Payload struct {
				Type string
				Item struct{ Type string }
			}
		}
		if json.Unmarshal(scan.Bytes(), &row) == nil {
			fmt.Println("rollout match", row.Type, row.Payload.Type, row.Payload.Item.Type)
		}
	}
	if scan.Err() != nil {
		fmt.Println("incomplete rollout scan")
	}
}
