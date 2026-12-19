package conversation

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStoreInspectClassifiesRecordStates(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		_, state, err := store.Inspect("missing-sess", now)
		if err != nil || state != RecordStateAbsent {
			t.Fatalf("Inspect(absent) = (%q, %v), want (%q, nil)", state, err, RecordStateAbsent)
		}
	})

	t.Run("corrupt_json", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		store := NewStore(root)
		writeFile(t, filepath.Join(root, "corrupt-sess", "record.json"), "{not-valid-json")
		_, state, err := store.Inspect("corrupt-sess", now)
		if state != RecordStateCorrupt || !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("Inspect(corrupt) = (%q, %v), want (%q, ErrRecordCorrupt)", state, err, RecordStateCorrupt)
		}
	})

	t.Run("corrupt_missing_fields", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		store := NewStore(root)
		writeFile(t, filepath.Join(root, "empty-obj", "record.json"), `{}`)
		_, state, err := store.Inspect("empty-obj", now)
		if state != RecordStateCorrupt || !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("Inspect(empty obj) = (%q, %v), want (%q, ErrRecordCorrupt)", state, err, RecordStateCorrupt)
		}
	})

	t.Run("unreadable_symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		store := NewStore(root)
		target := filepath.Join(t.TempDir(), "other.json")
		writeFile(t, target, `{"sessionId":"sym","harness":"codex","conversationId":"t1"}`)
		dir := filepath.Join(root, "sym-sess")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "record.json")); err != nil {
			t.Fatal(err)
		}
		_, state, err := store.Inspect("sym-sess", now)
		if state != RecordStateUnreadable || !errors.Is(err, ErrRecordUnreadable) {
			t.Fatalf("Inspect(symlink) = (%q, %v), want (%q, ErrRecordUnreadable)", state, err, RecordStateUnreadable)
		}
	})

	t.Run("unreadable_chmod", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 is not enforced on windows or root")
		}
		root := t.TempDir()
		store := NewStore(root)
		path := filepath.Join(root, "unreadable-sess", "record.json")
		writeFile(t, path, `{"sessionId":"unreadable-sess","harness":"codex","conversationId":"t1"}`)
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		_, state, err := store.Inspect("unreadable-sess", now)
		if state != RecordStateUnreadable || !errors.Is(err, ErrRecordUnreadable) {
			t.Fatalf("Inspect(chmod 0000) = (%q, %v), want (%q, ErrRecordUnreadable)", state, err, RecordStateUnreadable)
		}
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		c := codexFixture(t)
		if _, err := store.Capture("exp-sess", c, now.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Finalize("exp-sess", EndStatusEnded, "done", now.Add(-48*time.Hour), 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		_, state, err := store.Inspect("exp-sess", now)
		if err != nil || state != RecordStateExpired {
			t.Fatalf("Inspect(expired) = (%q, %v), want (%q, nil)", state, err, RecordStateExpired)
		}
	})

	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		c := codexFixture(t)
		if _, err := store.Capture("ok-sess", c, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Finalize("ok-sess", EndStatusEnded, "done", now.Add(-time.Hour), 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		_, state, err := store.Inspect("ok-sess", now)
		if err != nil || state != RecordStateValid {
			t.Fatalf("Inspect(valid) = (%q, %v), want (%q, nil)", state, err, RecordStateValid)
		}
	})
}

