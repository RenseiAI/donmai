package runner

import (
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/env"
)

// TestAntigravityIdleWakeResumesWithTheSameEnvironment drives a session
// that names the harness through Run with the real adapter and the
// stand-in program, then delivers a platform message after the turn has
// ended. The idle session takes no message, so the runner wakes it through
// the provider the session itself selected, by Resume, and never through
// routing. The resumed session gets the Spec the session was spawned with
// (the same environment layer, the same default tool denials), and its
// program inherits exactly the environment the first program did: the
// filtered environment of this process, with the inherited home, and no
// key or credential.
func TestAntigravityIdleWakeResumesWithTheSameEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	withheld := []string{
		"ANTHROPIC_API_KEY", "DONMAI_CONTROL_TOKEN", env.SessionReadTokenEnv,
		"GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
	}
	for _, key := range withheld {
		t.Setenv(key, "runner-test-withheld")
	}
	t.Setenv(acpAgentResumeEnv, "1")
	var provider *antigravityThroughRunner
	var report string
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity),
		inject: "recall: a message that arrives after the turn",
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, report = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
	})
	provider.mu.Lock()
	spec, spawnErr := provider.spec, provider.spawnErr
	resumeSpec, resumeErr, resumed := provider.resumeSpec, provider.resumeErr, provider.resumed
	provider.mu.Unlock()
	if spawnErr != nil {
		t.Fatalf("the adapter refused the session: %v (status %q)", spawnErr, res.Status)
	}
	if !resumed {
		t.Fatalf("the idle session was not woken through the session's own provider: status %q (%s: %s)", res.Status, res.FailureMode, res.Error)
	}
	if resumeErr != nil {
		t.Fatalf("Resume: %v", resumeErr)
	}
	if !reflect.DeepEqual(resumeSpec.Env, spec.Env) {
		t.Errorf("the resumed Spec.Env = %v; want the spawned session's %v", resumeSpec.Env, spec.Env)
	}
	if len(spec.DisallowedTools) == 0 || !slices.Equal(resumeSpec.DisallowedTools, spec.DisallowedTools) {
		t.Errorf("the resumed Spec.DisallowedTools = %v; want the spawned session's default denials %v", resumeSpec.DisallowedTools, spec.DisallowedTools)
	}
	paths, err := filepath.Glob(report + ".*")
	if err != nil || len(paths) != 2 {
		t.Fatalf("program reports = %v (%v); want one for the first program and one for the woken one", paths, err)
	}
	byMethods := map[string]acpAgentReport{}
	for _, path := range paths {
		r := readACPAgentReport(t, path)
		byMethods[strings.Join(r.Methods, ",")] = r
	}
	first, ok := byMethods["initialize,session/new,session/prompt"]
	woken, ok2 := byMethods["initialize,session/resume,session/prompt"]
	if !ok || !ok2 {
		t.Fatalf("protocol methods = %v; want a new session and a resumed one", slices.Collect(maps.Keys(byMethods)))
	}
	for name, r := range map[string]acpAgentReport{"first": first, "woken": woken} {
		if !r.HasHome || r.Home != home {
			t.Errorf("the %s program's HOME = %q (set %v); want the inherited %q", name, r.Home, r.HasHome, home)
		}
		for _, key := range withheld {
			if slices.Contains(r.EnvKeys, key) {
				t.Errorf("the %s program's environment carries %s", name, key)
			}
		}
	}
	a, b := slices.Sorted(slices.Values(first.EnvKeys)), slices.Sorted(slices.Values(woken.EnvKeys))
	if !slices.Equal(a, b) {
		t.Errorf("the woken program's environment names differ from the first program's:\nfirst %v\nwoken %v", a, b)
	}
}
