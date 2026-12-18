//go:build darwin || linux

package afcli

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

func headlessTestLaunch(t *testing.T) sessionshim.Launch {
	t.Helper()
	return sessionshim.Launch{
		Identity:     sessionshim.Identity{OrgID: "org-h", SessionID: "sess-h"},
		RegistryDir:  t.TempDir(),
		Orphan:       sessionshim.DefaultOrphanPolicy(),
		ProcessEpoch: 1,
		Workload:     sessionshim.WorkloadHeadless,
		WorkareaPath: "/w/sess-h",
	}
}

// TestHeadlessShimLaunchFromEnv pins when `agent run` becomes a headless
// supervisor: only when the workload key is present. Without it every
// existing path (direct child, interactive shim) is untouched; with it a
// launch that does not decode fails closed instead of running unsupervised.
func TestHeadlessShimLaunchFromEnv(t *testing.T) {
	t.Parallel()
	headless := headlessTestLaunch(t)
	interactive := headless
	interactive.Workload = ""
	cases := []struct {
		name         string
		env          map[string]string
		wantHeadless bool
		wantErr      bool
	}{
		{name: "no contract", env: map[string]string{}},
		{name: "interactive contract", env: interactive.Env()},
		{name: "headless contract", env: headless.Env(), wantHeadless: true},
		{name: "workload without the gate", env: map[string]string{sessionshim.EnvWorkload: "headless"}, wantErr: true},
		{name: "unknown workload", env: func() map[string]string {
			m := headless.Env()
			m[sessionshim.EnvWorkload] = "batch"
			return m
		}(), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			launch, isHeadless, err := headlessShimLaunchFromEnv(func(k string) string { return tc.env[k] })
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if isHeadless != tc.wantHeadless {
				t.Fatalf("headless = %v, want %v", isHeadless, tc.wantHeadless)
			}
			if tc.wantHeadless && launch != headless {
				t.Fatalf("launch = %+v, want %+v", launch, headless)
			}
		})
	}
}

// TestHeadlessRunnerEnvDropsTheGateAndMarksTheSeat proves the runner child is
// an ordinary worker (it cannot decode the launch again) that still knows its
// seat is shim-owned.
func TestHeadlessRunnerEnvDropsTheGateAndMarksTheSeat(t *testing.T) {
	t.Parallel()
	var parent []string
	for k, v := range headlessTestLaunch(t).Env() {
		parent = append(parent, k+"="+v)
	}
	parent = append(parent, "PATH=/bin", sessionshim.EnvHeadlessSeat+"=0")
	child := headlessRunnerEnv(parent)
	lookup := map[string]string{}
	for _, kv := range child {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := lookup[k]; dup {
			t.Fatalf("runner env repeats %s", k)
		}
		lookup[k] = v
	}
	if _, err := sessionshim.LaunchFromEnv(func(k string) string { return lookup[k] }); err != sessionshim.ErrNoLaunch {
		t.Fatalf("runner env decodes a launch (err %v); the runner would become a shim too", err)
	}
	for _, k := range []string{sessionshim.EnvWorkload, sessionshim.EnvWorkareaPath, sessionshim.EnvWorkareaRoot} {
		if _, ok := lookup[k]; ok {
			t.Fatalf("runner env keeps %s", k)
		}
	}
	if lookup[sessionshim.EnvHeadlessSeat] != "1" || lookup["PATH"] != "/bin" {
		t.Fatalf("runner env = %v, want the seat marker and the inherited PATH", lookup)
	}
}

func TestShimSeatFromEnvHonoursTheHeadlessSeatMarker(t *testing.T) {
	for _, key := range sessionshim.EnvKeys() {
		t.Setenv(key, "")
	}
	t.Setenv(sessionshim.EnvHeadlessSeat, "")
	if got := shimSeatFromEnv(); got != nil {
		t.Fatalf("seat without marker or contract = %+v, want nil", got)
	}
	t.Setenv(sessionshim.EnvHeadlessSeat, "1")
	got := shimSeatFromEnv()
	if got == nil || got.Attempt != shimTerminalAttempt {
		t.Fatalf("seat with the headless marker = %+v, want attempt %d", got, shimTerminalAttempt)
	}
}

// TestHeadlessRunnerUnderAShim drives the production RunnerProcess under
// StartHeadlessFromEnv: the record is headless, the runner group is its own,
// and the tombstone proves the group reaped both for a run that ends on its
// own and for one the shim stops.
func TestHeadlessRunnerUnderAShim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		script   string
		stop     bool
		wantCode uint64
	}{
		{name: "run completes", script: "sleep 0.5; exit 3", wantCode: 3},
		{name: "shim stops the run", script: "trap 'exit 0' TERM; while :; do sleep 0.1; done", stop: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, err := os.MkdirTemp("/tmp", "hsr")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			launch := headlessTestLaunch(t)
			launch.RegistryDir = dir
			launch.Identity.SessionID = "s-" + strings.ReplaceAll(tc.name, " ", "-")
			runner, err := startHeadlessRunner("/bin/sh", []string{"-c", tc.script}, []string{"PATH=/bin:/usr/bin"}, 2*time.Second)
			if err != nil {
				t.Fatalf("startHeadlessRunner: %v", err)
			}
			if pgid, _ := syscall.Getpgid(runner.PID()); pgid != runner.PID() || pgid == syscall.Getpgrp() {
				t.Fatalf("runner pgid = %d, want its own group %d", pgid, runner.PID())
			}
			shim, err := sessionshim.StartHeadlessFromEnv(launch, runner)
			if err != nil {
				_ = runner.Stop(context.Background())
				t.Fatalf("StartHeadlessFromEnv: %v", err)
			}
			registry, err := sessionshim.NewRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}
			if rec, err := registry.Get(launch.Identity); err == nil && rec.Workload != sessionshim.WorkloadHeadless {
				t.Fatalf("record workload = %q, want headless", rec.Workload)
			}
			if tc.stop {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := shim.Terminate(ctx); err != nil {
					t.Fatalf("Terminate: %v", err)
				}
			}
			select {
			case <-shim.TerminalDone():
			case <-time.After(15 * time.Second):
				t.Fatal("no terminal observation")
			}
			tomb, err := registry.GetTombstone(launch.Identity)
			if err != nil {
				t.Fatalf("tombstone: %v", err)
			}
			if !tomb.GroupReaped || tomb.ExitCode != tc.wantCode || tomb.Workload != sessionshim.WorkloadHeadless {
				t.Fatalf("tombstone = %+v, want headless, group reaped, exit %d", tomb, tc.wantCode)
			}
			_ = shim.Close()
		})
	}
}
