package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Process is an agent child process with a Client on its standard input
// and output.
type Process struct {
	*Client

	cmd      *exec.Cmd
	exited   chan struct{}
	waitErr  error
	stopOnce sync.Once
	stopErr  error
}

// Start launches cmd and connects a Client to it. The caller builds cmd:
// program path, arguments, working directory, environment and standard
// error. cmd.Stdin and cmd.Stdout must be nil; Start owns them.
//
// Environment: a nil cmd.Env passes this whole process's environment to
// the agent. Build cmd.Env explicitly with only what the agent needs.
//
// Standard error: a nil cmd.Stderr is discarded. To keep a bounded tail,
// set cmd.Stderr to a writer that retains only the last N bytes. A writer
// that is not an *os.File makes cmd.Wait wait until every holder of the
// pipe closes it; set cmd.WaitDelay to bound that.
//
// End the process with Shutdown or Close. If the agent exits on its own, its output
// reaches end of file, calls in flight fail with ErrClosed wrapping io.EOF,
// and Exited is closed. A grandchild the agent started that keeps the
// agent's output open delays that end of file: calls in flight then stay
// blocked until their context ends or Shutdown or Close runs, while Exited
// is already closed. This package does not put the agent in its own
// process group; set cmd.SysProcAttr for that.
func Start(cmd *exec.Cmd, opts Options) (*Process, error) {
	if cmd.Stdin != nil || cmd.Stdout != nil {
		return nil, errors.New("acp: Start owns cmd.Stdin and cmd.Stdout; leave them nil")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	// An os.Pipe rather than cmd.StdoutPipe: Wait must not close the read
	// end while frames the agent wrote before exiting are still unread.
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	cmd.Stdout = outW
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("acp: start agent: %w", err)
	}
	_ = outW.Close()

	c, err := NewClient(outR, stdin, opts)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = outR.Close()
		return nil, err
	}
	p := &Process{Client: c, cmd: cmd, exited: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

// Exited is closed when the child process has exited.
func (p *Process) Exited() <-chan struct{} { return p.exited }

// ExitErr returns cmd.Wait's result once the process has exited (nil for a
// zero exit status), and nil before.
func (p *Process) ExitErr() error {
	select {
	case <-p.exited:
		return p.waitErr
	default:
		return nil
	}
}

// ProcessCloseGrace is how long Process.Close lets the agent exit on its
// own after its input closes before killing it. Call Shutdown to choose
// the time.
const ProcessCloseGrace = 2 * time.Second

// Close stops the agent and reaps it: it is Shutdown with a deadline of
// ProcessCloseGrace. The Client's own Close does not touch the process, so
// a Process must be closed through this method or Shutdown. Safe to call
// more than once and after Shutdown.
func (p *Process) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), ProcessCloseGrace)
	defer cancel()
	return p.Shutdown(ctx)
}

// Pid returns the child's process id.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// Shutdown ends the session with the agent: it closes the agent's input so
// the agent can exit on its own, waits for it until ctx ends, then kills it,
// and finally closes the Client, which waits for the caller's handlers
// serving agent requests to return. Closing the input does not wait for a
// write in progress, so an agent that stopped reading cannot hold Shutdown
// past ctx; the blocked call fails with ErrClosed. It returns the
// process's exit error and is safe to call more than once.
func (p *Process) Shutdown(ctx context.Context) error {
	p.stopOnce.Do(func() {
		p.closeInput()
		select {
		case <-p.exited:
		case <-ctx.Done():
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
		_ = p.Client.Close()
		p.stopErr = p.waitErr
	})
	return p.stopErr
}
