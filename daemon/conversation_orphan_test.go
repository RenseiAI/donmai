package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

type orphanTestEnv struct {
	convDir      string
	registryDir  string
	adoptRoot    string
	worktreeRoot string
	now          time.Time
}

func newOrphanTestEnv(t *testing.T) orphanTestEnv {
	t.Helper()
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	return orphanTestEnv{
		convDir:      t.TempDir(),
		registryDir:  privateRegistryDir(t),
		adoptRoot:    t.TempDir(),
		worktreeRoot: wtRoot,
		now:          time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
}

func (e orphanTestEnv) newDaemon(hostCred func(string, map[string]string) conversation.Credential) *Daemon {
	if hostCred == nil {
		hostCred = testHostCredential
	}
	now := e.now
	return New(Options{
		ConversationDir:            e.convDir,
		SessionShim:                SessionShimConfig{RegistryDir: e.registryDir},
		conversationAdoptRoots:     []string{e.adoptRoot},
		conversationWorktreeRoot:   e.worktreeRoot,
		conversationHostCredential: hostCred,
		conversationNow:            func() time.Time { return now },
	})
}

func (e orphanTestEnv) writeOrphanCodexHome(t *testing.T, name, thread, cwd, account string, useMarkerOnly bool, modTime time.Time) string {
	t.Helper()
	home := filepath.Join(e.adoptRoot, name)
	rollout := filepath.Join(home, "sessions", "2026", "12", "10", "rollout-2026-12-10T00-00-00-"+thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"type":"session_meta","payload":{"id":"` + thread + `","timestamp":"2026-12-10T00:00:00Z","cwd":"` + cwd + `","source":"cli"}}` + "\n"
	if err := os.WriteFile(rollout, []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(rollout, modTime, modTime); err != nil {
			t.Fatal(err)
		}
	}
	if account != "" {
		if err := os.WriteFile(filepath.Join(home, conversation.CodexLoginFile), codexLogin(account), 0o600); err != nil {
			t.Fatal(err)
		}
		if useMarkerOnly {
			if _, err := conversation.RecordHomeAccount(home); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(home, conversation.CodexLoginFile)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return home
}

func putScopedTombstone(t *testing.T, d *Daemon, orgID, sessionID string, reaped bool, observedAt time.Time, key *sessionshim.ResumeKey) {
	t.Helper()
	registry, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if orgID == "" {
		orgID = d.sessionShimConfig().orgID()
	}
	if err := registry.PutTombstone(sessionshim.Tombstone{
		SchemaVersion:      sessionshim.RecordSchemaVersion,
		OrgID:              orgID,
		SessionID:          sessionID,
		ShimID:             "shim-" + sessionID,
		ProcessEpoch:       1,
		ObservedAtUnixNano: observedAt.UnixNano(),
		GroupReaped:        reaped,
		ResumeKey:          key,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOrphanCodexDiscoveryPreviewAndClaimRetainOnce(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)

	const predID = "0b1f6a52-3c1e-4f0e-9d39-7a4c2f1d8e60"
	const orgID = "org-alpha"
	deletedWorktree := filepath.Join(env.worktreeRoot, predID)
	origEnd := env.now.Add(-10 * 24 * time.Hour)

	home := env.writeOrphanCodexHome(t, "donmai-codex-home-orphan-1", "thread-orphan-1", deletedWorktree, testHostAccount, false, origEnd)
	if err := os.WriteFile(filepath.Join(home, "mcp-gateway-fallback-bearer"), []byte("secret-bearer"), 0o600); err != nil {
		t.Fatal(err)
	}
	putScopedTombstone(t, d, orgID, predID, true, origEnd, nil)

	// Preview must be strictly read-only and discover the exact candidate.
	resp, status := d.ResumeSession(predID, ResumeRequest{
		OrganizationID: orgID,
		Mode:           "native",
		DryRun:         true,
	})
	if status != http.StatusOK || resp.Mode != conversation.ModeNative || resp.Refused {
		t.Fatalf("preview = (%d, %+v), want 200 native", status, resp)
	}
	if resp.ConversationID != "thread-orphan-1" {
		t.Errorf("preview conversationId = %q, want thread-orphan-1", resp.ConversationID)
	}
	if resp.CandidateBinding == "" {
		t.Error("preview candidateBinding is empty")
	}
	if resp.Predecessor != PredecessorEnded || resp.PredecessorEvidence != EvidenceShimReaped {
		t.Errorf("preview liveness = %q/%q, want ended/shim_reaped", resp.Predecessor, resp.PredecessorEvidence)
	}
	// Preview must leave conversation store and private home untouched.
	if _, found, err := d.conversationStore().Get(predID); err != nil || found {
		t.Fatalf("preview wrote store record: found=%v err=%v", found, err)
	}
	if _, err := os.Lstat(filepath.Join(home, conversation.CodexLoginFile)); err != nil {
		t.Errorf("preview touched auth.json: %v", err)
	}

	// Claim retains once, preserves original end time & stricter expiry, and
	// never copies raw login files into retention.
	detail := &SessionDetail{SessionID: "succ-1", OrganizationID: orgID, Mode: "interactive"}
	if _, err := d.admitResume(SessionSpec{
		SessionID:      "succ-1",
		OrganizationID: orgID,
		Harness:        conversation.HarnessCodex,
		Resume: &ResumeDirective{
			PredecessorSessionID: predID,
			Mode:                 "native",
			ConversationID:       "thread-orphan-1",
			CandidateBinding:     resp.CandidateBinding,
		},
	}, detail); err != nil {
		t.Fatalf("admitResume: %v", err)
	}
	if detail.NativeResume == nil || detail.NativeResume.ConversationID != "thread-orphan-1" {
		t.Fatalf("detail.NativeResume = %+v, want thread-orphan-1", detail.NativeResume)
	}
	rec, found, err := d.conversationStore().Get(predID)
	if err != nil || !found || !rec.Retained || !rec.Ended() {
		t.Fatalf("retained record = (%+v, found=%v, err=%v)", rec, found, err)
	}
	if rec.EndedAt == nil || !rec.EndedAt.Equal(origEnd) {
		t.Errorf("EndedAt = %v, want original end time %v (not now)", rec.EndedAt, origEnd)
	}
	wantUntil := origEnd.Add(d.conversationRetention())
	if rec.RetainUntil == nil || !rec.RetainUntil.Equal(wantUntil) {
		t.Errorf("RetainUntil = %v, want %v (must not restart retention clock)", rec.RetainUntil, wantUntil)
	}
	if _, err := os.Lstat(filepath.Join(home, conversation.CodexLoginFile)); !os.IsNotExist(err) {
		t.Errorf("auth.json survived claim retention: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, "mcp-gateway-fallback-bearer")); !os.IsNotExist(err) {
		t.Errorf("bearer file survived claim retention: %v", err)
	}
	retainedPath, err := d.conversationStore().RetainedPath(predID)
	if err != nil {
		t.Fatal(err)
	}
	for _, secretName := range []string{conversation.CodexLoginFile, "mcp-gateway-fallback-bearer"} {
		if _, err := os.Lstat(filepath.Join(retainedPath, secretName)); !os.IsNotExist(err) {
			t.Errorf("secret file %s leaked into retained state", secretName)
		}
	}
}

func TestOrphanCodexExpiredRefusedWithoutRestartingClock(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)

	const predID = "pred-expired-orphan"
	deletedWorktree := filepath.Join(env.worktreeRoot, predID)
	origEnd := env.now.Add(-45 * 24 * time.Hour) // older than 30d default retention

	env.writeOrphanCodexHome(t, "donmai-codex-home-exp", "thread-exp", deletedWorktree, testHostAccount, true, origEnd)
	putScopedTombstone(t, d, "org-exp", predID, true, origEnd, nil)

	resp, status := d.ResumeSession(predID, ResumeRequest{OrganizationID: "org-exp", Mode: "native", DryRun: true})
	if status != http.StatusConflict || !resp.Refused || !hasReason(resp.Reasons, conversation.ReasonStateExpired) {
		t.Fatalf("expired orphan preview = (%d, %+v), want 409 state_expired", status, resp)
	}

	_, err := d.admitResume(SessionSpec{
		SessionID:      "succ-exp",
		OrganizationID: "org-exp",
		Harness:        conversation.HarnessCodex,
		Resume:         &ResumeDirective{PredecessorSessionID: predID, Mode: "native"},
	}, &SessionDetail{SessionID: "succ-exp", OrganizationID: "org-exp"})
	var refusal *ResumeRefusal
	if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonStateExpired) {
		t.Fatalf("expired orphan claim err = %v, want ResumeRefusal(state_expired)", err)
	}
	if _, found, _ := d.conversationStore().Get(predID); found {
		t.Error("expired orphan must not be written into store")
	}
}

func TestOrphanCodexAmbiguousAndSubagentOnlyRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		setup    func(t *testing.T, env orphanTestEnv, cwd string)
		wantCode string
	}{
		{
			name: "ambiguous two top-level rollouts",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				env.writeOrphanCodexHome(t, "donmai-codex-home-1", "thread-1", cwd, testHostAccount, true, env.now.Add(-time.Hour))
				env.writeOrphanCodexHome(t, "donmai-codex-home-2", "thread-2", cwd, testHostAccount, true, env.now.Add(-30*time.Minute))
			},
			wantCode: conversation.ReasonDiscoveryAmbiguous,
		},
		{
			name: "subagent-only rollout",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				home := filepath.Join(env.adoptRoot, "donmai-codex-home-sub")
				rollout := filepath.Join(home, "sessions", "2026", "12", "19", "rollout-2026-12-19T00-00-00-thread-sub.jsonl")
				if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
					t.Fatal(err)
				}
				meta := `{"type":"session_meta","payload":{"id":"thread-sub","timestamp":"2026-12-19T00:00:00Z","cwd":"` + cwd + `","source":{"subagent":{"thread_spawn":{"parent_thread_id":"p"}}}}}` + "\n"
				if err := os.WriteFile(rollout, []byte(meta), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: conversation.ReasonDiscoverySubagentOnly,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newOrphanTestEnv(t)
			d := env.newDaemon(nil)
			cwd := filepath.Join(env.worktreeRoot, "pred-1")
			tc.setup(t, env, cwd)
			putScopedTombstone(t, d, "org-a", "pred-1", true, env.now.Add(-time.Hour), nil)

			resp, status := d.ResumeSession("pred-1", ResumeRequest{OrganizationID: "org-a", Mode: "native", DryRun: true})
			if status != http.StatusConflict || !resp.Refused || !hasReason(resp.Reasons, tc.wantCode) {
				t.Fatalf("status=%d resp=%+v, want 409 with %s", status, resp, tc.wantCode)
			}
			if hasReason(resp.Reasons, conversation.ReasonStateMissing) {
				t.Errorf("reasons = %+v, must not collapse into generic state_missing", resp.Reasons)
			}
		})
	}
}

func TestOrphanDiscoveryRefusesWhenPredecessorNotProvablyDead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		setup    func(t *testing.T, env orphanTestEnv, d *Daemon, home string)
		wantCode string
	}{
		{
			name:     "no tombstone (liveness unknown)",
			setup:    func(*testing.T, orphanTestEnv, *Daemon, string) {},
			wantCode: conversation.ReasonStateMissing,
		},
		{
			name: "unreaped tombstone (GroupReaped=false)",
			setup: func(t *testing.T, env orphanTestEnv, d *Daemon, _ string) {
				putScopedTombstone(t, d, "org-a", "pred-live", false, env.now.Add(-time.Hour), nil)
			},
			wantCode: conversation.ReasonStateMissing,
		},
		{
			name: "session currently running here",
			setup: func(t *testing.T, env orphanTestEnv, d *Daemon, _ string) {
				putScopedTombstone(t, d, "org-a", "pred-live", true, env.now.Add(-time.Hour), nil)
				d.sessionDetails.Set(&SessionDetail{SessionID: "pred-live", OrganizationID: "org-a"})
			},
			wantCode: conversation.ReasonPredecessorRunning,
		},
		{
			name: "candidate home has live owner manifest",
			setup: func(t *testing.T, env orphanTestEnv, d *Daemon, home string) {
				putScopedTombstone(t, d, "org-a", "pred-live", true, env.now.Add(-time.Hour), nil)
				d.opts.conversationProcessGone = func(pid int) bool { return pid != 77777 }
				if err := os.WriteFile(filepath.Join(home, conversation.OwnerManifestFile), []byte(`{"ownerPid":77777}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: conversation.ReasonPredecessorRunning,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newOrphanTestEnv(t)
			d := env.newDaemon(nil)
			cwd := filepath.Join(env.worktreeRoot, "pred-live")
			home := env.writeOrphanCodexHome(t, "donmai-codex-home-live", "thread-live", cwd, testHostAccount, true, env.now.Add(-time.Hour))
			tc.setup(t, env, d, home)

			resp, status := d.ResumeSession("pred-live", ResumeRequest{OrganizationID: "org-a", Mode: "native", DryRun: true})
			if status != http.StatusConflict || !resp.Refused || !hasReason(resp.Reasons, tc.wantCode) {
				t.Fatalf("status=%d resp=%+v, want refused with %s", status, resp, tc.wantCode)
			}
		})
	}
}

