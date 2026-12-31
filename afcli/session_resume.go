package afcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/afclient"
	daemonRuntime "github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

type sessionResumeDoer interface {
	ResumeSessionPreflight(ctx context.Context, sessionID string, req afclient.SessionResumeRequest) (*afclient.SessionResumeResponse, error)
}

type sessionResumeClientFactory func(cfg afclient.DaemonConfig) sessionResumeDoer

func defaultSessionResumeClient(cfg afclient.DaemonConfig) sessionResumeDoer {
	client, err := localOperatorClient(cfg, daemonRuntime.DefaultConfigPath())
	if err != nil || client == nil {
		return afclient.NewDaemonClient(withControlToken(cfg))
	}
	return afclient.NewDaemonClientWithHTTPClient(cfg, client)
}

// newSessionResumeCmd constructs `session resume <session-id>`, which evaluates
// resuming an ended session on the local daemon with explicit workspace branch
// handling (`--workspace=branch|clean-base`).
func newSessionResumeCmd(factory sessionResumeClientFactory) *cobra.Command {
	var (
		interactive, endpointBound, platformGateway bool

		native             bool
		mode               string
		workspace          string
		harness            string
		conversationID     string
		repository         string
		requireSameAccount bool
		dryRun             bool
		host               string
		port               int
		jsonOut            bool
	)
	cmd := &cobra.Command{
		Use:          "resume <session-id>",
		Short:        "Preflight resuming an ended session on the local daemon",
		Long:         "Preflight resuming an ended session on the local daemon, including isolated worktree branch verification. If the predecessor's pushed branch is missing on the remote, pass --workspace=clean-base to explicitly proceed from a fresh base worktree without recovering unpushed local edits.",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID := strings.TrimSpace(args[0])
			if sessionID == "" {
				return fmt.Errorf("session id is required")
			}
			resolvedMode, err := resolveSessionResumeMode(mode, native)
			if err != nil {
				return err
			}
			policy, ok := conversation.ParseWorkspacePolicy(strings.TrimSpace(workspace))
			if !ok {
				return fmt.Errorf("invalid --workspace value %q: want %q or %q",
					workspace, conversation.WorkspacePolicyBranch, conversation.WorkspacePolicyCleanBase)
			}
			if !dryRun {
				return fmt.Errorf("local daemon session resume is a read-only preflight and requires --dry-run")
			}
			cfg := afclient.DaemonConfig{Host: host, Port: port}
			client := factory(cfg)
			resp, err := client.ResumeSessionPreflight(cmd.Context(), sessionID, afclient.SessionResumeRequest{
				Mode:               string(resolvedMode),
				DryRun:             dryRun,
				Interactive:        interactive,
				EndpointBound:      endpointBound,
				PlatformGateway:    platformGateway,
				Harness:            strings.TrimSpace(harness),
				ConversationID:     strings.TrimSpace(conversationID),
				RequireSameAccount: requireSameAccount,
				WorkspacePolicy:    string(policy),
				Repository:         strings.TrimSpace(repository),
			})
			if err != nil {
				return err
			}
			if jsonOut {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(resp); err != nil {
					return fmt.Errorf("encode resume response: %w", err)
				}
			} else {
				renderSessionResumeResponse(cmd.OutOrStdout(), resp)
			}
			if resp.Refused {
				return formatSessionResumeRefusalError(resp)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&native, "native", false, "Require native conversation resume (equivalent to --mode=native)")
	cmd.Flags().StringVar(&mode, "mode", "", "Resume mode: auto (default), native, or lossy")
	cmd.Flags().StringVar(&workspace, "workspace", string(conversation.WorkspacePolicyBranch), "Workspace policy when predecessor branch is missing: branch (default, refuse) or clean-base")
	cmd.Flags().BoolVar(&interactive, "interactive", false, "Assume an interactive successor")
	cmd.Flags().BoolVar(&endpointBound, "endpoint-bound", false, "Defer endpoint credential verification to the runner")
	cmd.Flags().BoolVar(&platformGateway, "platform-gateway", false, "Assume a platform gateway for interactive login")
	cmd.Flags().StringVar(&harness, "harness", "", "Successor harness override")
	cmd.Flags().StringVar(&conversationID, "conversation-id", "", "Expected harness conversation ID")
	cmd.Flags().StringVar(&repository, "repository", "", "Repository remote URL or path to verify the predecessor branch against")
	cmd.Flags().BoolVar(&requireSameAccount, "require-same-account", false, "Refuse unless the successor runs under the predecessor's account")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "Run read-only resume preflight without mutating state")
	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "Local daemon host")
	cmd.Flags().IntVar(&port, "port", 7734, "Local daemon port")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output response as JSON")

	return cmd
}

