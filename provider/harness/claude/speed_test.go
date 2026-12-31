package claude

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestResolveFastMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		speed   agent.SpeedLevel
		param   map[string]any
		want    bool
		wantErr string
	}{
		{name: "unset sends nothing"},
		{name: "standard sends nothing", speed: agent.SpeedStandard},
		{name: "standard ignores a param", speed: agent.SpeedStandard, param: map[string]any{"speed": "fast"}},
		{name: "fast default mapping", speed: agent.SpeedFast, want: true},
		{name: "wire param", speed: agent.SpeedFast, param: map[string]any{"speed": "fast"}, want: true},
		{name: "setting param", speed: agent.SpeedFast, param: map[string]any{"fastMode": true}, want: true},
		{name: "wire param selects fast for ultrafast", speed: agent.SpeedUltrafast, param: map[string]any{"speed": "fast"}, want: true},
		{name: "ultrafast default is refused", speed: agent.SpeedUltrafast, wantErr: "no Claude equivalent"},
		{name: "unknown speed is refused", speed: "turbo", wantErr: "is not one of"},
		{name: "other wire value is refused", speed: agent.SpeedFast, param: map[string]any{"speed": "standard"}, wantErr: "speedParam.speed must be"},
		{name: "non-string wire value is refused", speed: agent.SpeedFast, param: map[string]any{"speed": true}, wantErr: "speedParam.speed must be"},
		{name: "fastMode false is refused", speed: agent.SpeedFast, param: map[string]any{"fastMode": false}, wantErr: "must be true"},
		{name: "fastMode string is refused", speed: agent.SpeedFast, param: map[string]any{"fastMode": "true"}, wantErr: "must be true"},
		{name: "param with another provider's key is refused", speed: agent.SpeedFast, param: map[string]any{"service_tier": "priority"}, wantErr: "carries neither"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveFastMode(agent.Spec{Speed: tt.speed, SpeedParam: tt.param})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tt.want {
				t.Fatalf("fast = %t, want %t", got, tt.want)
			}
		})
	}
}

func settingsOf(t *testing.T, argv []string) (map[string]any, bool) {
	t.Helper()
	i := slices.Index(argv, "--settings")
	if i < 0 || i+1 >= len(argv) {
		return nil, false
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(argv[i+1]), &settings); err != nil {
		t.Fatalf("--settings is not JSON: %q: %v", argv[i+1], err)
	}
	return settings, true
}

// TestBuildArgs_FastModeRidesSettings pins the headless lane: fast mode adds
// "fastMode": true to the one --settings string the spawn and every
// --resume carry, beside the routing pin when there is one; the standard
// speed leaves a host-login argv without --settings at all.
func TestBuildArgs_FastModeRidesSettings(t *testing.T) {
	t.Parallel()
	routed := map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:1/v1"}
	cases := []struct {
		name     string
		spec     agent.Spec
		wantFast bool
		wantEnv  bool
	}{
		{name: "no speed, no routing: no settings", spec: agent.Spec{}},
		{name: "standard: no settings", spec: agent.Spec{Speed: agent.SpeedStandard}},
		{name: "fast alone", spec: agent.Spec{Speed: agent.SpeedFast}, wantFast: true},
		{name: "fast beside the routing pin", spec: agent.Spec{Speed: agent.SpeedFast, Env: routed}, wantFast: true, wantEnv: true},
		{name: "routing pin alone", spec: agent.Spec{Env: routed}, wantEnv: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv, _ := buildArgs(tc.spec, "", "", "")
			settings, present := settingsOf(t, argv)
			if present != (tc.wantFast || tc.wantEnv) {
				t.Fatalf("--settings present=%t, want %t: %q", present, tc.wantFast || tc.wantEnv, argv)
			}
			if got, _ := settings[claudeFastModeSettingKey].(bool); got != tc.wantFast {
				t.Errorf("fastMode = %v, want %t: %v", settings[claudeFastModeSettingKey], tc.wantFast, settings)
			}
			if _, ok := settings["env"]; ok != tc.wantEnv {
				t.Errorf("env present=%t, want %t: %v", ok, tc.wantEnv, settings)
			}
			resume := resumePinArgs(tc.spec)
			if !present {
				if resume != nil {
					t.Errorf("resume extras = %q, want none", resume)
				}
				return
			}
			if want := argv[slices.Index(argv, "--settings")+1]; len(resume) != 2 || resume[1] != want {
				t.Errorf("resume extras = %q, want the spawn's --settings %q", resume, want)
			}
		})
	}
}