func TestMultiOrgIsolationInPreviewAndClaim(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)

	const predID = "sess-org-a-only"
	cwd := filepath.Join(env.worktreeRoot, predID)
	home := env.writeOrphanCodexHome(t, "donmai-codex-home-orga", "thread-orga", cwd, testHostAccount, true, env.now.Add(-time.Hour))
	putScopedTombstone(t, d, "org-a", predID, true, env.now.Add(-time.Hour), &sessionshim.ResumeKey{
		CodexHome: home,
		ThreadID:  "thread-orga",
	})

	// Org A succeeds in preview (directly and via HTTP with X-Donmai-Org).
	respA, statusA := d.ResumeSession(predID, ResumeRequest{OrganizationID: "org-a", Mode: "native", DryRun: true})
	if statusA != http.StatusOK || respA.Mode != conversation.ModeNative || respA.ConversationID != "thread-orga" {
		t.Fatalf("org-a preview = (%d, %+v), want 200 native thread-orga", statusA, respA)
	}

	// Org B MUST NOT resolve or adopt Org A's session in preview or claim.
	respB, statusB := d.ResumeSession(predID, ResumeRequest{OrganizationID: "org-b", Mode: "native", DryRun: true})
	if statusB != http.StatusConflict || !respB.Refused || respB.ConversationID != "" {
		t.Fatalf("org-b preview leaked org-a session: status=%d resp=%+v", statusB, respB)
	}
	if respB.Predecessor == PredecessorEnded {
		t.Errorf("org-b preview saw org-a's tombstone liveness: %+v", respB)
	}

	// Empty org (default "local") MUST NOT see org-a's session either.
	respDefault, statusDefault := d.ResumeSession(predID, ResumeRequest{Mode: "native", DryRun: true})
	if statusDefault != http.StatusConflict || !respDefault.Refused || respDefault.ConversationID != "" {
		t.Fatalf("default-org preview leaked org-a session: status=%d resp=%+v", statusDefault, respDefault)
	}

	// Claim from Org B must refuse.
	_, err := d.admitResume(SessionSpec{
		SessionID:      "succ-b",
		OrganizationID: "org-b",
		Harness:        conversation.HarnessCodex,
		Resume:         &ResumeDirective{PredecessorSessionID: predID, Mode: "native"},
	}, &SessionDetail{SessionID: "succ-b", OrganizationID: "org-b"})
	var refusal *ResumeRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("org-b claim err = %v, want ResumeRefusal", err)
	}

	// Now Org A claims and retains with OrganizationID="org-a"; Org B still
	// cannot see the retained record via diagnostics or preview.
	if _, err := d.admitResume(SessionSpec{
		SessionID:      "succ-a",
		OrganizationID: "org-a",
		Harness:        conversation.HarnessCodex,
		Resume:         &ResumeDirective{PredecessorSessionID: predID, Mode: "native"},
	}, &SessionDetail{SessionID: "succ-a", OrganizationID: "org-a"}); err != nil {
		t.Fatalf("org-a claim failed: %v", err)
	}
	diagB, _ := d.DiagnoseConversation(predID, ConversationDiagnoseRequest{OrganizationID: "org-b", Mode: "native"})
	if diagB.EligibleNative || diagB.Discovery.ConversationID != "" {
		t.Fatalf("org-b diagnose saw org-a retained record: %+v", diagB)
	}
}

