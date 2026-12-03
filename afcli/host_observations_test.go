package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/afclient"
)

type fakeObservationsClient struct {
	obs         afclient.HostObservations
	scannedWith []string
	scanned     bool
	retried     bool
}

func (f *fakeObservationsClient) HostObservations() (*afclient.HostObservations, error) {
	out := f.obs
	return &out, nil
}

func (f *fakeObservationsClient) ScanHostObservationsWith(_ context.Context, req afclient.HostObservationsScan) (*afclient.HostObservations, error) {
	f.scanned, f.scannedWith, f.retried = true, req.Kinds, req.RetryRefused
	out := f.obs
	return &out, nil
}

func sampleHostObservations() afclient.HostObservations {
	codex := json.RawMessage(`{"harness":"codex","provider":"openai-chatgpt","plan":"pro","allowances":[{"id":"codex","unit":"percent","windows":[{"id":"primary","kind":"session","used":5},{"id":"secondary","kind":"weekly","used":40}]}],"billing":{"mode":"allowance"}}`)
	muse := json.RawMessage(`{"harness":"muse","provider":"muse","allowances":[],"billing":{"mode":"unknown"}}`)
	agy := json.RawMessage(`{"harness":"antigravity","provider":"google-antigravity","allowances":[],"billing":{"mode":"unknown"}}`)
	return afclient.HostObservations{
		Report: afclient.HostObservationReport{Version: 1, Full: true, Kinds: []string{"subscription-login"}, Items: []afclient.HostObservationItem{
			{Kind: "subscription-login", ItemKey: "k1", Slot: "default", Readiness: afclient.ObservationReadiness{State: "ready"}, Attributes: codex},
			{Kind: "subscription-login", ItemKey: "k2", Slot: "0123456789abcdef", Readiness: afclient.ObservationReadiness{State: "unknown"}, Attributes: muse},
			{Kind: "subscription-login", ItemKey: "k3", Slot: "default", Readiness: afclient.ObservationReadiness{State: "unavailable", Reasons: []string{"login_refused"}}, Attributes: agy},
		}},
		Marks: []afclient.HostObservationMark{
			{Kind: "subscription-login", ItemKey: "k1", Slot: "default", New: true, Enabled: true},
			{Kind: "subscription-login", ItemKey: "k2", Slot: "0123456789abcdef", Enabled: false},
			{Kind: "subscription-login", ItemKey: "k3", Slot: "default", Enabled: true, Refused: true},
		},
	}
}

func TestHostObservationsCmd(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantScan  bool
		wantRetry bool
		wantErr   string
		// disableRefused marks the refused login disabled in daemon.yaml.
		disableRefused bool
		wantIn         []string
		wantAbsent     []string
	}{
		{
			name: "checklist", args: nil,
			wantIn: []string{
				"[x]  subscription-login  codex/openai-chatgpt  plan=pro  slot=default  ready  primary 5% · secondary 40%  NEW",
				"[ ]  subscription-login  muse/muse  plan=-  slot=0123456789abcdef  unknown  no windows",
			},
		},
		{name: "rescan", args: []string{"--rescan", "--kind", "subscription-login"}, wantScan: true, wantIn: []string{
			"NEW",
			"[x]  subscription-login  antigravity/google-antigravity  plan=-  slot=default  unavailable  no windows  REFUSED",
			"antigravity: the account was refused, so its program was not run again. After fixing the account, run: observations --rescan --retry-refused",
		}},
		{name: "rescan retrying refused", args: []string{"--rescan", "--retry-refused", "--kind", "subscription-login"}, wantScan: true, wantRetry: true, wantIn: []string{
			"antigravity: the account is still refused",
		}, wantAbsent: []string{"was not run again"}},
		{name: "retry without rescan", args: []string{"--retry-refused"}, wantErr: "--retry-refused needs --rescan"},
		{name: "retry of a disabled item", args: []string{"--rescan", "--retry-refused", "--kind", "subscription-login"}, disableRefused: true, wantScan: true, wantRetry: true, wantIn: []string{
			"antigravity: the account was refused, and the item is disabled on this host (observations.items in daemon.yaml), so no scan runs its program.",
		}, wantAbsent: []string{"five minutes", "was not run again"}},
		{name: "json", args: []string{"--json"}, wantIn: []string{`"marks": [`, `"new": true`, `"itemKey": "k1"`}},
		{name: "kind filter", args: []string{"--kind", "git-identity"}, wantIn: []string{"no observed items"}, wantAbsent: []string{"codex"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeObservationsClient{obs: sampleHostObservations()}
			if tt.disableRefused {
				for i := range fake.obs.Marks {
					if fake.obs.Marks[i].Refused {
						fake.obs.Marks[i].Enabled = false
					}
				}
			}
			cmd := newHostObservationsCmd(func(afclient.DaemonConfig) hostObservationsClient { return fake })
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs(tt.args)
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("execute = %v, want %q", err, tt.wantErr)
				}
				if fake.scanned {
					t.Error("a refused flag combination still scanned")
				}
				return
			}
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			if fake.scanned != tt.wantScan || (tt.wantScan && strings.Join(fake.scannedWith, ",") != "subscription-login") {
				t.Errorf("scanned = %v with %v, want %v", fake.scanned, fake.scannedWith, tt.wantScan)
			}
			if fake.retried != tt.wantRetry {
				t.Errorf("retryRefused sent = %v, want %v", fake.retried, tt.wantRetry)
			}
			for _, want := range tt.wantIn {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, out.String())
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(out.String(), absent) {
					t.Errorf("output carries %q:\n%s", absent, out.String())
				}
			}
		})
	}
}

