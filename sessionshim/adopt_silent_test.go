package sessionshim

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestAShimThatDoesNotAnswerCanBeAdoptedLater: a pass quarantines a live shim that
// does not answer, whether the caller said so or the pass found out itself, and
// names it, so that the caller can come back to it.
func TestAShimThatDoesNotAnswerCanBeAdoptedLater(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	for _, known := range []bool{true, false} {
		t.Run(map[bool]string{true: "the caller knows", false: "the pass finds out"}[known], func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}
			id := Identity{OrgID: "org-silent", SessionID: "sess-silent"}
			healthy := Identity{OrgID: "org-silent", SessionID: "sess-healthy"}
			startInProcessShim(t, reg, dir, id, 1)
			startInProcessShim(t, reg, dir, healthy, 1)
			record, err := reg.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			proxyPath := dir + "/silent.sock"
			proxy := startStallingProxy(t, proxyPath, record.SocketPath, healthyTimeout)
			repointRecordAtSocket(t, reg, id, proxyPath)
			opts := AdoptOptions{
				Registry: reg, ControllerID: "controller-silent", DialTimeout: healthyTimeout,
				Silent: func(candidate Identity) bool { return candidate == id },
			}
			if !known {
				// The only dial of the silent shim runs out of time.
				opts.Silent = nil
				opts.Filter = func(candidate Identity) bool { return candidate == id }
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()
				result, err := Adopt(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				requireUnanswered(t, result, id)
				return
			}
			result, err := Adopt(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer result.Close()
			requireUnanswered(t, result, id)
			if got := proxy.connections.Load(); got != 0 {
				t.Errorf("the pass dialed the silent shim %d time(s)", got)
			}
			if len(result.Adopted) != 1 || result.Adopted[0].Identity() != healthy {
				t.Errorf("adopted = %d session(s), want the healthy one", len(result.Adopted))
			}
		})
	}
}

func requireUnanswered(t *testing.T, result AdoptionResult, id Identity) {
	t.Helper()
	if !slices.ContainsFunc(result.Unanswered, func(r Record) bool { return r.Identity() == id }) || len(result.Unanswered) != 1 {
		t.Fatalf("unanswered = %+v, want the silent session", result.Unanswered)
	}
	if len(result.Quarantined) != 1 {
		t.Fatalf("quarantined = %+v, want the silent session", result.Quarantined)
	}
	if q := result.Quarantined[0]; q.Identity() != id || q.ControllerGeneration != 0 || q.AgeSeconds != 0 || !q.ConsumesCapacity {
		t.Errorf("quarantine = %+v, want it new and with an unknown generation", q)
	}
}

// TestAnExchangeEndsWithItsContext: a caller that no longer wants the answer of a
// silent shim does not wait for it.
func TestAnExchangeEndsWithItsContext(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{OrgID: "org-silent", SessionID: "sess-cancelled"}
	startInProcessShim(t, reg, dir, id, 1)
	record, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	proxy := startStallingProxy(t, dir+"/silent.sock", record.SocketPath, healthyTimeout)
	repointRecordAtSocket(t, reg, id, dir+"/silent.sock")
	if record, err = reg.Get(id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := KeepAlive(ctx, record, KeepAliveOptions{Timeout: 2 * healthyTimeout})
		ended <- err
	}()
	for proxy.connections.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("a silent shim answered")
		}
	case <-time.After(healthyTimeout / 2):
		t.Error("the exchange outlives its context")
	}
}
