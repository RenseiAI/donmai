package conversation

import "testing"

func TestCredentialEnv(t *testing.T) {
	for _, mode := range []string{"host-session", "local", "byok", "metered", "shared", "", "unknown"} {
		t.Run("mode="+mode, func(t *testing.T) {
			env := map[string]string{
				"ANTHROPIC_API_KEY": "first", "ANTHROPIC_AUTH_TOKEN": "second",
				"CLAUDE_CODE_OAUTH_TOKEN": "third", "CLAUDE_CONFIG_DIR": t.TempDir(),
				"OPENAI_API_KEY": "fourth", "CODEX_API_KEY": "fifth",
			}
			filtered := CredentialEnv(HarnessClaude, mode, env)
			for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
				_, present := filtered[k]
				if present != (mode != "host-session" && mode != "local") || env[k] == "" {
					t.Errorf("wrong handling of %s", k)
				}
			}
			for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN"} {
				if filtered[k] == "" || filtered[k] != env[k] {
					t.Errorf("lost %s", k)
				}
			}
			codex := CredentialEnv(HarnessCodex, mode, env)
			if codex["OPENAI_API_KEY"] != "fourth" || codex["CODEX_API_KEY"] != "fifth" {
				t.Error("lost Codex key")
			}
		})
	}
}