func TestHostObservationsCmd_KindFilterNarrowsCoverage(t *testing.T) {
	tests := []struct {
		name      string
		kind      string
		wantFull  bool
		wantKinds string
		wantItems int
	}{
		// A filter that covers none of the reported kinds is partial: it
		// never claims an authoritative "no subscription logins".
		{name: "uncovered kind", kind: "git-identity", wantFull: false, wantKinds: "", wantItems: 0},
		{name: "covered kind", kind: "subscription-login", wantFull: true, wantKinds: "subscription-login", wantItems: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeObservationsClient{obs: sampleHostObservations()}
			cmd := newHostObservationsCmd(func(afclient.DaemonConfig) hostObservationsClient { return fake })
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"--json", "--kind", tt.kind})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute: %v", err)
			}
			var got afclient.HostObservations
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v\n%s", err, out.String())
			}
			if got.Report.Full != tt.wantFull || strings.Join(got.Report.Kinds, ",") != tt.wantKinds || len(got.Report.Items) != tt.wantItems {
				t.Fatalf("full=%v kinds=%v items=%d, want full=%v kinds=[%s] items=%d", got.Report.Full, got.Report.Kinds, len(got.Report.Items), tt.wantFull, tt.wantKinds, tt.wantItems)
			}
		})
	}
}

func TestHostObservationsCmd_IPv6HostReachesAValidURL(t *testing.T) {
	for _, host := range []string{"::1", "[::1]"} {
		var cfg afclient.DaemonConfig
		cmd := newHostObservationsCmd(func(c afclient.DaemonConfig) hostObservationsClient {
			cfg = c
			return &fakeObservationsClient{obs: sampleHostObservations()}
		})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs([]string{"--host", host, "--port", "60874"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--host %s: %v", host, err)
		}
		if got := cfg.BaseURL(); got != "http://[::1]:60874" {
			t.Fatalf("--host %s: base URL %q, want http://[::1]:60874", host, got)
		}
	}
}

// TestHostObservationsCmd_ReadIntervalNotes: the Antigravity login's
// periodic read interval in force is said in plain words for each source,
// nothing is said when nobody asked for one or on any other item, and the
// JSON output carries the two fields as the daemon sent them.
func TestHostObservationsCmd_ReadIntervalNotes(t *testing.T) {
	seconds := func(n int64) *int64 { return &n }
	source := func(s string) *string { return &s }
	tests := []struct {
		name       string
		seconds    *int64
		source     *string
		onCodex    bool
		wantIn     string
		wantJSON   []string
		wantAbsent []string
	}{
		{
			name: "policy", seconds: seconds(3600), source: source("policy"),
			wantIn:   "antigravity: a periodic read runs every 3600 seconds, set by policy.",
			wantJSON: []string{`"usageReadIntervalSeconds": 3600`, `"usageReadIntervalSource": "policy"`},
		},
		{
			name: "host value", seconds: seconds(7200), source: source("host"),
			wantIn:   "antigravity: a periodic read runs every 7200 seconds, set by this host's configuration.",
			wantJSON: []string{`"usageReadIntervalSeconds": 7200`, `"usageReadIntervalSource": "host"`},
		},
		{
			name: "host switched off", seconds: seconds(0), source: source("host"),
			wantIn:     "antigravity: the periodic read is switched off on this host (harness.antigravity.usageReadIntervalSeconds is 0 in daemon.yaml).",
			wantJSON:   []string{`"usageReadIntervalSeconds": 0`, `"usageReadIntervalSource": "host"`},
			wantAbsent: []string{"runs every"},
		},
		{
			// Also what the daemon sends where reads are disabled.
			name: "nobody asked, or reads disabled", seconds: seconds(0), source: source(""),
			wantJSON:   []string{`"usageReadIntervalSeconds": 0`, `"usageReadIntervalSource": ""`},
			wantAbsent: []string{"periodic read"},
		},
		{name: "older daemon sends no fields", wantAbsent: []string{"periodic read", "usageReadInterval"}},
		{
			name: "fields on another item are not shown", seconds: seconds(3600), source: source("policy"), onCodex: true,
			wantAbsent: []string{"periodic read"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeObservationsClient{obs: sampleHostObservations()}
			target := "k3"
			if tt.onCodex {
				target = "k1"
			}
			for i := range fake.obs.Marks {
				if fake.obs.Marks[i].ItemKey == target {
					fake.obs.Marks[i].UsageReadIntervalSeconds, fake.obs.Marks[i].UsageReadIntervalSource = tt.seconds, tt.source
				}
			}
			for _, asJSON := range []bool{false, true} {
				cmd := newHostObservationsCmd(func(afclient.DaemonConfig) hostObservationsClient { return fake })
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&bytes.Buffer{})
				if asJSON {
					cmd.SetArgs([]string{"--json"})
				}
				if err := cmd.Execute(); err != nil {
					t.Fatalf("execute: %v", err)
				}
				got := out.String()
				if asJSON {
					for _, want := range tt.wantJSON {
						if !strings.Contains(got, want) {
							t.Errorf("JSON lacks %q:\n%s", want, got)
						}
					}
					continue
				}
				if tt.wantIn != "" && !strings.Contains(got, tt.wantIn) {
					t.Errorf("output lacks %q:\n%s", tt.wantIn, got)
				}
				for _, absent := range tt.wantAbsent {
					if strings.Contains(got, absent) {
						t.Errorf("output carries %q:\n%s", absent, got)
					}
				}
			}
		})
	}
}
