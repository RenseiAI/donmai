package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// letNextSessionGoAhead gives the turn to the next session although the one that
// has it is not done, so that a test can let two of them overlap. In production
// that happens when a session cannot wait longer for its turn.
func letNextSessionGoAhead(d *Daemon) {
	turns := &d.shims.turns
	turns.mu.Lock()
	defer turns.mu.Unlock()
	turns.taken = false
	turns.callNextLocked()
}

func TestSessionShimTurnOrder(t *testing.T) {
	t.Parallel()
	var turns sessionShimTurns
	places := map[string]sessionShimTurnPlace{}
	for _, name := range []string{"reconnect 1", "reconnect 2", "gone", "reconnect 3", "reconnect 4", "launch 1", "launch 2", "launch 3"} {
		places[name] = turns.join(name[0] == 'l')
	}
	has := func(name string) bool {
		select {
		case <-places[name].came:
			return true
		default:
			return false
		}
	}
	places["gone"].leave()
	waiting := []string{"reconnect 1", "launch 1", "reconnect 2", "launch 2", "reconnect 3", "launch 3", "reconnect 4"}
	for i, name := range waiting {
		for j, other := range waiting[i:] {
			if got, want := has(other), j == 0; got != want {
				t.Fatalf("turn %d is for %s: %s has it = %v", i+1, name, other, got)
			}
		}
		// Twice, as a session does whose batch is committed.
		places[name].leave()
		places[name].leave()
	}
	if turns.taken {
		t.Fatal("the turn was not given back")
	}
}

func TestTakeSessionShimTurn(t *testing.T) {
	t.Parallel()
	id := sessionshim.Identity{OrgID: "org", SessionID: "session"}
	over := func(d sessionShimReadoptionDisposition) func() (sessionShimReadoptionDisposition, bool) {
		return func() (sessionShimReadoptionDisposition, bool) { return d, true }
	}
	for _, tc := range []struct {
		name string
		// held is how long another session keeps the turn.
		held, cancelled, wantWait time.Duration
		wait                      sessionShimTurnWait
		wantTurn                  bool
		wantOver                  sessionShimReadoptionDisposition
		wantErr                   error
	}{
		{name: "a free turn without time to wait", wantTurn: true},
		{name: "a turn that comes in time", held: time.Second, wait: sessionShimTurnWait{limit: 2 * time.Second}, wantWait: time.Second, wantTurn: true},
		{name: "a turn that comes too late", held: time.Hour, wait: sessionShimTurnWait{limit: 2 * time.Second}, wantWait: 2 * time.Second},
		{name: "a turn without a limit", held: time.Hour, wait: sessionShimTurnUnlimited, wantWait: time.Hour, wantTurn: true},
		{name: "a session that waits on at the limit", held: 5 * time.Second, wait: sessionShimTurnWait{
			limit: 2 * time.Second, atLimit: func() (time.Duration, sessionShimReadoptionDisposition, bool) { return 2 * time.Second, 0, false },
		}, wantWait: 5 * time.Second, wantTurn: true},
		{name: "a session that ends at the limit", held: 5 * time.Second, wait: sessionShimTurnWait{
			limit: 2 * time.Second, atLimit: func() (time.Duration, sessionShimReadoptionDisposition, bool) { return 0, readoptionLineageGone, true },
		}, wantWait: 2 * time.Second, wantOver: readoptionLineageGone},
		{name: "a session released during the wait", held: time.Second, wait: sessionShimTurnWait{
			limit: 2 * time.Second, afterWait: over(readoptionLineageGone),
		}, wantWait: time.Second, wantOver: readoptionLineageGone},
		{name: "a stop of the daemon", held: 5 * time.Second, cancelled: time.Second, wait: sessionShimTurnUnlimited, wantWait: time.Second, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &Daemon{shims: newSessionShimState()}
				if tc.held > 0 {
					time.AfterFunc(tc.held, d.shims.turns.join(false).leave)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.cancelled > 0 {
					time.AfterFunc(tc.cancelled, cancel)
				}
				began := time.Now()
				turn, err := d.takeSessionShimTurn(ctx, id, false, tc.wait)
				if got := time.Since(began); got != tc.wantWait {
					t.Errorf("waited %s, want %s", got, tc.wantWait)
				}
				ended := (*sessionShimTurnOver)(nil)
				switch {
				case tc.wantOver != 0:
					if !errors.As(err, &ended) || ended.disposition != tc.wantOver {
						t.Errorf("error = %v, want disposition %d", err, tc.wantOver)
					}
				case !errors.Is(err, tc.wantErr):
					t.Errorf("error = %v, want %v", err, tc.wantErr)
				}
				time.Sleep(2 * time.Hour)
				d.shims.turns.mu.Lock()
				taken := d.shims.turns.taken
				d.shims.turns.mu.Unlock()
				if taken != tc.wantTurn {
					t.Errorf("has the turn = %v, want %v", taken, tc.wantTurn)
				}
				turn.end()
				if d.shims.turns.taken || len(d.shims.turns.reconnects) != 0 {
					t.Error("the queue is not empty at the end")
				}
			})
		})
	}
}

