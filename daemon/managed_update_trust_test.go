package daemon

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

const (
	managedTestCustomerSAN    = "customer-signer@example.com"
	managedTestCustomerIssuer = "https://customer-issuer.example"
	managedTestVendorSAN      = "vendor-signer@example.com"
	managedTestVendorIssuer   = "https://vendor-issuer.example"
)

// virtualSigstoreRootJSON serializes a VirtualSigstore's trust material to
// the wire bytes the managed projection carries. The in-memory VS stores
// transparency-log IDs as hex-string bytes, which double-encodes through
// NewTrustedRoot+MarshalJSON; decoding the hex to raw bytes first yields a
// JSON document that the production parser accepts and that verifies
// entities signed by the same VS.
func virtualSigstoreRootJSON(t *testing.T, vs *ca.VirtualSigstore) []byte {
	t.Helper()
	fixLogs := func(in map[string]*root.TransparencyLog) map[string]*root.TransparencyLog {
		out := make(map[string]*root.TransparencyLog, len(in))
		for id, tl := range in {
			raw, err := hex.DecodeString(id)
			if err != nil {
				t.Fatalf("decode log id %q: %v", id, err)
			}
			cp := *tl
			cp.ID = raw
			out[id] = &cp
		}
		return out
	}
	tr, err := root.NewTrustedRoot(
		root.TrustedRootMediaType01,
		vs.FulcioCertificateAuthorities(),
		fixLogs(vs.CTLogs()),
		vs.TimestampingAuthorities(),
		fixLogs(vs.RekorLogs()),
	)
	if err != nil {
		t.Fatalf("NewTrustedRoot: %v", err)
	}
	js, err := tr.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	if _, err := root.NewTrustedRootFromJSON(js); err != nil {
		t.Fatalf("round-trip parse: %v", err)
	}
	return js
}

func managedTestProjection(t *testing.T, vs *ca.VirtualSigstore, san, issuer string) *ManagedUpdateTrustProjection {
	t.Helper()
	rootBytes := virtualSigstoreRootJSON(t, vs)
	signers := []UpdateSigner{{SAN: san, Issuer: issuer}}
	return &ManagedUpdateTrustProjection{
		Digest:    computeManagedUpdateTrustDigest(signers, rootBytes),
		Signers:   signers,
		TrustRoot: base64.StdEncoding.EncodeToString(rootBytes),
	}
}

func newManagedTestDaemon(t *testing.T, configPath string, enabled bool, localSigners []UpdateSigner) *Daemon {
	t.Helper()
	d := newRestartTestDaemon(t, nil)
	d.opts.ConfigPath = configPath
	d.config = &Config{
		APIVersion: "v1",
		Kind:       "DaemonConfig",
		Machine:    MachineConfig{ID: "managed-test-machine"},
		Capacity:   CapacityConfig{MaxConcurrentSessions: 2},
		Orchestrator: OrchestratorConfig{
			URL: "https://coordinator.example",
		},
		AutoUpdate: AutoUpdateConfig{
			Channel:             ChannelStable,
			Schedule:            ScheduleManual,
			DrainTimeoutSeconds: 1,
			Signers:             localSigners,
			ManagedTrust:        ManagedUpdateTrustConfig{Enabled: enabled},
		},
	}
	return d
}

// driveManagedProjectionThroughHeartbeat feeds proj through the real
// heartbeat consumer: an httptest platform returns it in the heartbeat
// response and the HeartbeatService invokes the daemon's
// OnManagedUpdateTrust callback.
func driveManagedProjectionThroughHeartbeat(t *testing.T, d *Daemon, proj *ManagedUpdateTrustProjection) {
	t.Helper()
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"acknowledged":       true,
			"managedUpdateTrust": proj,
		})
	}))
	t.Cleanup(srv.Close)
	hb := NewHeartbeatService(HeartbeatOptions{
		WorkerID:             "managed-test-worker",
		Hostname:             "managed-test-host",
		OrchestratorURL:      srv.URL,
		RuntimeJWT:           "managed-test-jwt",
		GetActiveCount:       func() int { return 0 },
		GetMaxCount:          func() int { return 1 },
		GetStatus:            func() RegistrationStatus { return RegistrationIdle },
		OnManagedUpdateTrust: d.applyManagedUpdateTrustProjection,
	})
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	if err := hb.sendOneResult(ctx); err != nil {
		t.Fatalf("heartbeat with managed projection: %v", err)
	}
}

