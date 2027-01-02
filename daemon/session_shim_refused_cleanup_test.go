package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// refusedWithLivingSession starts a daemon whose startup the control plane
// refuses. A session of the daemon before it still lives: it has a record in the
// configured registry, a Codex home, and a scratch folder with a login file,
// which is returned. With unusable set, the registry cannot be opened until the
// daemon has started.
func refusedWithLivingSession(t *testing.T, refuse string, unusable bool) (*startupFoundingHarness, string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	h := newStartupFoundingHarness(t)
	self, err := sessionshim.Self()
	requireScratchOK(t, err)
	reg, err := sessionshim.NewRegistry(h.registryDir)
	requireScratchOK(t, err)
	id := sessionshim.Identity{OrgID: h.orgID, SessionID: "living"}
	rec := validShimDiscoveryRecord(h.registryDir, id, 1, self, "shim-living")
	rec.ProcessStartTicks, rec.BootID = self.StartTicks, self.BootID
	rec.SocketPath = reg.SocketPath(id)
	rec.ResumeKey = &sessionshim.ResumeKey{CodexHome: filepath.Join(t.TempDir(), "home"), ThreadID: "thread"}
	requireScratchOK(t, os.MkdirAll(rec.ResumeKey.CodexHome, 0o700))
	requireScratchOK(t, reg.Put(rec))
	dir := restartScratch(t)
	login := filepath.Join(dir, "auth.json")
	mustWrite(t, login, []byte("x"), 0o600)
	o := &h.daemon.opts
	o.ConversationDir = t.TempDir()
	o.SpawnerOptions.SessionTmpRecordDir = t.TempDir()
	o.SpawnerOptions.WorktreeParentDir = t.TempDir()
	requireScratchOK(t, saveSessionTmpRecord(o.SpawnerOptions.SessionTmpRecordDir, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"living": {Path: dir, PID: 1 << 30}}}))
	if refuse == "registration" {
		h.setRefuseComposedRegistration(true)
	} else {
		h.setRefuseFirstProjectedHeartbeat(1)
	}
	away := h.registryDir + "-away"
	if unusable {
		requireScratchOK(t, os.Rename(h.registryDir, away))
		mustWrite(t, h.registryDir, nil, 0o600)
	}
	requireScratchOK(t, h.daemon.Start(t.Context()))
	t.Cleanup(func() { _ = h.daemon.Stop(context.Background()) })
	if unusable {
		// In one step: a cleanup pass of Start may be looking at this moment.
		link := away + "-link"
		requireScratchOK(t, os.Symlink(away, link))
		requireScratchOK(t, os.Rename(link, h.registryDir))
	}
	// Start goes on asking a session that did not answer. A setup would replace
	// that hold while it ends.
	for end := time.Now().Add(30 * time.Second); h.daemon.currentSessionShimHold() != nil; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the hold of the startup does not end")
		}
	}
	if h.daemon.sessionShimEnabled() {
		t.Fatal("the refused host still offers durable sessions")
	}
	return h, login
}

// workerReadsDetail is what every worker does when it starts.
func workerReadsDetail(t *testing.T, h *startupFoundingHarness) {
	t.Helper()
	if _, ok := h.daemon.sessionDetails.StoreIfAbsent(&SessionDetail{SessionID: "other", RunPublishedAt: time.Now()}); !ok {
		t.Fatal("detail not stored")
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/daemon/sessions/other", strings.NewReader(""))
	req.Host, req.RemoteAddr = "127.0.0.1", "127.0.0.1:1"
	NewServer(h.daemon).httpd.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("detail = %d %s", rr.Code, rr.Body)
	}
}

// requireLivingKept runs a cleanup pass and checks what protects the session.
func requireLivingKept(t *testing.T, h *startupFoundingHarness, login string) {
	t.Helper()
	d := h.daemon
	if l := d.shimLiveness("living", h.orgID); l != conversation.LivenessRunning {
		t.Errorf("liveness = %v, want running", l)
	}
	if homes, ok := d.liveAdoptedCodexHomes(t.Context()); !ok || len(homes) == 0 {
		t.Errorf("protected homes %v, readable %t", homes, ok)
	}
	d.sweepConversations(time.Now())
	if _, err := os.Stat(login); err != nil {
		t.Errorf("login file: %v", err)
	}
}

