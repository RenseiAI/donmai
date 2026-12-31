package matrix

import (
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

func TestBuildHarnessesRejectsDuplicateCanonicalID(t *testing.T) {
	manifest := agent.HarnessManifest{
		Name: agent.HarnessCodex, HumanLabel: "Codex", Family: agent.FamilyHarness,
		ContractABI: "harness/v2",
	}
	_, _, err := buildHarnessesFrom([]HarnessHarvest{
		{Name: agent.HarnessCodex, Manifest: func() agent.HarnessManifest { return manifest }},
		{Name: agent.HarnessCodex, Manifest: func() agent.HarnessManifest { return manifest }},
	})
	if err == nil || !strings.Contains(err.Error(), `duplicate harness id "codex"`) {
		t.Fatalf("buildHarnessesFrom() error = %v, want duplicate canonical id denial", err)
	}
}

func TestConcreteInBoxHarnessesDoNotUnionCapabilities(t *testing.T) {
	_, byName, err := buildHarnesses()
	if err != nil {
		t.Fatalf("buildHarnesses(): %v", err)
	}
	gemini, ok := byName[agent.HarnessGeminiDirect]
	if !ok {
		t.Fatal("gemini-direct harness missing")
	}
	ollama, ok := byName[agent.HarnessOllama]
	if !ok {
		t.Fatal("ollama harness missing")
	}

	if !reflect.DeepEqual(gemini.Drives, []agent.WireProtocol{agent.ProtoGeminiGenerate}) ||
		!reflect.DeepEqual(gemini.DrivesHosts, []agent.ServingHost{agent.HostDirect, agent.HostVertex}) ||
		gemini.Caps.StreamingTransport != "none" || !gemini.Caps.AcceptsMcpServerSpec {
		t.Fatalf("gemini-direct capability row is not concrete: %+v", gemini)
	}
	if !reflect.DeepEqual(ollama.Drives, []agent.WireProtocol{agent.ProtoOllama}) ||
		!reflect.DeepEqual(ollama.DrivesHosts, []agent.ServingHost{agent.HostLocal}) ||
		ollama.Caps.StreamingTransport != "ndjson" || ollama.Caps.AcceptsMcpServerSpec {
		t.Fatalf("ollama capability row is not concrete: %+v", ollama)
	}
	if len(gemini.PromptDelivery) != 1 || !strings.HasPrefix(gemini.PromptDelivery[0].ID, "gemini-direct/") {
		t.Fatalf("gemini-direct prompt profiles = %+v", gemini.PromptDelivery)
	}
	if len(ollama.PromptDelivery) != 1 || !strings.HasPrefix(ollama.PromptDelivery[0].ID, "ollama/") {
		t.Fatalf("ollama prompt profiles = %+v", ollama.PromptDelivery)
	}
}

func TestConcreteInBoxCellsPreserveEvidenceLevels(t *testing.T) {
	built, err := Build()
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	// The in-box loop cells name no proving lane, so all three derive the
	// unproven default — experimental and not smoked. This test pins that
	// the derivation reaches cells it was never hand-tuned for: no typed
	// value survives anywhere, including here.
	want := map[CellKey]struct {
		stability string
		smoked    bool
	}{
		{Harness: agent.HarnessGeminiDirect, Endpoint: agent.CompanyGoogle, Host: agent.HostDirect}: {stability: UnprovenStability, smoked: false},
		{Harness: agent.HarnessGeminiDirect, Endpoint: agent.CompanyGoogle, Host: agent.HostVertex}: {stability: UnprovenStability, smoked: false},
		{Harness: agent.HarnessOllama, Endpoint: agent.CompanyLocal, Host: agent.HostLocal}:         {stability: UnprovenStability, smoked: false},
	}
	for _, cell := range built.Matrix.Cells {
		expected, ok := want[cell.Key()]
		if !ok {
			continue
		}
		if cell.Stability != expected.stability || cell.Smoked != expected.smoked {
			t.Errorf("cell %+v evidence = stability %q smoked %v; want %q/%v", cell.Key(), cell.Stability, cell.Smoked, expected.stability, expected.smoked)
		}
		delete(want, cell.Key())
	}
	if len(want) != 0 {
		t.Fatalf("missing concrete in-box cells: %+v", want)
	}
}

func TestBuildCellsRejectsHostOutsideHarnessDrivesHosts(t *testing.T) {
	harnesses, harnessByName, err := buildHarnesses()
	if err != nil {
		t.Fatalf("buildHarnesses(): %v", err)
	}
	if len(harnesses) == 0 {
		t.Fatal("buildHarnesses(): no harnesses")
	}
	_, endpointByCompany := buildEndpoints()

	tests := []struct {
		name string
		cell HarnessEndpointCell
		want string
	}{
		{
			name: "codex cannot use Anthropic OAuth host",
			cell: HarnessEndpointCell{
				Harness:   agent.HarnessCodex,
				Endpoint:  agent.CompanyAnthropic,
				Host:      agent.HostOAuthCLI,
				Protocol:  agent.ProtoAnthropicMessages,
				AuthModes: []agent.AuthMode{agent.AuthHostSession},
			},
			want: `protocol "anthropic-messages" not in harness "codex" drives [openai-chat openai-responses]`,
		},
		{
			name: "codex cannot use OpenAI gateway host",
			cell: HarnessEndpointCell{
				Harness:   agent.HarnessCodex,
				Endpoint:  agent.CompanyOpenAI,
				Host:      agent.HostGateway,
				Protocol:  agent.ProtoOpenAIChat,
				AuthModes: []agent.AuthMode{agent.AuthBYOK},
			},
			want: `host "gateway" not in harness "codex" drivesHosts [azure direct oauth-cli]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildCells([]HarnessEndpointCell{tt.cell}, harnessByName, endpointByCompany)
			if err == nil {
				t.Fatal("buildCells() error = nil, want undeclared host error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("buildCells() error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestMoveCapsCannotWidenHarness(t *testing.T) {
	_, h, err := buildHarnesses()
	if err != nil {
		t.Fatal(err)
	}
	_, ep := buildEndpoints()
	yes := true
	for name, caps := range map[string]*CapsOverride{"interrupt": {SupportsInterrupt: &yes}, "transcriptRead": {SupportsTranscriptRead: &yes}} {
		cell := HarnessEndpointCell{Harness: agent.HarnessOllama, Endpoint: agent.CompanyLocal, Host: agent.HostLocal, Protocol: agent.ProtoOllama, Transport: agent.TransportDirectAPI, AuthModes: []agent.AuthMode{agent.AuthLocal}, Caps: caps}
		if _, err := buildCells([]HarnessEndpointCell{cell}, h, ep); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s override: %v", name, err)
		}
	}
}