func TestAccountProofMarkerConflictAndSwitchedAccount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		setup    func(t *testing.T, env orphanTestEnv, cwd string)
		wantCode string
		wantOK   bool
	}{
		{
			name: "owner-validated donmai-account.json succeeds",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				env.writeOrphanCodexHome(t, "donmai-codex-home-ok", "thread-ok", cwd, testHostAccount, true, env.now.Add(-time.Hour))
			},
			wantOK: true,
		},
		{
			name: "missing account proof refused",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				env.writeOrphanCodexHome(t, "donmai-codex-home-none", "thread-none", cwd, "", false, env.now.Add(-time.Hour))
			},
			wantCode: conversation.ReasonCredentialUnverified,
		},
		{
			name: "conflicting marker and auth.json refused",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				home := env.writeOrphanCodexHome(t, "donmai-codex-home-conf", "thread-conf", cwd, testHostAccount, true, env.now.Add(-time.Hour))
				if err := os.WriteFile(filepath.Join(home, conversation.CodexLoginFile), codexLogin("acct-switched"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: conversation.ReasonCredentialUnverified,
		},
		{
			name: "switched host account refused in strict native",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				env.writeOrphanCodexHome(t, "donmai-codex-home-sw", "thread-sw", cwd, "acct-old", true, env.now.Add(-time.Hour))
			},
			wantCode: conversation.ReasonCredentialMismatch,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newOrphanTestEnv(t)
			d := env.newDaemon(nil)
			cwd := filepath.Join(env.worktreeRoot, "pred-acct")
			tc.setup(t, env, cwd)
			putScopedTombstone(t, d, "org-a", "pred-acct", true, env.now.Add(-time.Hour), nil)

			resp, status := d.ResumeSession("pred-acct", ResumeRequest{OrganizationID: "org-a", Mode: "native", DryRun: true})
			if tc.wantOK {
				if status != http.StatusOK || resp.Mode != conversation.ModeNative || resp.Refused {
					t.Fatalf("status=%d resp=%+v, want 200 native", status, resp)
				}
				return
			}
			if status != http.StatusConflict || !resp.Refused || !hasReason(resp.Reasons, tc.wantCode) {
				t.Fatalf("status=%d resp=%+v, want 409 %s", status, resp, tc.wantCode)
			}
		})
	}
}

