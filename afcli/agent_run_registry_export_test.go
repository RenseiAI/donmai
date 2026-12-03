package afcli

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/provider/acp"
)

// canonicalAgentRunProviders is the canonical provider set the agent-run
// registry is the single source for: the legacy providers, the pi harness
// (greenfield, registration-only pending donmai-smokes step20 real-binary
// coverage), and the interactive-only shell harness (W4 interactive
// sessions). Kept here as the test's independent oracle so a silent
// drop/rename of any ctor in the production list (agentRunProviderCtors)
// fails loudly. Mirrors matrix's harvested harness set. An intentional
// addition updates THIS list in the same change that adds the ctor — that
// friction is the point.
var canonicalAgentRunProviders = []agent.ProviderName{
	agent.ProviderStub,
	agent.ProviderClaude,
	agent.ProviderCodex,
	agent.ProviderOllama,
	agent.ProviderGemini,
	agent.ProviderMuse,
	agent.ProviderOpenCode,
	agent.ProviderPi,
	agent.ProviderShell,
	agent.ProviderAntigravity,
}

// TestBuildAgentRunRegistry_DeclaresAllCanonicalProviders is the host-independent
// no-behavior-change proof: the single-source ctor list (agentRunProviderCtors)
// enumerates EXACTLY the canonical ProviderNames — no more, no fewer —
// regardless of what is probe-available on this host. Every embedder that
// calls BuildAgentRunRegistry gets the same ten providers with no forked
// list to drift.
func TestBuildAgentRunRegistry_DeclaresAllCanonicalProviders(t *testing.T) {
	t.Parallel()

	got := make([]agent.ProviderName, 0, len(agentRunProviderCtors()))
	seen := map[agent.ProviderName]bool{}
	for _, c := range agentRunProviderCtors() {
		pn := agent.ProviderName(c.name)
		if seen[pn] {
			t.Errorf("ctor name %q declared more than once", c.name)
		}
		seen[pn] = true
		got = append(got, pn)
	}

	want := append([]agent.ProviderName(nil), canonicalAgentRunProviders...)
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })

	if !reflect.DeepEqual(got, want) {
		t.Errorf("agent-run ctor providers = %v; want exactly %v", got, want)
	}
}

// TestBuildAgentRunRegistry_EachCtorNamesAProvider asserts each ctor's declared
// name is a real ProviderName const. Pairs with the count check above to prove
// no entry is a typo'd / orphaned name that would silently fail to resolve.
func TestBuildAgentRunRegistry_EachCtorNamesAProvider(t *testing.T) {
	t.Parallel()

	known := map[agent.ProviderName]bool{}
	for _, p := range canonicalAgentRunProviders {
		known[p] = true
	}
	for _, c := range agentRunProviderCtors() {
		if !known[agent.ProviderName(c.name)] {
			t.Errorf("ctor name %q is not one of the canonical ProviderNames", c.name)
		}
	}
}

// TestBuildAgentRunRegistry_PublicEqualsInternal proves the exported builder
// and the retained unexported alias produce an identical registry — i.e.
// exporting the builder introduced no behavior change. The registries are
// compared by their resolved provider-name sets (whatever is probe-available
// on this host); both must agree exactly.
func TestBuildAgentRunRegistry_PublicEqualsInternal(t *testing.T) {
	t.Parallel()

	pub := BuildAgentRunRegistry(quietLogger()).Names()
	internal := buildAgentRunRegistry(quietLogger()).Names()

	// Names() returns sorted slices, so a direct compare is stable.
	if !reflect.DeepEqual(pub, internal) {
		t.Errorf("BuildAgentRunRegistry resolved %v but buildAgentRunRegistry resolved %v; they must be identical",
			pub, internal)
	}

	// Every resolved provider must be one of the canonical ten — the
	// registry never resolves a name outside the single-source set.
	canon := map[agent.ProviderName]bool{}
	for _, p := range canonicalAgentRunProviders {
		canon[p] = true
	}
	for _, n := range pub {
		if !canon[n] {
			t.Errorf("registry resolved unexpected provider %q (not in the canonical set)", n)
		}
	}
}

