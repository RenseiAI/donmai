package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	antigravityprovider "github.com/RenseiAI/donmai/provider/harness/antigravity"
	codexprovider "github.com/RenseiAI/donmai/provider/harness/codex"
	geminiprovider "github.com/RenseiAI/donmai/provider/harness/gemini"
)

// explicitOnlyRunner registers the real codex, gemini and antigravity
// providers (zero values; nothing is resolved or started).
func explicitOnlyRunner(t *testing.T, client *http.Client) *Runner {
	t.Helper()
	r := selectRunner(t, client)
	for _, p := range []agent.Provider{&codexprovider.Provider{}, &geminiprovider.Provider{}, &antigravityprovider.Provider{}} {
		if err := r.registry.Register(p); err != nil {
			t.Fatalf("Register(%q): %v", p.Name(), err)
		}
	}
	return r
}

// TestSelectProviderByPosterior_ExplicitSelectionOnlyNotOffered: a harness
// declaring ExplicitSelectionOnly is never posted as a default routing
// candidate, and an answer naming it is not accepted. The filter is the
// declaration, not the stability tier: gemini is unstable too and stays a
// candidate.
func TestSelectProviderByPosterior_ExplicitSelectionOnlyNotOffered(t *testing.T) {
	if got := (&geminiprovider.Provider{}).Manifest().Stability; got != agent.StabilityUnstable {
		t.Fatalf("gemini stability = %q; this test needs another unstable harness", got)
	}
	for _, tc := range []struct {
		answer   string
		want     string
		accepted bool
	}{
		{answer: "codex", want: "codex", accepted: true},
		{answer: string(agent.ProviderAntigravity), want: "", accepted: false},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			var gotBody routingSelectRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_ = json.NewDecoder(req.Body).Decode(&gotBody)
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"selectedProvider":"` + tc.answer + `","source":"mab-routing"}`))
			}))
			defer srv.Close()
			t.Setenv("ROUTING_SELECTOR_ENABLED", "true")
			r := explicitOnlyRunner(t, srv.Client())

			name, ok := r.selectProviderByPosterior(context.Background(), selectWork(srv.URL))
			if want := []string{"codex", "gemini"}; !slices.Equal(gotBody.Candidates, want) {
				t.Errorf("candidates = %v, want exactly %v", gotBody.Candidates, want)
			}
			if name != tc.want || ok != tc.accepted {
				t.Errorf("selectProviderByPosterior = (%q, %v), want (%q, %v)", name, ok, tc.want, tc.accepted)
			}
		})
	}
}

// TestSelectProviderByPosterior_OnlyExplicitSelectionOnly_NoPost: a host
// whose only real harness is reached by name has no candidate, so it posts
// nothing, exactly as for an empty registry.
func TestSelectProviderByPosterior_OnlyExplicitSelectionOnly_NoPost(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	t.Setenv("ROUTING_SELECTOR_ENABLED", "true")
	r := selectRunner(t, srv.Client(), "stub")
	if err := r.registry.Register(&antigravityprovider.Provider{}); err != nil {
		t.Fatal(err)
	}
	if name, ok := r.selectProviderByPosterior(context.Background(), selectWork(srv.URL)); ok || name != "" {
		t.Fatalf("no candidates must no-op, got (%q,%v)", name, ok)
	}
	if hits.Load() != 0 {
		t.Fatalf("no candidates must POST nothing, got %d", hits.Load())
	}
}