func TestManagedUpdateTrust_HeartbeatRestartCustomerPassesVendorFails(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	vendorVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("vendor VS: %v", err)
	}
	proj := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	// Local trust pins the vendor root and vendor identity, so the vendor
	// bundle verifies under a local construction: a union mutant (managed
	// OR local) would accept it. Replacement must still reject it.
	localVendor := []UpdateSigner{{SAN: managedTestVendorSAN, Issuer: managedTestVendorIssuer}}
	vendorRootPath := filepath.Join(dir, "vendor-root.json")
	if err := os.WriteFile(vendorRootPath, virtualSigstoreRootJSON(t, vendorVS), 0o600); err != nil {
		t.Fatalf("write vendor root: %v", err)
	}
	d := newManagedTestDaemon(t, configPath, true, localVendor)
	d.config.AutoUpdate.TrustRootPath = vendorRootPath

	driveManagedProjectionThroughHeartbeat(t, d, proj)

	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	blocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if blocked {
		t.Fatalf("managed trust blocked after valid projection: %q", d.managedTrustBlockedReason)
	}
	if active == nil || !strings.EqualFold(active.Digest, proj.Digest) {
		t.Fatalf("managed trust not active after heartbeat: active=%+v", active)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); err != nil {
		t.Fatalf("managed policy not persisted: %v", err)
	}

	// Restart: a fresh Daemon on the same config dir reloads the persisted
	// pair before verifying.
	second := newManagedTestDaemon(t, configPath, true, localVendor)
	second.config.AutoUpdate.TrustRootPath = vendorRootPath
	second.ensureManagedTrustLoaded()
	second.managedTrustMu.RLock()
	restarted := second.managedTrustActive
	restartBlocked := second.managedTrustBlocked
	second.managedTrustMu.RUnlock()
	if restartBlocked || restarted == nil || !strings.EqualFold(restarted.Digest, proj.Digest) {
		t.Fatalf("restart did not reload managed pair: active=%+v blocked=%v", restarted, restartBlocked)
	}

	verifier := second.managedUpdateVerifier(second.Config().AutoUpdate)
	sv, ok := verifier.(*sigstoreBinaryVerifier)
	if !ok {
		t.Fatalf("managed verifier type = %T, want *sigstoreBinaryVerifier (real updater verifier)", verifier)
	}
	if sv.rootSource != "managed" {
		t.Errorf("managed verifier rootSource = %q, want managed", sv.rootSource)
	}

	binary := []byte("managed-update-binary-v1")
	customerEntity, err := customerVS.Sign(managedTestCustomerSAN, managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("customer sign: %v", err)
	}
	if ok, reason := sv.verifyEntity(customerEntity, hexSHA256(binary)); !ok {
		t.Errorf("customer-signed binary: want valid, got invalid (%s)", reason)
	}
	vendorEntity, err := vendorVS.Sign(managedTestVendorSAN, managedTestVendorIssuer, binary)
	if err != nil {
		t.Fatalf("vendor sign: %v", err)
	}
	// The fixture verifies under the local vendor construction, so the
	// managed rejection below pins replacement rather than a broken
	// fixture: a union of managed and local trust would accept it.
	if lv := newAutoUpdateVerifier(second.Config().AutoUpdate); true {
		localSig, ok := lv.(*sigstoreBinaryVerifier)
		if !ok {
			t.Fatalf("local verifier type = %T, want *sigstoreBinaryVerifier", lv)
		}
		if ok, reason := localSig.verifyEntity(vendorEntity, hexSHA256(binary)); !ok {
			t.Fatalf("vendor bundle must verify under local trust: %s", reason)
		}
	}
	if ok, reason := sv.verifyEntity(vendorEntity, hexSHA256(binary)); ok {
		t.Errorf("vendor-only binary: want invalid (replacement, not union), got valid (%s)", reason)
	}
	// Same customer root, vendor identity: the managed pair pins the
	// customer identity, so this must fail. A union mutant that appends
	// the local (vendor) identities to the managed identities would
	// accept it, so this assertion kills that mutant independently of
	// roots (the root already matches the managed pair).
	crossEntity, err := customerVS.Sign(managedTestVendorSAN, managedTestVendorIssuer, binary)
	if err != nil {
		t.Fatalf("cross sign: %v", err)
	}
	if ok, reason := sv.verifyEntity(crossEntity, hexSHA256(binary)); ok {
		t.Errorf("vendor identity under customer root: want invalid (replacement, not union), got valid (%s)", reason)
	}
	if ok, reason := sv.verifyEntity(customerEntity, hexSHA256([]byte("tampered-binary"))); ok {
		t.Errorf("tampered binary: want invalid, got valid (%s)", reason)
	} else if reason == "" {
		t.Error("tampered binary: want explanation, got empty reason")
	}
}

func TestManagedUpdateTrust_WrongIdentityAndUntrustedRootFail(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	otherVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("other VS: %v", err)
	}
	proj := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
	driveManagedProjectionThroughHeartbeat(t, d, proj)
	verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
	sv, ok := verifier.(*sigstoreBinaryVerifier)
	if !ok {
		t.Fatalf("managed verifier type = %T, want *sigstoreBinaryVerifier", verifier)
	}
	binary := []byte("managed-binary-identity")
	// Wrong customer identity under the trusted root.
	wrongEntity, err := customerVS.Sign("someone-else@example.com", managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("wrong-identity sign: %v", err)
	}
	if ok, _ := sv.verifyEntity(wrongEntity, hexSHA256(binary)); ok {
		t.Error("wrong customer identity: want invalid, got valid (identity check bypassed)")
	}
	// Right identity under an untrusted root.
	untrustedEntity, err := otherVS.Sign(managedTestCustomerSAN, managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("untrusted-root sign: %v", err)
	}
	if ok, _ := sv.verifyEntity(untrustedEntity, hexSHA256(binary)); ok {
		t.Error("right identity under untrusted root: want invalid, got valid (root check bypassed)")
	}
	// Right identity under the trusted root still passes.
	goodEntity, err := customerVS.Sign(managedTestCustomerSAN, managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("good sign: %v", err)
	}
	if ok, reason := sv.verifyEntity(goodEntity, hexSHA256(binary)); !ok {
		t.Errorf("right identity under trusted root: want valid, got invalid (%s)", reason)
	}
}

func TestManagedUpdateTrust_OptedOutIgnoresRemotePolicy(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	proj := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	local := []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}}
	d := newManagedTestDaemon(t, configPath, false, local)
	driveManagedProjectionThroughHeartbeat(t, d, proj)
	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	blocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if active != nil || blocked {
		t.Fatalf("opted-out host must ignore remote policy: active=%+v blocked=%v", active, blocked)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); !os.IsNotExist(err) {
		t.Fatalf("opted-out host must not persist remote policy")
	}
	verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
	if _, isManaged := verifier.(*sigstoreBinaryVerifier); isManaged {
		// Local signers + embedded root also build a sigstore verifier, so
		// distinguish by rootSource: opted-out must use the local path,
		// never the managed pair.
		if sv := verifier.(*sigstoreBinaryVerifier); sv.rootSource == "managed" {
			t.Fatal("opted-out verifier uses managed pair, want local behavior")
		}
	}
}

func managedTestValidProjection(t *testing.T, vs *ca.VirtualSigstore) *ManagedUpdateTrustProjection {
	t.Helper()
	return managedTestProjection(t, vs, managedTestCustomerSAN, managedTestCustomerIssuer)
}