func TestFinalizeDoesNotDeleteCredentialsWhenCopyFails(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0000 is not enforced on windows or root")
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	store := NewStore(t.TempDir())
	c := codexFixture(t)
	rollout := filepath.Join(c.StatePath, "sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl")
	if err := os.Chmod(rollout, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rollout, 0o600) })

	if _, err := store.Capture("fail-copy", c, now); err != nil {
		t.Fatal(err)
	}
	rec, found, err := store.Finalize("fail-copy", EndStatusEnded, "done", now, 24*time.Hour)
	if !found || err == nil {
		t.Fatalf("Finalize with unreadable rollout: found=%v err=%v, want copy error", found, err)
	}
	if rec.Ended() {
		t.Fatalf("Finalize sealed record despite copy failure: %+v", rec)
	}
	if !exists(filepath.Join(c.StatePath, CodexLoginFile)) {
		t.Fatal("Finalize deleted auth.json even though copying conversation files failed")
	}
	// Restore readability and confirm retry succeeds cleanly.
	if err := os.Chmod(rollout, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, found, err = store.Finalize("fail-copy", EndStatusEnded, "done", now, 24*time.Hour)
	if err != nil || !found || !rec.Ended() || !rec.Retained {
		t.Fatalf("retry Finalize failed: rec=%+v found=%v err=%v", rec, found, err)
	}
	if exists(filepath.Join(c.StatePath, CodexLoginFile)) {
		t.Fatal("auth.json survived successful Finalize retry")
	}
}

func TestFinalizeWithPreservesOriginalEndTimeAndStricterExpiry(t *testing.T) {
	t.Parallel()
	origEnd := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stricter := origEnd.Add(5 * 24 * time.Hour)

	store := NewStore(t.TempDir())
	c := codexFixture(t)
	if _, err := store.Capture("orig-end", c, origEnd); err != nil {
		t.Fatal(err)
	}
	rec, found, err := store.FinalizeWith("orig-end", FinalizeOptions{
		Status:      EndStatusEnded,
		Reason:      "adopted",
		EndedAt:     origEnd,
		Retention:   30 * 24 * time.Hour,
		RetainUntil: stricter,
	})
	if err != nil || !found {
		t.Fatalf("FinalizeWith: found=%v err=%v", found, err)
	}
	if rec.EndedAt == nil || !rec.EndedAt.Equal(origEnd) {
		t.Fatalf("EndedAt = %v, want %v", rec.EndedAt, origEnd)
	}
	if rec.RetainUntil == nil || !rec.RetainUntil.Equal(stricter) {
		t.Fatalf("RetainUntil = %v, want stricter %v", rec.RetainUntil, stricter)
	}
}