func TestRecordClassificationDistinctReasons(t *testing.T) {
	t.Parallel()

	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		env := newOrphanTestEnv(t)
		d := env.newDaemon(nil)
		resp, status := d.ResumeSession("rec-absent", ResumeRequest{Mode: "native", DryRun: true})
		if status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonStateMissing) {
			t.Fatalf("absent = (%d, %+v), want state_missing", status, resp)
		}
	})

	t.Run("corrupt", func(t *testing.T) {
		t.Parallel()
		env := newOrphanTestEnv(t)
		d := env.newDaemon(nil)
		p := filepath.Join(env.convDir, "rec-corrupt", "record.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		resp, status := d.ResumeSession("rec-corrupt", ResumeRequest{Mode: "native", DryRun: true})
		if status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonStateCorrupt) || hasReason(resp.Reasons, conversation.ReasonStateMissing) {
			t.Fatalf("corrupt = (%d, %+v), want state_corrupt only", status, resp)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 is not enforced on windows or root")
		}
		env := newOrphanTestEnv(t)
		d := env.newDaemon(nil)
		p := filepath.Join(env.convDir, "rec-unreadable", "record.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"sessionId":"rec-unreadable","harness":"codex","conversationId":"t1"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

		resp, status := d.ResumeSession("rec-unreadable", ResumeRequest{Mode: "native", DryRun: true})
		if status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonStateUnreadable) || hasReason(resp.Reasons, conversation.ReasonStateMissing) {
			t.Fatalf("unreadable = (%d, %+v), want state_unreadable only", status, resp)
		}
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		env := newOrphanTestEnv(t)
		d := env.newDaemon(nil)
		c := codexConversationFixture(t)
		if _, err := d.conversationStore().Capture("rec-expired", c, env.now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.conversationStore().Finalize("rec-expired", conversation.EndStatusEnded, "done", env.now.Add(-48*time.Hour), 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		resp, status := d.ResumeSession("rec-expired", ResumeRequest{Mode: "native", DryRun: true})
		if status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonStateExpired) {
			t.Fatalf("expired = (%d, %+v), want state_expired", status, resp)
		}
	})
}