func TestManagedUpdateTrust_InvalidDigestRootOversizedUnavailableBlock(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	valid := managedTestValidProjection(t, customerVS)
	validRootBytes, err := base64.StdEncoding.DecodeString(valid.TrustRoot)
	if err != nil {
		t.Fatalf("decode valid root: %v", err)
	}
	_ = validRootBytes

	cases := []struct {
		name   string
		mutate func(*ManagedUpdateTrustProjection)
	}{
		{"invalid root not base64", func(p *ManagedUpdateTrustProjection) { p.TrustRoot = "!!!not-base64!!!" }},
		{"invalid root not JSON", func(p *ManagedUpdateTrustProjection) {
			p.TrustRoot = base64.StdEncoding.EncodeToString([]byte("{not-json"))
			p.Digest = computeManagedUpdateTrustDigest(p.Signers, []byte("{not-json"))
		}},
		{"wrong digest", func(p *ManagedUpdateTrustProjection) { p.Digest = strings.Repeat("0", 64) }},
		{"malformed digest", func(p *ManagedUpdateTrustProjection) { p.Digest = "zz" }},
		{"no signers", func(p *ManagedUpdateTrustProjection) {
			p.Signers = nil
			p.Digest = computeManagedUpdateTrustDigest(nil, validRootBytes)
		}},
		{"oversized payload", func(p *ManagedUpdateTrustProjection) {
			big := make([]byte, maxManagedUpdateTrustRootBytes+1)
			p.TrustRoot = base64.StdEncoding.EncodeToString(big)
			p.Digest = strings.Repeat("a", 64)
		}},
		{"unavailable projection", func(p *ManagedUpdateTrustProjection) {
			p.Unavailable = true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "daemon.yaml")
			d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
			// Seed a valid policy first so we can prove the bad projection
			// preserves the prior pair instead of partially replacing it.
			d.applyManagedUpdateTrustProjection(valid)
			before, err := os.ReadFile(managedUpdateTrustPath(configPath))
			if err != nil {
				t.Fatalf("seed valid: %v", err)
			}
			bad := *valid
			bad.Signers = append([]UpdateSigner(nil), valid.Signers...)
			tc.mutate(&bad)
			d.applyManagedUpdateTrustProjection(&bad)
			d.managedTrustMu.RLock()
			blocked := d.managedTrustBlocked
			d.managedTrustMu.RUnlock()
			if !blocked {
				t.Fatalf("invalid projection %q must block updates", tc.name)
			}
			after, err := os.ReadFile(managedUpdateTrustPath(configPath))
			if err != nil {
				t.Fatalf("read after invalid: %v", err)
			}
			if string(before) != string(after) {
				t.Fatalf("invalid projection %q partially replaced persisted pair", tc.name)
			}
			verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
			if _, ok := verifier.(failClosedVerifier); !ok {
				t.Fatalf("blocked verifier type = %T, want failClosedVerifier", verifier)
			}
			if ok, _ := verifier.Verify(context.Background(), strings.Repeat("a", 64), "anything"); ok {
				t.Fatalf("blocked verifier must refuse every swap")
			}
			// Valid retry recovers.
			d.applyManagedUpdateTrustProjection(valid)
			d.managedTrustMu.RLock()
			stillBlocked := d.managedTrustBlocked
			active := d.managedTrustActive
			d.managedTrustMu.RUnlock()
			if stillBlocked || active == nil || !strings.EqualFold(active.Digest, valid.Digest) {
				t.Fatalf("valid retry must recover: blocked=%v active=%+v", stillBlocked, active)
			}
		})
	}
}

func TestManagedUpdateTrust_DuplicateDeliveryHarmlessAndUnconfiguredLeavesLocal(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	valid := managedTestValidProjection(t, customerVS)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
	d.applyManagedUpdateTrustProjection(valid)
	before, err := os.ReadFile(managedUpdateTrustPath(configPath))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Duplicate delivery is a no-op.
	d.applyManagedUpdateTrustProjection(valid)
	after, err := os.ReadFile(managedUpdateTrustPath(configPath))
	if err != nil {
		t.Fatalf("read after duplicate: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("duplicate digest rewrote persisted pair")
	}
	d.managedTrustMu.RLock()
	blocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if blocked {
		t.Fatal("duplicate digest must not block")
	}
	// Unconfigured (nil) leaves local policy unchanged.
	d.applyManagedUpdateTrustProjection(nil)
	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	d.managedTrustMu.RUnlock()
	if active == nil || !strings.EqualFold(active.Digest, valid.Digest) {
		t.Fatalf("nil projection must leave active policy unchanged")
	}
}

func TestManagedUpdateTrust_PersistenceFailureBlocksAndRecovers(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	valid := managedTestValidProjection(t, customerVS)
	dir := t.TempDir()
	// Make the managed path a directory so persistence fails.
	configPath := filepath.Join(dir, "daemon.yaml")
	if err := os.MkdirAll(managedUpdateTrustPath(configPath), 0o700); err != nil {
		t.Fatalf("mkdir blocking path: %v", err)
	}
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
	d.applyManagedUpdateTrustProjection(valid)
	d.managedTrustMu.RLock()
	blocked := d.managedTrustBlocked
	reason := d.managedTrustBlockedReason
	d.managedTrustMu.RUnlock()
	if !blocked {
		t.Fatal("persistence failure must block updates")
	}
	if strings.TrimSpace(reason) == "" {
		t.Fatal("persistence failure must carry a reason")
	}
	verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
	if _, ok := verifier.(failClosedVerifier); !ok {
		t.Fatalf("persistence-failure verifier = %T, want failClosedVerifier", verifier)
	}
	// Repair the path and retry: valid retry recovers.
	if err := os.Remove(managedUpdateTrustPath(configPath)); err != nil {
		t.Fatalf("remove blocking dir: %v", err)
	}
	d.managedTrustMu.Lock()
	d.managedTrustLoaded = false
	d.managedTrustBlocked = false
	d.managedTrustBlockedReason = ""
	d.managedTrustActive = nil
	d.managedTrustMu.Unlock()
	d.applyManagedUpdateTrustProjection(valid)
	d.managedTrustMu.RLock()
	stillBlocked := d.managedTrustBlocked
	active := d.managedTrustActive
	d.managedTrustMu.RUnlock()
	if stillBlocked || active == nil {
		t.Fatalf("valid retry after repair must recover: blocked=%v active=%+v", stillBlocked, active)
	}
}

// managedObservationEnvelope wraps a legacy projection as the new
// state-envelope PolicyJSON: the inner document is the JSON encoding of the
// projection, the outer digest is the lowercase SHA-256 of those exact bytes.
func managedObservationEnvelope(t *testing.T, proj *ManagedUpdateTrustProjection) string {
	t.Helper()
	inner, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal inner projection: %v", err)
	}
	outer := hexSHA256(inner)
	quoted, err := json.Marshal(string(inner))
	if err != nil {
		t.Fatalf("quote inner: %v", err)
	}
	return `{"state":"configured","policyJson":` + string(quoted) + `,"digest":"` + outer + `"}`
}

