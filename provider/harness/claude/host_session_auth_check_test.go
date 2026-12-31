package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestCheckHostSessionLogin_RestrictedNativeHome(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	config := filepath.Join(home, "claude-config")
	t.Setenv("HOME", home)
	t.Setenv("USER", "probe-operator")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	for _, name := range []string{"GITHUB_TOKEN", "DONMAI_DAEMON_JWT", "NODE_OPTIONS", "HTTP_PROXY", "OPENAI_API_KEY"} {
		t.Setenv(name, "synthetic-must-not-inherit")
	}
	script := fmt.Sprintf(`
[ "$1" = auth ] && [ "$2" = status ] && [ "$3" = --json ] || exit 21
[ "$HOME" = %q ] || exit 22
[ "$XDG_CONFIG_HOME" = %q ] || exit 23
[ "$CLAUDE_CONFIG_DIR" = %q ] || exit 24
[ "$(pwd -P)" != "$HOME" ] || exit 25
[ "$USER" = "probe-operator" ] || exit 29
[ -n "$TMPDIR" ] && [ "$XDG_CACHE_HOME" = "$TMPDIR" ] || exit 26
[ -z "${GITHUB_TOKEN+x}" ] && [ -z "${DONMAI_DAEMON_JWT+x}" ] || exit 27
[ -z "${NODE_OPTIONS+x}" ] && [ -z "${HTTP_PROXY+x}" ] && [ -z "${OPENAI_API_KEY+x}" ] || exit 28
printf '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}\n'
`, home, xdg, config)
	binary := writeFakeCLI(t, "synthetic-claude-login", script)
	if err := CheckHostSessionLogin(t.Context(), binary); err != nil {
		t.Fatalf("restricted native host login refused: %v", err)
	}
}

func TestCheckHostSessionLogin_RefusesUnverifiedStatus(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, output := range []string{"{}", `{"loggedIn":false}`, `{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty"}`, `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"thirdParty"}`, strings.Repeat("x", hostLoginOutputMax+1)} {
		binary := writeFakeCLI(t, "synthetic-claude-login", "printf '%s\\n' '"+output+"'")
		err := CheckHostSessionLogin(t.Context(), binary)
		if !errors.Is(err, agent.ErrProviderUnavailable) {
			t.Fatalf("unverified status accepted: %v", err)
		}
		// An answered status is a verdict, never an unfinished check.
		if errors.Is(err, agent.ErrProbeUnfinished) {
			t.Fatalf("login verdict marked unfinished: %v", err)
		}
	}
}

func TestCheckHostSessionLogin_BoundsOwnedChildAndCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owned process group requires unix")
	}
	t.Setenv("HOME", t.TempDir())
	binary := writeFakeCLI(t, "synthetic-claude-login", `
(sleep 0.4; printf survived > "$0.child-survived") &
printf '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}\n'
`)
	if err := CheckHostSessionLogin(t.Context(), binary); err != nil {
		t.Fatalf("owned login status: %v", err)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(binary + ".fixture.child-survived"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned login child survived: %v", err)
	}
	busy := writeFakeCLI(t, "synthetic-claude-busy", "while :; do :; done")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := CheckHostSessionLogin(ctx, busy); !errors.Is(err, agent.ErrProviderUnavailable) || !errors.Is(err, agent.ErrProbeUnfinished) {
		t.Fatalf("timed-out login status not marked unfinished: %v", err)
	}
	if elapsed := time.Since(started); elapsed > testlimit.Hang {
		t.Fatalf("login status held caller for %s", elapsed)
	}
}

// The check's own limit, not the caller's context, ends a CLI that never
// answers; that outcome is unfinished, not a signed-out verdict.
func TestCheckHostSessionLogin_OwnLimitIsUnfinished(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owned process group requires unix")
	}
	t.Setenv("HOME", t.TempDir())
	defer func(limit time.Duration) { hostLoginTimeout = limit }(hostLoginTimeout)
	hostLoginTimeout = 500 * time.Millisecond
	hung := writeFakeCLI(t, "synthetic-claude-hung", "exec sleep 600")
	start := time.Now()
	err := CheckHostSessionLogin(context.Background(), hung)
	if !errors.Is(err, agent.ErrProbeUnfinished) || !errors.Is(err, agent.ErrProviderUnavailable) {
		t.Fatalf("own-limit login error = %v, want unfinished and provider-unavailable", err)
	}
	if elapsed := time.Since(start); elapsed < hostLoginTimeout || !strings.Contains(err.Error(), "did not answer within "+hostLoginTimeout.String()) {
		t.Fatalf("own-limit login check returned %v after %s, want its %s limit named and used", err, elapsed, hostLoginTimeout)
	}
}

func TestCheckHostSessionLogin_PreservesRelativeConfigLocators(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "relative-claude-config")
	t.Setenv("XDG_CONFIG_HOME", "relative-xdg-config")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	claudeConfig := filepath.Join(cwd, "relative-claude-config")
	xdgConfig := filepath.Join(cwd, "relative-xdg-config")
	script := fmt.Sprintf(`
[ "$1" = auth ] && [ "$2" = status ] && [ "$3" = --json ] || exit 21
[ "$HOME" = %q ] || exit 22
[ "$CLAUDE_CONFIG_DIR" = %q ] || exit 23
[ "$XDG_CONFIG_HOME" = %q ] || exit 24
[ "$(pwd -P)" != %q ] || exit 25
printf '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}\n'
`, home, claudeConfig, xdgConfig, cwd)
	binary := writeFakeCLI(t, "synthetic-claude-relative-login", script)
	if err := CheckHostSessionLogin(t.Context(), binary); err != nil {
		t.Fatalf("relative native config locator lost: %v", err)
	}
}

// TestIsClaudeLoginRefusal_PathFragmentIsNotRefusal pins the corrupt-config
// shape: a diagnostic quoting an operator-selected directory whose name
// holds the refusal phrase (split across a line break in the directory
// name) must not read as logged out, while the CLI's own refusal sentences
// still do.
func TestIsClaudeLoginRefusal_PathFragmentIsNotRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stderr string
		want   bool
	}{
		{
			"corrupt config quoting phrase-named directory",
			"not logged in - archived/.claude.json: JSON Parse error: Expected '}'\n",
			false,
		},
		{
			"error-prefixed corrupt config quoting phrase-named directory",
			"Error: not logged in - archived/.claude.json: JSON Parse error: Expected '}'\n",
			false,
		},
		{
			"windows path quoting phrase-named directory",
			"not logged in - archived\\.claude.json: JSON Parse error\n",
			false,
		},
		{"bare refusal", "Not logged in\n", true},
		{"refusal sentence", "Not logged in. Run claude auth login to authenticate.\n", true},
		{"error-prefixed refusal", "Error: Not logged in\n", true},
		{"unrelated output", "Configuration error: unexpected token\n", false},
		{"empty", "", false},
	} {
		if got := isClaudeLoginRefusal(tc.stderr); got != tc.want {
			t.Errorf("%s: isClaudeLoginRefusal = %v, want %v", tc.name, got, tc.want)
		}
	}
}