func TestSymlinkAndPathTraversalRefusedInAdopt(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)
	realHome := env.writeOrphanCodexHome(t, "donmai-codex-home-real", "thread-1", "/w/real", testHostAccount, true, env.now.Add(-time.Hour))

	// Symlinked home inside approved root must be rejected.
	linkHome := filepath.Join(env.adoptRoot, "donmai-codex-home-symlink")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	resp, status := d.ResumeSession("sym", ResumeRequest{
		Mode:   "native",
		DryRun: true,
		Adopt:  &AdoptCodexState{CodexHome: linkHome, ConversationID: "thread-1"},
	})
	if status != http.StatusConflict || !resp.Refused {
		t.Fatalf("symlinked Adopt home accepted: status=%d resp=%+v", status, resp)
	}

	// Intermediate symlink directory inside approved root must be rejected.
	outsideRoot := t.TempDir()
	outsideHome := filepath.Join(outsideRoot, "donmai-codex-home-escaped")
	if err := os.MkdirAll(filepath.Join(outsideHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	symParent := filepath.Join(env.adoptRoot, "symparent")
	if err := os.Symlink(outsideRoot, symParent); err != nil {
		t.Fatal(err)
	}
	resp, status = d.ResumeSession("symparent", ResumeRequest{
		Mode:   "native",
		DryRun: true,
		Adopt:  &AdoptCodexState{CodexHome: filepath.Join(symParent, "donmai-codex-home-escaped"), ConversationID: "thread-1"},
	})
	if status != http.StatusConflict || !resp.Refused {
		t.Fatalf("intermediate symlink Adopt home accepted: status=%d resp=%+v", status, resp)
	}

	// Path traversal segment must be rejected even if cleaned path is inside root.
	traversal := filepath.Join(env.adoptRoot, "sub") + "/../donmai-codex-home-real"
	resp, status = d.ResumeSession("trav", ResumeRequest{
		Mode:   "native",
		DryRun: true,
		Adopt:  &AdoptCodexState{CodexHome: traversal, ConversationID: "thread-1"},
	})
	if status != http.StatusConflict || !resp.Refused {
		t.Fatalf("traversal Adopt home accepted: status=%d resp=%+v", status, resp)
	}
}

func TestCandidateBindingMismatchRefusedAtClaim(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)
	cwd := filepath.Join(env.worktreeRoot, "pred-bind")
	env.writeOrphanCodexHome(t, "donmai-codex-home-bind", "thread-bind", cwd, testHostAccount, true, env.now.Add(-time.Hour))
	putScopedTombstone(t, d, "org-a", "pred-bind", true, env.now.Add(-time.Hour), nil)

	_, err := d.admitResume(SessionSpec{
		SessionID:      "succ-bind",
		OrganizationID: "org-a",
		Harness:        conversation.HarnessCodex,
		Resume: &ResumeDirective{
			PredecessorSessionID: "pred-bind",
			Mode:                 "native",
			CandidateBinding:     "sha256:stale-binding",
		},
	}, &SessionDetail{SessionID: "succ-bind", OrganizationID: "org-a"})
	var refusal *ResumeRefusal
	if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonCandidateChanged) {
		t.Fatalf("binding mismatch err = %v, want ResumeRefusal(candidate_changed)", err)
	}
}