// turnAuthority refuses a batch while another session has an open preparation, as
// a control plane does that wants every session of the host in each batch.
type turnAuthority struct {
	mu      sync.Mutex
	open    map[sessionshim.Identity]bool
	refused int
	// adopted is set from an adoption until the activation of its batch. early counts
	// where the session no longer had the turn meanwhile.
	adopted bool
	early   int
	// wait, when set, holds back every answer to whether a session is still held.
	wait func()
	// asked counts how often the daemon asked whether a session is still held: once
	// for its keepalive and once for each attempt to reconnect.
	asked atomic.Int64
}

func (a *turnAuthority) refusals() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refused
}

// newTurnFixture is a daemon with n sessions whose embedder is a turnAuthority.
func newTurnFixture(t *testing.T, n int, mutators ...func(*SessionShimConfig)) (*readoptIsolationFixture, *turnAuthority) {
	t.Helper()
	a := &turnAuthority{open: map[sessionshim.Identity]bool{}}
	mutators = append(mutators, func(cfg *SessionShimConfig) {
		cfg.LineageLive = func(context.Context, sessionshim.Identity) bool {
			a.asked.Add(1)
			a.mu.Lock()
			wait := a.wait
			a.mu.Unlock()
			if wait != nil {
				wait()
			}
			return true
		}
	})
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{
		Mode: ReadoptionLineageLive, Backoff: 20 * time.Millisecond, BackoffCap: 50 * time.Millisecond,
		Window: readoptionNever, AttemptTimeout: readoptionNever, KeepaliveInterval: readoptionNever,
	}, mutators...)
	f.daemon.spawner.opts.MaxConcurrentSessions = n + 1
	checkTurn := func() { // With a.mu held.
		turns := &f.daemon.shims.turns
		turns.mu.Lock()
		defer turns.mu.Unlock()
		if !turns.taken {
			a.early++
		}
	}
	t.Cleanup(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.early != 0 {
			t.Errorf("a session was adopted or activated %d time(s) without a turn", a.early)
		}
	})
	for i := len(f.ids); i < n; i++ {
		f.launch(t, fmt.Sprintf("turn-%d", i))
	}
	shims := &f.daemon.opts.SessionShim
	shims.CallbackTimeout = readoptionNever
	prepare, adopt, commit := shims.PrepareAdoption, shims.OnAdoption, shims.OnAdoptionBatch
	shims.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		a.mu.Lock()
		a.open[p.Identity] = true
		a.mu.Unlock()
		// Time for the others to commit a batch meanwhile, if nothing stops them.
		time.Sleep(20 * time.Millisecond)
		return prepare(ctx, p)
	}
	shims.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
		receipt, err := adopt(ctx, evidence)
		if err == nil {
			a.mu.Lock()
			delete(a.open, evidence.Identity)
			a.adopted = true
			checkTurn()
			a.mu.Unlock()
		}
		return receipt, err
	}
	shims.OnAdoptionPreparationAbandoned = func(_ context.Context, abandoned SessionShimAbandonedPreparation) {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.open, abandoned.Identity)
	}
	shims.OnAdoptionBatch = func(ctx context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		a.mu.Lock()
		open := len(a.open)
		if open > 0 {
			a.refused++
		}
		a.mu.Unlock()
		if open > 0 {
			return SessionShimAdoptionBatchReceipt{}, errors.New("the batch omits an open preparation")
		}
		return commit(ctx, batch)
	}
	shims.OnAdoptionActivated = func(context.Context, string, string) {
		a.mu.Lock()
		if a.adopted {
			a.adopted = false
			checkTurn()
		}
		a.mu.Unlock()
		// As the heartbeat of the embedder. It takes a moment, in which nobody else
		// may prepare. There is none once the test has stopped the daemon.
		time.Sleep(20 * time.Millisecond)
		if projection, err := f.daemon.SessionShimHeartbeatProjection(f.orgID); err == nil {
			f.daemon.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, projection)
		}
	}
	f.daemon.refreshSessionShimIdentity()
	return f, a
}

