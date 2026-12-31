package afcli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon"
)

// ── mock configReaderWriter ───────────────────────────────────────────────────

// mockConfigRW is an in-memory configReaderWriter for tests.
// A non-nil readErr causes ReadConfig to fail.
// A non-nil writeErr causes WriteConfig to fail.
type mockConfigRW struct {
	cfg      *afclient.DaemonYAML
	readErr  error
	writeErr error
	written  *afclient.DaemonYAML
}

func (m *mockConfigRW) ReadConfig() (*afclient.DaemonYAML, error) {
	if m.readErr != nil {
		return nil, m.readErr
	}
	if m.cfg == nil {
		return &afclient.DaemonYAML{}, nil
	}
	// Return a shallow copy so mutations don't bleed between Read calls.
	cp := *m.cfg
	cp.Projects = make([]afclient.ProjectEntry, len(m.cfg.Projects))
	copy(cp.Projects, m.cfg.Projects)
	return &cp, nil
}

func (m *mockConfigRW) WriteConfig(cfg *afclient.DaemonYAML) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	m.written = cfg
	return nil
}

// newTestProjectCmd builds the project command tree with the given mock RW and
// simulated stdin, then executes it with args.  Returns stdout+stderr and any
// execution error.
func newTestProjectCmd(rw configReaderWriter, stdin string, args []string) (*bytes.Buffer, error) {
	cmd := newProjectCmdWithRW(rw, Config{})
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf, err
}

// ── allow ─────────────────────────────────────────────────────────────────────

func TestProjectAllowNoCredentials(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar", "--no-credentials",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	if len(rw.written.Projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(rw.written.Projects))
	}
	p := rw.written.Projects[0]
	if p.RepoURL != "github.com/foo/bar" {
		t.Errorf("expected repoURL github.com/foo/bar, got %q", p.RepoURL)
	}
	if p.CredentialHelper != nil {
		t.Errorf("expected nil credential helper, got %+v", p.CredentialHelper)
	}
}

func TestProjectAllowNonInteractiveNoCredentials(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	buf, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar",
		"--non-interactive", "--no-credentials",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	// Output should confirm project allowed.
	if !strings.Contains(buf.String(), "project allowed") {
		t.Errorf("expected 'project allowed' in output, got: %s", buf.String())
	}
}

func TestProjectAllowNonInteractiveWithoutNoCredentials(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	buf, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar", "--non-interactive",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should warn and write without credentials.
	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	if rw.written.Projects[0].CredentialHelper != nil {
		t.Error("expected nil credential helper in non-interactive mode")
	}
	// Warning should mention credentials.
	if !strings.Contains(buf.String(), "credentials") {
		t.Errorf("expected warning about credentials in output, got: %s", buf.String())
	}
}

func TestProjectAllowInteractiveOSXKeychain(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	// Simulate user selecting "1" (osxkeychain).
	_, err := newTestProjectCmd(rw, "1\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	h := rw.written.Projects[0].CredentialHelper
	if h == nil {
		t.Fatal("expected credential helper to be set")
	}
	if h.Kind != afclient.CredentialHelperOSXKeychain {
		t.Errorf("expected osxkeychain, got %q", h.Kind)
	}
}

func TestProjectAllowInteractiveSSH(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	// Simulate "2\n" then custom key path.
	_, err := newTestProjectCmd(rw, "2\n/home/user/.ssh/id_rsa\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h == nil {
		t.Fatal("expected credential helper")
	}
	if h.Kind != afclient.CredentialHelperSSH {
		t.Errorf("expected ssh, got %q", h.Kind)
	}
	if h.SSHKeyPath != "/home/user/.ssh/id_rsa" {
		t.Errorf("expected /home/user/.ssh/id_rsa, got %q", h.SSHKeyPath)
	}
}

func TestProjectAllowInteractiveSSHDefaultPath(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	// "2\n" then empty line → default path.
	_, err := newTestProjectCmd(rw, "2\n\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h.SSHKeyPath != "~/.ssh/id_ed25519" {
		t.Errorf("expected default key path, got %q", h.SSHKeyPath)
	}
}

func TestProjectAllowInteractivePAT(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	// "3\n" then env-var name.
	_, err := newTestProjectCmd(rw, "3\nMY_TOKEN\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h.Kind != afclient.CredentialHelperPAT {
		t.Errorf("expected pat, got %q", h.Kind)
	}
	if h.EnvVarName != "MY_TOKEN" {
		t.Errorf("expected MY_TOKEN, got %q", h.EnvVarName)
	}
}

func TestProjectAllowInteractivePATDefault(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	// "3\n" then empty → default GITHUB_TOKEN.
	_, err := newTestProjectCmd(rw, "3\n\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h.EnvVarName != "GITHUB_TOKEN" {
		t.Errorf("expected GITHUB_TOKEN, got %q", h.EnvVarName)
	}
}

func TestProjectAllowInteractiveGH(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "4\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h.Kind != afclient.CredentialHelperGH {
		t.Errorf("expected gh, got %q", h.Kind)
	}
}