func driveObservationThroughHeartbeat(t *testing.T, d *Daemon, envelope string) {
	t.Helper()
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + envelope + `}`))
	}))
	t.Cleanup(srv.Close)
	opts := HeartbeatOptions{
		WorkerID: "managed-obs-worker", Hostname: "managed-obs-host",
		OrchestratorURL: srv.URL, RuntimeJWT: "managed-obs-jwt",
		HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
		GetActiveCount:                        func() int { return 0 },
		GetMaxCount:                           func() int { return 1 },
		GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
		ManagedUpdateTrustEnabled:             true,
		ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
		OnManagedUpdateTrustObservation:       d.handleManagedUpdateTrustObservation,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
		t.Fatalf("observation beat: %v", err)
	}
}

// AC-1 via the real heartbeat transport: a valid configured envelope carrying
// the customer pair persists, survives restart, and the real updater verifier
// passes customer while failing vendor-only and tampered artifacts.
func TestManagedUpdateTrustObservation_EndToEndViaHeartbeat(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	vendorVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("vendor VS: %v", err)
	}
	proj := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	envelope := managedObservationEnvelope(t, proj)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	localVendor := []UpdateSigner{{SAN: managedTestVendorSAN, Issuer: managedTestVendorIssuer}}
	vendorRootPath := filepath.Join(dir, "vendor-root.json")
	if err := os.WriteFile(vendorRootPath, virtualSigstoreRootJSON(t, vendorVS), 0o600); err != nil {
		t.Fatalf("write vendor root: %v", err)
	}
	d := newManagedTestDaemon(t, configPath, true, localVendor)
	d.config.AutoUpdate.TrustRootPath = vendorRootPath
	driveObservationThroughHeartbeat(t, d, envelope)

	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	blocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if blocked {
		t.Fatalf("observation blocked after valid envelope: %q", d.managedTrustBlockedReason)
	}
	if active == nil || !strings.EqualFold(active.Digest, proj.Digest) {
		t.Fatalf("observation not active after heartbeat: active=%+v", active)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); err != nil {
		t.Fatalf("observation not persisted: %v", err)
	}

	second := newManagedTestDaemon(t, configPath, true, localVendor)
	second.config.AutoUpdate.TrustRootPath = vendorRootPath
	second.ensureManagedTrustLoaded()
	second.managedTrustMu.RLock()
	restarted := second.managedTrustActive
	restartBlocked := second.managedTrustBlocked
	second.managedTrustMu.RUnlock()
	if restartBlocked || restarted == nil || !strings.EqualFold(restarted.Digest, proj.Digest) {
		t.Fatalf("restart did not reload observed pair: active=%+v blocked=%v", restarted, restartBlocked)
	}
	verifier := second.managedUpdateVerifier(second.Config().AutoUpdate)
	sv, ok := verifier.(*sigstoreBinaryVerifier)
	if !ok {
		t.Fatalf("observed verifier type = %T, want *sigstoreBinaryVerifier", verifier)
	}
	if sv.rootSource != "managed" {
		t.Fatalf("observed verifier rootSource = %q, want managed", sv.rootSource)
	}
	binary := []byte("managed-observation-binary-v1")
	customerEntity, err := customerVS.Sign(managedTestCustomerSAN, managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("customer sign: %v", err)
	}
	if ok, reason := sv.verifyEntity(customerEntity, hexSHA256(binary)); !ok {
		t.Fatalf("customer-signed via observation: want valid, got invalid (%s)", reason)
	}
	vendorEntity, err := vendorVS.Sign(managedTestVendorSAN, managedTestVendorIssuer, binary)
	if err != nil {
		t.Fatalf("vendor sign: %v", err)
	}
	if ok, _ := sv.verifyEntity(vendorEntity, hexSHA256(binary)); ok {
		t.Fatal("vendor-only via observation: want invalid, got valid")
	}
	if ok, _ := sv.verifyEntity(customerEntity, hexSHA256([]byte("tampered-binary"))); ok {
		t.Fatal("tampered via observation: want invalid, got valid")
	}
}