// TestRefusedStartupKeepsLivingSession refuses a startup and lets the daemon open
// another registry afterwards. The session in the first one keeps its protection.
func TestRefusedStartupKeepsLivingSession(t *testing.T) {
	for _, refuse := range []string{"registration", "heartbeat"} {
		for name, trigger := range map[string]func(*testing.T, *startupFoundingHarness){
			"nothing else":              func(*testing.T, *startupFoundingHarness) {},
			"a worker reads its detail": workerReadsDetail,
			"a preview of a follow-up": func(_ *testing.T, h *startupFoundingHarness) {
				h.daemon.ResumeSession("unknown", ResumeRequest{Mode: "auto", DryRun: true, OrganizationID: h.orgID})
			},
			"a setup in another folder": func(t *testing.T, h *startupFoundingHarness) {
				cfg := h.secondConfig()
				cfg.RegistryDir = filepath.Join(t.TempDir(), "second")
				requireScratchOK(t, h.daemon.InstallSessionShimComposition(t.Context(), cfg))
			},
			"a setup that fails": func(t *testing.T, h *startupFoundingHarness) {
				cfg := h.secondConfig()
				cfg.RegistryDir = filepath.Join(t.TempDir(), "file")
				cfg.RetryInstallFailure = func(error) bool { return false }
				mustWrite(t, cfg.RegistryDir, nil, 0o600)
				if err := h.daemon.InstallSessionShimComposition(t.Context(), cfg); err == nil {
					t.Fatal("installed a plain file")
				}
				workerReadsDetail(t, h)
			},
		} {
			t.Run(refuse+"/"+name, func(t *testing.T) {
				h, login := refusedWithLivingSession(t, refuse, false)
				trigger(t, h)
				requireLivingKept(t, h, login)
			})
		}
	}
	t.Run("the directory is usable only after the start", func(t *testing.T) {
		h, login := refusedWithLivingSession(t, "registration", true)
		requireLivingKept(t, h, login)
	})
}

// TestRefusedStartupRegistryVanished takes the first registry away after the
// daemon has opened another one. Nothing can be told about its sessions then.
func TestRefusedStartupRegistryVanished(t *testing.T) {
	h, login := refusedWithLivingSession(t, "registration", false)
	workerReadsDetail(t, h)
	requireScratchOK(t, os.Rename(h.registryDir, h.registryDir+"-away"))
	d := h.daemon
	if l := d.shimLiveness("living", h.orgID); l != conversation.LivenessUnproven {
		t.Errorf("liveness = %v, want unproven", l)
	}
	d.sweepConversations(time.Now())
	if _, err := os.Stat(login); err != nil {
		t.Errorf("login file: %v", err)
	}
}

// TestReplacedRegistryStaysKnown opens a registry for use and for a hold, and
// then configures another one. The cleanup still reads the first, and does not
// take its disappearance for an empty one.
func TestReplacedRegistryStaysKnown(t *testing.T) {
	for name, open := range map[string]func(*testing.T, *Daemon){
		"used": func(t *testing.T, d *Daemon) {
			_, err := d.sessionShimRegistry()
			requireScratchOK(t, err)
		},
		"held": func(_ *testing.T, d *Daemon) {
			d.holdReleasedSessionShims(d.sessionShimConfig(), false)
			d.releaseSessionShimSetupHold()
			d.shims.mu.Lock()
			d.shims.successorHold = nil
			d.shims.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			configure := func(dir string) {
				d.opts.SessionShim.RegistryDir = dir
				d.refreshSessionShimIdentity()
			}
			first := t.TempDir()
			configure(first)
			open(t, d)
			configure(t.TempDir())
			_, err := d.sessionShimRegistry()
			requireScratchOK(t, err)
			regs, err := d.cleanupRegistries()
			requireScratchOK(t, err)
			if !slices.ContainsFunc(regs, func(r *sessionshim.Registry) bool { return r.Dir() == first }) {
				t.Errorf("the cleanup reads %d registries, not the first one", len(regs))
			}
			requireScratchOK(t, os.RemoveAll(first))
			if _, err := d.cleanupRegistries(); err == nil {
				t.Error("a vanished registry counts as empty")
			}
		})
	}
}

// TestRegistryInTwoSpellings names one directory twice. Its sessions are read once,
// so the end marker of one is not taken for two that contradict each other.
func TestRegistryInTwoSpellings(t *testing.T) {
	for name, spelling := range map[string]string{"same": "registry", "upper case": "REGISTRY", "link": "link"} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			base := t.TempDir()
			path, other := filepath.Join(base, "registry"), filepath.Join(base, spelling)
			requireScratchOK(t, os.Mkdir(path, 0o700))
			if name == "link" {
				requireScratchOK(t, os.Symlink(path, other))
			}
			if _, err := os.Stat(other); err != nil {
				t.Skip("this volume tells upper and lower case apart")
			}
			d.opts.SessionShim.RegistryDir = path
			d.opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: other}
			d.refreshSessionShimIdentity()
			regs, err := d.cleanupRegistries()
			if err != nil || len(regs) != 1 {
				t.Errorf("%d registries, %v, want one", len(regs), err)
			}
			start := time.Now().Add(-time.Hour)
			c := codexConversationFixture(t)
			c.HarnessPID, c.RunPublishedAt = 0, start
			_, err = d.conversationStore().CaptureForRun("pred", c, start, start)
			requireScratchOK(t, err)
			putScopedTombstone(t, d, "", "pred", true, start.Add(time.Minute), nil)
			if _, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, Credential: &c.Credential}); status != http.StatusOK {
				t.Errorf("follow-up refused: %d", status)
			}
			d.sweepConversations(time.Now())
			if rec, _, _ := d.conversationStore().Get("pred"); !rec.Ended() {
				t.Error("the ended session stays open")
			}
		})
	}
}