// loseAll takes the carriers of ids and returns a wait for all of them to be back.
func (f *readoptIsolationFixture) loseAll(t *testing.T, ids ...sessionshim.Identity) (await func(what string)) {
	t.Helper()
	generations := map[sessionshim.Identity]shimwire.Generation{}
	for _, id := range ids {
		generations[id] = f.entry(t, id).controller.Generation()
	}
	for _, id := range ids {
		f.loseCarrier(t, id)
	}
	return func(what string) {
		t.Helper()
		waitFor(t, readoptionGuard, what, func() bool {
			return !slices.ContainsFunc(ids, func(id sessionshim.Identity) bool { return !f.readopted(id, generations[id]) })
		})
	}
}

func TestSessionsThatDropTogetherReconnectWithoutARefusedBatch(t *testing.T) {
	t.Parallel()
	f, authority := newTurnFixture(t, 6)
	f.loseAll(t, f.ids...)("every session to reconnect")
	if got := authority.refusals(); got != 0 {
		t.Errorf("refused batches = %d, want none", got)
	}
	if got, limit := authority.asked.Load(), int64(2*len(f.ids)); got > limit {
		t.Errorf("a session needed more than one attempt: asked %d times, want at most %d", got, limit)
	}
}

// loseBehindFront takes the carrier of id and puts a listener in front of its shim.
// Each connection goes to serve.
//
// The shim writes its record with its own socket again when it loses its controller
// and when a keepalive extends its deadline. So the listener comes after the first,
// and until then the daemon neither sends a keepalive nor reconnects.
func (f *readoptIsolationFixture) loseBehindFront(
	t *testing.T, authority *turnAuthority, id sessionshim.Identity, serve func(client, shim net.Conn),
) {
	t.Helper()
	fronted := make(chan struct{})
	defer close(fronted)
	wait := func() { <-fronted }
	authority.mu.Lock()
	authority.wait = wait
	authority.mu.Unlock()
	f.daemon.shims.mu.Lock()
	f.daemon.shims.transportRecoveryAttemptHook = wait
	f.daemon.shims.mu.Unlock()
	f.loseCarrier(t, id)
	registry, err := sessionshim.NewRegistry(f.registry)
	if err != nil {
		t.Fatal(err)
	}
	var record sessionshim.Record
	waitFor(t, readoptionGuard, "the shim to record the loss", func() bool {
		record, err = registry.Get(id)
		return err == nil && record.Phase == shimwire.PhaseOrphaned
	})
	target := record.SocketPath
	record.SocketPath = filepath.Join(f.workareaParent, "front.sock")
	listener := listenUnix(t, record.SocketPath)
	record.SocketDevice, record.SocketInode = socketDeviceInode(t, record.SocketPath)
	if err := registry.Put(record); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close() //nolint:errcheck
				shim, err := net.Dial("unix", target)
				if err != nil {
					return
				}
				defer shim.Close() //nolint:errcheck
				serve(client, shim)
			}()
		}
	}()
}

