package codex

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/RenseiAI/donmai/agent"
)

func TestResolveServiceTier(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		speed   agent.SpeedLevel
		param   map[string]any
		want    string
		wantErr string
	}{
		{name: "unset sends nothing"},
		{name: "standard sends nothing", speed: agent.SpeedStandard},
		{name: "standard ignores a param", speed: agent.SpeedStandard, param: map[string]any{"service_tier": "priority"}},
		{name: "fast default mapping", speed: agent.SpeedFast, want: "priority"},
		{name: "ultrafast default mapping", speed: agent.SpeedUltrafast, want: "ultrafast"},
		{name: "param overrides default mapping", speed: agent.SpeedFast, param: map[string]any{"service_tier": "fast"}, want: "fast"},
		{name: "camelCase param key", speed: agent.SpeedUltrafast, param: map[string]any{"serviceTier": "custom"}, want: "custom"},
		{name: "unknown speed is refused", speed: "turbo", wantErr: "is not one of"},
		{name: "case-different speed is refused", speed: "Fast", wantErr: "is not one of"},
		{name: "param without a service tier is refused", speed: agent.SpeedFast, param: map[string]any{"speed": "fast"}, wantErr: "carries no service_tier"},
		{name: "non-string param is refused", speed: agent.SpeedFast, param: map[string]any{"service_tier": true}, wantErr: "must be a non-empty string"},
		{name: "empty param is refused", speed: agent.SpeedFast, param: map[string]any{"service_tier": " "}, wantErr: "must be a non-empty string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveServiceTier(agent.Spec{Speed: tt.speed, SpeedParam: tt.param})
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
				t.Fatalf("tier = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNewSpawnPlan_ServiceTierRidesEveryRequest pins the headless lane: a
// requested speed rides serviceTier on thread/start, thread/resume and
// turn/start (so a resumed thread and every later turn keep the tier), and
// standard or unset sends the key nowhere.
func TestNewSpawnPlan_ServiceTierRidesEveryRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		speed agent.SpeedLevel
		param map[string]any
		want  any // nil => key absent
	}{
		{name: "fast", speed: agent.SpeedFast, want: "priority"},
		{name: "ultrafast", speed: agent.SpeedUltrafast, want: "ultrafast"},
		{name: "param override", speed: agent.SpeedFast, param: map[string]any{"service_tier": "fast"}, want: "fast"},
		{name: "standard", speed: agent.SpeedStandard},
		{name: "unset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan := NewSpawnPlan(agent.Spec{Cwd: t.TempDir(), Model: "m", Speed: tt.speed, SpeedParam: tt.param})
			for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume, "turn/start": plan.TurnStart} {
				got, ok := params["serviceTier"]
				if tt.want == nil {
					if ok {
						t.Errorf("%s carries serviceTier=%v with speed %q", method, got, tt.speed)
					}
					continue
				}
				if got != tt.want {
					t.Errorf("%s serviceTier = %v, want %v", method, got, tt.want)
				}
			}
		})
	}
}

// TestSpawn_RefusesUnappliableSpeed pins fail-closed at the provider entry
// points: an unknown speed (or a param with no service tier) is refused
// before the app-server is started, never run at the standard tier.
func TestSpawn_RefusesUnappliableSpeed(t *testing.T) {
	t.Parallel()
	for _, spec := range []agent.Spec{
		{Cwd: t.TempDir(), Speed: "turbo"},
		{Cwd: t.TempDir(), Speed: agent.SpeedFast, SpeedParam: map[string]any{"speed": "fast"}},
	} {
		p := &Provider{}
		if _, err := p.Spawn(context.Background(), spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Errorf("Spawn(speed=%q param=%v) err = %v, want ErrSpawnFailed", spec.Speed, spec.SpeedParam, err)
		}
		if _, err := p.Resume(context.Background(), "thread", spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Errorf("Resume(speed=%q param=%v) err = %v, want ErrSpawnFailed", spec.Speed, spec.SpeedParam, err)
		}
	}
}