func TestConcurrentClaimsAgainstOrphanExactlyOneWinner(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)

	const predID = "pred-race"
	cwd := filepath.Join(env.worktreeRoot, predID)
	env.writeOrphanCodexHome(t, "donmai-codex-home-race", "thread-race", cwd, testHostAccount, false, env.now.Add(-2*time.Hour))
	putScopedTombstone(t, d, "org-race", predID, true, env.now.Add(-2*time.Hour), nil)

	const claimants = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []string
	var refusedAlready int
	var otherErrs []error

	for i := range claimants {
		wg.Add(1)
		succID := "succ-race-" + string(rune('a'+i))
		go func(id string) {
			defer wg.Done()
			<-start
			detail := &SessionDetail{SessionID: id, OrganizationID: "org-race", Mode: "interactive"}
			_, err := d.admitResume(SessionSpec{
				SessionID:      id,
				OrganizationID: "org-race",
				Harness:        conversation.HarnessCodex,
				Resume:         &ResumeDirective{PredecessorSessionID: predID, Mode: "native"},
			}, detail)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winners = append(winners, id)
				return
			}
			var ref *ResumeRefusal
			if errors.As(err, &ref) && hasReason(ref.Reasons, conversation.ReasonPredecessorAlreadyResumed) {
				refusedAlready++
				return
			}
			otherErrs = append(otherErrs, err)
		}(succID)
	}
	close(start)
	wg.Wait()

	if len(winners) != 1 {
		t.Fatalf("winners = %v (count %d), refusedAlready=%d, otherErrs=%v; want exactly 1 winner", winners, len(winners), refusedAlready, otherErrs)
	}
	if refusedAlready != claimants-1 || len(otherErrs) != 0 {
		t.Fatalf("refusedAlready=%d otherErrs=%v, want %d refusals and 0 other errors", refusedAlready, otherErrs, claimants-1)
	}
	if !d.conversationStore().RetainedReadable(predID) {
		t.Fatal("retained transcript missing after concurrent claim race")
	}
	holder, ok := d.conversationStore().SuccessorOf(predID)
	if !ok || holder != winners[0] {
		t.Fatalf("SuccessorOf = (%q, %v), want %q", holder, ok, winners[0])
	}
}