// TestASilentShimDoesNotKeepTheTurn: the first session to reconnect has a shim that
// accepts and does not answer, or not after its Hello. The others reconnect.
func TestASilentShimDoesNotKeepTheTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		hello bool
	}{
		{"at once", false},
		{"after its Hello", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, authority := newTurnFixture(t, 3)
			silent := f.ids[0]
			reached := make(chan struct{}, 100)
			f.loseBehindFront(t, authority, silent, func(client, shim net.Conn) {
				if tc.hello {
					hello, err := shimwire.NewReader(shim).Read()
					if err != nil || shimwire.NewWriter(client).WriteMessage(hello) != nil {
						return
					}
				}
				reached <- struct{}{}
				_, _ = io.Copy(io.Discard, client)
			})
			select {
			case <-reached:
			case <-time.After(readoptionGuard):
				t.Fatal("timed out waiting for the daemon to reach the silent shim")
			}
			if !tc.hello {
				turns := &f.daemon.shims.turns
				turns.mu.Lock()
				taken := turns.taken
				turns.mu.Unlock()
				if taken {
					t.Error("a shim that has not answered has the turn")
				}
			}
			f.loseAll(t, f.ids[1:]...)("the sessions behind the silent one to reconnect")
			if got := authority.refusals(); got != 0 {
				t.Errorf("refused batches = %d, want none", got)
			}
		})
	}
}

// TestALaunchOutlivesItsWaitForTheTurn: the wait takes longer than the launch may.
func TestALaunchOutlivesItsWaitForTheTurn(t *testing.T) {
	t.Parallel()
	f, _ := newTurnFixture(t, 2)
	d := f.daemon
	const launch = 3 * time.Second
	d.opts.SessionShim.LaunchTimeout = launch
	d.refreshSessionShimIdentity()
	turn := d.shims.turns.join(false)
	launched := make(chan error, 1)
	go func() {
		_, err := d.spawner.AcceptWork(f.interactiveSpec("turn-launch"))
		launched <- err
	}()
	waitFor(t, readoptionGuard, "the launch to wait for its turn", func() bool {
		d.shims.turns.mu.Lock()
		defer d.shims.turns.mu.Unlock()
		return len(d.shims.turns.launches) == 1
	})
	select {
	case err := <-launched:
		t.Fatalf("the launch did not wait for its turn: %v", err)
	case <-time.After(launch):
	}
	turn.leave()
	if err := <-launched; err != nil {
		t.Fatalf("launch: %v", err)
	}
}

// TestALaunchGoesAheadWithoutItsTurn: whoever has the turn never gives it back. A
// session must still start on this host.
func TestALaunchGoesAheadWithoutItsTurn(t *testing.T) {
	t.Parallel()
	f, _ := newTurnFixture(t, 2)
	d := f.daemon
	const wait = 5 * time.Second
	d.opts.SessionShim.CallbackTimeout = wait
	d.refreshSessionShimIdentity()
	turn := d.shims.turns.join(false)
	defer turn.leave()
	began := time.Now()
	launched := make(chan error, 1)
	go func() {
		_, err := d.spawner.AcceptWork(f.interactiveSpec("turn-launch"))
		launched <- err
	}()
	select {
	case err := <-launched:
		if err != nil {
			t.Fatalf("launch: %v", err)
		}
		if took := time.Since(began); took < wait {
			t.Errorf("the launch waited %s for its turn, want %s", took, wait)
		}
	case <-time.After(readoptionGuard):
		t.Fatal("the launch still waits for its turn")
	}
}

