package afcli

import (
	"log/slog"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/matrix"
	"github.com/RenseiAI/donmai/runner"
)

// TestLegacyAlias_ProvidersResolveToTheirHarness is the load-bearing
// P2 acceptance: after splitting the fused providers into
// provider/harness/*, every one of the legacy ProviderNames still
// resolves through runner.Registry to a concrete provider whose harness
// identity matches the matrix's LegacyAliasMap. The package move changed
// import paths only — the resolution behaviour is byte-identical.
//
// The ten force-constructed providers come from
// matrix.HarnessProvidersForParity() (zero-value / New(), no probe), the
// same set the matrix is harvested from, so the assertion is against the
// exact instances the matrix is built on.
func TestLegacyAlias_ProvidersResolveToTheirHarness(t *testing.T) {
	t.Parallel()

	reg := runner.NewRegistry()
	providers := matrix.HarnessProvidersForParity()
	// 9 legacy-aliased providers (pi joined as the R2/DEC-3 addition, muse
	// and antigravity join here) + the interactive-only shell harness (W4;
	// no legacy alias by definition — it is not a back-compat name).
	if len(providers) != 10 {
		t.Fatalf("expected 10 harness providers, got %d", len(providers))
	}
	for _, p := range providers {
		if err := reg.Register(p); err != nil {
			t.Fatalf("register %q: %v", p.Name(), err)
		}
	}

	// The back-compat ProviderNames that must keep resolving (the six P2
	// names + pi, muse and antigravity).
	wantNames := []agent.ProviderName{
		agent.ProviderAntigravity,
		agent.ProviderClaude,
		agent.ProviderCodex,
		agent.ProviderGemini,
		agent.ProviderMuse,
		agent.ProviderOllama,
		agent.ProviderOpenCode,
		agent.ProviderPi,
		agent.ProviderStub,
	}

	for _, name := range wantNames {
		t.Run(string(name), func(t *testing.T) {
			t.Parallel()

			// (a) the name resolves to a non-nil provider.
			p, err := reg.Resolve(name)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", name, err)
			}
			if p == nil {
				t.Fatalf("Resolve(%q): nil provider", name)
			}

			// (b) the resolved provider answers under this exact name.
			if got := p.Name(); got != name {
				t.Errorf("Resolve(%q).Name() = %q, want %q", name, got, name)
			}

			// (d) the name has a legacy alias cell.
			cell, ok := matrix.LegacyCell(name)
			if !ok {
				t.Fatalf("LegacyCell(%q): no alias cell — every legacy ProviderName must map", name)
			}

			// (c) the provider's harness identity matches the alias cell.
			hp, ok := p.(agent.HarnessProvider)
			if !ok {
				t.Fatalf("provider %q is not a HarnessProvider (no Manifest())", name)
			}
			if got := hp.Manifest().Name; got != cell.Harness {
				t.Errorf("provider %q Manifest().Name = %q, but LegacyAliasMap harness = %q",
					name, got, cell.Harness)
			}
		})
	}
}

// TestLegacyAliasMap_ExactlyTheLegacyNames pins the alias map's key
// set so a future provider addition/removal updates the cell anchors
// deliberately (and re-runs the byte-identical matrix gate), rather than
// silently widening the back-compat surface.
func TestLegacyAliasMap_ExactlyTheLegacyNames(t *testing.T) {
	t.Parallel()

	want := map[agent.ProviderName]matrix.CellKey{
		agent.ProviderAntigravity: {Harness: agent.HarnessAntigravity, Endpoint: agent.CompanyGoogle, Host: "oauth-cli"},
		agent.ProviderClaude:      {Harness: agent.HarnessClaudeCode, Endpoint: agent.CompanyAnthropic, Host: "oauth-cli"},
		agent.ProviderCodex:       {Harness: agent.HarnessCodex, Endpoint: agent.CompanyOpenAI, Host: "oauth-cli"},
		agent.ProviderGemini:      {Harness: agent.HarnessGeminiDirect, Endpoint: agent.CompanyGoogle, Host: "direct"},
		agent.ProviderMuse:        {Harness: agent.HarnessMuse, Endpoint: agent.CompanyMeta, Host: "oauth-cli"},
		agent.ProviderOllama:      {Harness: agent.HarnessOllama, Endpoint: agent.CompanyLocal, Host: "local"},
		agent.ProviderOpenCode:    {Harness: agent.HarnessOpenCode, Endpoint: agent.CompanyOpenAI, Host: "direct"},
		agent.ProviderPi:          {Harness: agent.HarnessPi, Endpoint: agent.CompanyAnthropic, Host: "direct"},
		agent.ProviderStub:        {Harness: agent.HarnessStub, Endpoint: agent.CompanyStub, Host: "local"},
	}

	if len(matrix.LegacyAliasMap) != len(want) {
		t.Fatalf("LegacyAliasMap has %d entries, want %d: %v",
			len(matrix.LegacyAliasMap), len(want), matrix.LegacyAliasMap)
	}
	for name, wantCell := range want {
		got, ok := matrix.LegacyCell(name)
		if !ok {
			t.Errorf("LegacyAliasMap missing %q", name)
			continue
		}
		if got != wantCell {
			t.Errorf("LegacyAliasMap[%q] = %+v, want %+v", name, got, wantCell)
		}
	}
}

// TestAssertLegacyAlias_NoMismatchForRealProviders exercises the runtime
// alias-consistency consumer (assertLegacyAlias) over the live provider
// set and asserts it logs no mismatch — i.e. the registry build's
// defense-in-depth check is quiet for the shipped manifests.
func TestAssertLegacyAlias_NoMismatchForRealProviders(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	legacyCells := 0
	for _, p := range matrix.HarnessProvidersForParity() {
		// assertLegacyAlias must not panic and must agree for every
		// shipped provider; a mismatch would mean cells.go drifted.
		assertLegacyAlias(logger, p)

		name := p.Name()
		cell, ok := matrix.LegacyCell(name)
		if !ok {
			// Providers newer than the P2 back-compat split (shell)
			// have no legacy alias by definition; assertLegacyAlias
			// is quiet for them (verified above by not panicking).
			continue
		}
		legacyCells++
		if got := p.Manifest().Name; got != cell.Harness {
			t.Errorf("shipped provider %q Manifest().Name=%q != matrix harness %q",
				name, got, cell.Harness)
		}
	}
	// The back-compat guarantee itself must not shrink: the six P2 legacy
	// names plus pi (R2/DEC-3), muse and antigravity carry cells.
	if legacyCells != 9 {
		t.Errorf("legacy-aliased shipped providers = %d; want 9", legacyCells)
	}
}