func TestDiscoverCodexOrphan(t *testing.T) {
	t.Parallel()

	t.Run("unique_match_with_deleted_worktree", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wtRoot := filepath.Join(t.TempDir(), "worktrees")
		if err := os.MkdirAll(wtRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		deletedCwd := filepath.Join(wtRoot, "sess-uuid-1")
		home := filepath.Join(root, "donmai-codex-home-1")
		writeRollout(t, home, "thread-1", sessionMeta("thread-1", "2026-12-10T00:00:00Z", deletedCwd, `"cli"`))
		writeCodexAuth(t, home, "acct-1", "user-1")
		if _, err := RecordHomeAccount(home); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(home, CodexLoginFile)); err != nil {
			t.Fatal(err)
		}

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-uuid-1",
			Roots:         []string{root},
			WorktreeRoot:  wtRoot,
			WorktreePaths: []string{deletedCwd},
		})
		if res.Status != CodexDiscoveryUnique || res.Candidate == nil {
			t.Fatalf("DiscoverCodexOrphan = %+v, want unique candidate", res)
		}
		if res.Candidate.ConversationID != "thread-1" {
			t.Errorf("ConversationID = %q, want thread-1", res.Candidate.ConversationID)
		}
		if res.Candidate.Binding == "" {
			t.Error("Binding is empty")
		}
		if res.Candidate.AccountProof.Status != AccountProofVerified || res.Candidate.AccountProof.Source != "account_marker" {
			t.Errorf("AccountProof = %+v, want verified account_marker", res.Candidate.AccountProof)
		}
	})

	t.Run("ambiguous_two_top_level_matches_refused", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		cwd := filepath.Join(t.TempDir(), "worktrees", "sess-ambig")
		h1 := filepath.Join(root, "donmai-codex-home-a")
		h2 := filepath.Join(root, "donmai-codex-home-b")
		writeRollout(t, h1, "thread-a", sessionMeta("thread-a", "2026-12-10T00:00:00Z", cwd, `"cli"`))
		writeRollout(t, h2, "thread-b", sessionMeta("thread-b", "2026-12-11T00:00:00Z", cwd, `"cli"`))

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-ambig",
			Roots:         []string{root},
			WorktreePaths: []string{cwd},
		})
		if res.Status != CodexDiscoveryAmbiguous || res.TopLevelMatches != 2 {
			t.Fatalf("DiscoverCodexOrphan = %+v, want ambiguous with 2 matches", res)
		}
	})

	t.Run("subagent_only_refused", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		cwd := filepath.Join(t.TempDir(), "worktrees", "sess-sub")
		h := filepath.Join(root, "donmai-codex-home-sub")
		writeRollout(t, h, "thread-sub", sessionMeta("thread-sub", "2026-12-10T00:00:00Z", cwd, `{"subagent":{"thread_spawn":{"parent_thread_id":"p1"}}}`))

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-sub",
			Roots:         []string{root},
			WorktreePaths: []string{cwd},
		})
		if res.Status != CodexDiscoverySubagentOnly || res.SubagentMatches != 1 {
			t.Fatalf("DiscoverCodexOrphan = %+v, want subagent_only", res)
		}
	})

	t.Run("giant_first_line_bounded_safely", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		cwd := filepath.Join(t.TempDir(), "worktrees", "sess-giant")
		h := filepath.Join(root, "donmai-codex-home-giant")
		huge := `{"type":"session_meta","payload":{"id":"thread-giant","cwd":"` + cwd + `","pad":"` + strings.Repeat("a", maxSessionMetaLineBytes+4096) + `"}}`
		writeRollout(t, h, "thread-giant", huge)

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-giant",
			Roots:         []string{root},
			WorktreePaths: []string{cwd},
		})
		if res.Status != CodexDiscoveryNotFound {
			t.Fatalf("giant first line should be rejected safely; got %+v", res)
		}
	})

	t.Run("ignores_non_private_home_and_rejects_symlinks", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		outside := t.TempDir()
		cwd := filepath.Join(t.TempDir(), "worktrees", "sess-sym")

		// Non-private directory under root is ignored.
		ambient := filepath.Join(root, "other-codex-dir")
		writeRollout(t, ambient, "thread-ambient", sessionMeta("thread-ambient", "2026-12-10T00:00:00Z", cwd, `"cli"`))

		// Symlinked private home pointing outside root is rejected.
		outsideHome := filepath.Join(outside, "donmai-codex-home-out")
		writeRollout(t, outsideHome, "thread-out", sessionMeta("thread-out", "2026-12-10T00:00:00Z", cwd, `"cli"`))
		if err := os.Symlink(outsideHome, filepath.Join(root, "donmai-codex-home-link")); err != nil {
			t.Fatal(err)
		}

		// Real private home containing a symlinked rollout is rejected.
		realHome := filepath.Join(root, "donmai-codex-home-real")
		sessDir := filepath.Join(realHome, "sessions", "2026", "12", "10")
		if err := os.MkdirAll(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		extRollout := filepath.Join(outside, "ext.jsonl")
		writeFile(t, extRollout, sessionMeta("thread-sym", "2026-12-10T00:00:00Z", cwd, `"cli"`)+"\n")
		if err := os.Symlink(extRollout, filepath.Join(sessDir, "rollout-2026-12-10T00-00-00-thread-sym.jsonl")); err != nil {
			t.Fatal(err)
		}

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-sym",
			Roots:         []string{root},
			WorktreePaths: []string{cwd},
		})
		if res.Status != CodexDiscoveryNotFound {
			t.Fatalf("expected not_found when only ambient/symlinked candidates exist; got %+v", res)
		}
	})

	t.Run("live_owner_manifest_refused", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		cwd := filepath.Join(t.TempDir(), "worktrees", "sess-live")
		h := filepath.Join(root, "donmai-codex-home-live")
		writeRollout(t, h, "thread-live", sessionMeta("thread-live", "2026-12-10T00:00:00Z", cwd, `"cli"`))
		writeFile(t, filepath.Join(h, OwnerManifestFile), `{"ownerPid":99999}`)

		res := DiscoverCodexOrphan(CodexOrphanQuery{
			SessionID:     "sess-live",
			Roots:         []string{root},
			WorktreePaths: []string{cwd},
			OwnerAlive:    func(pid int, _, _ int64, _ string) bool { return pid == 99999 },
		})
		if res.Status != CodexDiscoveryLiveOwner {
			t.Fatalf("DiscoverCodexOrphan(live owner) = %+v, want live_owner", res)
		}
	})
}