// AC-2/AC-3 via the observation path: refused envelopes block while
// preserving the persisted pair, unconfigured preserves, and a valid retry
// plus duplicate digest recover without rewrite.
func TestManagedUpdateTrustObservation_RefusalsPreservePriorAndRecover(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	valid := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	validEnvelope := managedObservationEnvelope(t, valid)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
	driveObservationThroughHeartbeat(t, d, validEnvelope)
	before, err := os.ReadFile(managedUpdateTrustPath(configPath))
	if err != nil {
		t.Fatalf("seed valid: %v", err)
	}

	inner, _ := json.Marshal(valid)
	quotedInner, _ := json.Marshal(string(inner))
	badOuter := `{"state":"configured","policyJson":` + string(quotedInner) + `,"digest":"` + strings.Repeat("0", 64) + `"}`
	unavailable := `{"state":"unavailable"}`
	cases := []struct {
		name     string
		envelope string
		omitBody bool
	}{
		{"outer digest mismatch", badOuter, false},
		{"unavailable", unavailable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.omitBody {
				t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"acknowledged":true}`))
				}))
				t.Cleanup(srv.Close)
				opts := HeartbeatOptions{
					WorkerID: "managed-obs-worker", Hostname: "managed-obs-host",
					OrchestratorURL: srv.URL, RuntimeJWT: "managed-obs-jwt",
					HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
					GetActiveCount:                        func() int { return 0 },
					GetMaxCount:                           func() int { return 1 },
					GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
					ManagedUpdateTrustEnabled:             true,
					ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
					OnManagedUpdateTrustObservation:       d.handleManagedUpdateTrustObservation,
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
					t.Fatalf("beat: %v", err)
				}
			} else {
				driveObservationThroughHeartbeat(t, d, tc.envelope)
			}
			d.managedTrustMu.RLock()
			blocked := d.managedTrustBlocked
			d.managedTrustMu.RUnlock()
			if !blocked {
				t.Fatalf("%s must block updates", tc.name)
			}
			after, err := os.ReadFile(managedUpdateTrustPath(configPath))
			if err != nil {
				t.Fatalf("read after %s: %v", tc.name, err)
			}
			if string(before) != string(after) {
				t.Fatalf("%s partially replaced persisted pair", tc.name)
			}
			verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
			if _, ok := verifier.(failClosedVerifier); !ok {
				t.Fatalf("%s verifier = %T, want failClosedVerifier", tc.name, verifier)
			}
		})
	}

	// Wrong inner digest via a correctly wrapped outer envelope: transport
	// delivers configured, the daemon refuses the inner mismatch.
	badInner := *valid
	badInner.Digest = strings.Repeat("0", 64)
	badInnerEnvelope := managedObservationEnvelope(t, &badInner)
	driveObservationThroughHeartbeat(t, d, badInnerEnvelope)
	d.managedTrustMu.RLock()
	innerBlocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if !innerBlocked {
		t.Fatal("inner digest mismatch must block updates")
	}

	// Unconfigured preserves without blocking.
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	unconfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":{"state":"unconfigured"}}`))
	}))
	t.Cleanup(unconfSrv.Close)
	// Clear the block first with a valid retry, then prove unconfigured
	// preserves the active pair without blocking.
	driveObservationThroughHeartbeat(t, d, validEnvelope)
	d.managedTrustMu.RLock()
	recoveredBlocked := d.managedTrustBlocked
	recovered := d.managedTrustActive
	d.managedTrustMu.RUnlock()
	if recoveredBlocked || recovered == nil {
		t.Fatalf("valid retry must recover: blocked=%v active=%+v", recoveredBlocked, recovered)
	}
	unconfOpts := HeartbeatOptions{
		WorkerID: "managed-obs-worker", Hostname: "managed-obs-host",
		OrchestratorURL: unconfSrv.URL, RuntimeJWT: "managed-obs-jwt",
		HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
		GetActiveCount:                        func() int { return 0 },
		GetMaxCount:                           func() int { return 1 },
		GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
		ManagedUpdateTrustEnabled:             true,
		ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
		OnManagedUpdateTrustObservation:       d.handleManagedUpdateTrustObservation,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := NewHeartbeatService(unconfOpts).sendOneResult(ctx); err != nil {
		t.Fatalf("unconfigured beat: %v", err)
	}
	d.managedTrustMu.RLock()
	unconfBlocked := d.managedTrustBlocked
	unconfActive := d.managedTrustActive
	d.managedTrustMu.RUnlock()
	if unconfBlocked || unconfActive == nil || !strings.EqualFold(unconfActive.Digest, valid.Digest) {
		t.Fatalf("unconfigured must preserve: blocked=%v active=%+v", unconfBlocked, unconfActive)
	}

	// Duplicate valid digest is a no-op without rewrite.
	infoBefore, err := os.Stat(managedUpdateTrustPath(configPath))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	driveObservationThroughHeartbeat(t, d, validEnvelope)
	infoAfter, err := os.Stat(managedUpdateTrustPath(configPath))
	if err != nil {
		t.Fatalf("stat after duplicate: %v", err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatal("duplicate digest rewrote persisted pair")
	}

	// Absent member leaves trust unchanged: a fresh host holding a valid
	// pair stays unblocked with the persisted pair retained and the
	// verifier still enforcing it.
	freshDir := t.TempDir()
	freshConfig := filepath.Join(freshDir, "daemon.yaml")
	fresh := newManagedTestDaemon(t, freshConfig, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
	driveObservationThroughHeartbeat(t, fresh, validEnvelope)
	freshBefore, err := os.ReadFile(managedUpdateTrustPath(freshConfig))
	if err != nil {
		t.Fatalf("seed fresh valid: %v", err)
	}
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	absentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true}`))
	}))
	t.Cleanup(absentSrv.Close)
	absentOpts := HeartbeatOptions{
		WorkerID: "managed-obs-worker", Hostname: "managed-obs-host",
		OrchestratorURL: absentSrv.URL, RuntimeJWT: "managed-obs-jwt",
		HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
		GetActiveCount:                        func() int { return 0 },
		GetMaxCount:                           func() int { return 1 },
		GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
		ManagedUpdateTrustEnabled:             true,
		ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
		OnManagedUpdateTrustObservation:       fresh.handleManagedUpdateTrustObservation,
	}
	absentCtx, absentCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer absentCancel()
	if err := NewHeartbeatService(absentOpts).sendOneResult(absentCtx); err != nil {
		t.Fatalf("absent beat: %v", err)
	}
	fresh.managedTrustMu.RLock()
	absentBlocked := fresh.managedTrustBlocked
	absentActive := fresh.managedTrustActive
	fresh.managedTrustMu.RUnlock()
	if absentBlocked {
		t.Fatalf("absent member must leave trust unchanged, blocked with %q", fresh.managedTrustBlockedReason)
	}
	if absentActive == nil || !strings.EqualFold(absentActive.Digest, valid.Digest) {
		t.Fatalf("absent member must preserve pair: %+v", absentActive)
	}
	freshAfter, err := os.ReadFile(managedUpdateTrustPath(freshConfig))
	if err != nil {
		t.Fatalf("read after absent: %v", err)
	}
	if string(freshBefore) != string(freshAfter) {
		t.Fatal("absent member rewrote persisted pair")
	}
	if _, ok := fresh.managedUpdateVerifier(fresh.Config().AutoUpdate).(failClosedVerifier); ok {
		t.Fatal("absent member verifier must not fail closed")
	}
}

// Opted-out hosts ignore configured envelopes via the observation path.
func TestManagedUpdateTrustObservation_OptedOutIgnoresConfigured(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	proj := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	envelope := managedObservationEnvelope(t, proj)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, false, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})
	driveObservationThroughHeartbeat(t, d, envelope)
	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	blocked := d.managedTrustBlocked
	d.managedTrustMu.RUnlock()
	if active != nil || blocked {
		t.Fatalf("opted-out must ignore: active=%+v blocked=%v", active, blocked)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); !os.IsNotExist(err) {
		t.Fatalf("opted-out must not persist")
	}
}

// Production wiring: opted-in hosts enable the new transport with a bounded
// budget and the daemon observation consumer; opted-out hosts keep the
// exact legacy wire.
func TestManagedUpdateTrustHeartbeatOpts_Wiring(t *testing.T) {
	optedIn := &Config{
		Orchestrator: OrchestratorConfig{URL: "https://coordinator.example"},
		AutoUpdate:   AutoUpdateConfig{ManagedTrust: ManagedUpdateTrustConfig{Enabled: true}},
	}
	var opts HeartbeatOptions
	applyManagedUpdateTrustHeartbeatOpts(optedIn, &opts, func(ManagedUpdateTrustObservation) error { return nil })
	if !opts.ManagedUpdateTrustEnabled {
		t.Fatal("opted-in must enable transport")
	}
	if opts.ManagedUpdateTrustResponseBudgetBytes <= 0 {
		t.Fatal("opted-in must supply a positive budget")
	}
	if opts.OnManagedUpdateTrustObservation == nil {
		t.Fatal("opted-in must wire observation consumer")
	}
	if opts.HTTPClient == nil || opts.HTTPClient.Timeout <= 0 {
		t.Fatal("opted-in with nil lane client must supply an explicit deadline-bound client so the shipped binary enrolls")
	}
	// Production path: Daemon.Start passes its nil OrchestratorHTTPClient
	// through, so apply must have made these exact options enrollable.
	// Drive the production entry point and assert the enrollment member
	// plus a configured projection applies.
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	wantPolicy, wantDigest := managedTrustTestPolicy()
	wantEnvelope := managedTrustConfigured()
	var requestBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		requestBody = buf
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + wantEnvelope + `}`))
	}))
	t.Cleanup(srv.Close)
	var gotObs []ManagedUpdateTrustObservation
	opts.OrchestratorURL = srv.URL
	opts.WorkerID = "wiring-prod-worker"
	opts.Hostname = "wiring-prod-host"
	opts.RuntimeJWT = "wiring-prod.jwt"
	opts.GetActiveCount = func() int { return 0 }
	opts.GetMaxCount = func() int { return 1 }
	opts.GetStatus = func() RegistrationStatus { return RegistrationIdle }
	opts.OnManagedUpdateTrustObservation = func(obs ManagedUpdateTrustObservation) error {
		gotObs = append(gotObs, obs)
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
		t.Fatalf("production-path beat: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &wire); err != nil {
		t.Fatalf("production-path request malformed: %v", err)
	}
	if got := string(wire["managedUpdateTrust"]); got != `{"version":1,"enabled":true}` {
		t.Fatalf("production-path enrollment = %s, want exact member", got)
	}
	if len(gotObs) != 1 || gotObs[0].Kind != ManagedUpdateTrustConfigured || string(gotObs[0].PolicyJSON) != wantPolicy || gotObs[0].Digest != wantDigest {
		t.Fatalf("production-path observation = %+v, want configured with exact policy bytes/digest", gotObs)
	}

	optedOut := &Config{
		Orchestrator: OrchestratorConfig{URL: "https://coordinator.example"},
		AutoUpdate:   AutoUpdateConfig{ManagedTrust: ManagedUpdateTrustConfig{Enabled: false}},
	}
	var off HeartbeatOptions
	applyManagedUpdateTrustHeartbeatOpts(optedOut, &off, func(ManagedUpdateTrustObservation) error { return nil })
	if off.ManagedUpdateTrustEnabled || off.OnManagedUpdateTrustObservation != nil {
		t.Fatal("opted-out must keep legacy wire")
	}

	unbound := &Config{
		AutoUpdate: AutoUpdateConfig{ManagedTrust: ManagedUpdateTrustConfig{Enabled: true}},
	}
	var unb HeartbeatOptions
	applyManagedUpdateTrustHeartbeatOpts(unbound, &unb, func(ManagedUpdateTrustObservation) error { return nil })
	if unb.ManagedUpdateTrustEnabled {
		t.Fatal("unbound coordinator must not enable transport")
	}
}

// B1: both consumers wired as Daemon.Start does must leave trust unchanged
// on absent and legacy beats. Absent (no member) delivers Unconfigured and
// never blocks; a legacy-shaped member is decided by the legacy consumer
// only, never re-blocked by the observation adapter.
func TestManagedUpdateTrustObservation_BothConsumersAbsentLegacyUnblocked(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	validLegacy := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	validLegacyJSON, err := json.Marshal(validLegacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"absent member", `{"acknowledged":true}`},
		{"explicit null", `{"acknowledged":true,"managedUpdateTrust":null}`},
		{"legacy projection", `{"acknowledged":true,"managedUpdateTrust":` + string(validLegacyJSON) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "daemon.yaml")
			d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: managedTestCustomerSAN, Issuer: managedTestCustomerIssuer}})
			t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			opts := HeartbeatOptions{
				WorkerID: "both-consumers-worker", Hostname: "both-consumers-host",
				OrchestratorURL: srv.URL, RuntimeJWT: "both-consumers-jwt",
				HTTPClient:           &http.Client{Timeout: 5 * time.Second},
				GetActiveCount:       func() int { return 0 },
				GetMaxCount:          func() int { return 1 },
				GetStatus:            func() RegistrationStatus { return RegistrationIdle },
				OnManagedUpdateTrust: d.applyManagedUpdateTrustProjection,
			}
			applyManagedUpdateTrustHeartbeatOpts(d.Config(), &opts, d.handleManagedUpdateTrustObservation)
			if !opts.ManagedUpdateTrustEnabled {
				t.Fatal("opted-in must enroll via Start wiring")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
				t.Fatalf("beat %s: %v", tc.name, err)
			}
			d.managedTrustMu.RLock()
			blocked := d.managedTrustBlocked
			reason := d.managedTrustBlockedReason
			d.managedTrustMu.RUnlock()
			if blocked {
				t.Fatalf("%s must leave trust unchanged, blocked with %q", tc.name, reason)
			}
			if _, ok := d.managedUpdateVerifier(d.Config().AutoUpdate).(failClosedVerifier); ok {
				t.Fatalf("%s verifier must not fail closed", tc.name)
			}
		})
	}
}

// B2: the transport fixture's own canonical policy bytes must apply through
// the observation consumer without the legacy empty-trust-root block.
func TestManagedUpdateTrustObservation_CanonicalFixtureApplies(t *testing.T) {
	policy, digest := managedTrustTestPolicy()
	quoted, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("quote policy: %v", err)
	}
	envelope := `{"state":"configured","policyJson":` + string(quoted) + `,"digest":"` + digest + `"}`
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + envelope + `}`))
	}))
	t.Cleanup(srv.Close)
	opts := HeartbeatOptions{
		WorkerID: "canonical-worker", Hostname: "canonical-host",
		OrchestratorURL: srv.URL, RuntimeJWT: "canonical-jwt",
		HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
		GetActiveCount:                        func() int { return 0 },
		GetMaxCount:                           func() int { return 1 },
		GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
		ManagedUpdateTrustEnabled:             true,
		ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
		OnManagedUpdateTrustObservation:       d.handleManagedUpdateTrustObservation,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
		t.Fatalf("canonical beat: %v", err)
	}
	d.managedTrustMu.RLock()
	blocked := d.managedTrustBlocked
	reason := d.managedTrustBlockedReason
	canonical := d.managedCanonicalActive
	d.managedTrustMu.RUnlock()
	if blocked {
		t.Fatalf("canonical fixture must not block, got %q", reason)
	}
	if canonical == nil || canonical.Digest != digest || string(canonical.PolicyJSON) != policy {
		t.Fatalf("canonical not active: %+v", canonical)
	}
	if _, err := os.Stat(ManagedUpdatePolicyStatePath(configPath)); err != nil {
		t.Fatalf("canonical not persisted: %v", err)
	}
	// Restart reloads the persisted canonical pair.
	second := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})
	second.ensureManagedCanonicalLoaded()
	second.managedTrustMu.RLock()
	restarted := second.managedCanonicalActive
	restartBlocked := second.managedTrustBlocked
	second.managedTrustMu.RUnlock()
	if restartBlocked || restarted == nil || restarted.Digest != digest {
		t.Fatalf("restart did not reload canonical: active=%+v blocked=%v", restarted, restartBlocked)
	}
	if _, ok := second.managedUpdateVerifier(second.Config().AutoUpdate).(failClosedVerifier); ok {
		t.Fatal("canonical verifier must not fail closed")
	}
}

// B3: a transient transport failure must not set the sticky block, so a
// 2xx-valid, 503, 2xx-unconfigured sequence stays unblocked with the prior
// pair retained.
func TestManagedUpdateTrustObservation_TransportFaultDoesNotStrand(t *testing.T) {
	policy, digest := managedTrustTestPolicy()
	quoted, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("quote policy: %v", err)
	}
	validEnvelope := `{"state":"configured","policyJson":` + string(quoted) + `,"digest":"` + digest + `"}`
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch phase.Load() {
		case 0:
			_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + validEnvelope + `}`))
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily unavailable"}`))
		default:
			_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":{"state":"unconfigured"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	mkOpts := func() HeartbeatOptions {
		return HeartbeatOptions{
			WorkerID: "strand-worker", Hostname: "strand-host",
			OrchestratorURL: srv.URL, RuntimeJWT: "strand-jwt",
			HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
			GetActiveCount:                        func() int { return 0 },
			GetMaxCount:                           func() int { return 1 },
			GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
			ManagedUpdateTrustEnabled:             true,
			ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
			OnManagedUpdateTrustObservation:       d.handleManagedUpdateTrustObservation,
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	phase.Store(0)
	if err := NewHeartbeatService(mkOpts()).sendOneResult(ctx); err != nil {
		t.Fatalf("valid beat: %v", err)
	}
	d.managedTrustMu.RLock()
	if d.managedTrustBlocked || d.managedCanonicalActive == nil {
		blocked, active := d.managedTrustBlocked, d.managedCanonicalActive
		d.managedTrustMu.RUnlock()
		t.Fatalf("valid must activate unblocked: blocked=%v active=%+v", blocked, active)
	}
	d.managedTrustMu.RUnlock()
	phase.Store(1)
	_ = NewHeartbeatService(mkOpts()).sendOneResult(ctx)
	d.managedTrustMu.RLock()
	faultBlocked := d.managedTrustBlocked
	faultActive := d.managedCanonicalActive
	d.managedTrustMu.RUnlock()
	if faultBlocked {
		t.Fatalf("transport fault must not set sticky block")
	}
	if faultActive == nil || faultActive.Digest != digest {
		t.Fatalf("transport fault must retain prior pair: %+v", faultActive)
	}
	phase.Store(2)
	if err := NewHeartbeatService(mkOpts()).sendOneResult(ctx); err != nil {
		t.Fatalf("unconfigured beat: %v", err)
	}
	d.managedTrustMu.RLock()
	defer d.managedTrustMu.RUnlock()
	if d.managedTrustBlocked {
		t.Fatalf("unconfigured after transport fault must stay unblocked, got %q", d.managedTrustBlockedReason)
	}
	if d.managedCanonicalActive == nil || d.managedCanonicalActive.Digest != digest {
		t.Fatalf("unconfigured must retain prior pair: %+v", d.managedCanonicalActive)
	}
}

