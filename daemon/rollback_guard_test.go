package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

type rollbackGuardAllowVerifier struct{}

func (rollbackGuardAllowVerifier) Verify(context.Context, string, string) (bool, string) {
	return true, "ok"
}

type capturedLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]any
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingLogHandler) snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

type rollbackFixtureCDN struct {
	srv           *httptest.Server
	manifestCalls atomic.Int32
	binaryCalls   atomic.Int32
}

func newRollbackFixtureCDN(t *testing.T, manifestVersion string, payload []byte, onBinaryFetch func()) *rollbackFixtureCDN {
	t.Helper()
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	f := &rollbackFixtureCDN{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest.json"):
			f.manifestCalls.Add(1)
			_ = json.NewEncoder(w).Encode(VersionManifest{
				Version: manifestVersion,
				SHA256:  hexSum,
			})
		case strings.HasSuffix(r.URL.Path, ".sigstore"):
			_, _ = w.Write([]byte("signed"))
		default:
			f.binaryCalls.Add(1)
			if onBinaryFetch != nil {
				onBinaryFetch()
			}
			_, _ = w.Write(payload)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestMeetsHeadlessAdoptionVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		version string
		want    bool
	}{
		{"older patch with v prefix", "v0.73.37", false},
		{"older patch without v prefix", "0.73.37", false},
		{"older minor", "v0.72.99", false},
		{"prerelease of minimum fails closed", "v0.73.38-rc.1", false},
		{"empty fails closed", "", false},
		{"dev fails closed", "dev", false},
		{"unparseable fails closed", "not-a-version", false},
		{"exact minimum with v prefix", "v0.73.38", true},
		{"exact minimum without v prefix", "0.73.38", true},
		{"minimum with build metadata", "v0.73.38+meta.1", true},
		{"newer patch", "v0.73.39", true},
		{"prerelease of newer patch", "v0.73.39-rc.1", true},
		{"newer minor", "v0.74.0", true},
		{"newer major", "v1.0.0", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := MeetsHeadlessAdoptionVersion(tc.version); got != tc.want {
				t.Fatalf("MeetsHeadlessAdoptionVersion(%q) = %v, want %v", tc.version, got, tc.want)
			}
		})
	}
}

