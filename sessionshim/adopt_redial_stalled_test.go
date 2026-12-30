package sessionshim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

// droppingProxy fronts a real shim socket and hangs up on the first dropped
// connections, which is a transient failure that costs the test no waiting.
// Every later connection is held for delay and then reaches the shim.
type droppingProxy struct {
	connections atomic.Int32
}

func startDroppingProxy(t *testing.T, path, target string, dropped int32, delay time.Duration) *droppingProxy {
	t.Helper()
	return startDroppingProxyWith(t, path, target, dropped, delay, func(conn net.Conn) { _ = conn.Close() })
}

// dropAfterHello relays the shim's Hello and hangs up on the controller's
// answer. The controller has prepared by then, and the shim has seen no Welcome.
func dropAfterHello(target string) func(net.Conn) {
	return func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		upstream, err := net.Dial("unix", target)
		if err != nil {
			return
		}
		defer func() { _ = upstream.Close() }()
		go func() { _, _ = io.Copy(conn, upstream) }()
		// The whole answer: hanging up on unread bytes is a reset on Linux, which
		// is not the transient end of stream this stands for.
		_, _ = shimwire.NewReader(conn).Read()
	}
}

func startDroppingProxyWith(
	t *testing.T, path, target string, dropped int32, delay time.Duration, drop func(net.Conn),
) *droppingProxy {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on the interposing socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	proxy := &droppingProxy{}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			if proxy.connections.Add(1) <= dropped {
				go drop(conn)
				continue
			}
			go func() {
				time.Sleep(delay)
				proxyConnection(conn, target)
			}()
		}
	}()
	return proxy
}

// TestAStalledShimIsDialedOnceMoreAfterTheRest covers the last chance a
// startup pass gives a live shim before it quarantines it. A quarantined
// lineage is not dialed again, so its shim ends the harness at its orphan
// deadline.
func TestAStalledShimIsDialedOnceMoreAfterTheRest(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	const never = int32(1000)
	tests := []struct {
		name string
		// off leaves RedialStalledLast unset.
		off bool
		// dropped is how many connections fail before one is answered.
		dropped int32
		// delay is how long an answered connection takes. Longer than the
		// retry cap, it proves the last dial runs under the full timeout.
		delay time.Duration
		// lose makes the filter refuse the session once the walk is over.
		lose bool
		// forbid makes RedialAllowed refuse the last dial, and taken makes the
		// filter refuse the session from then on.
		forbid, taken   bool
		wantConnections int32
		wantAdopted     bool
		wantQuarantined bool
	}{
		{
			name: "answered slowly", dropped: adoptionDialAttempts, delay: adoptionRetryDialTimeout + 500*time.Millisecond,
			wantConnections: adoptionDialAttempts + 1, wantAdopted: true,
		},
		{name: "still failing", dropped: never, wantConnections: adoptionDialAttempts + 1, wantQuarantined: true},
		{name: "lost to another daemon", dropped: adoptionDialAttempts, lose: true, wantConnections: adoptionDialAttempts},
		{name: "taken over just now", dropped: adoptionDialAttempts, forbid: true, taken: true, wantConnections: adoptionDialAttempts},
		{name: "not allowed", dropped: adoptionDialAttempts, forbid: true, wantConnections: adoptionDialAttempts, wantQuarantined: true},
		{name: "not asked for", off: true, dropped: adoptionDialAttempts, wantConnections: adoptionDialAttempts, wantQuarantined: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			slow := Identity{OrgID: "org", SessionID: "slow"}
			healthy := []Identity{{OrgID: "org", SessionID: "a-healthy"}, {OrgID: "org", SessionID: "z-healthy"}}
			startInProcessShim(t, reg, dir, slow, 1)
			others := make([]*Shim, 0, len(healthy))
			before := make([]shimwire.Generation, 0, len(healthy))
			for _, id := range healthy {
				shim := startInProcessShim(t, reg, dir, id, 1)
				others = append(others, shim)
				before = append(before, shim.Generation())
			}
			record, err := reg.Get(slow)
			if err != nil {
				t.Fatalf("read the published record: %v", err)
			}
			proxyPath := dir + "/drop.sock"
			proxy := startDroppingProxy(t, proxyPath, record.SocketPath, test.dropped, test.delay)
			repointRecordAtSocket(t, reg, slow, proxyPath)

			prepares := 0
			var forbidden atomic.Bool
			result, err := Adopt(context.Background(), AdoptOptions{
				Registry:     reg,
				ControllerID: "controller-redial",
				RedialAllowed: func(_ context.Context, rec Record) bool {
					if rec.Identity() != slow {
						t.Errorf("asked about %s, which did not stall", rec.Identity())
					}
					forbidden.Store(test.forbid)
					return !test.forbid
				},
				DialTimeout:       time.Minute,
				RedialStalledLast: !test.off,
				Filter: func(id Identity) bool {
					// Every in-walk dial precedes the last question about the
					// slow session, so this is the moment before the last dial.
					if id != slow || proxy.connections.Load() < adoptionDialAttempts {
						return true
					}
					for i, shim := range others {
						if shim.Generation() <= before[i] {
							t.Errorf("%s was still waiting when the stalled shim was dialed again", healthy[i])
						}
					}
					return !test.lose && !(test.taken && forbidden.Load())
				},
				Prepare: func(_ context.Context, evidence AdoptionPreparation) (PreparedAdoption, error) {
					if evidence.Identity == slow {
						prepares++
					}
					return PreparedAdoption{}, nil
				},
			})
			if err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			defer result.Close()

			adopted := 0
			for _, ctrl := range result.Adopted {
				if ctrl.Identity() == slow {
					adopted++
				}
			}
			wantAdopted, wantQuarantined := 0, 0
			if test.wantAdopted {
				wantAdopted = 1
			}
			if test.wantQuarantined {
				wantQuarantined = 1
			}
			if adopted != wantAdopted || len(result.Quarantined) != wantQuarantined {
				t.Fatalf("slow session adopted %d time(s), quarantined %+v; want %d and %d",
					adopted, result.Quarantined, wantAdopted, wantQuarantined)
			}
			if got := len(result.Adopted) - adopted; got != len(healthy) {
				t.Fatalf("%d healthy session(s) adopted, want %d", got, len(healthy))
			}
			if test.wantQuarantined && result.Quarantined[0].Reason != QuarantineAdoptionFailed {
				t.Fatalf("quarantine reason = %q, want %q", result.Quarantined[0].Reason, QuarantineAdoptionFailed)
			}
			if got := proxy.connections.Load(); got != test.wantConnections {
				t.Fatalf("the slow shim was dialed %d time(s), want %d", got, test.wantConnections)
			}
			if test.wantAdopted && prepares != 1 {
				t.Fatalf("the slow session was prepared %d time(s), want 1", prepares)
			}
		})
	}
}