// Most-recent valid application wins across formats: canonical A then a
// valid legacy rotation B must leave B authoritative live and after
// restart (B-signed binaries verify), and a later canonical application
// must supersede the legacy record in turn. A legacy rotation arriving
// through the legacy member consumer takes effect the same way.
func TestManagedUpdateTrustObservation_CanonicalLegacyRotationAuthoritative(t *testing.T) {
	customerVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("customer VS: %v", err)
	}
	vendorVS, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("vendor VS: %v", err)
	}
	policy, digest := managedTrustTestPolicy()
	quoted, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("quote policy: %v", err)
	}
	canonicalEnvelope := `{"state":"configured","policyJson":` + string(quoted) + `,"digest":"` + digest + `"}`

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	d := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})

	driveObservationThroughHeartbeat(t, d, canonicalEnvelope)
	d.managedTrustMu.RLock()
	if d.managedTrustBlocked || d.managedCanonicalActive == nil {
		blocked, canonical := d.managedTrustBlocked, d.managedCanonicalActive
		d.managedTrustMu.RUnlock()
		t.Fatalf("canonical must activate unblocked: blocked=%v canonical=%+v", blocked, canonical)
	}
	d.managedTrustMu.RUnlock()

	legacy := managedTestProjection(t, customerVS, managedTestCustomerSAN, managedTestCustomerIssuer)
	driveObservationThroughHeartbeat(t, d, managedObservationEnvelope(t, legacy))

	d.managedTrustMu.RLock()
	blocked := d.managedTrustBlocked
	reason := d.managedTrustBlockedReason
	active := d.managedTrustActive
	canonical := d.managedCanonicalActive
	d.managedTrustMu.RUnlock()
	if blocked {
		t.Fatalf("legacy rotation must not block, got %q", reason)
	}
	if active == nil || !strings.EqualFold(active.Digest, legacy.Digest) {
		t.Fatalf("legacy rotation not active: %+v", active)
	}
	if canonical != nil {
		t.Fatalf("legacy rotation must supersede canonical, still active: %+v", canonical)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); err != nil {
		t.Fatalf("legacy pair not persisted: %v", err)
	}
	if _, err := os.Stat(ManagedUpdatePolicyStatePath(configPath)); !os.IsNotExist(err) {
		t.Fatalf("superseded canonical record must be removed, stat err=%v", err)
	}

	binary := []byte("rotation-binary-v1")
	customerEntity, err := customerVS.Sign(managedTestCustomerSAN, managedTestCustomerIssuer, binary)
	if err != nil {
		t.Fatalf("customer sign: %v", err)
	}
	vendorEntity, err := vendorVS.Sign(managedTestVendorSAN, managedTestVendorIssuer, binary)
	if err != nil {
		t.Fatalf("vendor sign: %v", err)
	}
	verifier := d.managedUpdateVerifier(d.Config().AutoUpdate)
	sv, ok := verifier.(*sigstoreBinaryVerifier)
	if !ok {
		t.Fatalf("rotated verifier type = %T, want *sigstoreBinaryVerifier", verifier)
	}
	if ok, reason := sv.verifyEntity(customerEntity, hexSHA256(binary)); !ok {
		t.Errorf("rotated customer binary: want valid, got invalid (%s)", reason)
	}
	if ok, _ := sv.verifyEntity(vendorEntity, hexSHA256(binary)); ok {
		t.Error("rotated vendor binary: want invalid, got valid")
	}

	restarted := newManagedTestDaemon(t, configPath, true, []UpdateSigner{{SAN: "local@example.com", Issuer: "https://issuer.example"}})
	restarted.ensureManagedTrustLoaded()
	restarted.ensureManagedCanonicalLoaded()
	restarted.managedTrustMu.RLock()
	restartBlocked := restarted.managedTrustBlocked
	restartActive := restarted.managedTrustActive
	restartCanonical := restarted.managedCanonicalActive
	restarted.managedTrustMu.RUnlock()
	if restartBlocked || restartActive == nil || !strings.EqualFold(restartActive.Digest, legacy.Digest) {
		t.Fatalf("restart must reload legacy pair: blocked=%v active=%+v", restartBlocked, restartActive)
	}
	if restartCanonical != nil {
		t.Fatalf("restart must not resurrect canonical: %+v", restartCanonical)
	}
	rsv, ok := restarted.managedUpdateVerifier(restarted.Config().AutoUpdate).(*sigstoreBinaryVerifier)
	if !ok {
		t.Fatal("restarted verifier must enforce the managed pair")
	}
	if ok, reason := rsv.verifyEntity(customerEntity, hexSHA256(binary)); !ok {
		t.Errorf("restarted customer binary: want valid, got invalid (%s)", reason)
	}
	if ok, _ := rsv.verifyEntity(vendorEntity, hexSHA256(binary)); ok {
		t.Error("restarted vendor binary: want invalid, got valid")
	}

	// A later canonical application supersedes the legacy record in turn.
	driveObservationThroughHeartbeat(t, restarted, canonicalEnvelope)
	restarted.managedTrustMu.RLock()
	rebBlocked := restarted.managedTrustBlocked
	rebCanonical := restarted.managedCanonicalActive
	rebActive := restarted.managedTrustActive
	restarted.managedTrustMu.RUnlock()
	if rebBlocked || rebCanonical == nil || rebCanonical.Digest != digest {
		t.Fatalf("canonical re-application must activate: blocked=%v canonical=%+v", rebBlocked, rebCanonical)
	}
	if rebActive != nil {
		t.Fatalf("canonical re-application must supersede legacy, still active: %+v", rebActive)
	}
	if _, err := os.Stat(ManagedUpdatePolicyStatePath(configPath)); err != nil {
		t.Fatalf("canonical pair not persisted: %v", err)
	}
	if _, err := os.Stat(managedUpdateTrustPath(configPath)); !os.IsNotExist(err) {
		t.Fatalf("superseded legacy record must be removed, stat err=%v", err)
	}

	// The legacy member consumer (Daemon.Start wiring) rotates back the
	// same way.
	driveManagedProjectionThroughHeartbeat(t, restarted, legacy)
	restarted.managedTrustMu.RLock()
	memBlocked := restarted.managedTrustBlocked
	memActive := restarted.managedTrustActive
	memCanonical := restarted.managedCanonicalActive
	restarted.managedTrustMu.RUnlock()
	if memBlocked || memActive == nil || !strings.EqualFold(memActive.Digest, legacy.Digest) {
		t.Fatalf("legacy member rotation must activate: blocked=%v active=%+v", memBlocked, memActive)
	}
	if memCanonical != nil {
		t.Fatalf("legacy member rotation must supersede canonical: %+v", memCanonical)
	}
}
