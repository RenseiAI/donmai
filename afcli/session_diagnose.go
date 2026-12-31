package afcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/afclient"
)

// sessionDiagnoseDaemonClient is the subset of *afclient.DaemonClient used
// by `session diagnose`. Defined as an interface so CLI tests can inject a
// fake without starting a server.
type sessionDiagnoseDaemonClient interface {
	DiagnoseConversationContext(ctx context.Context, sessionID string, opts afclient.ConversationDiagnoseOptions) (*afclient.ConversationDiagnoseResponse, error)
}

type sessionDiagnoseClientFactory func(cfg afclient.DaemonConfig) sessionDiagnoseDaemonClient

func defaultSessionDiagnoseClientFactory(cfg afclient.DaemonConfig) sessionDiagnoseDaemonClient {
	return afclient.NewDaemonClient(withControlToken(cfg))
}

func resolveSessionDiagnoseDaemonConfig() afclient.DaemonConfig {
	cfg := afclient.DefaultDaemonConfig()
	if override := strings.TrimSpace(os.Getenv("DONMAI_DAEMON_URL")); override != "" {
		if h, p, ok := splitHTTPHostPort(override); ok {
			cfg.Host = h
			cfg.Port = p
		}
	}
	return cfg
}

// newSessionDiagnoseCmd constructs `donmai session diagnose <session-id>`.
// It calls the local daemon's strictly non-mutating diagnostic route and
// renders separate structured outcomes for discovery, historical identity,
// current identity, liveness, retention, and workspace.
func newSessionDiagnoseCmd(orgFunc func() string) *cobra.Command {
	return newSessionDiagnoseCmdWithFactory(defaultSessionDiagnoseClientFactory, orgFunc)
}

