package afcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
)

// hostObservationsClient is the slice of the daemon client that
// `host observations` uses.
type hostObservationsClient interface {
	HostObservations() (*afclient.HostObservations, error)
	ScanHostObservationsWith(ctx context.Context, req afclient.HostObservationsScan) (*afclient.HostObservations, error)
}

// defaultHostObservationsClient reuses the daemon factory's client.
func defaultHostObservationsClient(cfg afclient.DaemonConfig) hostObservationsClient {
	client, _ := defaultDaemonFactory(cfg).(hostObservationsClient)
	return client
}

func newHostObservationsCmd(newClient func(afclient.DaemonConfig) hostObservationsClient) *cobra.Command {
	var (
		kinds                        []string
		rescan, retryRefused, asJSON bool
		port                         int
		host                         string
	)
	cmd := &cobra.Command{
		Use:   "observations",
		Short: "List this host's observed items as a checklist",
		Long: "List what the daemon observes on this host (for example subscription logins) with each\n" +
			"item's readiness, usage windows and local enabled flag. Items absent from the previous\n" +
			"completed scan are marked NEW. --rescan runs a full scan first (at most one a minute).\n" +
			"A login whose account the program refused (suspended, verification or subscription\n" +
			"required) is marked REFUSED, and no scan runs its program again until you fix the\n" +
			"account and rescan with --retry-refused.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if retryRefused && !rescan {
				return errors.New("host observations: --retry-refused needs --rescan")
			}
			cfg := afclient.DefaultDaemonConfig()
			if host != "" {
				cfg.Host = host
			}
			if port != 0 {
				cfg.Port = port
			}
			client := newClient(cfg)
			if client == nil {
				return errors.New("host observations: no daemon client")
			}
			var (
				obs *afclient.HostObservations
				err error
			)
			if rescan {
				obs, err = client.ScanHostObservationsWith(cmd.Context(), afclient.HostObservationsScan{Kinds: kinds, RetryRefused: retryRefused})
			} else {
				obs, err = client.HostObservations()
			}
			if err != nil {
				return fmt.Errorf("host observations: %w", err)
			}
			filterObservations(obs, kinds)
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(obs)
			}
			writeObservationChecklist(cmd.OutOrStdout(), obs)
			writeReadIntervalNotes(cmd.OutOrStdout(), obs)
			writeRefusalNotes(cmd.OutOrStdout(), obs, cmd.CommandPath(), retryRefused)
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&kinds, "kind", nil, "Only this kind (repeatable), for example subscription-login")
	cmd.Flags().BoolVar(&rescan, "rescan", false, "Run a full scan now before listing")
	cmd.Flags().BoolVar(&retryRefused, "retry-refused", false, "With --rescan: also run the program of a login whose account was refused; use it after the account was fixed (at most one start per five minutes)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the report and marks as JSON")
	cmd.Flags().IntVar(&port, "port", 0, "Daemon HTTP port (default from daemon.yaml: 7734)")
	cmd.Flags().StringVar(&host, "host", "", "Daemon HTTP host (default: 127.0.0.1)")
	return cmd
}

// filterObservations keeps only items and marks of kinds, when given, and
// narrows the report's coverage to match: its kinds become the requested
// kinds the report actually covers, and it stays full only for a non-empty
// coverage. A filter that covers none of the reported kinds therefore never
// reads as an authoritative "no items".
func filterObservations(obs *afclient.HostObservations, kinds []string) {
	if len(kinds) == 0 {
		return
	}
	keep := func(kind string) bool { return slices.Contains(kinds, kind) }
	obs.Report.Kinds = slices.DeleteFunc(obs.Report.Kinds, func(k string) bool { return !keep(k) })
	if len(obs.Report.Kinds) == 0 {
		obs.Report.Full = false
	}
	obs.Report.Items = slices.DeleteFunc(obs.Report.Items, func(it afclient.HostObservationItem) bool { return !keep(it.Kind) })
	obs.Marks = slices.DeleteFunc(obs.Marks, func(m afclient.HostObservationMark) bool { return !keep(m.Kind) })
}

