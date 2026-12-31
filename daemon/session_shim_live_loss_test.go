//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

var quickReadoption = SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond}

// TestLiveShimIsTakenBackAfterAnyConnectionLoss pins that a connection which
// ends for a reason nobody foresaw is no verdict on the shim. The second loss
// follows the first at once, and each is reported twice at the same time.
func TestLiveShimIsTakenBackAfterAnyConnectionLoss(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
	for loss := 1; loss <= 2; loss++ {
		entry, err := f.daemon.adoptedShimEntry(f.id.OrgID, f.id.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		lost := entry.controller
		_ = lost.Close()
		var reports sync.WaitGroup
		for range 2 {
			reports.Go(func() {
				f.daemon.releaseShimIfLive(f.id, lost, classifyShimStreamEnd(shimStreamEnded, lost.StreamEndCause()))
			})
		}
		reports.Wait()
		requireReplacement(t, f, lost)
		if adoptions, _ := f.snapshot(); adoptions != loss {
			t.Fatalf("%d adoptions after loss %d, want one for each loss", adoptions, loss)
		}
	}
}

// TestShimWithAnotherOwnerIsNotTakenBack pins the exception for a second owner.
func TestShimWithAnotherOwnerIsNotTakenBack(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
	second, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{
		Registry: f.registry, ControllerID: "another-daemon", DialTimeout: readoptionGuard,
	})
	if err != nil || len(second.Adopted) != 1 {
		t.Fatalf("second Adopt = %+v, %v", second, err)
	}
	owner := second.Adopted[0]
	t.Cleanup(func() { _ = owner.Close() })
	<-f.controller.Done() // the shim hangs up on the first controller

	f.daemon.releaseShimIfLive(f.id, f.controller, shimStreamEnded)

	if adoptions, _ := f.snapshot(); adoptions != 0 {
		t.Errorf("the session was adopted %d times over its new owner", adoptions)
	}
	if owner.Closed() {
		t.Error("the new owner lost its connection")
	}
	if adopted := f.daemon.AdoptedSessionShims(); len(adopted) != 0 {
		t.Errorf("still published as adopted: %v", adopted)
	}
}

// lookAgain is well inside the time shimDropRecovers looks.
const lookAgain = 200 * time.Millisecond

func processReadsAsGone(f *readoptFixture) {
	f.daemon.shims.mu.Lock()
	defer f.daemon.shims.mu.Unlock()
	f.daemon.shims.absenceLiveness = func(sessionshim.ProcessIdentity) (bool, error) { return false, nil }
}

func useSocket(t *testing.T, f *readoptFixture, path string) {
	t.Helper()
	record, err := f.registry.Get(f.id)
	if err != nil {
		t.Fatal(err)
	}
	record.SocketPath, record.SocketDevice, record.SocketInode = path, 0, 0
	if err := f.registry.Put(record); err != nil {
		t.Fatal(err)
	}
}

func listenUnix(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func closeSocketPath(t *testing.T, f *readoptFixture) {
	t.Helper()
	useSocket(t, f, f.dir+"/nobody.sock")
}

func endSession(t *testing.T, f *readoptFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	if err := f.shim.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
}

// unreadableFor gives the session's record a mode the registry refuses to read.
func unreadableFor(t *testing.T, f *readoptFixture, limit time.Duration) {
	t.Helper()
	path := filepath.Join(f.registry.Dir(), f.id.RecordName())
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // the unsafe mode is the point
		t.Fatal(err)
	}
	restore := time.AfterFunc(limit, func() { _ = os.Chmod(path, sessionshim.RecordFileMode) })
	t.Cleanup(func() { restore.Stop() })
}

// TestShimStandingNeedsASuccessfulRead pins that an unreadable registry never
// says that a session is over.
func TestShimStandingNeedsASuccessfulRead(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
	hello := f.controller.Hello()
	key := shimIncarnation{identity: f.id, shimID: hello.ShimID, processEpoch: hello.ProcessEpoch}
	check := func(what string, wantOver, wantErr bool) {
		t.Helper()
		if _, over, err := sessionShimStanding(f.registry, key); over != wantOver || (err != nil) != wantErr {
			t.Errorf("%s: over = %v, err = %v, want over %v, an error %v", what, over, err, wantOver, wantErr)
		}
		if live := sessionShimIncarnationStillLive(f.registry, f.id, hello.ShimID, hello.ProcessEpoch); live == wantOver {
			t.Errorf("%s: still live = %v", what, live)
		}
	}
	check("a live session", false, false)

	dir := f.registry.Dir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // the unsafe mode is the point
		t.Fatal(err)
	}
	check("a directory that cannot be read", false, true)
	if err := os.Chmod(dir, sessionshim.RegistryDirMode); err != nil {
		t.Fatal(err)
	}

	unreadableFor(t, f, time.Hour)
	check("a record that cannot be read", false, true)

	endSession(t, f)
	check("an ended session", true, false)
}