func TestProjectAllowInteractiveNone(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "5\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written.Projects[0].CredentialHelper != nil {
		t.Error("expected nil credential helper for choice 5")
	}
}

func TestProjectAllowInteractiveDefaultChoice(t *testing.T) {
	t.Parallel()

	// Empty input → default choice 1 (osxkeychain).
	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	h := rw.written.Projects[0].CredentialHelper
	if h == nil || h.Kind != afclient.CredentialHelperOSXKeychain {
		t.Errorf("expected osxkeychain default, got %+v", h)
	}
}

func TestProjectAllowInvalidChoice(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "99\n", []string{
		"allow", "github.com/foo/bar",
	})
	if err == nil {
		t.Fatal("expected error for invalid choice")
	}
	if !strings.Contains(err.Error(), "invalid choice") {
		t.Errorf("expected 'invalid choice' in error, got: %v", err)
	}
}

func TestProjectAllowReadError(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{readErr: errors.New("disk error")}
	_, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar", "--no-credentials",
	})
	if err == nil {
		t.Fatal("expected error from read failure")
	}
}

func TestProjectAllowWriteError(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{writeErr: errors.New("permission denied")}
	_, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar", "--no-credentials",
	})
	if err == nil {
		t.Fatal("expected error from write failure")
	}
}

func TestProjectAllowRetiredCloneStrategyFlagIsIgnored(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	buf, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar",
		"--no-credentials",
		"--clone-strategy", "full",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	if len(rw.written.Projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(rw.written.Projects))
	}
	// The retired flag is accepted for script compatibility but nothing is
	// stored: the project allow entry carries no clone override.
	if rw.written.Projects[0].RepoURL != "github.com/foo/bar" {
		t.Errorf("expected repoURL github.com/foo/bar, got %q", rw.written.Projects[0].RepoURL)
	}
	if !strings.Contains(buf.String(), "retired") {
		t.Errorf("expected retirement warning in output, got: %s", buf.String())
	}
}

func TestProjectAllowHiddenCloneStrategyFlagNamesRemovalVersion(t *testing.T) {
	t.Parallel()

	cmd := newProjectCmdWithRW(&mockConfigRW{}, Config{})
	var allow *cobra.Command
	for _, sub := range cmd.Commands() {
		if sub.Name() == "allow" {
			allow = sub
			break
		}
	}
	if allow == nil {
		t.Fatal("allow subcommand not found")
	}
	flag := allow.Flags().Lookup("clone-strategy")
	if flag == nil {
		t.Fatal("expected retired --clone-strategy flag to remain registered as a hidden no-op")
	}
	if !flag.Hidden {
		t.Error("--clone-strategy should be hidden")
	}
	if !strings.Contains(flag.Usage, cloneStrategyRemovalVersion) {
		t.Errorf("flag usage should name the removal version, got: %q", flag.Usage)
	}
}