// writeObservationChecklist prints one checklist line per item.
func writeObservationChecklist(w io.Writer, obs *afclient.HostObservations) {
	if len(obs.Report.Items) == 0 {
		_, _ = fmt.Fprintln(w, "no observed items")
		return
	}
	marks := map[string]afclient.HostObservationMark{}
	for _, m := range obs.Marks {
		marks[m.ItemKey+"/"+m.Slot] = m
	}
	for _, it := range obs.Report.Items {
		mark, ok := marks[it.ItemKey+"/"+it.Slot]
		box := "[x]"
		if ok && !mark.Enabled {
			box = "[ ]"
		}
		line := []string{box, it.Kind}
		if it.Kind == observation.KindSubscriptionLogin {
			var attrs observation.SubscriptionLogin
			if err := json.Unmarshal(it.Attributes, &attrs); err == nil {
				plan := attrs.Plan
				if plan == "" {
					plan = "-"
				}
				line = append(line, attrs.Harness+"/"+attrs.Provider, "plan="+plan)
				line = append(line, "slot="+it.Slot, it.Readiness.State, windowsSummary(attrs))
			}
		} else {
			line = append(line, "slot="+it.Slot, it.Readiness.State)
		}
		if mark.Refused {
			line = append(line, "REFUSED")
		}
		if mark.New {
			line = append(line, "NEW")
		}
		_, _ = fmt.Fprintln(w, strings.Join(line, "  "))
	}
}

// writeReadIntervalNotes says, for the Antigravity login, how often the
// daemon reads it periodically and who set that: a pushed policy, or this
// host's configuration, which can also switch the read off. Nothing is
// said when nobody asked for a periodic read (reads happen on demand and
// when a session starts). It names no registration.
func writeReadIntervalNotes(w io.Writer, obs *afclient.HostObservations) {
	harnesses := map[string]string{}
	for _, it := range obs.Report.Items {
		var attrs observation.SubscriptionLogin
		if json.Unmarshal(it.Attributes, &attrs) == nil {
			harnesses[it.ItemKey+"/"+it.Slot] = attrs.Harness
		}
	}
	for _, m := range obs.Marks {
		harness := harnesses[m.ItemKey+"/"+m.Slot]
		if harness != agent.UsageHarnessAntigravity || m.UsageReadIntervalSeconds == nil || m.UsageReadIntervalSource == nil {
			continue
		}
		seconds := *m.UsageReadIntervalSeconds
		switch source := *m.UsageReadIntervalSource; {
		case source == "policy" && seconds > 0:
			_, _ = fmt.Fprintf(w, "%s: a periodic read runs every %d seconds, set by policy.\n", harness, seconds)
		case source == "host" && seconds > 0:
			_, _ = fmt.Fprintf(w, "%s: a periodic read runs every %d seconds, set by this host's configuration.\n", harness, seconds)
		case source == "host":
			_, _ = fmt.Fprintf(w, "%s: the periodic read is switched off on this host (harness.antigravity.usageReadIntervalSeconds is 0 in daemon.yaml).\n", harness)
		}
	}
}

// writeRefusalNotes says, for each login whose account is refused, that
// its program was not run again and how to retry it.
func writeRefusalNotes(w io.Writer, obs *afclient.HostObservations, command string, retried bool) {
	harnesses := map[string]string{}
	for _, it := range obs.Report.Items {
		var attrs observation.SubscriptionLogin
		if json.Unmarshal(it.Attributes, &attrs) == nil {
			harnesses[it.ItemKey+"/"+it.Slot] = attrs.Harness
		}
	}
	for _, m := range obs.Marks {
		if !m.Refused {
			continue
		}
		harness := harnesses[m.ItemKey+"/"+m.Slot]
		if !m.Enabled {
			_, _ = fmt.Fprintf(w, "%s: the account was refused, and the item is disabled on this host (observations.items in daemon.yaml), so no scan runs its program.\n", harness)
			continue
		}
		if retried {
			_, _ = fmt.Fprintf(w, "%s: the account is still refused; a retry runs the program at most once per five minutes.\n", harness)
			continue
		}
		_, _ = fmt.Fprintf(w, "%s: the account was refused, so its program was not run again. After fixing the account, run: %s --rescan --retry-refused\n", harness, command)
	}
}

// windowsSummary renders each window's usage, for example "primary 5%".
func windowsSummary(attrs observation.SubscriptionLogin) string {
	var parts []string
	for _, a := range attrs.Allowances {
		for _, win := range a.Windows {
			if a.Unit == observation.UnitTokens && win.Limit != nil {
				parts = append(parts, fmt.Sprintf("%s %g/%g", win.ID, win.Used, *win.Limit))
				continue
			}
			parts = append(parts, fmt.Sprintf("%s %g%%", win.ID, win.Used))
		}
	}
	if len(parts) == 0 {
		return "no windows"
	}
	return strings.Join(parts, " · ")
}