// TestBuildInteractiveLaunch_ServiceTier pins the interactive lane: a
// requested speed rides a process-local service_tier override carrying the
// value the headless lane sends as serviceTier, the named bootstrap
// app-server inherits it through appServerConfigArgs, standard emits
// nothing, and an unknown speed refuses the launch.
func TestBuildInteractiveLaunch_ServiceTier(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	cases := []struct {
		speed   agent.SpeedLevel
		param   map[string]any
		want    string // "" => no override
		wantErr bool
	}{
		{speed: agent.SpeedFast, want: "priority"},
		{speed: agent.SpeedUltrafast, want: "ultrafast"},
		{speed: agent.SpeedFast, param: map[string]any{"service_tier": "fast"}, want: "fast"},
		{speed: agent.SpeedStandard},
		{speed: ""},
		{speed: "turbo", wantErr: true},
		{speed: agent.SpeedFast, param: map[string]any{"speed": "fast"}, wantErr: true},
	}
	for _, tc := range cases {
		spec := agent.Spec{Cwd: workspace, Model: "gpt-5.6-sol", Speed: tc.speed, SpeedParam: tc.param}
		launch, err := buildInteractiveLaunch(spec)
		if tc.wantErr {
			if err == nil {
				t.Errorf("speed %q param %v: buildInteractiveLaunch succeeded, want refusal: %q", tc.speed, tc.param, launch.argv)
			}
			continue
		}
		if err != nil {
			t.Fatalf("buildInteractiveLaunch(speed=%q): %v", tc.speed, err)
		}
		for label, argv := range map[string][]string{"tui": launch.argv, "bootstrap app-server": appServerConfigArgs(launch.argv)} {
			got, ok := decodeServiceTierOverride(t, argv)
			if tc.want == "" {
				if ok {
					t.Errorf("%s: argv carries a service_tier override with speed %q: %q", label, tc.speed, argv)
				}
				continue
			}
			if !ok || got != tc.want {
				t.Errorf("%s speed %q: service_tier override = %q (present=%t), want %q: %q", label, tc.speed, got, ok, tc.want, argv)
			}
		}
		if headless := turnStartParams("t", spec, nil)["serviceTier"]; tc.want != "" && headless != tc.want {
			t.Errorf("speed %q: headless turn/start serviceTier = %v, interactive override = %q", tc.speed, headless, tc.want)
		}
	}
}

func decodeServiceTierOverride(t *testing.T, argv []string) (string, bool) {
	t.Helper()
	for i, arg := range argv {
		if !strings.HasPrefix(arg, "service_tier=") {
			continue
		}
		if i == 0 || argv[i-1] != "--config" {
			t.Fatalf("service_tier override is not introduced by --config: %q", argv)
		}
		var decoded struct {
			Tier string `toml:"service_tier"`
		}
		if err := toml.Unmarshal([]byte(arg), &decoded); err != nil {
			t.Fatalf("service_tier override is not semantic TOML: %v\n%s", err, arg)
		}
		return decoded.Tier, true
	}
	return "", false
}

// TestResumeExistingNamedThread_CarriesServiceTier pins the interactive
// attach-to-existing path: the thread/resume it sends carries the requested
// tier, so an attached thread does not keep a tier from an earlier run.
func TestResumeExistingNamedThread_CarriesServiceTier(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		speed agent.SpeedLevel
		want  any
	}{{agent.SpeedFast, "priority"}, {agent.SpeedStandard, nil}} {
		var got map[string]any
		request := func(_ context.Context, _ string, params map[string]any, _ time.Duration) (json.RawMessage, error) {
			got = params
			return json.RawMessage(`{}`), nil
		}
		if err := resumeExistingNamedThreadWithRequest(context.Background(), agent.Spec{SessionName: testThreadUUID, Speed: tc.speed}, request, time.Second); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if tier, ok := got["serviceTier"]; tc.want == nil && ok || tc.want != nil && tier != tc.want {
			t.Errorf("speed %q: thread/resume serviceTier = %v (present=%t), want %v", tc.speed, tier, ok, tc.want)
		}
	}
}

// TestTranslateInstructions_Speed pins the translation report and the
// effective-settings row for a requested speed.
func TestTranslateInstructions_Speed(t *testing.T) {
	t.Parallel()
	report := translateInstructions(agent.Spec{Cwd: "/w", Speed: agent.SpeedFast})
	var found bool
	for _, line := range report.Lines {
		if line.Instruction == agent.InstructionSpeed {
			found = true
			if line.Outcome != agent.TranslationApplied || !strings.Contains(line.Native, "serviceTier=priority") {
				t.Errorf("speed line = %+v", line)
			}
		}
	}
	if !found {
		t.Fatalf("no speed line in %+v", report.Lines)
	}
	for _, tc := range []struct {
		spec     agent.Spec
		echo     string
		mismatch bool
	}{
		{agent.Spec{Speed: agent.SpeedFast}, "priority", false},
		{agent.Spec{Speed: agent.SpeedFast, SpeedParam: map[string]any{"service_tier": "fast"}}, "priority", false},
		{agent.Spec{Speed: agent.SpeedUltrafast}, "priority", true},
	} {
		ev, ok := effectiveSettings(tc.spec, json.RawMessage(`{"model":"m","serviceTier":"`+tc.echo+`"}`))
		if !ok {
			t.Fatal("effectiveSettings not ok")
		}
		var row *agent.EffectiveSetting
		for i := range ev.Settings {
			if ev.Settings[i].Setting == agent.InstructionSpeed {
				row = &ev.Settings[i]
			}
		}
		if row == nil || row.Applied != tc.echo || row.Mismatch != tc.mismatch {
			t.Errorf("speed %q: row = %+v, want applied %q mismatch %v", tc.spec.Speed, row, tc.echo, tc.mismatch)
		}
	}
	ev, _ := effectiveSettings(agent.Spec{}, json.RawMessage(`{"model":"m"}`))
	for _, s := range ev.Settings {
		if s.Setting == agent.InstructionSpeed {
			t.Errorf("unrequested speed adds a row: %+v", s)
		}
	}
}
