package afcli

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// backtickDonmaiVerb is the exact pattern that indicates a hardcoded
// command invocation that will be wrong when embedded as another binary.
const backtickDonmaiVerb = "`donmai "

// collectCommandStrings gathers all user-facing text fields for a command.
func collectCommandStrings(cmd *cobra.Command) []string {
	fields := []string{cmd.Use, cmd.Short, cmd.Long, cmd.Example}
	addUsage := func(flag *pflag.Flag) {
		fields = append(fields, flag.Usage)
	}
	cmd.Flags().VisitAll(addUsage)
	cmd.PersistentFlags().VisitAll(addUsage)
	return fields
}

// walkCommandTree visits cmd and all its sub-commands recursively.
// For each command it calls fn with the command's full path and the
// collected user-facing strings.
func walkCommandTree(cmd *cobra.Command, path string, fn func(path string, fields []string)) {
	fn(path, collectCommandStrings(cmd))
	for _, sub := range cmd.Commands() {
		subPath := path + " " + sub.Name()
		walkCommandTree(sub, subPath, fn)
	}
}

// Match standalone and hyphenated tokens while allowing the public GitHub org.
var downstreamBrand = regexp.MustCompile(`(?i)\b` + "ren" + "sei" + `\b`)

func checkCommandHelp(t *testing.T, configured, want string) *cobra.Command {
	t.Helper()
	root := &cobra.Command{Use: want}
	RegisterCommands(root, Config{
		BinaryName:              configured,
		EnableLegacyWorkerFleet: true,
		EnableDashboard:         true,
		ClientFactory: func() afclient.DataSource {
			return afclient.NewMockClient()
		},
	})

	walkCommandTree(root, want, func(path string, fields []string) {
		for _, field := range fields {
			if downstreamBrand.MatchString(field) {
				t.Errorf("%s contains downstream branding in %q", path, field)
			}
		}
	})

	run, _, err := root.Find([]string{"host", "run"})
	if err != nil {
		t.Fatal(err)
	}
	if hint := "Start the long-running " + want + " daemon process."; !strings.Contains(run.Long, hint) {
		t.Errorf("host run help missing %q", hint)
	}
	return root
}

func TestRegisterCommands_NoBinaryNameLeakWhenEmbedded(t *testing.T) {
	t.Parallel()

	const embedBinary = "testhost"
	root := checkCommandHelp(t, embedBinary, embedBinary)

	type leak struct {
		path  string
		field string
	}
	var leaks []leak

	walkCommandTree(root, embedBinary, func(path string, fields []string) {
		for _, f := range fields {
			if strings.Contains(f, backtickDonmaiVerb) {
				leaks = append(leaks, leak{path: path, field: f})
			}
		}
	})

	if len(leaks) > 0 {
		msgs := make([]string, 0, len(leaks))
		for _, l := range leaks {
			msgs = append(msgs, fmt.Sprintf("  command %q contains %q in:\n    %s", l.path, backtickDonmaiVerb, l.field))
		}
		t.Errorf("embed-boundary leak: %d command(s) contain hardcoded `donmai <verb>` invocations"+
			" when BinaryName=%q:\n%s\n\nFix: replace hardcoded `donmai` with the binaryName(cfg) seam.",
			len(leaks), embedBinary, strings.Join(msgs, "\n"))
	}
}

// TestRegisterCommands_StandaloneBinaryNameIsDefault asserts that the
// default (empty BinaryName) resolves to "donmai" — i.e. the seam works
// for the standalone case and doesn't accidentally suppress binary name
// hints entirely.
func TestRegisterCommands_StandaloneBinaryNameIsDefault(t *testing.T) {
	t.Parallel()

	checkCommandHelp(t, "", "donmai")
	cfg := Config{}
	if got := binaryName(cfg); got != "donmai" {
		t.Errorf("binaryName(Config{}) = %q, want %q", got, "donmai")
	}
}