// TestLiveShimIsTakenBackThroughAnUnreadableRegistry pins the same for a whole
// recovery: the record cannot be read when the connection ends.
func TestLiveShimIsTakenBackThroughAnUnreadableRegistry(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
	unreadableFor(t, f, lookAgain)
	f.daemon.releaseShimIfLive(f.id, f.controller, shimStreamEnded)
	requireReplacement(t, f, f.controller)
}

// TestEndedShimIsReleasedAtTheFirstLook pins that waiting is only for what is
// not known: a proven end does not take the time for a look without an answer.
func TestEndedShimIsReleasedAtTheFirstLook(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*testing.T, *readoptFixture){
		"ended": endSession,
		"process gone": func(t *testing.T, f *readoptFixture) {
			processReadsAsGone(f)
			closeSocketPath(t, f)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
			prepare(t, f)
			// A busy host can stall one of them.
			for range 5 {
				start := time.Now()
				if f.daemon.shimDropRecovers(f.id, f.controller) {
					t.Fatal("a session with a proven end is tried again")
				}
				if time.Since(start) < shimDropSettle {
					return
				}
			}
			t.Errorf("each of five looks took longer than %s", shimDropSettle)
		})
	}
}

// TestShimDropRecoversUnlessTheEndIsProven covers the answers that need no
// connection to a second controller.
func TestShimDropRecoversUnlessTheEndIsProven(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, f *readoptFixture)
		want    bool
	}{
		{name: "the shim answers", prepare: func(*testing.T, *readoptFixture) {}, want: true},
		{name: "the shim does not answer", want: true, prepare: closeSocketPath},
		{name: "the process is gone", prepare: func(t *testing.T, f *readoptFixture) {
			processReadsAsGone(f)
			closeSocketPath(t, f)
		}},
		{name: "the process is gone and left its socket", prepare: func(t *testing.T, f *readoptFixture) {
			processReadsAsGone(f)
			left := listenUnix(t, f.dir+"/left.sock")
			left.SetUnlinkOnClose(false)
			_ = left.Close()
			useSocket(t, f, left.Addr().String())
		}},
		{name: "the process reads as gone, but the shim answers", want: true, prepare: func(_ *testing.T, f *readoptFixture) {
			processReadsAsGone(f)
		}},
		{name: "the process reads as gone, but its socket is open", want: true, prepare: func(t *testing.T, f *readoptFixture) {
			processReadsAsGone(f)
			silent := listenUnix(t, f.dir+"/silent.sock")
			useSocket(t, f, silent.Addr().String())
		}},
		{name: "the session has ended", prepare: endSession},
		{name: "the record cannot be read for a moment", want: true, prepare: func(t *testing.T, f *readoptFixture) {
			unreadableFor(t, f, lookAgain)
		}},
		{name: "the record cannot be read at all", want: true, prepare: func(t *testing.T, f *readoptFixture) {
			unreadableFor(t, f, time.Hour)
		}},
		{name: "the record is withdrawn, and another one cannot be read", prepare: func(t *testing.T, f *readoptFixture) {
			other := sessionshim.Identity{OrgID: f.id.OrgID, SessionID: "another"}
			if err := os.WriteFile(filepath.Join(f.registry.Dir(), other.RecordName()), []byte("{"), sessionshim.RecordFileMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(f.registry.Dir(), f.id.RecordName())); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: quickReadoption})
			tc.prepare(t, f)
			if got := f.daemon.shimDropRecovers(f.id, f.controller); got != tc.want {
				t.Errorf("shimDropRecovers = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSessionOutlivesADroppedConnection drops the connection to a real shim
// process and pins that the session still answers once the time in which the shim
// would have ended it is over.
func TestSessionOutlivesADroppedConnection(t *testing.T) {
	f := newShimSpawnFixture(t)
	f.stopShimTime()
	f.daemon.spawner.opts.ShimOwns = f.daemon.shimOwnsSession
	spec := f.interactiveSpec("sess-dropped-connection")
	if _, err := f.daemon.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("AcceptWork: %v", err)
	}
	id := f.identity(spec.SessionID)
	f.exchange(t, id, "before")
	entry, err := f.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	_ = entry.controller.Close()

	waitFor(t, readoptionGuard, "the session on a new connection", func() bool {
		now, err := f.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
		return err == nil && now.controller != entry.controller
	})
	f.passShimTime(t, 2*f.daemon.opts.SessionShim.Orphan.Deadline)
	f.exchange(t, id, "after")
	if now, err := f.daemon.adoptedShimEntry(id.OrgID, id.SessionID); err != nil || now.shimID != entry.shimID || now.controller == entry.controller {
		t.Errorf("adopted entry = %+v, %v, want the same shim on a new connection", now, err)
	}
}
