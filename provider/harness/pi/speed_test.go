package pi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func speedEndpoint(company agent.Company, proto agent.WireProtocol, host agent.ServingHost) *agent.EndpointBinding {
	return &agent.EndpointBinding{Company: company, Model: "m-1", BaseURL: "https://api.example.test/v1", Protocol: proto, Host: host}
}

func TestResolveSpeedPin(t *testing.T) {
	t.Parallel()
	anthropic := speedEndpoint(agent.CompanyAnthropic, agent.ProtoAnthropicMessages, agent.HostDirect)
	openAIResponses := speedEndpoint(agent.CompanyOpenAI, agent.ProtoOpenAIResponses, agent.HostDirect)
	openAIChat := speedEndpoint(agent.CompanyOpenAI, agent.ProtoOpenAIChat, agent.HostDirect)
	tests := []struct {
		name    string
		ep      *agent.EndpointBinding
		model   string
		speed   agent.SpeedLevel
		param   map[string]any
		want    map[string]string
		wantErr string
	}{
		{name: "unset sends nothing", ep: anthropic},
		{name: "standard sends nothing", ep: anthropic, speed: agent.SpeedStandard},
		{name: "standard on an unsupported cell sends nothing", ep: speedEndpoint(agent.CompanyGoogle, agent.ProtoGeminiGenerate, agent.HostDirect), speed: agent.SpeedStandard},
		{name: "anthropic fast", ep: anthropic, speed: agent.SpeedFast, want: map[string]string{"speed": "fast"}},
		{name: "openai responses fast", ep: openAIResponses, speed: agent.SpeedFast, want: map[string]string{"service_tier": "priority"}},
		{name: "openai chat fast", ep: openAIChat, speed: agent.SpeedFast, want: map[string]string{"service_tier": "priority"}},
		{name: "anthropic param overrides", ep: anthropic, speed: agent.SpeedFast, param: map[string]any{"speed": "turbo"}, want: map[string]string{"speed": "turbo"}},
		{name: "openai camelCase param", ep: openAIChat, speed: agent.SpeedFast, param: map[string]any{"serviceTier": "flexible"}, want: map[string]string{"service_tier": "flexible"}},
		{name: "param with the other provider's key is refused", ep: anthropic, speed: agent.SpeedFast, param: map[string]any{"service_tier": "priority"}, wantErr: "carries no speed"},
		{name: "non-string param is refused", ep: openAIChat, speed: agent.SpeedFast, param: map[string]any{"service_tier": 1}, wantErr: "non-empty string"},
		{name: "ultrafast is refused", ep: anthropic, speed: agent.SpeedUltrafast, wantErr: "fast is the fastest"},
		{name: "unknown speed is refused", ep: anthropic, speed: "turbo", wantErr: "is not one of"},
		{name: "gateway host is refused", ep: speedEndpoint(agent.CompanyAnthropic, agent.ProtoAnthropicMessages, agent.HostGateway), speed: agent.SpeedFast, wantErr: "no speed field"},
		{name: "anthropic company on chat protocol is refused", ep: speedEndpoint(agent.CompanyAnthropic, agent.ProtoOpenAIChat, agent.HostDirect), speed: agent.SpeedFast, wantErr: "no speed field"},
		{name: "openai company on messages protocol is refused", ep: speedEndpoint(agent.CompanyOpenAI, agent.ProtoAnthropicMessages, agent.HostDirect), speed: agent.SpeedFast, wantErr: "no speed field"},
		{name: "other company is refused", ep: speedEndpoint(agent.CompanyGoogle, agent.ProtoOpenAIChat, agent.HostDirect), speed: agent.SpeedFast, wantErr: "no speed field"},
		{name: "no endpoint is refused", speed: agent.SpeedFast, wantErr: "no speed field"},
		{name: "native built-in provider is refused", ep: &agent.EndpointBinding{Company: agent.CompanyAnthropic, Protocol: agent.ProtoAnthropicMessages, Host: agent.HostDirect}, model: "anthropic/claude-x", speed: agent.SpeedFast, wantErr: "no speed field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			model := tt.model
			if model == "" {
				model = "m-1"
			}
			got, err := resolveSpeedPin(agent.Spec{Model: model, Endpoint: tt.ep, Speed: tt.speed, SpeedParam: tt.param})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("pin = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestProviderPinEnv_SpeedPin pins the env the extension reads: always
// exported (empty when no speed is requested), and the JSON object of the
// provider's own key when one is.
func TestProviderPinEnv_SpeedPin(t *testing.T) {
	t.Parallel()
	ep := speedEndpoint(agent.CompanyAnthropic, agent.ProtoAnthropicMessages, agent.HostDirect)
	for _, tc := range []struct {
		speed agent.SpeedLevel
		want  string
	}{
		{"", ""},
		{agent.SpeedStandard, ""},
		{agent.SpeedFast, `{"speed":"fast"}`},
	} {
		env := providerPinEnv(agent.Spec{Model: "m-1", Endpoint: ep, Speed: tc.speed})
		if !containsEnv(env, piSpeedParamEnvVar, tc.want) {
			t.Errorf("speed %q: env lacks %s=%s: %v", tc.speed, piSpeedParamEnvVar, tc.want, env)
		}
	}
}

// TestSpawn_RefusesUnsupportedSpeed proves a speed the cell cannot carry is
// refused before the child starts, on Spawn and Resume.
func TestSpawn_RefusesUnsupportedSpeed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "fake-pi.sh")
	if err := testexec.WriteFile(bin, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{
		PiBin: bin, HandshakeTimeout: testlimit.Hang, handshakeToken: testHandshakeToken,
		VersionProbe: func(context.Context, string) (string, error) { return PinnedVersion, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	for _, spec := range []agent.Spec{
		{Cwd: t.TempDir(), Model: "m-1", Endpoint: speedEndpoint(agent.CompanyGoogle, agent.ProtoOpenAIChat, agent.HostDirect), Speed: agent.SpeedFast, ProviderConfig: map[string]any{"maxOutputTokens": 4096}},
		{Cwd: t.TempDir(), Model: "m-1", Endpoint: speedEndpoint(agent.CompanyAnthropic, agent.ProtoAnthropicMessages, agent.HostDirect), Speed: agent.SpeedUltrafast, ProviderConfig: map[string]any{"maxOutputTokens": 4096}},
	} {
		if _, err := p.Spawn(context.Background(), spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Fatalf("Spawn err = %v, want ErrSpawnFailed naming speed", err)
		}
		if _, err := p.Resume(context.Background(), "session", spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) || !strings.Contains(err.Error(), "speed") {
			t.Fatalf("Resume err = %v, want ErrSpawnFailed naming speed", err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the pi binary ran; a refused speed must stop before the child starts")
	}
}

type speedPinReport struct {
	ParseCases map[string]map[string]string `json:"parseCases"`
	MergeCases struct {
		Merged            map[string]any `json:"merged"`
		OriginalUntouched bool           `json:"originalUntouched"`
		NoPin             any            `json:"noPin"`
		NotObject         any            `json:"notObject"`
	} `json:"mergeCases"`
	Hook struct {
		PinOnly                 any    `json:"pinOnly"`
		PinOnlyForeign          any    `json:"pinOnlyForeign"`
		PinAndWindowSpeed       string `json:"pinAndWindowSpeed"`
		PinAndWindowFitted      bool   `json:"pinAndWindowFitted"`
		PinAndWindowFitsNothing any    `json:"pinAndWindowFitsNothing"`
		NeitherRegistered       bool   `json:"neitherRegistered"`
	} `json:"hook"`
}

// TestExtension_SpeedPin runs the REAL extension under node: the pin parser
// accepts exactly one non-empty string field, and the one
// before_provider_request hook merges it into the injected provider's
// payloads (alongside the output fit when a window is registered) and leaves
// every other provider alone.
func TestExtension_SpeedPin(t *testing.T) {
	t.Parallel()
	r := decodeSection[speedPinReport](t, toolCallBoundsFixture(t), "speedPin")
	wantParse := map[string]map[string]string{
		"anthropic": {"speed": "fast"}, "openai": {"service_tier": "priority"},
		"empty": nil, "unset": nil, "notJSON": nil, "twoFields": nil, "nonString": nil, "blankValue": nil, "array": nil,
	}
	if !reflect.DeepEqual(r.ParseCases, wantParse) {
		t.Errorf("parse cases = %v, want %v", r.ParseCases, wantParse)
	}
	if r.MergeCases.Merged["speed"] != "fast" || r.MergeCases.Merged["model"] != "fixture-model" || !r.MergeCases.OriginalUntouched {
		t.Errorf("merge = %v (original untouched %v), want speed added to a copy", r.MergeCases.Merged, r.MergeCases.OriginalUntouched)
	}
	if r.MergeCases.NoPin != nil || r.MergeCases.NotObject != nil {
		t.Errorf("merge without pin = %v, of non-object = %v; want no replacement", r.MergeCases.NoPin, r.MergeCases.NotObject)
	}
	pinOnly, _ := r.Hook.PinOnly.(map[string]any)
	if pinOnly["speed"] != "fast" {
		t.Errorf("hook with only a speed pin = %v, want speed merged", r.Hook.PinOnly)
	}
	if r.Hook.PinOnlyForeign != "unchanged" {
		t.Errorf("hook on another provider = %v, want unchanged", r.Hook.PinOnlyForeign)
	}
	if r.Hook.PinAndWindowSpeed != "fast" || !r.Hook.PinAndWindowFitted {
		t.Errorf("hook with pin and window: speed %q fitted %v, want both", r.Hook.PinAndWindowSpeed, r.Hook.PinAndWindowFitted)
	}
	fitsNothing, _ := r.Hook.PinAndWindowFitsNothing.(map[string]any)
	if fitsNothing["speed"] != "fast" {
		t.Errorf("hook with pin and window on a payload that needs no fit = %v, want speed merged", r.Hook.PinAndWindowFitsNothing)
	}
	if r.Hook.NeitherRegistered {
		t.Error("a hook was registered with neither a speed pin nor a window")
	}
}
