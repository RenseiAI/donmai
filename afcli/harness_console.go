package afcli

import (
	"fmt"
	"os"

	providerantigravity "github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/spf13/cobra"
)

// newHarnessConsoleCmd constructs the hidden `harness-console` parent command
// for donmai-owned interactive PTY consoles that bridge a terminal to a
// protocol-driven harness subprocess.
func newHarnessConsoleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           providerantigravity.ConsoleCommand,
		Short:         "Run a donmai-owned interactive console bridge (internal)",
		Hidden:        true,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newAntigravityConsoleCmd())
	return cmd
}

// newAntigravityConsoleCmd constructs the hidden
// `harness-console antigravity` subcommand launched under a PTY by the
// antigravity harness's interactive spawn mode. It drives the user's
// installed program exclusively as `agy acp` over pipes and never passes the
// program a terminal.
func newAntigravityConsoleCmd() *cobra.Command {
	return &cobra.Command{
		Use:           providerantigravity.ConsoleSubcommandAntigravity,
		Short:         "Run the interactive ACP console bridge for the antigravity harness",
		Hidden:        true,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runAntigravityConsole,
	}
}

func runAntigravityConsole(cmd *cobra.Command, _ []string) error {
	cfgR := os.NewFile(providerantigravity.ConsoleConfigFD, "console-config")
	evW := os.NewFile(providerantigravity.ConsoleEventsFD, "console-events")
	ctrlR := os.NewFile(providerantigravity.ConsoleControlFD, "console-control")
	if cfgR == nil || evW == nil || ctrlR == nil {
		return fmt.Errorf("antigravity console: missing inherited control descriptors")
	}
	code := providerantigravity.RunConsole(cmd.Context(), os.Stdin, os.Stdout, cfgR, evW, ctrlR)
	if code != 0 {
		return &StubAgentExit{Code: code}
	}
	return nil
}