func TestCheckHeadlessRollbackGuard(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		targetVersion     string
		liveSessions      []string
		override          HeadlessRollbackOverride
		wantErr           bool
		wantOverrideRef   bool
		wantMissing       []string
		wantContains      []string
		wantOverrideLog   bool
		wantLoggedStrands []string
	}{
		{
			name:          "AC-2 no live headless sessions allows older version",
			targetVersion: "v0.73.37",
			liveSessions:  nil,
			wantErr:       false,
		},
		{
			name:          "AC-2 no live headless sessions allows unparseable version",
			targetVersion: "dev",
			liveSessions:  []string{"", "   "},
			wantErr:       false,
		},
		{
			name:          "live headless sessions allow minimum adoption-capable version",
			targetVersion: MinHeadlessSessionAdoptionVersion,
			liveSessions:  []string{"sess-a"},
			wantErr:       false,
		},
		{
			name:          "live headless sessions allow newer version",
			targetVersion: "v0.73.39",
			liveSessions:  []string{"sess-a", "sess-b"},
			wantErr:       false,
		},
		{
			name:          "AC-1 live headless sessions refuse older version with names and min version",
			targetVersion: "v0.73.37",
			liveSessions:  []string{"sess-b", "sess-a", "sess-a"},
			wantErr:       true,
			wantContains:  []string{"v0.73.37", MinHeadlessSessionAdoptionVersion, "sess-a", "sess-b"},
		},
		{
			name:          "AC-1 live headless sessions refuse prerelease below minimum",
			targetVersion: "v0.73.38-rc.1",
			liveSessions:  []string{"sess-pre"},
			wantErr:       true,
			wantContains:  []string{"v0.73.38-rc.1", MinHeadlessSessionAdoptionVersion, "sess-pre"},
		},
		{
			name:          "AC-1 live headless sessions refuse unparseable target version",
			targetVersion: "dev",
			liveSessions:  []string{"sess-dev"},
			wantErr:       true,
			wantContains:  []string{"dev", MinHeadlessSessionAdoptionVersion, "sess-dev"},
		},
		{
			name:            "AC-3 override flag without naming sessions refuses",
			targetVersion:   "v0.73.37",
			liveSessions:    []string{"sess-a", "sess-b"},
			override:        HeadlessRollbackOverride{Allow: true},
			wantErr:         true,
			wantOverrideRef: true,
			wantMissing:     []string{"sess-a", "sess-b"},
			wantContains:    []string{"override refused", MinHeadlessSessionAdoptionVersion, "sess-a", "sess-b"},
		},
		{
			name:            "AC-3 override flag with blank session names refuses",
			targetVersion:   "v0.73.37",
			liveSessions:    []string{"sess-a"},
			override:        HeadlessRollbackOverride{Allow: true, StrandSessions: []string{"", "  "}},
			wantErr:         true,
			wantOverrideRef: true,
			wantMissing:     []string{"sess-a"},
			wantContains:    []string{"sess-a", MinHeadlessSessionAdoptionVersion},
		},
		{
			name:            "AC-3 override flag with partial session list refuses naming missing session",
			targetVersion:   "v0.73.37",
			liveSessions:    []string{"sess-a", "sess-b"},
			override:        HeadlessRollbackOverride{Allow: true, StrandSessions: []string{"sess-a"}},
			wantErr:         true,
			wantOverrideRef: true,
			wantMissing:     []string{"sess-b"},
			wantContains:    []string{"missing: [sess-b]", "sess-a", MinHeadlessSessionAdoptionVersion},
		},
		{
			name:          "AC-3 naming sessions without explicit override flag still refuses",
			targetVersion: "v0.73.37",
			liveSessions:  []string{"sess-a"},
			override:      HeadlessRollbackOverride{Allow: false, StrandSessions: []string{"sess-a"}},
			wantErr:       true,
			wantContains:  []string{"sess-a", MinHeadlessSessionAdoptionVersion},
		},
		{
			name:              "AC-3 override flag naming every live headless session succeeds and logs warning",
			targetVersion:     "v0.73.37",
			liveSessions:      []string{"sess-b", "sess-a"},
			override:          HeadlessRollbackOverride{Allow: true, StrandSessions: []string{" sess-a ", "sess-b"}},
			wantErr:           false,
			wantOverrideLog:   true,
			wantLoggedStrands: []string{"sess-a", "sess-b"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := &capturingLogHandler{}
			logger := slog.New(handler)

			err := CheckHeadlessRollbackGuard(tc.targetVersion, tc.liveSessions, tc.override, logger)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected refusal error, got nil")
				}
				if !errors.Is(err, ErrHeadlessRollbackRefused) {
					t.Fatalf("err = %v, want wrapping ErrHeadlessRollbackRefused", err)
				}
				var guardErr *HeadlessRollbackGuardError
				if !errors.As(err, &guardErr) {
					t.Fatalf("err = %T, want *HeadlessRollbackGuardError", err)
				}
				if guardErr.OverrideRequested != tc.wantOverrideRef {
					t.Fatalf("OverrideRequested = %v, want %v", guardErr.OverrideRequested, tc.wantOverrideRef)
				}
				if tc.wantMissing != nil && !reflect.DeepEqual(guardErr.MissingSessions, tc.wantMissing) {
					t.Fatalf("MissingSessions = %v, want %v", guardErr.MissingSessions, tc.wantMissing)
				}
				for _, substr := range tc.wantContains {
					if !strings.Contains(err.Error(), substr) {
						t.Errorf("error %q does not contain %q", err.Error(), substr)
					}
				}
				if logs := handler.snapshot(); len(logs) != 0 {
					t.Fatalf("refused attempt emitted unexpected override logs: %+v", logs)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			logs := handler.snapshot()
			if !tc.wantOverrideLog {
				if len(logs) != 0 {
					t.Fatalf("expected no override log, got %+v", logs)
				}
				return
			}
			if len(logs) != 1 {
				t.Fatalf("override log count = %d, want 1 (%+v)", len(logs), logs)
			}
			rec := logs[0]
			if rec.Level != slog.LevelWarn {
				t.Errorf("override log level = %v, want Warn", rec.Level)
			}
			if got := rec.Attrs["targetVersion"]; got != tc.targetVersion {
				t.Errorf("logged targetVersion = %v, want %q", got, tc.targetVersion)
			}
			if got := rec.Attrs["minHeadlessAdoptionVersion"]; got != MinHeadlessSessionAdoptionVersion {
				t.Errorf("logged minHeadlessAdoptionVersion = %v, want %q", got, MinHeadlessSessionAdoptionVersion)
			}
			if got := fmt.Sprint(rec.Attrs["strandedSessions"]); !strings.Contains(got, tc.wantLoggedStrands[0]) || !strings.Contains(got, tc.wantLoggedStrands[len(tc.wantLoggedStrands)-1]) {
				t.Errorf("logged strandedSessions = %v, want %v", rec.Attrs["strandedSessions"], tc.wantLoggedStrands)
			}
		})
	}
}