func resolveSessionResumeMode(rawMode string, native bool) (conversation.Mode, error) {
	trimmed := strings.TrimSpace(rawMode)
	if native {
		if trimmed != "" && trimmed != string(conversation.ModeNative) {
			return "", fmt.Errorf("--native cannot be combined with --mode=%s", trimmed)
		}
		return conversation.ModeNative, nil
	}
	parsed, ok := conversation.ParseMode(trimmed)
	if !ok {
		return "", fmt.Errorf("invalid --mode value %q: want auto, native, or lossy", rawMode)
	}
	return parsed, nil
}

func renderSessionResumeResponse(w io.Writer, resp *afclient.SessionResumeResponse) {
	status := "eligible"
	if resp.CredentialSource == "runner" {
		status = "pending account verification"
	}
	if resp.Refused {
		status = "refused"
	}
	_, _ = fmt.Fprintf(w, "Session:     %s\n", resp.PredecessorSessionID)
	_, _ = fmt.Fprintf(w, "Result:      %s\n", status)
	if resp.Mode != "" {
		_, _ = fmt.Fprintf(w, "Mode:        %s (requested %s)\n", resp.Mode, resp.RequestedMode)
	} else {
		_, _ = fmt.Fprintf(w, "Requested:   %s\n", resp.RequestedMode)
	}
	if resp.LaunchAssumption != "" {
		_, _ = fmt.Fprintln(w, "Assuming", resp.LaunchAssumption)
	}
	if resp.CredentialSource == "runner" {
		_, _ = fmt.Fprintln(w, "The runner must verify the account before launch.")
	}
	if resp.Harness != "" {
		_, _ = fmt.Fprintf(w, "Harness:     %s\n", resp.Harness)
	}
	if resp.ConversationID != "" {
		_, _ = fmt.Fprintf(w, "Conversation:%s\n", " "+resp.ConversationID)
	}
	if resp.Predecessor != "" {
		_, _ = fmt.Fprintf(w, "Predecessor: %s (%s)\n", resp.Predecessor, resp.PredecessorEvidence)
	}
	if resp.Branch != "" {
		_, _ = fmt.Fprintf(w, "Branch:      %s\n", resp.Branch)
	}
	if ws := resp.Workspace; ws != nil {
		_, _ = fmt.Fprintf(w, "Workspace:   %s (policy=%s)\n", ws.Status, ws.Policy)
		if ws.VerifiedTip != "" {
			_, _ = fmt.Fprintf(w, "VerifiedTip: %s\n", ws.VerifiedTip)
		}
		if ws.BaseBranch != "" {
			_, _ = fmt.Fprintf(w, "BaseBranch:  %s\n", ws.BaseBranch)
		}
		if ws.Note != "" {
			_, _ = fmt.Fprintf(w, "Note:        %s\n", ws.Note)
		}
	}
	if len(resp.Reasons) > 0 {
		_, _ = fmt.Fprintln(w, "Reasons:")
		for _, r := range resp.Reasons {
			_, _ = fmt.Fprintf(w, "  - %s: %s\n", r.Code, r.Message)
		}
	}
}

func formatSessionResumeRefusalError(resp *afclient.SessionResumeResponse) error {
	parts := make([]string, 0, len(resp.Reasons))
	for _, r := range resp.Reasons {
		parts = append(parts, r.Code+": "+r.Message)
	}
	if len(parts) == 0 {
		return fmt.Errorf("resume of session %s refused", resp.PredecessorSessionID)
	}
	return fmt.Errorf("resume of session %s refused: %s", resp.PredecessorSessionID, strings.Join(parts, "; "))
}