// TestBuildAgentRunRegistry_ForcedSuccessResolvesAllCanonical proves that when
// every ctor succeeds (the fully-provisioned-host case), the registry resolves
// ALL canonical ProviderNames — and that each ctor maps to the right name. It runs
// the SAME buildRegistryFromCtors core the production builder uses, but swaps
// each real New() for a fakeProvider carrying that ctor's declared name, so the
// assertion is host-independent yet exercises the real registration path
// (Register → Resolve) over the real single-source ctor list.
func TestBuildAgentRunRegistry_ForcedSuccessResolvesAllCanonical(t *testing.T) {
	t.Parallel()

	forced := make([]providerCtor, 0, len(agentRunProviderCtors()))
	for _, c := range agentRunProviderCtors() {
		name := c.name // capture
		forced = append(forced, providerCtor{
			name: name,
			new: func() (agent.Provider, error) {
				return &fakeProvider{name: agent.ProviderName(name)}, nil
			},
		})
	}

	reg := buildRegistryFromCtors(quietLogger(), forced, "donmai")

	for _, want := range canonicalAgentRunProviders {
		if _, err := reg.Resolve(want); err != nil {
			t.Errorf("registry cannot resolve %q: %v", want, err)
		}
	}
	if got := len(reg.Names()); got != len(canonicalAgentRunProviders) {
		t.Errorf("registry size = %d; want %d", got, len(canonicalAgentRunProviders))
	}
}

// TestAntigravityCtorSendsTheEmbeddersIdentity pins the client identity the
// Antigravity adapter announces: the embedding binary's own name and
// version, else this binary's default name and the daemon version. It is
// never another product's, and the session cannot choose it. The program
// is the host's configured one (the daemon's harness.antigravity.binaryPath,
// stated to the worker), else the one found on PATH.
func TestAntigravityCtorSendsTheEmbeddersIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		hints   agentRunCtorHints
		want    acp.Implementation
		program string
	}{
		{agentRunCtorHints{ClientName: "embedder", ClientVersion: "1.2.3"}, acp.Implementation{Name: "embedder", Version: "1.2.3"}, ""},
		{agentRunCtorHints{}, acp.Implementation{Name: "donmai", Version: daemon.Version}, ""},
		{agentRunCtorHints{AntigravityBinaryPath: "/opt/tools/agy"}, acp.Implementation{Name: "donmai", Version: daemon.Version}, "/opt/tools/agy"},
	} {
		if got := antigravityCtorOptions(tc.hints); got.ClientInfo != tc.want || got.BinaryPath != tc.program {
			t.Errorf("antigravityCtorOptions(%+v) = %+v; want client %+v and program %q", tc.hints, got, tc.want, tc.program)
		}
	}
}

// TestAgentRunRegistryNeverResolvesTheAntigravityProgramInTests pins the
// isolation every registry built by this package's tests relies on: with a
// file named like the program first on PATH (an inert script this test
// writes, never run), the registry still finds no Antigravity runtime, so no
// test can resolve or start a program installed on the machine.
func TestAgentRunRegistryNeverResolvesTheAntigravityProgramInTests(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: an inert test script.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for name, reg := range map[string]interface {
		Resolve(agent.ProviderName) (agent.Provider, error)
	}{
		"BuildAgentRunRegistry":    BuildAgentRunRegistry(quietLogger()),
		"buildRegistryForAgentRun": buildRegistryForAgentRun(quietLogger(), agentRunCtorHints{}, "donmai"),
	} {
		if p, err := reg.Resolve(agent.ProviderAntigravity); err == nil {
			t.Errorf("%s resolved the antigravity runtime %T from PATH; tests must never resolve the program", name, p)
		}
	}
}