func TestUpdater_RunUpdate_HeadlessRollbackGuard(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		currentVersion  string
		manifestVersion string
		targetVersion   string
		allowRollback   bool
		liveSessions    []string
		override        HeadlessRollbackOverride
		wantUpdated     bool
		wantErr         bool
		wantBinaryCalls int32
		wantContains    []string
		wantOverrideLog bool
	}{
		{
			name:            "AC-1 rollback below minimum refused before binary download",
			currentVersion:  "v0.73.39",
			manifestVersion: "v0.73.37",
			allowRollback:   true,
			liveSessions:    []string{"sess-h1", "sess-h2"},
			wantUpdated:     false,
			wantErr:         true,
			wantBinaryCalls: 0,
			wantContains:    []string{"v0.73.37", MinHeadlessSessionAdoptionVersion, "sess-h1", "sess-h2"},
		},
		{
			name:            "AC-1 forward update below minimum refused before binary download",
			currentVersion:  "v0.73.36",
			manifestVersion: "v0.73.37",
			allowRollback:   false,
			liveSessions:    []string{"sess-h1"},
			wantUpdated:     false,
			wantErr:         true,
			wantBinaryCalls: 0,
			wantContains:    []string{"v0.73.37", MinHeadlessSessionAdoptionVersion, "sess-h1"},
		},
		{
			name:            "AC-1 pinned target below minimum refused before manifest or binary download",
			currentVersion:  "v0.73.39",
			manifestVersion: "v0.73.37",
			targetVersion:   "v0.73.37",
			liveSessions:    []string{"sess-pinned"},
			wantUpdated:     false,
			wantErr:         true,
			wantBinaryCalls: 0,
			wantContains:    []string{"v0.73.37", MinHeadlessSessionAdoptionVersion, "sess-pinned"},
		},
		{
			name:            "rollback to adoption-capable minimum version succeeds with live headless session",
			currentVersion:  "v0.73.39",
			manifestVersion: MinHeadlessSessionAdoptionVersion,
			allowRollback:   true,
			liveSessions:    []string{"sess-h1"},
			wantUpdated:     true,
			wantErr:         false,
			wantBinaryCalls: 1,
		},
		{
			name:            "AC-2 rollback below minimum succeeds when no live headless sessions exist",
			currentVersion:  "v0.73.39",
			manifestVersion: "v0.73.37",
			allowRollback:   true,
			liveSessions:    nil,
			wantUpdated:     true,
			wantErr:         false,
			wantBinaryCalls: 1,
		},
		{
			name:            "AC-3 override without naming live sessions refused",
			currentVersion:  "v0.73.39",
			manifestVersion: "v0.73.37",
			allowRollback:   true,
			liveSessions:    []string{"sess-h1"},
			override:        HeadlessRollbackOverride{Allow: true},
			wantUpdated:     false,
			wantErr:         true,
			wantBinaryCalls: 0,
			wantContains:    []string{"override refused", "sess-h1", MinHeadlessSessionAdoptionVersion},
		},
		{
			name:            "AC-3 override naming all live headless sessions succeeds and logs once",
			currentVersion:  "v0.73.39",
			manifestVersion: "v0.73.37",
			allowRollback:   true,
			liveSessions:    []string{"sess-h1", "sess-h2"},
			override:        HeadlessRollbackOverride{Allow: true, StrandSessions: []string{"sess-h2", "sess-h1"}},
			wantUpdated:     true,
			wantErr:         false,
			wantBinaryCalls: 1,
			wantOverrideLog: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newBinary := []byte("daemon-binary-" + tc.manifestVersion)
			cdn := newRollbackFixtureCDN(t, tc.manifestVersion, newBinary, nil)
			binPath := filepath.Join(t.TempDir(), "donmai")
			if err := os.WriteFile(binPath, []byte("original-binary"), 0o755); err != nil { //nolint:gosec
				t.Fatal(err)
			}
			handler := &capturingLogHandler{}

			u := NewUpdater(UpdaterOptions{
				CurrentVersion:       tc.currentVersion,
				CurrentBinaryPath:    binPath,
				Config:               AutoUpdateConfig{Channel: ChannelStable},
				CDNBase:              cdn.srv.URL,
				Verifier:             rollbackGuardAllowVerifier{},
				SkipExit:             true,
				TargetVersion:        tc.targetVersion,
				AllowRollback:        tc.allowRollback,
				LiveHeadlessSessions: func() []string { return tc.liveSessions },
				RollbackOverride:     tc.override,
				Logger:               slog.New(handler),
			})

			res, err := u.RunUpdate(context.Background())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("RunUpdate succeeded (res=%+v), want refusal", res)
				}
				if !errors.Is(err, ErrHeadlessRollbackRefused) {
					t.Fatalf("err = %v, want wrapping ErrHeadlessRollbackRefused", err)
				}
				for _, substr := range tc.wantContains {
					if !strings.Contains(err.Error(), substr) {
						t.Errorf("error %q missing %q", err.Error(), substr)
					}
				}
				if res != nil && res.Updated {
					t.Fatalf("refused update reported Updated=true: %+v", res)
				}
				gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(gotBin) != "original-binary" {
					t.Fatalf("binary modified on refused update: %q", string(gotBin))
				}
			} else {
				if err != nil {
					t.Fatalf("RunUpdate: %v", err)
				}
				if res == nil || res.Updated != tc.wantUpdated {
					t.Fatalf("RunUpdate result = %+v, want Updated=%v", res, tc.wantUpdated)
				}
				gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(gotBin) != string(newBinary) {
					t.Fatalf("binary = %q, want %q", string(gotBin), string(newBinary))
				}
			}

			if got := cdn.binaryCalls.Load(); got != tc.wantBinaryCalls {
				t.Errorf("binary download calls = %d, want %d", got, tc.wantBinaryCalls)
			}
			logs := handler.snapshot()
			if tc.wantOverrideLog {
				if len(logs) != 1 || logs[0].Level != slog.LevelWarn {
					t.Errorf("override logs = %+v, want exactly 1 Warn log", logs)
				}
			} else if len(logs) != 0 {
				t.Errorf("unexpected override logs = %+v", logs)
			}
		})
	}
}