// TestInteractiveSettings_FastMode drives Spawn through the PTY lane with a
// fake claude that records its argv: fast mode reaches the interactive
// REPL's --settings string too.
func TestInteractiveSettings_FastMode(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv"`+"\n")
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt: "hello", Cwd: workdir, Speed: agent.SpeedFast,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	waitForExit(t, h)
	argv, err := os.ReadFile(filepath.Join(workdir, "argv"))
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	settings, ok := settingsOf(t, strings.Split(string(argv), "\n"))
	if !ok || settings[claudeFastModeSettingKey] != true {
		t.Fatalf("interactive --settings = %v (present=%t), want fastMode true: %q", settings, ok, argv)
	}
}

// TestSpawn_Headless_FastModeEchoesServedSpeed drives Spawn end to end
// through the headless lane: the fake CLI records its argv and reports the
// standard speed on its result line, as the CLI does when it falls back.
// The session asked for fast, so an effective-settings echo with a mismatch
// arrives ahead of the terminal result.
func TestSpawn_Headless_FastModeEchoesServedSpeed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cli := writeFakeCLI(t, "fake-claude-speed.sh",
		"#!/bin/sh\n"+
			"printf '%s\\n' \"$@\" > "+shQuote(filepath.Join(dir, "argv"))+"\n"+
			`printf '{"type":"system","subtype":"init","session_id":"sess-speed-1","fast_mode_state":"on"}\n'`+"\n"+
			`printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"usage":{"speed":"standard"},"fast_mode_state":"on"}\n'`+"\n")
	p, err := New(Options{Binary: cli, LookPath: func(name string) (string, error) { return name, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "hello", Cwd: dir, Speed: agent.SpeedFast})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	var echo *agent.EffectiveSettingsEvent
	sawResultFirst := false
	for ev := range h.Events() {
		switch e := ev.(type) {
		case agent.EffectiveSettingsEvent:
			echo = &e
		case agent.ResultEvent:
			if echo == nil {
				sawResultFirst = true
			}
		}
		if _, ok := ev.(agent.ResultEvent); ok {
			break
		}
	}
	if sawResultFirst || echo == nil {
		t.Fatalf("no speed echo ahead of the result (echo=%v)", echo)
	}
	want := agent.EffectiveSetting{Setting: agent.InstructionSpeed, Requested: "fast", Applied: "standard", Evidence: agent.EvidenceNativeEcho, Mismatch: true}
	if len(echo.Settings) != 1 || echo.Settings[0] != want {
		t.Errorf("echo = %+v, want %+v", echo.Settings, want)
	}
	argv, err := os.ReadFile(filepath.Join(dir, "argv"))
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	if settings, ok := settingsOf(t, strings.Split(string(argv), "\n")); !ok || settings[claudeFastModeSettingKey] != true {
		t.Errorf("headless --settings = %v (present=%t), want fastMode true", settings, ok)
	}
}

// TestSpawn_RefusesUnsupportedSpeed proves a speed this harness cannot
// select is refused before the CLI starts, on Spawn and Resume, in both
// spawn modes.
func TestSpawn_RefusesUnsupportedSpeed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	cli := writeFakeCLI(t, "fake-claude-refuse.sh", "#!/bin/sh\ntouch "+shQuote(marker)+"\n")
	p, err := New(Options{Binary: cli, LookPath: func(name string) (string, error) { return name, nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, spec := range []agent.Spec{
		{Prompt: "hello", Cwd: dir, Speed: agent.SpeedUltrafast},
		{Prompt: "hello", Cwd: dir, Speed: agent.SpeedFast, SpeedParam: map[string]any{"service_tier": "priority"}},
		{Prompt: "hello", Cwd: dir, Speed: agent.SpeedUltrafast, Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24}},
	} {
		if _, err := p.Spawn(context.Background(), spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Fatalf("Spawn err = %v, want ErrSpawnFailed naming speed", err)
		}
		if _, err := p.Resume(context.Background(), "sess", spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Fatalf("Resume err = %v, want ErrSpawnFailed naming speed", err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the CLI ran; a refused speed must stop before it starts")
	}
}

// TestManifest_DeclaresServiceSpeed keeps the manifest and the provider
// capabilities in step with the adapter.
func TestManifest_DeclaresServiceSpeed(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	if !p.Manifest().Caps.SupportsServiceSpeed || !p.Capabilities().SupportsServiceSpeed {
		t.Fatal("claude must declare serviceSpeed in its manifest and capabilities")
	}
}
