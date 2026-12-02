package prompt_test

import (
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/templates"
)

// guidanceFixture is deliberately template-shaped and markup-shaped: the
// block must reach the prompt verbatim, never evaluated or escaped.
const guidanceFixture = "Guidance block (fixture)\n- verb {{.Append}} <here> & {{{there}}}"

func guidanceWork(interactive bool) prompt.QueuedWork {
	qw := prompt.QueuedWork{
		SessionID:       "session-fixture",
		IssueIdentifier: "ISSUE-1",
		ProjectName:     "project-fixture",
		OrganizationID:  "org-fixture",
		Repository:      "example.invalid/owner/repo",
		Ref:             "main",
		WorkType:        string(prompt.WorkTypeDevelopment),
	}
	qw.CoordinationGuidance = guidanceFixture
	qw.SystemPromptOverride = "role-intent-fixture"
	qw.MemoryBlock = "memory-fixture"
	if interactive {
		qw.Mode = prompt.InteractiveRunMode
	}
	return qw
}

// TestCoordinationGuidance_RenderedAfterOperatingRules records the rendered
// system prompt for both templates. The golden files show the block between
// the last operating rule and the repository-specific / kit sections.
func TestCoordinationGuidance_RenderedAfterOperatingRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		interactive bool
		lastRule    string
	}{
		{"headless-with-coordination-guidance", false, "7. Session end is the end of your compute."},
		{"interactive-with-coordination-guidance", true, "7. The session stays alive until the human ends it."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := &prompt.Builder{SystemAppend: "append-fixture", SkillAppend: "skill-fixture"}
			system, _, err := b.Build(guidanceWork(tc.interactive))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			assertGolden(t, tc.name+".system", system)

			order := []string{tc.lastRule, guidanceFixture, "# Repository-specific instructions", "# Kit Skills", "role-intent-fixture", "# Agent Memory"}
			prev := -1
			for _, s := range order {
				if strings.Count(system, s) != 1 {
					t.Fatalf("%q occurs %d times, want 1", s, strings.Count(system, s))
				}
				i := strings.Index(system, s)
				if i <= prev {
					t.Fatalf("%q is out of order in the system prompt", s)
				}
				prev = i
			}
		})
	}
}

// TestCoordinationGuidance_AbsentIsByteIdentical proves an absent, empty or
// whitespace-only block leaves both system prompts byte-identical to a build
// that never set the field, on the text/template and the registry paths.
func TestCoordinationGuidance_AbsentIsByteIdentical(t *testing.T) {
	t.Parallel()
	reg, err := templates.New()
	if err != nil {
		t.Fatalf("templates.New: %v", err)
	}
	for _, interactive := range []bool{false, true} {
		for _, absent := range []string{"", " \n\t "} {
			for _, b := range []*prompt.Builder{
				{SystemAppend: "append-fixture", SkillAppend: "skill-fixture"},
				{SystemAppend: "append-fixture", SkillAppend: "skill-fixture", Registry: reg},
			} {
				base := guidanceWork(interactive)
				base.CoordinationGuidance = ""
				want, _, err := b.Build(base)
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				base.CoordinationGuidance = absent
				got, _, err := b.Build(base)
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				if got != want {
					t.Errorf("interactive=%v registry=%v absent=%q: system prompt changed", interactive, b.Registry != nil, absent)
				}
			}
		}
	}
}

// TestCoordinationGuidance_RegistryPathMatchesLegacy keeps the registry
// templates in step with the embedded ones for the new slot.
func TestCoordinationGuidance_RegistryPathMatchesLegacy(t *testing.T) {
	t.Parallel()
	reg, err := templates.New()
	if err != nil {
		t.Fatalf("templates.New: %v", err)
	}
	for _, interactive := range []bool{false, true} {
		qw := guidanceWork(interactive)
		raymond, _, err := (&prompt.Builder{Registry: reg}).Build(qw)
		if err != nil {
			t.Fatalf("registry Build: %v", err)
		}
		if !strings.Contains(raymond, "\n\n"+guidanceFixture) {
			t.Errorf("interactive=%v: registry output lacks the verbatim block:\n%s", interactive, raymond)
		}
	}
}

// TestCoordinationGuidance_RegistryAbsentMatchesRecordedBytes pins the
// registry-path system prompt, with a repository append and no guidance, to
// bytes recorded from the templates as they were before the slot existed. It
// fails if the absent case ever drifts from those bytes.
func TestCoordinationGuidance_RegistryAbsentMatchesRecordedBytes(t *testing.T) {
	t.Parallel()
	reg, err := templates.New()
	if err != nil {
		t.Fatalf("templates.New: %v", err)
	}
	for _, tc := range []struct {
		name        string
		interactive bool
	}{
		{"registry-append-no-guidance-headless", false},
		{"registry-append-no-guidance-interactive", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			qw := guidanceWork(tc.interactive)
			qw.CoordinationGuidance = ""
			system, _, err := (&prompt.Builder{Registry: reg, SystemAppend: "append-fixture", SkillAppend: "skill-fixture"}).Build(qw)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			assertGolden(t, tc.name+".system", system)
		})
	}
}