// TestUpdater_RunUpdate_RefusesIfHeadlessSessionAppearsDuringDownload verifies
// the pre-swap re-check closes the TOCTOU window: if a headless session starts
// after the manifest check while the binary is downloading, RunUpdate refuses
// before overwriting the binary.
func TestUpdater_RunUpdate_RefusesIfHeadlessSessionAppearsDuringDownload(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var live []string
	cdn := newRollbackFixtureCDN(t, "v0.73.37", []byte("older-binary"), func() {
		mu.Lock()
		live = []string{"sess-mid-download"}
		mu.Unlock()
	})
	binPath := filepath.Join(t.TempDir(), "donmai")
	if err := os.WriteFile(binPath, []byte("original-binary"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}

	u := NewUpdater(UpdaterOptions{
		CurrentVersion:    "v0.73.39",
		CurrentBinaryPath: binPath,
		Config:            AutoUpdateConfig{Channel: ChannelStable},
		CDNBase:           cdn.srv.URL,
		Verifier:          rollbackGuardAllowVerifier{},
		SkipExit:          true,
		AllowRollback:     true,
		LiveHeadlessSessions: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), live...)
		},
	})

	res, err := u.RunUpdate(context.Background())
	if !errors.Is(err, ErrHeadlessRollbackRefused) {
		t.Fatalf("RunUpdate err = %v (res=%+v), want ErrHeadlessRollbackRefused", err, res)
	}
	if !strings.Contains(err.Error(), "sess-mid-download") || !strings.Contains(err.Error(), MinHeadlessSessionAdoptionVersion) {
		t.Fatalf("error %q must name mid-download session and %s", err.Error(), MinHeadlessSessionAdoptionVersion)
	}
	gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(gotBin) != "original-binary" {
		t.Fatalf("binary overwritten despite mid-download headless session: %q", string(gotBin))
	}
}

