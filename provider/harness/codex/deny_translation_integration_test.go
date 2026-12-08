//go:build codex_integration

package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// TestIntegration_RealCodexAcceptsDenyTranslation checks the produced params
// against the installed app-server, which validates the whole thread config
// (features.shell_tool included),
// and the staged rule file against Codex's own exec-policy evaluator. Neither
// step reaches a model.
func TestIntegration_RealCodexAcceptsDenyTranslation(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Fatalf("requires codex on PATH: %v", err)
	}
	cwd := t.TempDir()
	spec := denySpec(agent.SandboxWorkspaceWrite, "Bash(git push*)", "Bash(env)", "Bash(git * --force)")
	spec.Cwd = cwd
	plan := NewSpawnPlan(spec)
	if plan.DenyErr != nil {
		t.Fatal(plan.DenyErr)
	}
	p, err := New(Options{CodexBin: binary, Cwd: cwd, HandshakeTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	p.startMu.Lock()
	err = p.stageExecPolicyRulesLocked(plan.ExecPolicyRules)
	p.startMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ensureStarted(); err != nil {
		t.Fatal(err)
	}
	raw, err := p.client.Request(t.Context(), "thread/start", plan.ThreadStart, 30*time.Second)
	if err != nil {
		t.Fatalf("thread/start refused the deny translation: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("thread/start response is not JSON: %s", raw)
	}

	rules := filepath.Join(p.config.home, "rules", codexDenyRulesFile)
	for argv, want := range map[string]string{"git push origin main": "forbidden", "env": "prompt", "git status": ""} {
		out, err := exec.Command(binary, append([]string{"execpolicy", "check", "--rules", rules, "--"}, strings.Fields(argv)...)...).Output() //nolint:gosec // G204: test-resolved codex binary
		if err != nil {
			t.Fatalf("execpolicy check %q: %v", argv, err)
		}
		var verdict struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(out, &verdict); err != nil || verdict.Decision != want {
			t.Errorf("execpolicy %q = %s (%v), want %q", argv, out, err, want)
		}
	}
}

// TestIntegration_RealCodexAcceptsResearchReadShellTurn drives the real
// installed codex app-server through thread/start, turn/start, thread/resume,
// and a second turn/start using the research card's read-only permission
// profile and a synthetic ChatGPT OAuth login pointed at a local mock server.
// Reproduces the workspace-requirements failure: omitting
// config.default_permissions makes Codex reject the turn during
// workspace-requirements reload with
// "failed to load workspace requirements: invalid input parameter".
func TestIntegration_RealCodexAcceptsResearchReadShellTurn(t *testing.T) {
	if !ReadDenyProfileEnforced(runtime.GOOS) {
		t.Skipf("read-deny permission profile is not enforced on %s", runtime.GOOS)
	}
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Fatalf("requires codex on PATH: %v", err)
	}
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer mockSrv.Close()

	fakeJWT := func(claims map[string]any) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
		raw, _ := json.Marshal(claims)
		body := base64.RawURLEncoding.EncodeToString(raw)
		return hdr + "." + body + ".sig"
	}

	cwd := t.TempDir()
	spec := agent.Spec{
		Cwd:              cwd,
		Model:            "gpt-6.2-sol",
		Effort:           agent.EffortHigh,
		Prompt:           "research the repository",
		SandboxLevel:     agent.SandboxWorkspaceWrite,
		Autonomous:       true,
		PermissionConfig: researchCardLists(),
	}
	plan := NewSpawnPlan(spec)
	if plan.DenyErr != nil {
		t.Fatal(plan.DenyErr)
	}

	p, err := New(Options{CodexBin: binary, Cwd: cwd, HandshakeTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	// Configure synthetic ChatGPT OAuth login against the local mock server so
	// Codex executes its workspace-requirements reload path inside turn/start
	// without contacting any external endpoint or reading host credentials.
	cfgLine := "\ncli_auth_credentials_store = \"file\"\nchatgpt_base_url = \"" + mockSrv.URL + "/backend-api/\"\n"
	f, err := os.OpenFile(p.config.configPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(cfgLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	authPayload, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"id_token":      fakeJWT(map[string]any{"email": "test@example.com", "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct_1", "chatgpt_plan_type": "enterprise"}}),
			"access_token":  fakeJWT(map[string]any{"exp": 2000000000, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct_1", "chatgpt_plan_type": "enterprise"}}),
			"refresh_token": "rt_dummy",
			"account_id":    "acct_1",
		},
		"last_refresh": "2026-12-07T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.config.home, codexAuthFileName), authPayload, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.ensureStarted(); err != nil {
		t.Fatal(err)
	}

	raw, err := p.client.Request(t.Context(), "thread/start", plan.ThreadStart, 30*time.Second)
	if err != nil {
		t.Fatalf("thread/start refused research profile: %v", err)
	}
	var startResp struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		ActivePermissionProfile struct {
			ID string `json:"id"`
		} `json:"activePermissionProfile"`
	}
	if err := json.Unmarshal(raw, &startResp); err != nil || startResp.Thread.ID == "" {
		t.Fatalf("thread/start response invalid: %s (%v)", raw, err)
	}
	if startResp.ActivePermissionProfile.ID != codexReadShellProfileID {
		t.Fatalf("activePermissionProfile.id = %q, want %q", startResp.ActivePermissionProfile.ID, codexReadShellProfileID)
	}

	assertTurnPassesWorkspaceRequirements := func(label string, turnParams map[string]any) {
		t.Helper()
		notifyCh := make(chan notification, 64)
		p.client.Subscribe(startResp.Thread.ID, func(n notification) {
			select {
			case notifyCh <- n:
			default:
			}
		})
		defer p.client.Unsubscribe(startResp.Thread.ID)

		if _, err := p.client.Request(t.Context(), "turn/start", turnParams, 30*time.Second); err != nil {
			t.Fatalf("%s turn/start refused: %v", label, err)
		}
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case n := <-notifyCh:
				if n.Method == "error" || n.Method == "turn/completed" {
					body := string(n.Params)
					if strings.Contains(body, "failed to load workspace requirements") || strings.Contains(body, "invalid input parameter") {
						t.Fatalf("%s failed workspace requirements: %s", label, body)
					}
					return
				}
			case <-deadline.C:
				t.Fatalf("%s timed out waiting for turn notification", label)
			}
		}
	}

	turn1 := turnStartParamsFor(startResp.Thread.ID, spec, plan.PromptInput, func() denyPlan { d, _ := translateDenies(spec); return d }())
	assertTurnPassesWorkspaceRequirements("initial turn", turn1)

	_, _ = p.client.Request(t.Context(), "turn/interrupt", map[string]any{"threadId": startResp.Thread.ID, "turnId": "current"}, 10*time.Second)

	resumeParams := map[string]any{"threadId": startResp.Thread.ID, "personality": "pragmatic"}
	for k, v := range plan.ThreadResume {
		resumeParams[k] = v
	}
	resumeParams["threadId"] = startResp.Thread.ID
	if _, err := p.client.Request(t.Context(), "thread/resume", resumeParams, 30*time.Second); err != nil {
		t.Fatalf("thread/resume refused research profile: %v", err)
	}
	turn2 := turnStartParamsFor(startResp.Thread.ID, spec, plan.PromptInput, func() denyPlan { d, _ := translateDenies(spec); return d }())
	assertTurnPassesWorkspaceRequirements("resumed turn", turn2)
}