func TestVerifyPrivateCodexHomeCredential(t *testing.T) {
	t.Parallel()

	t.Run("marker_only_verified", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "donmai-codex-home-m")
		writeCodexAuth(t, home, "acct-a", "user-a")
		want := LoginFileCredential(HarnessCodex, filepath.Join(home, CodexLoginFile))
		if _, err := RecordHomeAccount(home); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(home, CodexLoginFile)); err != nil {
			t.Fatal(err)
		}
		got := VerifyPrivateCodexHomeCredential(home)
		if got.Status != AccountProofVerified || got.Source != "account_marker" || got.Credential != want {
			t.Fatalf("Verify = %+v, want verified %+v", got, want)
		}
	})

	t.Run("conflicting_marker_and_auth_rejected", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "donmai-codex-home-conflict")
		writeCodexAuth(t, home, "acct-a", "user-a")
		if _, err := RecordHomeAccount(home); err != nil {
			t.Fatal(err)
		}
		// Overwrite auth.json with a different account.
		writeCodexAuth(t, home, "acct-b", "user-b")
		got := VerifyPrivateCodexHomeCredential(home)
		if got.Status != AccountProofConflict || got.Credential.Known() {
			t.Fatalf("Verify(conflict) = %+v, want conflict with unknown credential", got)
		}
	})

	t.Run("symlinked_marker_rejected", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "donmai-codex-home-symmarker")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		ext := filepath.Join(t.TempDir(), "ext-account.json")
		writeFile(t, ext, `{"kind":"host-login","fingerprint":"deadbeefdeadbeefdeadbeefdeadbeef"}`)
		if err := os.Symlink(ext, filepath.Join(home, AccountRecordFile)); err != nil {
			t.Fatal(err)
		}
		got := VerifyPrivateCodexHomeCredential(home)
		if got.Status != AccountProofUntrusted || got.Credential.Known() {
			t.Fatalf("Verify(symlink marker) = %+v, want untrusted", got)
		}
	})

	t.Run("world_readable_marker_rejected", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("unix permissions not enforced on windows")
		}
		home := filepath.Join(t.TempDir(), "donmai-codex-home-perm")
		writeCodexAuth(t, home, "acct-a", "user-a")
		if _, err := RecordHomeAccount(home); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(home, CodexLoginFile)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(home, AccountRecordFile), 0o644); err != nil { //nolint:gosec // G302: intentionally testing refusal of group/world-readable marker permissions.
			t.Fatal(err)
		}
		got := VerifyPrivateCodexHomeCredential(home)
		if got.Status != AccountProofUntrusted || got.Credential.Known() {
			t.Fatalf("Verify(0644 marker) = %+v, want untrusted", got)
		}
	})
}