func TestDaemon_LiveHeadlessSessions(t *testing.T) {
	t.Parallel()

	d := newRestartTestDaemon(t, nil)
	// Interactive sessions (direct and shim) must NOT be classified as headless.
	d.spawner.mu.Lock()
	d.spawner.sessions["direct-interactive"] = &spawnedSession{
		handle: SessionHandle{SessionID: "direct-interactive", State: SessionRunning},
		spec:   SessionSpec{SessionID: "direct-interactive", Mode: interactiveRunMode},
	}
	d.spawner.sessions["direct-headless"] = &spawnedSession{
		handle: SessionHandle{SessionID: "direct-headless", State: SessionRunning},
		spec:   SessionSpec{SessionID: "direct-headless", Mode: ""},
	}
	d.spawner.mu.Unlock()

	d.shims.mu.Lock()
	d.shims.adopted[sessionshim.Identity{OrgID: "org", SessionID: "shim-interactive"}] = adoptedShim{
		shimID:   "shim-int",
		workload: sessionshim.WorkloadInteractive,
	}
	d.shims.adopted[sessionshim.Identity{OrgID: "org", SessionID: "shim-headless-adopted"}] = adoptedShim{
		shimID:   "shim-hl-1",
		workload: sessionshim.WorkloadHeadless,
	}
	d.shims.launching[sessionshim.Identity{OrgID: "org", SessionID: "shim-headless-launching"}] = launchingShim{
		handle: SessionHandle{SessionID: "shim-headless-launching"},
		mode:   "",
	}
	d.shims.launching[sessionshim.Identity{OrgID: "org", SessionID: "shim-interactive-launching"}] = launchingShim{
		handle: SessionHandle{SessionID: "shim-interactive-launching"},
		mode:   interactiveRunMode,
	}
	d.shims.quarantined = []sessionshim.QuarantinedSession{
		{
			OrgID:            "org",
			SessionID:        "shim-interactive-quarantined",
			ProtocolMin:      shimwire.ProtocolMin,
			ProtocolMax:      shimwire.ProtocolMax,
			ConsumesCapacity: true,
		},
		{
			OrgID:            "org",
			SessionID:        "shim-headless-quarantined",
			ProtocolMin:      shimwire.HeadlessMin,
			ProtocolMax:      shimwire.HeadlessMax,
			ConsumesCapacity: true,
		},
	}
	d.shims.pendingHolds[sessionshim.Identity{OrgID: "org", SessionID: "shim-headless-held"}] = sessionShimPendingHold{
		record: sessionshim.Record{
			OrgID:     "org",
			SessionID: "shim-headless-held",
			Workload:  sessionshim.WorkloadHeadless,
		},
	}
	d.shims.mu.Unlock()

	got := d.LiveHeadlessSessions()
	want := []string{
		"direct-headless",
		"shim-headless-adopted",
		"shim-headless-held",
		"shim-headless-launching",
		"shim-headless-quarantined",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LiveHeadlessSessions() = %v, want %v", got, want)
	}
}

