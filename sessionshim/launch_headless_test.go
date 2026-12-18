package sessionshim_test

import (
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/ptyhost"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/sessionshim"
)

func baseLaunch() sessionshim.Launch {
	return sessionshim.Launch{
		Identity:     sessionshim.Identity{OrgID: "org-h", SessionID: "sess-h"},
		RegistryDir:  "/tmp/shims",
		Orphan:       sessionshim.DefaultOrphanPolicy(),
		ProcessEpoch: 3,
	}
}

// TestHeadlessLaunchRoundTripsThroughTheEnvironment pins the headless half of
// the launch contract: the workload and workarea keys ride the environment
// only for a headless launch, and decode back to the same launch.
func TestHeadlessLaunchRoundTripsThroughTheEnvironment(t *testing.T) {
	t.Parallel()
	want := baseLaunch()
	want.Workload = sessionshim.WorkloadHeadless
	want.WorkareaPath = "/w/sess-h/repo"
	want.WorkareaRoot = "/w/sess-h"
	env := want.Env()
	for _, key := range []string{sessionshim.EnvWorkload, sessionshim.EnvWorkareaPath, sessionshim.EnvWorkareaRoot} {
		if _, ok := env[key]; !ok {
			t.Fatalf("headless Env() omitted %s", key)
		}
		if !runtimeenv.IsRunnerOnly(key) {
			t.Fatalf("runtimeenv.IsRunnerOnly(%q) = false; a headless launch key would reach the harness", key)
		}
	}
	got, err := sessionshim.LaunchFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LaunchFromEnv: %v", err)
	}
	if got != want || !got.Headless() {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

// TestInteractiveLaunchEnvCarriesNoHeadlessKeys pins the switch-off promise
// at the contract: an interactive launch renders exactly its released keys.
func TestInteractiveLaunchEnvCarriesNoHeadlessKeys(t *testing.T) {
	t.Parallel()
	for _, workload := range []sessionshim.Workload{"", sessionshim.WorkloadInteractive} {
		l := baseLaunch()
		l.Workload = workload
		l.WorkareaPath = "/ignored"
		env := l.Env()
		if len(env) != len(sessionshim.EnvKeys()) {
			t.Fatalf("workload %q: Env() rendered %d keys, want the released %d", workload, len(env), len(sessionshim.EnvKeys()))
		}
		for key := range env {
			if strings.Contains(key, "WORKLOAD") || strings.Contains(key, "WORKAREA") {
				t.Fatalf("workload %q: interactive Env() rendered %s", workload, key)
			}
		}
	}
}

func TestHeadlessLaunchDecodeFailsClosed(t *testing.T) {
	t.Parallel()
	headless := baseLaunch()
	headless.Workload = sessionshim.WorkloadHeadless
	headless.WorkareaPath = "/w"
	cases := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"unknown workload", func(m map[string]string) { m[sessionshim.EnvWorkload] = "batch" }},
		{"headless without a workarea", func(m map[string]string) { delete(m, sessionshim.EnvWorkareaPath) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := headless.Env()
			tc.mutate(env)
			if _, err := sessionshim.LaunchFromEnv(func(k string) string { return env[k] }); err == nil {
				t.Fatal("LaunchFromEnv accepted a malformed headless launch")
			}
		})
	}
}

func TestStartPathsRefuseTheOtherProfile(t *testing.T) {
	t.Parallel()
	headless := baseLaunch()
	headless.Workload = sessionshim.WorkloadHeadless
	if _, err := sessionshim.StartFromEnvWithRoot(headless, ptyhost.Spec{Command: []string{"/bin/true"}}, "/tmp", ""); err == nil {
		t.Fatal("StartFromEnvWithRoot accepted a headless launch")
	}
	if _, err := sessionshim.StartHeadlessFromEnv(baseLaunch(), nil); err == nil {
		t.Fatal("StartHeadlessFromEnv accepted an interactive launch")
	}
}
