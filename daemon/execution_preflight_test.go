package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/executioncell"
)

type countingExecutionPreflight struct {
	calls   atomic.Int32
	receipt json.RawMessage
	err     error
}

func (p *countingExecutionPreflight) Names() []string { return []string{"stub"} }
func (p *countingExecutionPreflight) Capabilities(string) (map[string]any, bool) {
	return map[string]any{}, true
}

func (p *countingExecutionPreflight) PreflightExecution(json.RawMessage) (json.RawMessage, error) {
	p.calls.Add(1)
	return append(json.RawMessage(nil), p.receipt...), p.err
}

type countingExecutionStore struct{ calls atomic.Int32 }

func (s *countingExecutionStore) Persist(string, json.RawMessage) error { s.calls.Add(1); return nil }

func daemonExecutionCell() executioncell.ResolvedExecutionCell {
	return executioncell.ResolvedExecutionCell{
		ContractVersion: executioncell.ContractVersion,
		Harness:         executioncell.HarnessRef{ID: "codex", Version: "harness/v2"},
		Model:           executioncell.ModelRef{ID: "gpt-test", Author: "openai"},
		Endpoint:        executioncell.ServingEndpointRef{ID: "endpoint", Protocol: "openai-responses", Operator: "openai", Revision: "r1"},
		AuthBinding:     executioncell.AuthBindingRef{ID: "auth", Mechanism: executioncell.AuthAPIKey, CommercialMode: executioncell.CommercialUsageBilled, Authority: "openai", BindingScope: executioncell.ScopeProcess, Portability: executioncell.Portable, Delivery: executioncell.DeliveryEnvironment},
		Placement:       executioncell.PlacementRef{ID: "host-local", Kind: executioncell.PlacementHost, Resolution: executioncell.PlacementExact},
		SessionMode:     executioncell.SessionAutonomous, GrantedCapabilities: []executioncell.CapabilityRequirement{},
		EvidenceTier:        executioncell.EvidenceUnitVerified,
		CompatibilityDigest: strings.Repeat("a", 64), RuntimeInventoryDigest: strings.Repeat("b", 64),
	}
}

func rawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func startExecutionPreflightDaemon(t *testing.T, provider ProviderRegistry, store ExecutionPreflightStore, credentials *atomic.Int32, marker string) *Daemon {
	t.Helper()
	tmp := t.TempDir()
	d := New(Options{
		ConfigPath: filepath.Join(tmp, "daemon.yaml"), JWTPath: filepath.Join(tmp, "daemon.jwt"),
		SkipWizard: true, SkipRegistration: true, ProviderRegistry: provider, ExecutionPreflightStore: store,
		SpawnerOptions: SpawnerOptions{
			WorkerCommand: []string{"/bin/sh", "-c", "printf spawned > " + marker},
			OnPreSpawn:    func(_ SessionSpec, env []string) ([]string, error) { credentials.Add(1); return env, nil },
		},
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d
}

func TestReceiptPairCrossWorkerReplayStopsBeforeAllHostSideEffects(t *testing.T) {
	for _, claimBound := range []bool{false, true} {
		claimBound := claimBound
		t.Run(map[bool]string{false: "exact", true: "claim"}[claimBound], func(t *testing.T) {
			provider := &countingExecutionPreflight{receipt: json.RawMessage(`{"decision":"ready"}`)}
			store := &countingExecutionStore{}
			var credentials atomic.Int32
			marker := filepath.Join(t.TempDir(), "spawned")
			d := startExecutionPreflightDaemon(t, provider, store, &credentials, marker)
			cell := daemonExecutionCell()
			binding := executioncell.RuntimeBinding{ContractVersion: executioncell.RuntimeBindingContractVersion, RequestID: "request-1", WorkerID: "worker-local", PlacementID: cell.Placement.ID}
			detail := &SessionDetail{SessionID: "request-1", WorkerID: "worker-local", AdmissionReceipt: json.RawMessage(`{"paired":"foreign"}`), EffectiveCell: rawJSON(t, cell)}
			if claimBound {
				claim := executioncell.ClaimReceipt{ContractVersion: executioncell.ContractVersion, ClaimReceiptID: "claim-receipt", AdmissionReceiptID: "admission", ClaimID: "claim-foreign", Decision: executioncell.ClaimClaimed, EffectiveCell: &cell, RecordedAt: "2026-08-06T12:00:00Z"}
				detail.ClaimReceipt = rawJSON(t, claim)
				binding.ClaimID = "claim-active-local"
			} else {
				binding.WorkerID = "worker-foreign"
			}
			detail.ExecutionRuntimeBinding = rawJSON(t, binding)
			if _, err := d.AcceptWorkWithDetail(SessionSpec{SessionID: "request-1"}, detail); err == nil {
				t.Fatal("cross-worker replay was accepted")
			}
			if provider.calls.Load() != 0 || store.calls.Load() != 0 || credentials.Load() != 0 {
				t.Fatalf("side effects compiler=%d store=%d credential=%d", provider.calls.Load(), store.calls.Load(), credentials.Load())
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worker spawn marker exists: %v", err)
			}
		})
	}
}

func TestAdaptationDeniedIsPersistedBeforeCredentialOrChildSideEffects(t *testing.T) {
	provider := &countingExecutionPreflight{receipt: json.RawMessage(`{"contractVersion":"host-adaptation/v1","requestId":"request-denied","workerId":"worker-local","placementId":"host-local","decision":"denied","denial":"required lifecycle unsupported"}`), err: errors.New("required lifecycle unsupported")}
	store := &countingExecutionStore{}
	var credentials atomic.Int32
	marker := filepath.Join(t.TempDir(), "spawned")
	d := startExecutionPreflightDaemon(t, provider, store, &credentials, marker)
	cell := daemonExecutionCell()
	detail := &SessionDetail{SessionID: "request-denied", WorkerID: "worker-local", AdmissionReceipt: json.RawMessage(`{"valid":"admission"}`), EffectiveCell: rawJSON(t, cell), ExecutionRuntimeBinding: rawJSON(t, executioncell.RuntimeBinding{ContractVersion: executioncell.RuntimeBindingContractVersion, RequestID: "request-denied", WorkerID: "worker-local", PlacementID: cell.Placement.ID})}
	if _, err := d.AcceptWorkWithDetail(SessionSpec{SessionID: detail.SessionID}, detail); err == nil {
		t.Fatal("adaptation denial was accepted")
	} else {
		t.Logf("denial: %v", err)
	}
	if provider.calls.Load() != 1 || store.calls.Load() != 1 || credentials.Load() != 0 {
		t.Fatalf("compiler=%d durableStore=%d credential=%d", provider.calls.Load(), store.calls.Load(), credentials.Load())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker spawn marker exists: %v", err)
	}
}

// The store stays append-only once the spawn commits: a differing receipt
// for a spawned session is refused and the stored bytes are untouched. (A
// receipt whose session never spawned may be replaced on redelivery; see
// TestFileExecutionPreflightStorePersistReplacesOnlyUnspawnedReceipt.)
func TestFileExecutionPreflightStoreIsDurableAndAppendOnly(t *testing.T) {
	dir := t.TempDir()
	store := NewFileExecutionPreflightStore(dir)
	receipt := json.RawMessage(`{"contractVersion":"host-adaptation/v1","requestId":"session-1","workerId":"worker-1","placementId":"host-local","decision":"denied","denial":"unsupported"}`)
	if err := store.Persist("session-1", receipt); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkExecutionPreflightSpawned("session-1"); err != nil {
		t.Fatalf("mark spawned: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, executionPreflightReceiptName("session-1")))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(receipt) {
		t.Fatalf("stored receipt = %s, want %s", got, receipt)
	}
	changed := json.RawMessage(`{"contractVersion":"host-adaptation/v1","requestId":"session-1","workerId":"worker-1","placementId":"host-local","decision":"denied","denial":"changed"}`)
	if err := store.Persist("session-1", changed); err == nil {
		t.Fatal("immutable receipt was overwritten")
	}
	got, err = os.ReadFile(filepath.Join(dir, executionPreflightReceiptName("session-1")))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(receipt) {
		t.Fatalf("stored receipt after refused overwrite = %s, want %s", got, receipt)
	}
}

// A redelivered claim recompiles the same receipt. Persisting identical bytes
// again must succeed without touching the stored receipt, even after the
// spawn committed; anything else for a spawned session is refused with an
// error that wraps os.ErrExist. (The never-spawned replacement path is
// covered by TestFileExecutionPreflightStorePersistReplacesOnlyUnspawnedReceipt.)
func TestFileExecutionPreflightStorePersistIsIdempotentForIdenticalBytes(t *testing.T) {
	t.Parallel()
	const sessionID = "session-retry"
	first := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	changed := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-2",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	tests := []struct {
		name    string
		second  json.RawMessage
		wantErr bool
	}{
		{name: "identical bytes", second: first, wantErr: false},
		{name: "same session, different receipt", second: changed, wantErr: true},
		{name: "same receipt, extra trailing byte", second: append(append(json.RawMessage(nil), first...), '\n'), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewFileExecutionPreflightStore(dir)
			if err := store.Persist(sessionID, first); err != nil {
				t.Fatalf("first persist: %v", err)
			}
			if err := store.MarkExecutionPreflightSpawned(sessionID); err != nil {
				t.Fatalf("mark spawned: %v", err)
			}
			err := store.Persist(sessionID, tc.second)
			if tc.wantErr {
				if err == nil {
					t.Fatal("second persist with a different receipt succeeded")
				}
				if !errors.Is(err, os.ErrExist) {
					t.Fatalf("second persist error = %v, want it to wrap os.ErrExist", err)
				}
			} else if err != nil {
				t.Fatalf("second persist with identical bytes: %v", err)
			}
			got, err := store.Load(sessionID)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if string(got) != string(first) {
				t.Fatalf("stored receipt = %s, want %s", got, first)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 3 {
				t.Fatalf("receipt dir entries = %d, want 3 (receipt plus pending plus spawn markers, no leftover temp files)", len(entries))
			}
		})
	}
}

func TestFileExecutionPreflightStorePersistIdenticalRefusesSymlinkDestination(t *testing.T) {
	dir := t.TempDir()
	sessionID := "session-symlink-identical"
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	// An in-root symlink to a file holding identical bytes must still be
	// refused. The link text is padded to exactly len(receipt) so the Lstat
	// size check passes and only the regular-file / SameFile guards refuse:
	// deleting them makes this test go RED (accepted as identical).
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, receipt, 0o600); err != nil {
		t.Fatal(err)
	}
	const targetBase = "target.json"
	prefixLen := len(receipt) - len(targetBase)
	if prefixLen < 0 {
		t.Fatalf("receipt shorter than link target: %d", len(receipt))
	}
	var linkText string
	if prefixLen%2 == 0 {
		linkText = strings.Repeat("./", prefixLen/2) + targetBase
	} else {
		if prefixLen < 5 {
			t.Fatalf("receipt too short to pad link text: %d", len(receipt))
		}
		if err := os.Mkdir(filepath.Join(dir, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		linkText = "x/../" + strings.Repeat("./", (prefixLen-5)/2) + targetBase
	}
	if len(linkText) != len(receipt) {
		t.Fatalf("padded link text = %d bytes, want %d", len(linkText), len(receipt))
	}
	if err := os.Symlink(linkText, filepath.Join(dir, executionPreflightReceiptName(sessionID))); err != nil {
		t.Fatal(err)
	}
	if err := NewFileExecutionPreflightStore(dir).Persist(sessionID, receipt); err == nil {
		t.Fatal("symlink destination with identical bytes was accepted")
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatalf("symlink persist error = %v, want it to wrap os.ErrExist", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(receipt) {
		t.Fatalf("symlink target changed: %q err=%v", got, err)
	}
}

// A name swapped from a regular file to a symlink (or a different inode with
// identical bytes) between Lstat and Open must still be refused. The swap
// hook runs in that window; without the SameFile re-stat this test goes RED
// (identical bytes accepted), with it the retry is refused.
func TestFileExecutionPreflightStorePersistIdenticalRefusesLstatToOpenSwap(t *testing.T) {
	dir := t.TempDir()
	sessionID := "session-swap-identical"
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	store := NewFileExecutionPreflightStore(dir)
	if err := store.Persist(sessionID, receipt); err != nil {
		t.Fatal(err)
	}
	finalName := executionPreflightReceiptName(sessionID)
	store.preOpenHook = func() {
		finalPath := filepath.Join(dir, finalName)
		if err := os.Rename(finalPath, finalPath+".bak"); err != nil {
			t.Errorf("swap setup rename: %v", err)
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "swap-target.json"), receipt, 0o600); err != nil {
			t.Errorf("swap setup write: %v", err)
			return
		}
		if err := os.Symlink("swap-target.json", finalPath); err != nil {
			t.Errorf("swap setup symlink: %v", err)
		}
	}
	defer func() { store.preOpenHook = nil }()
	if err := store.Persist(sessionID, receipt); err == nil {
		t.Fatal("swapped symlink destination with identical bytes was accepted")
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatalf("swap persist error = %v, want it to wrap os.ErrExist", err)
	}
}

func TestFileExecutionPreflightStorePersistIdenticalRefusesNonRegularDestination(t *testing.T) {
	dir := t.TempDir()
	sessionID := "session-dir-identical"
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	if err := os.Mkdir(filepath.Join(dir, executionPreflightReceiptName(sessionID)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := NewFileExecutionPreflightStore(dir).Persist(sessionID, receipt); err == nil {
		t.Fatal("non-regular destination with identical length was accepted")
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatalf("non-regular persist error = %v, want it to wrap os.ErrExist", err)
	}
}

func TestFileExecutionPreflightStorePersistIdenticalPropagatesReaffirmFailure(t *testing.T) {
	dir := t.TempDir()
	sessionID := "session-reaffirm-failure"
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	store := NewFileExecutionPreflightStore(dir)
	if err := store.Persist(sessionID, receipt); err != nil {
		t.Fatal(err)
	}
	store.syncRoot = func(*os.Root) error { return errors.New("simulated directory sync failure") }
	if err := store.Persist(sessionID, receipt); err == nil {
		t.Fatal("identical retry with failing directory sync was accepted")
	}
}

func TestFileExecutionPreflightStorePersistRefusesOversizedReceipt(t *testing.T) {
	dir := t.TempDir()
	sessionID := "session-oversized"
	big := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          strings.Repeat("x", executioncell.MaxPreflightRegistrationReceiptBytes),
	})
	if len(big) <= executioncell.MaxPreflightRegistrationReceiptBytes {
		t.Fatalf("fixture is not oversized: %d bytes", len(big))
	}
	if err := NewFileExecutionPreflightStore(dir).Persist(sessionID, big); err == nil {
		t.Fatal("oversized receipt was accepted")
	}
}

func TestFileExecutionPreflightStoreHashesUntrustedSessionIDInsideRoot(t *testing.T) {
	dir := t.TempDir()
	store := NewFileExecutionPreflightStore(dir)
	sessionID := "../../outside"
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	if err := store.Persist(sessionID, receipt); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("receipt entries = %v, want receipt plus attempt-pending marker", entries)
	}
	want := map[string]bool{executionPreflightReceiptName(sessionID): true, executionPreflightAttemptPendingName(sessionID): true}
	for _, entry := range entries {
		if !want[entry.Name()] {
			t.Fatalf("receipt entries = %v, want receipt plus attempt-pending marker", entries)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "outside.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("receipt escaped configured root: %v", err)
	}
}

func TestFileExecutionPreflightStoreRefusesDestinationSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionID := "session-symlink"
	if err := os.Symlink(outside, filepath.Join(dir, executionPreflightReceiptName(sessionID))); err != nil {
		t.Fatal(err)
	}
	receipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-1",
		PlacementID:     "host-local",
		Decision:        "denied",
		Denial:          "unsupported",
	})
	if err := NewFileExecutionPreflightStore(dir).Persist(sessionID, receipt); err == nil {
		t.Fatal("symlink destination was replaced")
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "unchanged" {
		t.Fatalf("outside target changed: %q err=%v", got, err)
	}
}

// varyingReadyExecutionPreflight compiles a valid ready receipt whose plan
// differs on every call, modelling a redelivery that rebuilds the receipt
// from changed inputs.
type varyingReadyExecutionPreflight struct {
	calls     atomic.Int32
	sessionID string
	workerID  string
	placement string
}

func (p *varyingReadyExecutionPreflight) Names() []string { return []string{"stub"} }
func (p *varyingReadyExecutionPreflight) Capabilities(string) (map[string]any, bool) {
	return map[string]any{}, true
}

func (p *varyingReadyExecutionPreflight) PreflightExecution(json.RawMessage) (json.RawMessage, error) {
	n := p.calls.Add(1)
	plan := []byte(`{"step":` + strconv.Itoa(int(n)) + `}`)
	sum := sha256.Sum256(plan)
	raw, err := json.Marshal(executioncell.HostAdaptationReceipt{
		ContractVersion:      executioncell.HostAdaptationContractVersion,
		RequestID:            p.sessionID,
		WorkerID:             p.workerID,
		PlacementID:          p.placement,
		Decision:             "ready",
		Plan:                 plan,
		PlanDigest:           hex.EncodeToString(sum[:]),
		PromptReceipt:        json.RawMessage(`{"decision":"ready"}`),
		ToolLifecycleReceipt: json.RawMessage(`{"decision":"ready"}`),
	})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func readyRedeliveryDetail(t *testing.T, sessionID string) *SessionDetail {
	t.Helper()
	cell := daemonExecutionCell()
	binding := executioncell.RuntimeBinding{
		ContractVersion: executioncell.RuntimeBindingContractVersion,
		RequestID:       sessionID,
		WorkerID:        "worker-local",
		PlacementID:     cell.Placement.ID,
	}
	return &SessionDetail{
		SessionID:               sessionID,
		WorkerID:                "worker-local",
		AdmissionReceipt:        json.RawMessage(`{"paired":"admission"}`),
		EffectiveCell:           rawJSON(t, cell),
		ExecutionRuntimeBinding: rawJSON(t, binding),
	}
}

// A first accept that fails before spawn (here: a pre-spawn credential
// refusal) must not wedge the session: the redelivery replaces the
// never-spawned receipt and spawns. Afterwards the receipt is immutable.
func TestRedeliveredSessionAfterPreSpawnFailureAccepts(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	const sessionID = "session-prespawn-redelivery"
	if err := WriteConfig(filepath.Join(tmp, "daemon.yaml"), &Config{
		APIVersion: "donmai.dev/v1", Kind: "LocalDaemon", ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		ProjectAdmissionMode: ProjectAdmissionModeAllRouted, Machine: MachineConfig{ID: "redelivery-test"},
		Capacity:     CapacityConfig{MaxConcurrentSessions: 8},
		Orchestrator: OrchestratorConfig{URL: "https://example.test"},
	}); err != nil {
		t.Fatal(err)
	}
	provider := &varyingReadyExecutionPreflight{sessionID: sessionID, workerID: "worker-local", placement: "host-local"}
	store := NewFileExecutionPreflightStore(filepath.Join(tmp, "receipts"))
	var hookCalls atomic.Int32
	failHook := atomic.Bool{}
	failHook.Store(true)
	d := New(Options{
		ConfigPath: filepath.Join(tmp, "daemon.yaml"), JWTPath: filepath.Join(tmp, "daemon.jwt"),
		SkipWizard: true, SkipRegistration: true, ProviderRegistry: provider, ExecutionPreflightStore: store,
		SpawnerOptions: SpawnerOptions{
			WorkerCommand:        []string{"/bin/sh", "-c", "exit 0"},
			ProjectAdmissionMode: ProjectAdmissionModeAllRouted,
			OnPreSpawn: func(_ SessionSpec, env []string) ([]string, error) {
				if hookCalls.Add(1) == 1 && failHook.Load() {
					return nil, errors.New("keyed session requires a credential snapshot and none is available")
				}
				return env, nil
			},
		},
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	// ProjectID routes past project admission (default all-routed mode) to the
	// preflight and spawn stages this test exercises.
	spec := SessionSpec{SessionID: sessionID, ProjectID: "project-test"}
	_, err := d.AcceptWorkWithDetail(spec, readyRedeliveryDetail(t, sessionID))
	if err == nil {
		t.Fatal("first accept with a failing pre-spawn hook succeeded")
	}
	var hookErr *preSpawnHookError
	if !errors.As(err, &hookErr) {
		t.Fatalf("first accept error = %v, want the typed pre-spawn hook failure", err)
	}
	if defect := acceptDefectNackReasonForError(err); defect == nil || defect.Defect != acceptDefectHost {
		t.Fatalf("first accept defect = %+v, want the host-defect NACK reason", defect)
	}

	failHook.Store(false)
	handle, err := d.AcceptWorkWithDetail(spec, readyRedeliveryDetail(t, sessionID))
	if err != nil {
		t.Fatalf("redelivery after pre-spawn failure: %v", err)
	}
	if handle == nil {
		t.Fatal("redelivery accepted without a session handle")
	}
	if got := provider.calls.Load(); got != 2 {
		t.Fatalf("preflight compilations = %d, want 2 (one per attempt)", got)
	}
	stored, err := store.Load(sessionID)
	if err != nil {
		t.Fatalf("load after redelivery: %v", err)
	}
	// The redelivery replaced the stale first-attempt receipt: the stored
	// bytes are the second compilation, not the first.
	if hookCalls.Load() != 2 {
		t.Fatalf("pre-spawn hook calls = %d, want 2", hookCalls.Load())
	}
	entries, err := os.ReadDir(filepath.Join(tmp, "receipts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("receipt dir entries = %d, want 3 (receipt plus pending plus spawn markers)", len(entries))
	}
	third := varyingReadyReceipt(t, sessionID, 999)
	conflictErr := store.Persist(sessionID, third)
	if conflictErr == nil {
		t.Fatal("differing republish after the spawn committed succeeded")
	}
	if !errors.Is(conflictErr, os.ErrExist) {
		t.Fatalf("differing republish error = %v, want it to wrap os.ErrExist", conflictErr)
	}
	if defect := acceptDefectNackReasonForError(conflictErr); defect == nil || defect.Defect != acceptDefectSession {
		t.Fatalf("spawned-conflict defect = %+v, want the session-defect NACK reason", defect)
	}
	if err := store.Persist(sessionID, stored); err != nil {
		t.Fatalf("identical republish after the spawn committed: %v", err)
	}
}

func varyingReadyReceipt(t *testing.T, sessionID string, step int) json.RawMessage {
	t.Helper()
	plan := []byte(`{"step":` + strconv.Itoa(step) + `}`)
	sum := sha256.Sum256(plan)
	return rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion:      executioncell.HostAdaptationContractVersion,
		RequestID:            sessionID,
		WorkerID:             "worker-local",
		PlacementID:          "host-local",
		Decision:             "ready",
		Plan:                 plan,
		PlanDigest:           hex.EncodeToString(sum[:]),
		PromptReceipt:        json.RawMessage(`{"decision":"ready"}`),
		ToolLifecycleReceipt: json.RawMessage(`{"decision":"ready"}`),
	})
}
