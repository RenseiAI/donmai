package afcli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// headlessShimLaunchFromEnv reports the headless launch this worker was
// started with, if any.
//
// It answers only when the controller set the workload key: without it the
// worker is either an ordinary direct child or an interactive shim, and both
// keep their released paths untouched (the interactive contract is decoded by
// the PTY driver, which fails closed on a malformed launch itself). With it,
// a launch that does not decode is refused here rather than run directly: the
// controller is waiting for a headless discovery record, and a worker that
// quietly ran unsupervised would hold a seat nobody could adopt.
func headlessShimLaunchFromEnv(lookup func(string) string) (sessionshim.Launch, bool, error) {
	if lookup(sessionshim.EnvWorkload) == "" {
		return sessionshim.Launch{}, false, nil
	}
	launch, err := sessionshim.LaunchFromEnv(lookup)
	if err != nil {
		if errors.Is(err, sessionshim.ErrNoLaunch) {
			return sessionshim.Launch{}, false, fmt.Errorf("session shim: %s is set without %s=1", sessionshim.EnvWorkload, sessionshim.EnvOwnership)
		}
		return sessionshim.Launch{}, false, fmt.Errorf("session shim launch: %w", err)
	}
	return launch, launch.Headless(), nil
}

// headlessRunnerEnv is the runner's environment: this process's own, minus
// the keys that would make the runner decode the launch contract again, plus
// the seat marker that keeps its terminal outbox-before-send behaviour.
//
// Only the gate and the headless keys are removed. The remaining contract
// keys are inert without the gate (LaunchFromEnv answers ErrNoLaunch), and the
// runner-only boundary refuses every one of them to a harness child anyway.
func headlessRunnerEnv(environ []string) []string {
	drop := map[string]bool{
		sessionshim.EnvOwnership:    true,
		sessionshim.EnvWorkload:     true,
		sessionshim.EnvWorkareaPath: true,
		sessionshim.EnvWorkareaRoot: true,
		sessionshim.EnvHeadlessSeat: true,
	}
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if drop[key] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, sessionshim.EnvHeadlessSeat+"=1")
}

// runHeadlessShimSupervisor is a headless worker's shim half. The daemon
// launched this process detached, in its own session, with the headless launch
// contract in its environment. It starts the ordinary `agent run` worker as
// its child in a process group of its own, serves that run under
// sessionshim.StartHeadless, and exits once the terminal observation is
// durable.
//
// The run is a separate process rather than hosted in this one so the shim's
// stop and reap proof have a whole process group to act on: the runner and
// every harness it starts in that group are signalled together, and
// "group gone" is a fact the kernel answers rather than a list this process
// would have to keep.
func runHeadlessShimSupervisor(ctx context.Context, launch sessionshim.Launch) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("session shim: resolve the worker executable: %w", err)
	}
	runner, err := startHeadlessRunner(exe, os.Args[1:], headlessRunnerEnv(os.Environ()), launch.Orphan.TerminationGrace)
	if err != nil {
		return err
	}
	shim, err := sessionshim.StartHeadlessFromEnv(launch, runner)
	if err != nil {
		// Nothing has announced this run, so nothing can adopt it: end it
		// rather than leave an unsupervised seat behind.
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launch.Orphan.TerminationGrace+2*time.Second)
		defer cancel()
		_ = runner.Stop(stopCtx)
		return fmt.Errorf("session shim start: %w", err)
	}
	slog.Info("headless worker: session is shim-owned", //nolint:gosec // G706: structured slog handler escapes values; the identity was validated by LaunchFromEnv
		"session", launch.Identity.String(), "shimId", shim.ShimID(),
		"socket", shim.SocketPath(), "runnerPid", runner.PID())

	// A signal to this process is a host-level stop (the service manager or
	// an operator ending the scope): end the run through the shim so the
	// terminal observation is still written.
	sigCtx, stopSignals := signal.NotifyContext(context.WithoutCancel(ctx), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	//nolint:gosec // G118: the teardown must outlive the signal that cancelled sigCtx, so it runs on its own bounded clock
	go func() {
		select {
		case <-sigCtx.Done():
			termCtx, cancel := context.WithTimeout(context.Background(), launch.Orphan.TerminationGrace+shim.FinalizeBound())
			defer cancel()
			_ = shim.Terminate(termCtx)
		case <-shim.Done():
		}
	}()

	<-shim.Done()
	exit, _ := runner.Exit()
	if exit.ExitCode != 0 {
		return fmt.Errorf("headless worker: run exited %d%s", exit.ExitCode, signalSuffix(exit.Signal))
	}
	return nil
}

func signalSuffix(sig string) string {
	if sig == "" {
		return ""
	}
	return " (" + sig + ")"
}