// TestTheLastDialReplaysTheRetainedPreparation pins that a candidate prepared
// before the stall is not prepared again by the last dial while the shim's
// generation has not moved.
func TestTheLastDialReplaysTheRetainedPreparation(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org", SessionID: "prepared-once"}
	startInProcessShim(t, reg, dir, id, 1)
	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	proxyPath := dir + "/hello.sock"
	proxy := startDroppingProxyWith(t, proxyPath, record.SocketPath, adoptionDialAttempts, 0, dropAfterHello(record.SocketPath))
	repointRecordAtSocket(t, reg, id, proxyPath)

	prepares := 0
	result, err := Adopt(context.Background(), AdoptOptions{
		Registry:          reg,
		ControllerID:      "controller-replay",
		DialTimeout:       time.Minute,
		RedialStalledLast: true,
		Prepare: func(context.Context, AdoptionPreparation) (PreparedAdoption, error) {
			prepares++
			return PreparedAdoption{Correlation: []byte("candidate-1")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()
	if len(result.Adopted) != 1 || len(result.Quarantined) != 0 {
		t.Fatalf("adopted %d, quarantined %+v; want the session adopted", len(result.Adopted), result.Quarantined)
	}
	if got := proxy.connections.Load(); got != adoptionDialAttempts+1 || prepares != 1 {
		t.Fatalf("%d dial(s) and %d preparation(s), want %d and 1", got, prepares, adoptionDialAttempts+1)
	}
}

// gatedShims starts count live shims that each lose every dial of the walk. The
// extra dial of each reaches answer, which decides what happens to it.
func gatedShims(t *testing.T, count int, answer func(conn net.Conn, target string)) (*Registry, []*atomic.Int32) {
	t.Helper()
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	dials := make([]*atomic.Int32, count)
	for i := range count {
		id := Identity{OrgID: "org", SessionID: fmt.Sprintf("stalled-%02d", i)}
		startInProcessShim(t, reg, dir, id, 1)
		record, err := reg.Get(id)
		if err != nil {
			t.Fatalf("read the published record: %v", err)
		}
		path := fmt.Sprintf("%s/g%d.sock", dir, i)
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatalf("listen on the interposing socket: %v", err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		dials[i] = &atomic.Int32{}
		go func() {
			for {
				conn, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				if dials[i].Add(1) <= adoptionDialAttempts {
					_ = conn.Close()
					continue
				}
				go answer(conn, record.SocketPath)
			}
		}()
		repointRecordAtSocket(t, reg, id, path)
	}
	return reg, dials
}

// TestStalledShimsAreDialedTogether pins that the extra dials run side by side
// but only a few at a time. No dial is answered until a full set is waiting, so
// dialing one after the other would never finish.
func TestStalledShimsAreDialedTogether(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	const count = stalledRedialsAtOnce + 1
	var waiting atomic.Int32
	full := make(chan struct{})
	reg, _ := gatedShims(t, count, func(conn net.Conn, target string) {
		if waiting.Add(1) == stalledRedialsAtOnce {
			// Time for one dial too many to show up. A slow machine can only
			// hide it, never report one that did not happen.
			time.Sleep(200 * time.Millisecond)
			if got := waiting.Load(); got > stalledRedialsAtOnce {
				t.Errorf("%d stalled shims were dialed at once, want at most %d", got, stalledRedialsAtOnce)
			}
			close(full)
		}
		<-full
		proxyConnection(conn, target)
	})
	// Not atomic: the race detector reports a callback called concurrently.
	prepares := 0
	result, err := Adopt(context.Background(), AdoptOptions{
		Registry: reg, ControllerID: "controller-together",
		DialTimeout: time.Minute, RedialStalledLast: true,
		Prepare: func(context.Context, AdoptionPreparation) (PreparedAdoption, error) {
			prepares++
			return PreparedAdoption{}, nil
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()
	if len(result.Adopted) != count || len(result.Quarantined) != 0 || prepares != count {
		t.Fatalf("adopted %d, quarantined %+v, prepared %d; want all %d adopted",
			len(result.Adopted), result.Quarantined, prepares, count)
	}
}

// TestTheExtraDialsShareOneTimeout pins that hung shims cost the caller one dial
// timeout in all. The shim left over when a full set hangs gets no turn.
func TestTheExtraDialsShareOneTimeout(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	const count = stalledRedialsAtOnce + 1
	release := make(chan struct{})
	defer close(release)
	reg, dials := gatedShims(t, count, func(conn net.Conn, _ string) {
		<-release
		_ = conn.Close()
	})
	result, err := Adopt(context.Background(), AdoptOptions{
		Registry: reg, ControllerID: "controller-capped",
		DialTimeout: time.Second, RedialStalledLast: true,
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()
	extra := 0
	for _, d := range dials {
		extra += int(d.Load()) - adoptionDialAttempts
	}
	if len(result.Quarantined) != count || extra > stalledRedialsAtOnce {
		t.Fatalf("quarantined %d of %d after %d extra dials, want all of them after at most %d",
			len(result.Quarantined), count, extra, stalledRedialsAtOnce)
	}
}

// TestAFailedPreparationInTheExtraDialCostsOneSession pins that the last chance
// cannot do harm: an unanswered preparation there must not lose every session
// already adopted.
func TestAFailedPreparationInTheExtraDialCostsOneSession(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	for _, decisive := range []bool{false, true} {
		t.Run(fmt.Sprintf("decisive=%t", decisive), func(t *testing.T) {
			t.Parallel()
			reg, dials := gatedShims(t, 1, proxyConnection)
			healthy := Identity{OrgID: "org", SessionID: "z-healthy"}
			startInProcessShim(t, reg, shortTempDir(t), healthy, 1)
			refusal := errors.New("no answer from the control plane")
			result, err := Adopt(context.Background(), AdoptOptions{
				Registry: reg, ControllerID: "controller-harmless",
				DialTimeout: time.Minute, RedialStalledLast: true,
				Prepare: func(_ context.Context, evidence AdoptionPreparation) (PreparedAdoption, error) {
					if evidence.Identity != healthy {
						return PreparedAdoption{}, refusal
					}
					return PreparedAdoption{}, nil
				},
				QuarantinePreparationFailure: func(error) bool { return decisive },
			})
			if err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			defer result.Close()
			if len(result.Adopted) != 1 || len(result.Quarantined) != 1 || dials[0].Load() != adoptionDialAttempts+1 {
				t.Fatalf("adopted %d, quarantined %+v after %d dials; want the healthy session kept and the other quarantined",
					len(result.Adopted), result.Quarantined, dials[0].Load())
			}
			if got := strings.Contains(result.Quarantined[0].Detail, refusal.Error()); got != decisive {
				t.Fatalf("quarantine detail = %q, names the refusal = %t, want %t", result.Quarantined[0].Detail, got, decisive)
			}
		})
	}
}

// TestAnUnpreparedShimCostsOnlyItself covers a session whose preparation keeps
// failing, in every position of the walk. Aborting the pass for it leaves every
// other shim on the host to its orphan deadline.
func TestAnUnpreparedShimCostsOnlyItself(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	ids := []Identity{{OrgID: "org", SessionID: "a"}, {OrgID: "org", SessionID: "b"}, {OrgID: "org", SessionID: "c"}}
	refusal := errors.New("no answer from the control plane")
	// hangingPreparation is how long a preparation hangs, once in the walk and once
	// after it. The shim still has to say its Hello within that time.
	const hangingPreparation = 10 * time.Second
	tests := []struct {
		name string
		// failing maps a session to how many of its preparations fail.
		failing map[string]int
		// hang makes a failing preparation wait for its context.
		hang        bool
		off         bool
		wantAdopted int
		wantErr     bool
	}{
		{name: "first", failing: map[string]int{"a": 99}, wantAdopted: 2},
		{name: "middle", failing: map[string]int{"b": 99}, wantAdopted: 2},
		{name: "last", failing: map[string]int{"c": 99}, wantAdopted: 2},
		{name: "hanging", failing: map[string]int{"a": 99}, hang: true, wantAdopted: 2},
		{name: "answered the second time", failing: map[string]int{"b": 1}, wantAdopted: 3},
		{name: "all answered the second time", failing: map[string]int{"a": 1, "b": 1, "c": 1}, wantAdopted: 3},
		{name: "none", failing: map[string]int{"a": 99, "b": 99, "c": 99}, wantErr: true},
		{name: "not a startup pass", off: true, failing: map[string]int{"b": 99}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			for _, id := range ids {
				startInProcessShim(t, reg, dir, id, 1)
			}
			failing := maps.Clone(test.failing)
			dialTimeout := healthyTimeout
			if test.hang {
				dialTimeout = hangingPreparation
			}
			result, err := Adopt(context.Background(), AdoptOptions{
				Registry: reg, ControllerID: "controller-unprepared",
				DialTimeout: dialTimeout, retryDialTimeout: healthyRetries(0), RedialStalledLast: !test.off,
				Prepare: func(ctx context.Context, evidence AdoptionPreparation) (PreparedAdoption, error) {
					if failing[evidence.Identity.SessionID] == 0 {
						return PreparedAdoption{}, nil
					}
					failing[evidence.Identity.SessionID]--
					if test.hang {
						<-ctx.Done()
					}
					return PreparedAdoption{}, refusal
				},
			})
			if test.wantErr {
				if !errors.Is(err, refusal) || !errors.Is(err, ErrAdoptionPreparation) {
					t.Fatalf("Adopt = %v, want the preparation failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			defer result.Close()
			if len(result.Adopted) != test.wantAdopted || result.OccupiedSlots() != len(ids) {
				t.Fatalf("adopted %d, quarantined %+v; want %d adopted and every session accounted for",
					len(result.Adopted), result.Quarantined, test.wantAdopted)
			}
			for _, q := range result.Quarantined {
				if test.failing[q.SessionID] == 0 || q.Reason != QuarantineAdoptionFailed || !strings.Contains(q.Detail, refusal.Error()) {
					t.Fatalf("quarantined %+v, want only the unprepared session, with its reason", q)
				}
			}
		})
	}
}