func TestServer_Update_HeadlessRollbackGuard(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		seedHeadless     bool
		seedInteractive  bool
		req              afclient.DaemonUpdateRequest
		wantErr          bool
		wantContains     []string
		wantDaemonState  State
		wantBinarySwapTo string
	}{
		{
			name:            "AC-1 HTTP rollback refused synchronously without draining daemon",
			seedHeadless:    true,
			req:             afclient.DaemonUpdateRequest{AllowRollback: true},
			wantErr:         true,
			wantContains:    []string{"sess-http-headless", MinHeadlessSessionAdoptionVersion, "v0.73.37"},
			wantDaemonState: StateRunning,
		},
		{
			name:             "AC-2 HTTP rollback succeeds when only interactive session is live",
			seedInteractive:  true,
			req:              afclient.DaemonUpdateRequest{AllowRollback: true},
			wantErr:          false,
			wantBinarySwapTo: "rolled-back-v0.73.37",
		},
		{
			name:            "AC-3 HTTP override without naming sessions refused synchronously",
			seedHeadless:    true,
			req:             afclient.DaemonUpdateRequest{AllowRollback: true, AllowStrandHeadless: true},
			wantErr:         true,
			wantContains:    []string{"override refused", "sess-http-headless", MinHeadlessSessionAdoptionVersion},
			wantDaemonState: StateRunning,
		},
		{
			name:         "AC-3 HTTP override naming live headless session succeeds and swaps binary",
			seedHeadless: true,
			req: afclient.DaemonUpdateRequest{
				AllowRollback:          true,
				AllowStrandHeadless:    true,
				StrandHeadlessSessions: []string{"sess-http-headless"},
			},
			wantErr:          false,
			wantBinarySwapTo: "rolled-back-v0.73.37",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cdn := newRollbackFixtureCDN(t, "v0.73.37", []byte("rolled-back-v0.73.37"), nil)
			binPath := filepath.Join(t.TempDir(), "donmai")
			if err := os.WriteFile(binPath, []byte("current-v0.73.39"), 0o755); err != nil { //nolint:gosec
				t.Fatal(err)
			}

			d := newRestartTestDaemon(t, nil)
			d.opts.Version = "v0.73.39"
			d.autoUpdateBinaryPath = binPath
			d.autoUpdateVerifier = rollbackGuardAllowVerifier{}
			d.config = &Config{
				AutoUpdate: AutoUpdateConfig{
					Channel: ChannelStable,
					CDNBase: cdn.srv.URL,
				},
			}
			d.shims.mu.Lock()
			if tc.seedHeadless {
				d.shims.adopted[sessionshim.Identity{OrgID: "org", SessionID: "sess-http-headless"}] = adoptedShim{
					shimID:   "shim-hl",
					workload: sessionshim.WorkloadHeadless,
				}
			}
			if tc.seedInteractive {
				d.shims.adopted[sessionshim.Identity{OrgID: "org", SessionID: "sess-http-interactive"}] = adoptedShim{
					shimID:   "shim-int",
					workload: sessionshim.WorkloadInteractive,
				}
			}
			d.shims.mu.Unlock()

			srv := httptest.NewServer(NewServer(d).httpd.Handler)
			t.Cleanup(srv.Close)

			client := afclient.NewDaemonClientFromURL(srv.URL)
			resp, err := client.UpdateWithOptions(tc.req)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("UpdateWithOptions succeeded (resp=%+v), want refusal", resp)
				}
				for _, substr := range tc.wantContains {
					if !strings.Contains(err.Error(), substr) {
						t.Errorf("error %q missing %q", err.Error(), substr)
					}
				}
				if got := d.State(); got != tc.wantDaemonState {
					t.Errorf("daemon state after refusal = %q, want %q", got, tc.wantDaemonState)
				}
				gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(gotBin) != "current-v0.73.39" {
					t.Fatalf("binary modified on HTTP refusal: %q", string(gotBin))
				}
				return
			}

			if err != nil {
				t.Fatalf("UpdateWithOptions: %v", err)
			}
			if resp == nil || !resp.OK {
				t.Fatalf("UpdateWithOptions resp = %+v, want OK", resp)
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
				if readErr == nil && string(gotBin) == tc.wantBinarySwapTo {
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
			gotBin, _ := os.ReadFile(binPath) //nolint:gosec
			t.Fatalf("binary did not swap to %q in time; got %q", tc.wantBinarySwapTo, string(gotBin))
		})
	}
}