func TestDaemonRestartBetweenPreviewAndClaim(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)

	const predID = "pred-restart"
	cwd := filepath.Join(env.worktreeRoot, predID)
	origEnd := env.now.Add(-5 * 24 * time.Hour)
	home := env.writeOrphanCodexHome(t, "donmai-codex-home-restart", "thread-restart", cwd, testHostAccount, false, origEnd)

	// Daemon 1: preview & diagnose only.
	d1 := env.newDaemon(nil)
	putScopedTombstone(t, d1, "org-r", predID, true, origEnd, nil)
	pre, status := d1.ResumeSession(predID, ResumeRequest{OrganizationID: "org-r", Mode: "native", DryRun: true})
	if status != http.StatusOK || pre.ConversationID != "thread-restart" || pre.CandidateBinding == "" {
		t.Fatalf("d1 preview = (%d, %+v)", status, pre)
	}
	diag, dstatus := d1.DiagnoseConversation(predID, ConversationDiagnoseRequest{OrganizationID: "org-r", Mode: "native"})
	if dstatus != http.StatusOK || !diag.EligibleNative {
		t.Fatalf("d1 diagnose = (%d, %+v)", dstatus, diag)
	}
	// Verify zero files created in ConversationDir and auth.json untouched.
	if entries, err := os.ReadDir(env.convDir); err != nil || len(entries) != 0 {
		t.Fatalf("preview/diagnose mutated ConversationDir: entries=%v err=%v", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(home, conversation.CodexLoginFile)); err != nil {
		t.Fatalf("preview/diagnose touched auth.json: %v", err)
	}

	// Daemon 2 (brand new instance simulating restart): claims using binding from d1.
	d2 := env.newDaemon(nil)
	detail := &SessionDetail{SessionID: "succ-after-restart", OrganizationID: "org-r", Mode: "interactive"}
	if _, err := d2.admitResume(SessionSpec{
		SessionID:      "succ-after-restart",
		OrganizationID: "org-r",
		Harness:        conversation.HarnessCodex,
		Resume: &ResumeDirective{
			PredecessorSessionID: predID,
			Mode:                 "native",
			ConversationID:       pre.ConversationID,
			CandidateBinding:     pre.CandidateBinding,
		},
	}, detail); err != nil {
		t.Fatalf("d2 admitResume after restart failed: %v", err)
	}
	if detail.NativeResume == nil || detail.NativeResume.ConversationID != "thread-restart" {
		t.Fatalf("d2 NativeResume = %+v, want thread-restart", detail.NativeResume)
	}
	if !d2.conversationStore().RetainedReadable(predID) {
		t.Fatal("d2 did not retain transcript at claim")
	}
}

func TestConversationDiagnoseEndpointNonMutating(t *testing.T) {
	t.Parallel()
	env := newOrphanTestEnv(t)
	d := env.newDaemon(nil)
	srv := newQuotaTestServer(t, d)

	const predID = "pred-diag"
	cwd := filepath.Join(env.worktreeRoot, predID)
	origEnd := env.now.Add(-3 * 24 * time.Hour)
	home := env.writeOrphanCodexHome(t, "donmai-codex-home-diag", "thread-diag", cwd, testHostAccount, false, origEnd)
	putScopedTombstone(t, d, "org-diag", predID, true, origEnd, nil)

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/daemon/sessions/"+predID+"/conversation/diagnose?organizationId=org-diag&mode=native", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET diagnose status = %d, want 200", resp.StatusCode)
	}
	var got ConversationDiagnoseResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.EligibleNative {
		t.Fatalf("diagnose eligibleNative = false, reasons=%+v", got.Reasons)
	}
	if got.Discovery.Status != "orphan_codex" || got.Discovery.ConversationID != "thread-diag" || got.Discovery.CandidateBinding == "" {
		t.Errorf("Discovery = %+v", got.Discovery)
	}
	if got.HistoricalIdentity.Status != "verified" || got.HistoricalIdentity.Source != "private_login_link" {
		t.Errorf("HistoricalIdentity = %+v", got.HistoricalIdentity)
	}
	if got.CurrentIdentity.Status != "verified" || got.CurrentIdentity.MatchesHistorical == nil || !*got.CurrentIdentity.MatchesHistorical {
		t.Errorf("CurrentIdentity = %+v", got.CurrentIdentity)
	}
	if got.Liveness.Status != PredecessorEnded || got.Liveness.Evidence != EvidenceShimReaped || !got.Liveness.ProvablyDead {
		t.Errorf("Liveness = %+v", got.Liveness)
	}
	if got.Retention.RecordStatus != string(conversation.RecordStateAbsent) || got.Retention.Expired {
		t.Errorf("Retention = %+v", got.Retention)
	}
	if got.Workspace.Status != "worktree_missing" || got.Workspace.WorktreeExists || got.Workspace.OriginalCwd != cwd {
		t.Errorf("Workspace = %+v", got.Workspace)
	}
	// Confirm non-mutating: ConversationDir still empty and auth.json untouched.
	if entries, err := os.ReadDir(env.convDir); err != nil || len(entries) != 0 {
		t.Fatalf("diagnose mutated ConversationDir: entries=%v err=%v", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(home, conversation.CodexLoginFile)); err != nil {
		t.Fatalf("diagnose touched auth.json: %v", err)
	}

	// Non-GET must return 405.
	postReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/daemon/sessions/"+predID+"/conversation/diagnose", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST diagnose status = %d, want 405", postResp.StatusCode)
	}
}