// TestTheWindowRunsOnWhileASessionWaitsForItsTurn: another session keeps the turn
// for longer than the window.
func TestTheWindowRunsOnWhileASessionWaitsForItsTurn(t *testing.T) {
	t.Parallel()
	const window = 200 * time.Millisecond
	for _, tc := range []struct {
		name string
		// heldPast answers whether the session is held past its window.
		heldPast func(ended bool) bool
		want     sessionShimReadoptionDisposition
	}{
		{"not held past it", func(bool) bool { return false }, readoptionWindowExhausted},
		{"held past it", func(bool) bool { return true }, readoptionSucceeded},
		{"held past it at first", func(ended bool) bool { return !ended }, readoptionWindowExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ended, returned atomic.Bool
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy:         SessionShimReadoptionPolicy{Mode: ReadoptionLineageLive, Window: window, Backoff: time.Millisecond},
				lineageLive:    func(context.Context, sessionshim.Identity) bool { return true },
				heldPastWindow: func(context.Context, sessionshim.Identity) bool { return tc.heldPast(ended.Load()) },
			})
			lost := f.lostEntry(t)
			turn := f.daemon.shims.turns.join(false)
			defer turn.leave()
			// The window counts from the loss, and the shim is asked before the session
			// joins the queue. Whatever that takes, the window is over at the end. It may
			// even take the whole window: the session then never joins.
			var others sync.WaitGroup
			defer others.Wait()
			others.Go(func() {
				turns := &f.daemon.shims.turns
				for waiting := false; !waiting && !returned.Load(); time.Sleep(time.Millisecond) {
					turns.mu.Lock()
					waiting = len(turns.reconnects) != 0
					turns.mu.Unlock()
				}
				time.Sleep(5 * window)
				ended.Store(true)
				turn.leave()
			})
			got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 0)
			returned.Store(true)
			if got != tc.want {
				t.Fatalf("disposition = %d, want %d", got, tc.want)
			}
			adoptions, _ := f.snapshot()
			if want := tc.want == readoptionSucceeded; (adoptions != 0) != want {
				t.Fatalf("adoptions = %d, want some = %v", adoptions, want)
			}
		})
	}
}

func TestARebindWaitsForItsTurn(t *testing.T) {
	t.Parallel()
	f, _ := newTurnFixture(t, 2)
	d, id := f.daemon, f.ids[0]
	if !d.noteSessionShimCarrierBindLost(id, f.entry(t, id).controller) {
		t.Fatal("the session had no carrier")
	}
	turns := &d.shims.turns
	turn := turns.join(false)
	defer turn.leave()
	done := make(chan error, 1)
	go func() {
		_, err := d.RebindAdoptedSessionShim(context.Background(), id.OrgID, id.SessionID)
		done <- err
	}()
	waitFor(t, readoptionGuard, "the rebind to wait for its turn", func() bool {
		turns.mu.Lock()
		defer turns.mu.Unlock()
		return len(turns.reconnects) == 1
	})
	turn.leave()
	if err := <-done; err != nil {
		t.Fatalf("rebind: %v", err)
	}
}

// TestAFixedAttemptGoesAheadWithoutItsTurn: nothing extends the orphan deadline
// between fixed attempts, so they cannot wait for as long as others need.
func TestAFixedAttemptGoesAheadWithoutItsTurn(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{policy: SessionShimReadoptionPolicy{
		Attempts: 2, Backoff: time.Millisecond, AttemptTimeout: 5*testlimit.Hang - time.Second,
	}})
	lost := f.lostEntry(t)
	turn := f.daemon.shims.turns.join(false)
	defer turn.leave()
	if got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 3); got != readoptionSucceeded {
		t.Fatalf("disposition = %d, want readoptionSucceeded", got)
	}
}
