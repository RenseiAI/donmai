package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

type waitingMovePTY struct {
	*daemonMovePTYHandle
	prepare func() (bool, <-chan struct{})
	exit    func(context.Context) error
}

func (h waitingMovePTY) TurnCompleted() (bool, <-chan struct{}) { return h.prepare() }
func (h waitingMovePTY) CleanExit(ctx context.Context) error    { return h.exit(ctx) }

type waitingMoveHeadless struct {
	*daemonMoveHeadlessHandle
	stop func(context.Context) error
}

func (h waitingMoveHeadless) Stop(ctx context.Context) error { return h.stop(ctx) }

func adoptWaitingHeadless(t *testing.T, fx moveWorkareaFixture, ctrl *runner.HeadlessMoveController) *Daemon {
	registry, err := sessionshim.NewRegistry(shortShimTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	id := sessionshim.Identity{OrgID: "org", SessionID: "live"}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	proc := sessionshim.NewInProcessRunner(cancel)
	proc.SetMoveHooks(sessionshim.InProcessMoveHooks{
		Prepare: func(ctx context.Context, bound time.Duration) (sessionshim.HeadlessMovePrepareResult, error) {
			_, err := ctrl.Prepare(ctx, bound)
			return sessionshim.HeadlessMovePrepareResult{}, err
		},
		Abort: ctrl.Abort,
		Commit: func(ctx context.Context) error {
			_, err := ctrl.Commit(ctx, runner.DefaultMoveStopBound)
			if err == nil {
				cancel()
			}
			return err
		},
	})
	go func() { <-ctx.Done(); proc.Finish(sessionshim.RunnerExit{}) }()
	shim, err := sessionshim.StartHeadless(sessionshim.HeadlessOptions{Identity: id, Registry: registry, Runner: proc, WorkareaPath: fx.repoDir, WorkareaRoot: fx.workareaRoot, ProcessEpoch: 1, Orphan: sessionshim.OrphanPolicy{Deadline: 30 * time.Second, TerminationGrace: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = shim.Close() })
	rec, err := registry.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sessionshim.Dial(t.Context(), rec, sessionshim.ControllerOptions{Workload: sessionshim.WorkloadHeadless, ControllerID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &Daemon{shims: &sessionShimState{adopted: map[sessionshim.Identity]adoptedShim{id: {controller: conn, shimID: rec.ShimID, handle: SessionHandle{SessionID: "live", WorkareaRoot: fx.workareaRoot, WorktreePath: fx.repoDir}}}}}
}

func waitMoveCondition(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for !ready() {
		select {
		case <-deadline:
			t.Fatal("move phase not reached")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestMoveOwner(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"bound-pty", "adopted-pty", "bound-headless", "adopted-headless", "bound-no-controller"} {
		for _, rollback := range []bool{false, true} {
			name := kind
			if rollback {
				name += "-rollback"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				fx := setupMoveWorkareaFixture(t)
				d := &Daemon{}
				bound := strings.HasPrefix(kind, "bound")
				b := &MoveSessionBinding{SessionID: "live", WorkareaRoot: fx.workareaRoot}
				var sess *ptyhost.Session
				var ctrl *runner.HeadlessMoveController
				waiting, quiet, stopping, finish := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
				stop := func(ctx context.Context) error {
					select {
					case stopping <- struct{}{}:
					default:
					}
					select {
					case <-finish:
					case <-ctx.Done():
						return ctx.Err()
					}
					if sess != nil {
						_, err := sess.WriteCleanExit(ctx, []byte{4})
						return err
					}
					return nil
				}
				if strings.HasSuffix(kind, "pty") {
					prepare := func() (bool, <-chan struct{}) {
						select {
						case waiting <- struct{}{}:
						default:
						}
						return false, quiet
					}
					if bound {
						var err error
						sess, err = ptyhost.Spawn(ptyhost.Spec{Command: []string{"cat"}})
						if err != nil {
							t.Fatal(err)
						}
						defer func() { _ = sess.Stop(t.Context()) }()
						b.Class = MoveSessionClassPTY
						b.Handle = waitingMovePTY{&daemonMovePTYHandle{sess: sess}, prepare, stop}
					} else {
						var shim *sessionshim.Shim
						d, _, shim, _ = startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
						sess = shim.Session()
						shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{TurnCompleted: prepare, CleanExit: stop})
					}
				} else {
					b.Class = MoveSessionClassHeadless
					b.Handle = waitingMoveHeadless{&daemonMoveHeadlessHandle{}, stop}
					if kind != "bound-no-controller" {
						ctrl = runner.NewHeadlessMoveController(b.Handle, agent.Capabilities{})
						ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "active"})
						b.HeadlessController = ctrl
						if !bound {
							d = adoptWaitingHeadless(t, fx, ctrl)
						}
					}
				}
				if bound {
					if err := d.RegisterMoveSession(b); err != nil {
						t.Fatal(err)
					}
				}
				hook := filepath.Join(fx.bareRemote, "hooks", "pre-receive")
				phase := "publish"
				if rollback {
					phase = "rollback"
					other := setupMoveWorkareaFixture(t)
					if err := os.Rename(other.repoDir, filepath.Join(fx.workareaRoot, "second")); err != nil {
						t.Fatal(err)
					}
					if err := testexec.WriteFile(filepath.Join(other.bareRemote, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				body := `#!/bin/sh
read -r old new ref
case "$ref" in */first) ;; *) exit 1;; esac
case "$new" in 0000000000000000000000000000000000000000) phase=rollback;; *) phase=publish;; esac
if [ "$phase" = ` + phase + ` ]; then
 touch entered
 for i in $(seq 1 600); do test -f release && exit 0; sleep .05; done
 exit 1
fi
`
				if err := testexec.WriteFile(hook, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: "live", MoveID: "first", Timeout: 60 * time.Second, PTYQuietInterval: time.Millisecond})
					done <- err
				}()
				busy := func(stage string, frozen bool) {
					t.Helper()
					if bound {
						copyBinding := *b
						if err := d.RegisterMoveSession(&copyBinding); err != nil {
							t.Fatal(err)
						}
					}
					_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: "live", MoveID: "second", Timeout: time.Second, PTYQuietInterval: time.Millisecond})
					var refusal *runner.MoveStopRefusalError
					if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalInvalidRequest || (bound && refusal.Message != "move already in progress") {
						t.Errorf("%s: competing move: %v", stage, err)
					}
					if frozen && sess != nil {
						if _, err := sess.WriteInput([]byte("blocked\n")); err == nil || !sess.InputFrozen() {
							t.Errorf("%s: input released", stage)
						}
					}
					if frozen && ctrl != nil && ctrl.CanStartNewTurn() {
						t.Errorf("%s: turn released", stage)
					}
				}
				if sess != nil || ctrl != nil {
					waitMoveCondition(t, func() bool { return len(waiting) > 0 || ctrl != nil && !ctrl.CanStartNewTurn() })
					busy("prepare", false)
					close(quiet)
					if ctrl != nil {
						ctrl.ObserveEvent(agent.ToolResultEvent{ToolUseID: "active"})
					}
				}
				waitMoveCondition(t, func() bool { _, err := os.Stat(filepath.Join(fx.bareRemote, "entered")); return err == nil })
				busy(phase, !rollback)
				if err := os.WriteFile(filepath.Join(fx.bareRemote, "release"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if !rollback {
					waitMoveCondition(t, func() bool { return len(stopping) > 0 })
					busy("stop", true)
					close(finish)
				}
				err := <-done
				refs := runMoveTestGit(t, fx.bareRemote, "for-each-ref", "--format=%(refname)", worktree.MoveCheckpointRefPrefix)
				if !rollback {
					if err != nil || strings.TrimSpace(refs) != worktree.MoveCheckpointRefPrefix+"first" {
						t.Fatalf("first move: %v refs=%q", err, refs)
					}
					return
				}
				var refusal *runner.MoveStopRefusalError
				if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalCheckpointPushFailed || refs != "" {
					t.Fatalf("rollback: %v refs=%q", err, refs)
				}
				_, err = d.StopForMove(t.Context(), StopForMoveRequest{SessionID: "live", MoveID: "retry", PTYQuietInterval: time.Millisecond})
				if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalCheckpointPushFailed {
					t.Fatalf("retry: %v", err)
				}
			})
		}
	}
}