func TestOrphanCodexIncompleteCapRefusedAndDiagnosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		maxHomes      int
		maxRollouts   int
		setup         func(t *testing.T, env orphanTestEnv, cwd string)
		wantCapSubstr string
	}{
		{
			name:          "home_cap_refuses_and_diagnoses_incomplete",
			maxHomes:      2,
			wantCapSubstr: "home cap (2)",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				env.writeOrphanCodexHome(t, "donmai-codex-home-01", "thread-1", cwd, testHostAccount, true, env.now.Add(-time.Hour))
				env.writeOrphanCodexHome(t, "donmai-codex-home-02", "thread-o", "/w/other", testHostAccount, true, env.now.Add(-time.Hour))
				env.writeOrphanCodexHome(t, "donmai-codex-home-03", "thread-2", cwd, testHostAccount, true, env.now.Add(-time.Hour))
			},
		},
		{
			name:          "rollout_cap_refuses_and_diagnoses_incomplete",
			maxRollouts:   2,
			wantCapSubstr: "rollout-per-home cap (2)",
			setup: func(t *testing.T, env orphanTestEnv, cwd string) {
				home := env.writeOrphanCodexHome(t, "donmai-codex-home-01", "01-match", cwd, testHostAccount, true, env.now.Add(-time.Hour))
				for _, r := range []struct{ id, rcwd string }{
					{"02-other", "/w/other"},
					{"03-past", cwd},
				} {
					p := filepath.Join(home, "sessions", "2026", "12", "10", "rollout-2026-12-10T00-00-00-"+r.id+".jsonl")
					meta := `{"type":"session_meta","payload":{"id":"` + r.id + `","timestamp":"2026-12-10T00:00:00Z","cwd":"` + r.rcwd + `","source":"cli"}}` + "\n"
					if err := os.WriteFile(p, []byte(meta), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newOrphanTestEnv(t)
			d := env.newDaemon(nil)
			d.opts.conversationMaxOrphanHomes = tc.maxHomes
			d.opts.conversationMaxRolloutsPerHome = tc.maxRollouts

			const predID = "pred-cap"
			const orgID = "org-cap"
			cwd := filepath.Join(env.worktreeRoot, predID)
			tc.setup(t, env, cwd)
			putScopedTombstone(t, d, orgID, predID, true, env.now.Add(-time.Hour), nil)

			// Preview refuses strict native with discovery_incomplete.
			resp, status := d.ResumeSession(predID, ResumeRequest{OrganizationID: orgID, Mode: "native", DryRun: true})
			if status != http.StatusConflict || !resp.Refused || !hasReason(resp.Reasons, conversation.ReasonDiscoveryIncomplete) {
				t.Fatalf("preview = (%d, %+v), want 409 discovery_incomplete", status, resp)
			}
			if hasReason(resp.Reasons, conversation.ReasonStateMissing) {
				t.Errorf("preview reasons = %+v, must not collapse into state_missing", resp.Reasons)
			}

			// Claim admission also refuses with discovery_incomplete and writes nothing.
			_, err := d.admitResume(SessionSpec{
				SessionID:      "succ-cap",
				OrganizationID: orgID,
				Harness:        conversation.HarnessCodex,
				Resume:         &ResumeDirective{PredecessorSessionID: predID, Mode: "native"},
			}, &SessionDetail{SessionID: "succ-cap", OrganizationID: orgID})
			var refusal *ResumeRefusal
			if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonDiscoveryIncomplete) {
				t.Fatalf("admitResume err = %v, want ResumeRefusal(discovery_incomplete)", err)
			}
			if entries, rerr := os.ReadDir(env.convDir); rerr != nil || len(entries) != 0 {
				t.Fatalf("refused claim mutated ConversationDir: entries=%v err=%v", entries, rerr)
			}

			// Diagnostics reports incomplete naming the cap without mutating disk.
			diag, dstatus := d.DiagnoseConversation(predID, ConversationDiagnoseRequest{OrganizationID: orgID, Mode: "native"})
			if dstatus != http.StatusOK || diag.EligibleNative {
				t.Fatalf("diagnose = (%d, %+v), want 200 ineligible", dstatus, diag)
			}
			if diag.Discovery.Status != "incomplete" || diag.Discovery.Reason != conversation.ReasonDiscoveryIncomplete {
				t.Errorf("diagnose.Discovery = %+v, want status=incomplete reason=discovery_incomplete", diag.Discovery)
			}
			if !strings.Contains(diag.Discovery.Message, tc.wantCapSubstr) {
				t.Errorf("diagnose.Discovery.Message = %q, want substring %q", diag.Discovery.Message, tc.wantCapSubstr)
			}
		})
	}
}