// TestDaemonUpdate_RefusesBelowHeadlessAdoptionVersionWithLiveSession is our
// failing-first proof: with a live headless shim session on the daemon,
// updating to v0.73.37 (below the first headless-adoption release v0.73.38)
// must be refused instead of swapping the binary.
func TestDaemonUpdate_RefusesBelowHeadlessAdoptionVersionWithLiveSession(t *testing.T) {
	t.Parallel()

	cdn := newRollbackFixtureCDN(t, "v0.73.37", []byte("old-daemon-binary"), nil)
	binPath := filepath.Join(t.TempDir(), "donmai")
	if err := os.WriteFile(binPath, []byte("current-daemon-binary"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}

	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "v0.73.36"
	d.autoUpdateBinaryPath = binPath
	d.autoUpdateVerifier = rollbackGuardAllowVerifier{}
	d.config = &Config{
		AutoUpdate: AutoUpdateConfig{
			Channel: ChannelStable,
			CDNBase: cdn.srv.URL,
		},
	}
	// Plant a live quarantined headless shim session (live headless session
	// on the host that a daemon older than v0.73.38 cannot adopt).
	d.shims.mu.Lock()
	d.shims.quarantined = []sessionshim.QuarantinedSession{{
		OrgID:            "org-1",
		SessionID:        "sess-headless-live-1",
		ProtocolMin:      shimwire.HeadlessMin,
		ProtocolMax:      shimwire.HeadlessMax,
		ConsumesCapacity: true,
	}}
	d.shims.mu.Unlock()

	res, err := d.Update(context.Background())
	if err == nil {
		t.Fatalf("Update succeeded unexpectedly (result=%+v); want refusal naming live headless session and v0.73.38", res)
	}
	if !strings.Contains(err.Error(), "sess-headless-live-1") {
		t.Fatalf("refusal error %q does not name live headless session", err.Error())
	}
	if !strings.Contains(err.Error(), "v0.73.38") {
		t.Fatalf("refusal error %q does not name minimum adoption-capable version v0.73.38", err.Error())
	}
	gotBin, readErr := os.ReadFile(binPath) //nolint:gosec
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(gotBin) != "current-daemon-binary" {
		t.Fatalf("binary was overwritten to %q despite live headless session", string(gotBin))
	}
}