func newSessionDiagnoseCmdWithFactory(factory sessionDiagnoseClientFactory, orgFunc func() string) *cobra.Command {
	var (
		interactive, endpointBound, platformGateway bool
		requireSameAccount                          bool

		orgID          string
		mode           string
		harness        string
		conversationID string
		cwd            string
		branch         string
		jsonOut        bool
	)
	cmd := &cobra.Command{
		Use:   "diagnose <session-id>",
		Short: "Diagnose native resume eligibility for a session without mutating state",
		Long: `Inspect whether an ended session can be resumed natively on this host
without modifying any files, records, or daemon state.

Reports separate outcomes for discovery, historical identity, current
identity, liveness, retention, and workspace.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			effectiveOrg := strings.TrimSpace(orgID)
			if effectiveOrg == "" && orgFunc != nil {
				effectiveOrg = strings.TrimSpace(orgFunc())
			}
			client := factory(resolveSessionDiagnoseDaemonConfig())
			resp, err := client.DiagnoseConversationContext(cmd.Context(), args[0], afclient.ConversationDiagnoseOptions{
				OrganizationID:     effectiveOrg,
				Mode:               strings.TrimSpace(mode),
				Interactive:        interactive,
				EndpointBound:      endpointBound,
				PlatformGateway:    platformGateway,
				RequireSameAccount: requireSameAccount,
				Harness:            strings.TrimSpace(harness),
				ConversationID:     strings.TrimSpace(conversationID),
				Cwd:                strings.TrimSpace(cwd),
				Branch:             strings.TrimSpace(branch),
			})
			if err != nil {
				return fmt.Errorf("diagnose session %s: %w", args[0], err)
			}
			return renderConversationDiagnose(cmd.OutOrStdout(), resp, jsonOut)
		},
	}
	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID for org-scoped lookup")
	cmd.Flags().StringVar(&mode, "mode", "auto", "Resume mode to evaluate (auto, native, lossy)")
	cmd.Flags().BoolVar(&interactive, "interactive", false, "Assume an interactive successor")
	cmd.Flags().BoolVar(&endpointBound, "endpoint-bound", false, "Defer endpoint credential verification to the runner")
	cmd.Flags().BoolVar(&platformGateway, "platform-gateway", false, "Assume a platform gateway for interactive login")
	cmd.Flags().BoolVar(&requireSameAccount, "require-same-account", false, "Require the predecessor account even for a fresh briefing")
	cmd.Flags().StringVar(&harness, "harness", "", "Target successor harness override")
	cmd.Flags().StringVar(&conversationID, "conversation-id", "", "Expected harness conversation or thread ID")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Original working directory hint for orphan discovery")
	cmd.Flags().StringVar(&branch, "branch", "", "Expected branch hint for workspace reporting")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output structured JSON")
	return cmd
}

func renderConversationDiagnose(w io.Writer, resp *afclient.ConversationDiagnoseResponse, jsonOut bool) error {
	if jsonOut {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Session: %s\n", resp.SessionID)
	if resp.LaunchAssumption != "" {
		fmt.Fprintln(&b, "Assuming", resp.LaunchAssumption)
	}
	if resp.OrganizationID != "" {
		fmt.Fprintf(&b, "Organization: %s\n", resp.OrganizationID)
	}
	if resp.EligibleNative && resp.CurrentIdentity.Status == "pending" {
		fmt.Fprintln(&b, "Native eligibility pending runner account verification")
	} else {
		fmt.Fprintf(&b, "Native Eligible: %v (mode: %s)\n", resp.EligibleNative, resp.Mode)
	}

	fmt.Fprintf(&b, "\nDiscovery:\n")
	fmt.Fprintf(&b, "  status: %s\n", resp.Discovery.Status)
	if resp.Discovery.Source != "" {
		fmt.Fprintf(&b, "  source: %s\n", resp.Discovery.Source)
	}
	if resp.Discovery.Harness != "" {
		fmt.Fprintf(&b, "  harness: %s\n", resp.Discovery.Harness)
	}
	if resp.Discovery.ConversationID != "" {
		fmt.Fprintf(&b, "  conversationId: %s\n", resp.Discovery.ConversationID)
	}
	if resp.Discovery.CandidatePath != "" {
		fmt.Fprintf(&b, "  candidatePath: %s\n", resp.Discovery.CandidatePath)
	}
	if resp.Discovery.Reason != "" {
		fmt.Fprintf(&b, "  reason: %s\n", resp.Discovery.Reason)
	}
	if resp.Discovery.Message != "" {
		fmt.Fprintf(&b, "  message: %s\n", resp.Discovery.Message)
	}

	writeDiagIdentity(&b, "Historical Identity", resp.HistoricalIdentity)
	writeDiagIdentity(&b, "Current Identity", resp.CurrentIdentity)

	fmt.Fprintf(&b, "\nLiveness:\n")
	fmt.Fprintf(&b, "  status: %s\n", resp.Liveness.Status)
	fmt.Fprintf(&b, "  evidence: %s\n", resp.Liveness.Evidence)
	fmt.Fprintf(&b, "  provablyDead: %v\n", resp.Liveness.ProvablyDead)
	if resp.Liveness.EndedAt != nil {
		fmt.Fprintf(&b, "  endedAt: %s\n", resp.Liveness.EndedAt.UTC().Format(time.RFC3339))
	}
	if resp.Liveness.ResumedBy != "" {
		fmt.Fprintf(&b, "  resumedBy: %s\n", resp.Liveness.ResumedBy)
	}
	if resp.Liveness.Reason != "" {
		fmt.Fprintf(&b, "  reason: %s\n", resp.Liveness.Reason)
	}

	fmt.Fprintf(&b, "\nRetention:\n")
	fmt.Fprintf(&b, "  recordStatus: %s\n", resp.Retention.RecordStatus)
	fmt.Fprintf(&b, "  retained: %v\n", resp.Retention.Retained)
	fmt.Fprintf(&b, "  readable: %v\n", resp.Retention.Readable)
	fmt.Fprintf(&b, "  expired: %v\n", resp.Retention.Expired)
	if resp.Retention.OriginalEndedAt != nil {
		fmt.Fprintf(&b, "  originalEndedAt: %s\n", resp.Retention.OriginalEndedAt.UTC().Format(time.RFC3339))
	}
	if resp.Retention.RetainUntil != nil {
		fmt.Fprintf(&b, "  retainUntil: %s\n", resp.Retention.RetainUntil.UTC().Format(time.RFC3339))
	}
	if resp.Retention.Reason != "" {
		fmt.Fprintf(&b, "  reason: %s\n", resp.Retention.Reason)
	}

	fmt.Fprintf(&b, "\nWorkspace:\n")
	fmt.Fprintf(&b, "  status: %s\n", resp.Workspace.Status)
	if resp.Workspace.OriginalCwd != "" {
		fmt.Fprintf(&b, "  originalCwd: %s\n", resp.Workspace.OriginalCwd)
	}
	fmt.Fprintf(&b, "  worktreeExists: %v\n", resp.Workspace.WorktreeExists)
	if resp.Workspace.Branch != "" {
		fmt.Fprintf(&b, "  branch: %s\n", resp.Workspace.Branch)
	}
	if resp.Workspace.Message != "" {
		fmt.Fprintf(&b, "  message: %s\n", resp.Workspace.Message)
	}

	if len(resp.Reasons) > 0 {
		fmt.Fprintf(&b, "\nReasons:\n")
		for _, r := range resp.Reasons {
			fmt.Fprintf(&b, "  - %s: %s\n", r.Code, r.Message)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeDiagIdentity(b *strings.Builder, title string, id afclient.ConversationDiagnosticIdentity) {
	fmt.Fprintf(b, "\n%s:\n", title)
	fmt.Fprintf(b, "  status: %s\n", id.Status)
	if id.Source != "" {
		fmt.Fprintf(b, "  source: %s\n", id.Source)
	}
	if id.Kind != "" {
		fmt.Fprintf(b, "  kind: %s\n", id.Kind)
	}
	if id.Fingerprint != "" {
		fmt.Fprintf(b, "  fingerprint: %s\n", id.Fingerprint)
	}
	if id.MatchesHistorical != nil {
		fmt.Fprintf(b, "  matchesHistorical: %v\n", *id.MatchesHistorical)
	}
	if id.Reason != "" {
		fmt.Fprintf(b, "  reason: %s\n", id.Reason)
	}
	if id.Message != "" {
		fmt.Fprintf(b, "  message: %s\n", id.Message)
	}
}
