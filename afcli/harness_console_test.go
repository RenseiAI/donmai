package afcli

import (
	"testing"

	"github.com/RenseiAI/donmai/afclient"
	providerantigravity "github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/spf13/cobra"
)

func TestHarnessConsoleCommand_HiddenRegistration(t *testing.T) {
	t.Parallel()
	root := &cobra.Command{Use: "donmai"}
	RegisterCommands(root, Config{
		ClientFactory: func() afclient.DataSource { return afclient.NewMockClient() },
	})

	parent, _, err := root.Find([]string{providerantigravity.ConsoleCommand})
	if err != nil || parent == nil || parent.Name() != providerantigravity.ConsoleCommand {
		t.Fatalf("Find(%q) = %v, %v; want registered command", providerantigravity.ConsoleCommand, parent, err)
	}
	if !parent.Hidden {
		t.Error("harness-console parent command must be hidden")
	}

	sub, _, err := root.Find([]string{providerantigravity.ConsoleCommand, providerantigravity.ConsoleSubcommandAntigravity})
	if err != nil || sub == nil || sub.Name() != providerantigravity.ConsoleSubcommandAntigravity {
		t.Fatalf("Find(%q %q) = %v, %v; want registered subcommand",
			providerantigravity.ConsoleCommand, providerantigravity.ConsoleSubcommandAntigravity, sub, err)
	}
	if !sub.Hidden {
		t.Error("harness-console antigravity subcommand must be hidden")
	}
}