func TestDiscoverCodexOrphanCapTruncation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		setup           func(t *testing.T, root, cwd string)
		maxHomes        int
		maxRollouts     int
		wantStatus      CodexDiscoveryStatus
		wantTruncated   bool
		wantTruncatedBy string
		wantReasonSub   string
	}{
		{
			name: "home cap hit with 1 match before cap and 1 past cap returns incomplete",
			setup: func(t *testing.T, root, cwd string) {
				writeRollout(t, filepath.Join(root, "donmai-codex-home-01"), "thread-1", sessionMeta("thread-1", "2026-12-10T00:00:00Z", cwd, `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-02"), "thread-other", sessionMeta("thread-other", "2026-12-10T00:00:00Z", "/w/other", `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-03"), "thread-2", sessionMeta("thread-2", "2026-12-10T00:00:00Z", cwd, `"cli"`))
			},
			maxHomes:        2,
			wantStatus:      CodexDiscoveryIncomplete,
			wantTruncated:   true,
			wantTruncatedBy: "home_cap",
			wantReasonSub:   "home cap (2)",
		},
		{
			name: "home cap hit with 0 matches before cap and 1 past cap returns incomplete",
			setup: func(t *testing.T, root, cwd string) {
				writeRollout(t, filepath.Join(root, "donmai-codex-home-01"), "thread-o1", sessionMeta("thread-o1", "2026-12-10T00:00:00Z", "/w/other1", `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-02"), "thread-o2", sessionMeta("thread-o2", "2026-12-10T00:00:00Z", "/w/other2", `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-03"), "thread-target", sessionMeta("thread-target", "2026-12-10T00:00:00Z", cwd, `"cli"`))
			},
			maxHomes:        2,
			wantStatus:      CodexDiscoveryIncomplete,
			wantTruncated:   true,
			wantTruncatedBy: "home_cap",
			wantReasonSub:   "home cap (2)",
		},
		{
			name: "exact at home cap with 1 match is not truncated",
			setup: func(t *testing.T, root, cwd string) {
				writeRollout(t, filepath.Join(root, "donmai-codex-home-01"), "thread-1", sessionMeta("thread-1", "2026-12-10T00:00:00Z", cwd, `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-02"), "thread-other", sessionMeta("thread-other", "2026-12-10T00:00:00Z", "/w/other", `"cli"`))
			},
			maxHomes:      2,
			wantStatus:    CodexDiscoveryUnique,
			wantTruncated: false,
		},
		{
			name: "exact at home cap with 0 matches is not truncated",
			setup: func(t *testing.T, root, _ string) {
				writeRollout(t, filepath.Join(root, "donmai-codex-home-01"), "thread-o1", sessionMeta("thread-o1", "2026-12-10T00:00:00Z", "/w/other1", `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-02"), "thread-o2", sessionMeta("thread-o2", "2026-12-10T00:00:00Z", "/w/other2", `"cli"`))
			},
			maxHomes:      2,
			wantStatus:    CodexDiscoveryNotFound,
			wantTruncated: false,
		},
		{
			name: "rollout cap hit with 1 match before cap and 1 past cap returns incomplete",
			setup: func(t *testing.T, root, cwd string) {
				h := filepath.Join(root, "donmai-codex-home-01")
				writeRollout(t, h, "01-match", sessionMeta("01-match", "2026-12-10T00:00:00Z", cwd, `"cli"`))
				writeRollout(t, h, "02-other", sessionMeta("02-other", "2026-12-10T00:01:00Z", "/w/other", `"cli"`))
				writeRollout(t, h, "03-past", sessionMeta("03-past", "2026-12-10T00:02:00Z", cwd, `"cli"`))
			},
			maxRollouts:     2,
			wantStatus:      CodexDiscoveryIncomplete,
			wantTruncated:   true,
			wantTruncatedBy: "rollout_cap",
			wantReasonSub:   "rollout-per-home cap (2)",
		},
		{
			name: "rollout cap hit with 0 matches before cap and 1 past cap returns incomplete",
			setup: func(t *testing.T, root, cwd string) {
				h := filepath.Join(root, "donmai-codex-home-01")
				writeRollout(t, h, "01-other", sessionMeta("01-other", "2026-12-10T00:00:00Z", "/w/other1", `"cli"`))
				writeRollout(t, h, "02-other", sessionMeta("02-other", "2026-12-10T00:01:00Z", "/w/other2", `"cli"`))
				writeRollout(t, h, "03-target", sessionMeta("03-target", "2026-12-10T00:02:00Z", cwd, `"cli"`))
			},
			maxRollouts:     2,
			wantStatus:      CodexDiscoveryIncomplete,
			wantTruncated:   true,
			wantTruncatedBy: "rollout_cap",
			wantReasonSub:   "rollout-per-home cap (2)",
		},
		{
			name: "exact at rollout cap with 1 match is not truncated",
			setup: func(t *testing.T, root, cwd string) {
				h := filepath.Join(root, "donmai-codex-home-01")
				writeRollout(t, h, "01-match", sessionMeta("01-match", "2026-12-10T00:00:00Z", cwd, `"cli"`))
				writeRollout(t, h, "02-other", sessionMeta("02-other", "2026-12-10T00:01:00Z", "/w/other", `"cli"`))
			},
			maxRollouts:   2,
			wantStatus:    CodexDiscoveryUnique,
			wantTruncated: false,
		},
		{
			name: "exact at rollout cap with 0 matches is not truncated",
			setup: func(t *testing.T, root, _ string) {
				h := filepath.Join(root, "donmai-codex-home-01")
				writeRollout(t, h, "01-other", sessionMeta("01-other", "2026-12-10T00:00:00Z", "/w/other1", `"cli"`))
				writeRollout(t, h, "02-other", sessionMeta("02-other", "2026-12-10T00:01:00Z", "/w/other2", `"cli"`))
			},
			maxRollouts:   2,
			wantStatus:    CodexDiscoveryNotFound,
			wantTruncated: false,
		},
		{
			name: "ambiguity already established before cap still returns ambiguous",
			setup: func(t *testing.T, root, cwd string) {
				writeRollout(t, filepath.Join(root, "donmai-codex-home-01"), "thread-1", sessionMeta("thread-1", "2026-12-10T00:00:00Z", cwd, `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-02"), "thread-2", sessionMeta("thread-2", "2026-12-10T00:01:00Z", cwd, `"cli"`))
				writeRollout(t, filepath.Join(root, "donmai-codex-home-03"), "thread-3", sessionMeta("thread-3", "2026-12-10T00:02:00Z", cwd, `"cli"`))
			},
			maxHomes:        2,
			wantStatus:      CodexDiscoveryAmbiguous,
			wantTruncated:   true,
			wantTruncatedBy: "home_cap",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			cwd := filepath.Join(t.TempDir(), "worktrees", "sess-cap")
			tc.setup(t, root, cwd)

			res := DiscoverCodexOrphan(CodexOrphanQuery{
				SessionID:          "sess-cap",
				Roots:              []string{root},
				WorktreePaths:      []string{cwd},
				MaxHomes:           tc.maxHomes,
				MaxRolloutsPerHome: tc.maxRollouts,
			})
			if res.Status != tc.wantStatus {
				t.Fatalf("Status = %q, want %q (res=%+v)", res.Status, tc.wantStatus, res)
			}
			if res.Truncated != tc.wantTruncated {
				t.Errorf("Truncated = %v, want %v", res.Truncated, tc.wantTruncated)
			}
			if tc.wantTruncatedBy != "" && res.TruncatedBy != tc.wantTruncatedBy {
				t.Errorf("TruncatedBy = %q, want %q", res.TruncatedBy, tc.wantTruncatedBy)
			}
			if tc.wantReasonSub != "" && !strings.Contains(res.Reason, tc.wantReasonSub) {
				t.Errorf("Reason = %q, want substring %q", res.Reason, tc.wantReasonSub)
			}
			if tc.wantStatus == CodexDiscoveryIncomplete && res.Candidate != nil {
				t.Errorf("incomplete result must not return a candidate: %+v", res.Candidate)
			}
		})
	}
}
