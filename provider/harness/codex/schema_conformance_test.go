package codex

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/RenseiAI/donmai/agent"
)

// compileParamSchema compiles one vendored request param schema
// (testdata/schema, refreshed by scripts/generate-codex-notification-list.py).
func compileParamSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	path := filepath.Join("testdata", "schema", name+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name+".json", doc); err != nil {
		t.Fatalf("add %s: %v", name, err)
	}
	s, err := c.Compile(name + ".json")
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return s
}

func validateParams(t *testing.T, s *jsonschema.Schema, label string, params map[string]any) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("%s: marshal: %v", label, err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("%s: decode: %v", label, err)
	}
	if err := s.Validate(inst); err != nil {
		t.Errorf("%s does not satisfy the vendored Codex schema: %v\nparams: %s", label, err, raw)
	}
}

// TestCodexRequestsSatisfyVendoredSchemas validates every request the
// translator builds, across the Spec matrix, against the param schemas of the
// pinned Codex version: values, enums and nested shapes, not only key names
// (TestCodexRequestParamDrift covers those).
func TestCodexRequestsSatisfyVendoredSchemas(t *testing.T) {
	t.Parallel()
	threadStart := compileParamSchema(t, "ThreadStartParams")
	threadResume := compileParamSchema(t, "ThreadResumeParams")
	turnStart := compileParamSchema(t, "TurnStartParams")
	efforts := []agent.EffortLevel{"", agent.EffortLow, agent.EffortMedium, agent.EffortHigh, agent.EffortXHigh, agent.EffortMax}
	sandboxes := []agent.SandboxLevel{"", agent.SandboxReadOnly, agent.SandboxWorkspaceWrite, agent.SandboxFullAccess}
	for _, effort := range efforts {
		for _, sandbox := range sandboxes {
			for _, autonomous := range []bool{false, true} {
				spec := agent.Spec{
					Cwd: "/tmp/w", Model: "gpt-5.6-sol", Effort: effort, SandboxLevel: sandbox, Autonomous: autonomous,
					BaseInstructions: "base", SystemPromptAppend: "append", Prompt: "go",
					ResponseSchema: json.RawMessage(`{"type":"object"}`),
				}
				label := string(effort) + "/" + string(sandbox)
				plan := NewSpawnPlan(spec)
				validateParams(t, threadStart, "thread/start "+label, plan.ThreadStart)
				validateParams(t, turnStart, "turn/start "+label, turnStartParams("thread-1", spec, plan.PromptInput))
			}
		}
	}
	validateParams(t, threadResume, "thread/resume", threadResumeParams("thread-1", denyPlan{}))
	// A deny list adds a thread config to thread/start and thread/resume;
	// both must still satisfy the pinned schemas.
	denied := agent.Spec{
		Cwd: "/tmp/w", Model: "gpt-5.6-sol", Prompt: "go",
		PermissionConfig: &agent.PermissionConfig{DisallowPatterns: []string{"Bash", "Read"}},
	}
	deniedPlan := NewSpawnPlan(denied)
	deny, err := translateDenies(denied)
	if err != nil || deniedPlan.DenyErr != nil {
		t.Fatalf("deny plan: %v / %v", err, deniedPlan.DenyErr)
	}
	if _, ok := deniedPlan.ThreadStart["config"]; !ok {
		t.Fatalf("denied thread/start carries no config: %v", deniedPlan.ThreadStart)
	}
	validateParams(t, threadStart, "thread/start denied", deniedPlan.ThreadStart)
	validateParams(t, threadResume, "thread/resume denied", threadResumeParams("thread-1", deny))
	// A read-only shell forces the sandbox on all three requests, at every
	// requested level.
	for _, sandbox := range sandboxes {
		readOnly := agent.Spec{Cwd: "/tmp/w", Model: "gpt-5.6-sol", Prompt: "go", SandboxLevel: sandbox, Autonomous: true, PermissionConfig: readOnlySessionPermissions()}
		plan := NewSpawnPlan(readOnly)
		deny, err := translateDenies(readOnly)
		if err != nil || !deny.readOnlyShell {
			t.Fatalf("read-only plan: %v, read-only shell %v", err, deny.readOnlyShell)
		}
		label := "read-only shell/" + string(sandbox)
		validateParams(t, threadStart, "thread/start "+label, plan.ThreadStart)
		validateParams(t, threadResume, "thread/resume "+label, threadResumeParams("thread-1", deny))
		validateParams(t, turnStart, "turn/start "+label, turnStartParams("thread-1", readOnly, plan.PromptInput))
	}
}

// TestVendoredSchemasMatchInventory pins the vendored schemas and the
// protocol inventory to one Codex release, so a version bump that refreshes
// only one of them fails.
func TestVendoredSchemasMatchInventory(t *testing.T) {
	t.Parallel()
	read := func(path string) map[string]any {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	provenance := read(filepath.Join("testdata", "schema", "PROVENANCE.json"))
	inventory := read(filepath.Join("testdata", "protocol-inventory.json"))
	if provenance["generator"] == nil || provenance["generator"] != inventory["generator"] {
		t.Fatalf("schema generator %v != inventory generator %v; re-run scripts/generate-codex-notification-list.py", provenance["generator"], inventory["generator"])
	}
	for _, name := range []string{"LICENSE", "NOTICE"} {
		if info, err := os.Stat(filepath.Join("testdata", "schema", name)); err != nil || info.Size() == 0 {
			t.Errorf("vendored Codex %s missing: %v", name, err)
		}
	}
}