func TestProjectAllowUpsertExisting(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{
				RepoURL:          "github.com/foo/bar",
				CredentialHelper: &afclient.CredentialHelper{Kind: afclient.CredentialHelperGH},
			},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	_, err := newTestProjectCmd(rw, "", []string{
		"allow", "github.com/foo/bar",
		"--no-credentials",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(rw.written.Projects) != 1 {
		t.Fatalf("expected 1 project after upsert, got %d", len(rw.written.Projects))
	}
	if rw.written.Projects[0].RepoURL != "github.com/foo/bar" {
		t.Error("expected repo URL preserved after upsert")
	}
	if rw.written.Projects[0].CredentialHelper != nil {
		t.Error("expected nil credential helper after upsert with --no-credentials")
	}
}

// ── credentials ───────────────────────────────────────────────────────────────

func TestProjectCredentialsNotInAllowlist(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "1\n", []string{
		"credentials", "github.com/foo/bar",
	})
	if err == nil {
		t.Fatal("expected error for project not in allowlist")
	}
	if !strings.Contains(err.Error(), "not in the allowlist") {
		t.Errorf("expected 'not in the allowlist' in error, got: %v", err)
	}
}

func TestProjectCredentialsUpdateExisting(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	_, err := newTestProjectCmd(rw, "4\n", []string{
		"credentials", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	h := rw.written.Projects[0].CredentialHelper
	if h == nil || h.Kind != afclient.CredentialHelperGH {
		t.Errorf("expected gh credential helper, got %+v", h)
	}
}

func TestProjectCredentialsNonInteractiveError(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	_, err := newTestProjectCmd(rw, "", []string{
		"credentials", "github.com/foo/bar", "--non-interactive",
	})
	if err == nil {
		t.Fatal("expected error in non-interactive mode")
	}
}

func TestProjectCredentialsReadError(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{readErr: errors.New("io error")}
	_, err := newTestProjectCmd(rw, "1\n", []string{
		"credentials", "github.com/foo/bar",
	})
	if err == nil {
		t.Fatal("expected error from read failure")
	}
}

func TestProjectCredentialsWriteError(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing, writeErr: errors.New("write fail")}
	_, err := newTestProjectCmd(rw, "1\n", []string{
		"credentials", "github.com/foo/bar",
	})
	if err == nil {
		t.Fatal("expected error from write failure")
	}
}

// ── list ──────────────────────────────────────────────────────────────────────

func TestProjectListEmpty(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	buf, err := newTestProjectCmd(rw, "", []string{"list"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "No projects") {
		t.Errorf("expected 'No projects' in output, got: %s", buf.String())
	}
}

func TestProjectListWithProjects(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{
				RepoURL:          "github.com/foo/bar",
				CredentialHelper: &afclient.CredentialHelper{Kind: afclient.CredentialHelperOSXKeychain},
			},
			{
				RepoURL:          "github.com/baz/qux",
				CredentialHelper: nil,
			},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	buf, err := newTestProjectCmd(rw, "", []string{"list"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "github.com/foo/bar") {
		t.Errorf("expected foo/bar in output, got: %s", out)
	}
	if !strings.Contains(out, "github.com/baz/qux") {
		t.Errorf("expected baz/qux in output, got: %s", out)
	}
	if !strings.Contains(out, "osxkeychain") {
		t.Errorf("expected 'osxkeychain' in output, got: %s", out)
	}
	if !strings.Contains(out, "(none") {
		t.Errorf("expected '(none' for unconfigured credentials, got: %s", out)
	}
	// TestProjectListNoCloneStrategyColumn pins the retired column's absence:
	// the list table shows repo URL and credential helper only.
	if strings.Contains(out, "CLONE") {
		t.Errorf("retired clone column should not render, got: %s", out)
	}
	if !strings.Contains(out, "REPO URL") {
		t.Errorf("expected table header in output, got: %s", out)
	}
}

func TestProjectListSSHHelper(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{
				RepoURL: "github.com/foo/bar",
				CredentialHelper: &afclient.CredentialHelper{
					Kind:       afclient.CredentialHelperSSH,
					SSHKeyPath: "/home/user/.ssh/id_rsa",
				},
			},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	buf, err := newTestProjectCmd(rw, "", []string{"list"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "/home/user/.ssh/id_rsa") {
		t.Errorf("expected SSH key path in output, got: %s", buf.String())
	}
}

func TestProjectListPATHelper(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{
				RepoURL: "github.com/foo/bar",
				CredentialHelper: &afclient.CredentialHelper{
					Kind:       afclient.CredentialHelperPAT,
					EnvVarName: "MY_GITHUB_TOKEN",
				},
			},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	buf, err := newTestProjectCmd(rw, "", []string{"list"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(buf.String(), "$MY_GITHUB_TOKEN") {
		t.Errorf("expected env-var name in output, got: %s", buf.String())
	}
}

func TestProjectListReadError(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{readErr: errors.New("read error")}
	_, err := newTestProjectCmd(rw, "", []string{"list"})
	if err == nil {
		t.Fatal("expected error from read failure")
	}
}

// ── remove ────────────────────────────────────────────────────────────────────

func TestProjectRemoveConfirmed(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
			{RepoURL: "github.com/keep/me"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	buf, err := newTestProjectCmd(rw, "y\n", []string{
		"remove", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	if len(rw.written.Projects) != 1 {
		t.Fatalf("expected 1 project remaining, got %d", len(rw.written.Projects))
	}
	if rw.written.Projects[0].RepoURL != "github.com/keep/me" {
		t.Errorf("expected keep/me to remain, got %q", rw.written.Projects[0].RepoURL)
	}
	if !strings.Contains(buf.String(), "project removed") {
		t.Errorf("expected 'project removed' in output, got: %s", buf.String())
	}
}

func TestProjectRemoveAborted(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	buf, err := newTestProjectCmd(rw, "n\n", []string{
		"remove", "github.com/foo/bar",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written != nil {
		t.Error("expected config NOT to be written on abort")
	}
	if !strings.Contains(buf.String(), "aborted") {
		t.Errorf("expected 'aborted' in output, got: %s", buf.String())
	}
}

func TestProjectRemoveWithYesFlag(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	_, err := newTestProjectCmd(rw, "", []string{
		"remove", "github.com/foo/bar", "--yes",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil {
		t.Fatal("expected config to be written")
	}
	if len(rw.written.Projects) != 0 {
		t.Errorf("expected empty project list, got %d projects", len(rw.written.Projects))
	}
}

func TestProjectRemoveNonInteractive(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing}
	_, err := newTestProjectCmd(rw, "", []string{
		"remove", "github.com/foo/bar", "--non-interactive",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rw.written == nil || len(rw.written.Projects) != 0 {
		t.Error("expected project to be removed in non-interactive mode")
	}
}

func TestProjectRemoveNotFound(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{}
	_, err := newTestProjectCmd(rw, "", []string{
		"remove", "github.com/foo/bar", "--yes",
	})
	if err == nil {
		t.Fatal("expected error for project not found")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' in error, got: %v", err)
	}
}

func TestProjectRemoveReadError(t *testing.T) {
	t.Parallel()

	rw := &mockConfigRW{readErr: errors.New("io error")}
	_, err := newTestProjectCmd(rw, "", []string{
		"remove", "github.com/foo/bar", "--yes",
	})
	if err == nil {
		t.Fatal("expected error from read failure")
	}
}

func TestProjectRemoveWriteError(t *testing.T) {
	t.Parallel()

	existing := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
		},
	}
	rw := &mockConfigRW{cfg: existing, writeErr: errors.New("write fail")}
	_, err := newTestProjectCmd(rw, "", []string{
		"remove", "github.com/foo/bar", "--yes",
	})
	if err == nil {
		t.Fatal("expected error from write failure")
	}
}

// ── credentialHelperString ────────────────────────────────────────────────────

func TestCredentialHelperStringNil(t *testing.T) {
	t.Parallel()

	s := credentialHelperString(nil)
	if !strings.Contains(s, "none") {
		t.Errorf("expected 'none' for nil helper, got %q", s)
	}
}

func TestCredentialHelperStringSSHWithPath(t *testing.T) {
	t.Parallel()

	h := &afclient.CredentialHelper{Kind: afclient.CredentialHelperSSH, SSHKeyPath: "/path/to/key"}
	s := credentialHelperString(h)
	if !strings.Contains(s, "/path/to/key") {
		t.Errorf("expected key path in string, got %q", s)
	}
}

func TestCredentialHelperStringPATWithEnvVar(t *testing.T) {
	t.Parallel()

	h := &afclient.CredentialHelper{Kind: afclient.CredentialHelperPAT, EnvVarName: "MY_TOKEN"}
	s := credentialHelperString(h)
	if !strings.Contains(s, "$MY_TOKEN") {
		t.Errorf("expected $MY_TOKEN in string, got %q", s)
	}
}

// ── daemon_config helpers ─────────────────────────────────────────────────────

func TestDaemonYAMLFindProject(t *testing.T) {
	t.Parallel()

	d := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/a/b"},
			{RepoURL: "github.com/c/d"},
		},
	}
	if i := d.FindProject("github.com/a/b"); i != 0 {
		t.Errorf("expected index 0, got %d", i)
	}
	if i := d.FindProject("github.com/c/d"); i != 1 {
		t.Errorf("expected index 1, got %d", i)
	}
	if i := d.FindProject("github.com/x/y"); i != -1 {
		t.Errorf("expected -1 for missing project, got %d", i)
	}
}

func TestDaemonYAMLAddOrUpdateProject(t *testing.T) {
	t.Parallel()

	d := &afclient.DaemonYAML{}
	d.AddOrUpdateProject(afclient.ProjectEntry{RepoURL: "github.com/a/b"})
	if len(d.Projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(d.Projects))
	}

	// Update existing.
	d.AddOrUpdateProject(afclient.ProjectEntry{
		RepoURL: "github.com/a/b",
	})
	if len(d.Projects) != 1 {
		t.Fatalf("expected still 1 project after update, got %d", len(d.Projects))
	}
	if d.Projects[0].RepoURL != "github.com/a/b" {
		t.Errorf("expected repo URL preserved after update, got %q", d.Projects[0].RepoURL)
	}

	// Add new.
	d.AddOrUpdateProject(afclient.ProjectEntry{RepoURL: "github.com/c/d"})
	if len(d.Projects) != 2 {
		t.Fatalf("expected 2 projects, got %d", len(d.Projects))
	}
}

func TestDaemonYAMLRemoveProject(t *testing.T) {
	t.Parallel()

	d := &afclient.DaemonYAML{
		Projects: []afclient.ProjectEntry{
			{RepoURL: "github.com/a/b"},
			{RepoURL: "github.com/c/d"},
			{RepoURL: "github.com/e/f"},
		},
	}

	removed := d.RemoveProject("github.com/c/d")
	if !removed {
		t.Fatal("expected true from RemoveProject for existing project")
	}
	if len(d.Projects) != 2 {
		t.Fatalf("expected 2 projects after remove, got %d", len(d.Projects))
	}

	notRemoved := d.RemoveProject("github.com/x/y")
	if notRemoved {
		t.Error("expected false from RemoveProject for missing project")
	}
}

func TestSaveProjectCommands(t *testing.T) {
	const remote = "https://example.invalid/a.git"
	const seed = `machine: {id: fixture}
orchestrator: {url: stub}
projectAdmissionVersion: 2
enabledProjectIds: [p]
projects:
  - {id: p, repository: z, git: {sshKey: pz}, extra: pz}
  - {id: p, repository: https://example.invalid/a.git, git: {sshKey: pa}, extra: pa}
repositories:
  - {id: second, projectId: p, source: z, git: {sshKey: rz}, extra: rz}
  - {id: first, projectId: p, source: https://example.invalid/a.git, git: {sshKey: ra, credentialHelper: local}, extra: ra}
`
	for _, args := range [][]string{{"allow", "new", "--no-credentials"}, {"mode", "all-routed"}, {"credentials", remote}, {"remove", remote, "--yes"}} {
		t.Run(args[0], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := newTestProjectCmd(&fileConfigRW{path: path}, "4\n", args); err != nil {
				t.Fatal(err)
			}
			client, err := afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := daemon.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var raw struct{ Projects, Repositories []map[string]any }
			if err := yaml.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"allow": 3, "mode": 2, "credentials": 2, "remove": 1}[args[0]]
			if len(client.Repositories) != want || len(loaded.Repositories) != want || client.AdmitsAnyRoutedProject() != (args[0] == "mode") {
				t.Fatalf("wrong save: %s", data)
			}
			for section, entries := range map[string][]map[string]any{"projects": raw.Projects, "repositories": raw.Repositories} {
				if len(entries) != want {
					t.Fatalf("wrong %s: %s", section, data)
				}
				for _, row := range entries {
					source := row["repository"]
					if section == "repositories" {
						source = row["source"]
					}
					if source == "new" {
						continue
					}
					suffix := "z"
					if source == remote {
						suffix = "a"
					}
					tag := section[:1] + suffix
					git, _ := row["git"].(map[string]any)
					if git["sshKey"] != tag || row["extra"] != tag || (row["credentialHelper"] != nil) != (args[0] == "credentials" && source == remote) {
						t.Errorf("wrong fields for %v: %v", source, row)
					}
				}
			}
			for _, r := range loaded.Repositories {
				if r.Source == remote && (args[0] == "remove" || r.Git == nil || r.Git.CredentialHelper != "local") {
					t.Errorf("wrong remote after %s", args[0])
				}
			}
		})
	}
}

func TestHostSaveMatrix(t *testing.T) {
	const header = "machine: {id: fixture}\norchestrator: {url: stub}\n"
	const limits = "capacity: {maxConcurrentSessions: 3}\nrepoKeeper:\n  enabled: yes # switch\n  maxDiskGb: 50.0 # limit\n"
	const project = "{id: p, repository: p, git: {sshKey: 001}, extra: kept}"
	const repo = "{id: 001, projectId: p, source: p, git: {sshKey: 001}, extra: kept, primary: true, pathId: opaque}"
	const admission = "projectAdmissionVersion: 2\nenabledProjectIds: [p]\n"
	setHost := func(path string, args ...string) error {
		mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}
		_, err := newTestHostCmd(mock, append([]string{"set", "--config", path}, args...))
		return err
	}
	for _, version := range []string{"legacy", "v2"} {
		for _, change := range []string{"pause", "keeper", "mode", "add", "again", "credentials", "remove", "disable"} {
			t.Run(version+"/"+change, func(t *testing.T) {
				seed := header + limits + "projects: [" + project + "]\n"
				if version == "v2" {
					seed += admission + "repositories: [" + repo + "]\n"
				}
				path := filepath.Join(t.TempDir(), "daemon.yaml")
				if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := afclient.ReadDaemonYAML(path)
				if err != nil {
					t.Fatal(err)
				}
				var want string
				switch change {
				case "pause":
					err = setHost(path, "capacity.maxConcurrentSessions", "0")
					want = strings.Replace(seed, "Sessions: 3", "Sessions: 0", 1)
				case "keeper":
					err = setHost(path, "repoKeeper.fetchIntervalSeconds", "30")
					want = strings.Replace(seed, "# limit", "# limit\n  fetchIntervalSeconds: 30", 1)
				default:
					if change == "disable" {
						cfg.DisableProject("p")
						err = afclient.WriteDaemonYAML(path, cfg)
					} else {
						args := map[string][]string{"mode": {"mode", "all-routed"}, "add": {"allow", "new", "--no-credentials"}, "again": {"allow", "p", "--no-credentials"}, "credentials": {"credentials", "p"}, "remove": {"remove", "p", "--yes"}}
						_, err = newTestProjectCmd(&fileConfigRW{path: path}, "4\n", args[change])
					}
					p, r, ids := project, repo, "p"
					if version == "legacy" {
						r = "{id: repo-e691b75c971d, projectId: p, source: p, git: {sshKey: 001}, extra: kept}"
					}
					switch change {
					case "add":
						p += ", {id: new, repository: new}"
						r += ", {id: repo-22c1e94f29ee, projectId: new, source: new}"
						ids += ", new"
					case "remove":
						p, r, ids = "", "", ""
					case "disable":
						p, ids = "", ""
					case "credentials":
						p = strings.Replace(p, "extra: kept", "extra: kept, credentialHelper: {kind: gh}", 1)
						r = strings.Replace(r, "extra: kept", "extra: kept, credentialHelper: {kind: gh}", 1)
					}
					want = header + limits + "projectAdmissionVersion: 2\nenabledProjectIds: [" + ids + "]\nprojects: [" + p + "]\nrepositories: [" + r + "]\n"
					if change == "mode" {
						want += "projectAdmissionMode: all-routed\n"
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err = afclient.ReadDaemonYAML(path); err != nil {
					t.Fatal(err)
				}
				if _, err = daemon.LoadConfig(path); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var expected, actual map[string]any
				if err = errors.Join(yaml.Unmarshal([]byte(want), &expected), yaml.Unmarshal(data, &actual)); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(expected, actual) {
					t.Errorf("want %s got %s", want, data)
				}
				for _, line := range strings.SplitAfter(seed, "\n") {
					if strings.Contains(want, line) && !bytes.Contains(data, []byte(line)) {
						t.Errorf("changed %q in %s", line, data)
					}
				}
				if bytes.Count(data, []byte("001")) != strings.Count(want, "001") {
					t.Errorf("scalar spelling changed: %s", data)
				}
			})
		}
	}
	for name, sections := range map[string]string{
		"alias":     "base: &row " + project + "\nprojects: [*row]",
		"anchor":    "projects: &rows [" + project + "]",
		"merge":     "projects: [{<<: " + project + "}]",
		"rootMerge": "<<: {projects: [" + project + "]}",
		"ambiguous": "projects: [{id: p, repository: a}, {id: p, repository: a.git}]",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			seed := header + limits + sections + "\n"
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := newTestProjectCmd(&fileConfigRW{path: path}, "", []string{"allow", "new", "--no-credentials"})
			data, readErr := os.ReadFile(path)
			if err == nil || !strings.Contains(err.Error(), "projects") || name != "ambiguous" && !strings.Contains(err.Error(), "please write this entry out") || readErr != nil || string(data) != seed {
				t.Fatalf("expected unchanged refusal, got %v, %s", err, data)
			}
			if err = setHost(path, "capacity.maxConcurrentSessions", "0"); err != nil {
				t.Fatal(err)
			}
			if _, err = daemon.LoadConfig(path); err != nil {
				t.Fatal(err)
			}
			data, err = os.ReadFile(path)
			if err != nil || string(data) != strings.Replace(seed, "Sessions: 3", "Sessions: 0", 1) {
				t.Fatalf("pause: %v %s", err, data)
			}
		})
	}
}

func TestCommandsUseDaemonSaveCheck(t *testing.T) {
	const seed = "machine: {id: fixture}\norchestrator: {url: stub}\n"
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	// Exercise the actual registered reader and inject a validation error
	// after it accepts the candidate, before the writer can rename it.
	rejected := errors.New("candidate rejected")
	var check func([]byte, []byte, afclient.DaemonYAML) error
	check = afclient.RegisterDaemonSaveCheck(func(old, next []byte, want afclient.DaemonYAML) error {
		if err := check(old, next, want); err != nil {
			return err
		}
		return rejected
	})
	t.Cleanup(func() { afclient.RegisterDaemonSaveCheck(check) })
	if check == nil {
		t.Fatal("daemon reader missing")
	}
	for _, command := range []string{"project", "host"} {
		var err error
		if command == "project" {
			_, err = newTestProjectCmd(&fileConfigRW{path: path}, "", []string{"mode", "all-routed"})
		} else {
			mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}
			_, err = newTestHostCmd(mock, []string{"set", "--config", path, "capacity.maxConcurrentSessions", "0"})
		}
		data, readErr := os.ReadFile(path)
		if err == nil || !strings.Contains(err.Error(), rejected.Error()) || readErr != nil || string(data) != seed {
			t.Fatalf("%s: expected validation refusal, got %v", command, err)
		}
	}
}
