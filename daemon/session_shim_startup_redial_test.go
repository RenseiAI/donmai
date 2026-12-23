package daemon

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// TestStartupDialsAStalledSessionOnceMoreBeforeQuarantine proves the startup
// pass asks for the last dial. Three failed dials used to quarantine the live
// session, and nothing dialed it again.
func TestStartupDialsAStalledSessionOnceMoreBeforeQuarantine(t *testing.T) {
	const failedDials = 3
	f := newShimSpawnFixture(t)
	spec := f.interactiveSpec("stalled-at-startup")
	if _, err := f.daemon.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("launch: %v", err)
	}
	f.daemon.ReleaseAdoptedSessionShims()

	registry, err := sessionshim.NewRegistry(f.registry)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	// The shim writes its record once more when it sees its controller leave.
	// Repointing the record before that write would be undone by it.
	var record sessionshim.Record
	deadline := time.Now().Add(time.Minute)
	for {
		records, scanErr := registry.Scan()
		if scanErr != nil {
			t.Fatalf("scan: %v", scanErr)
		}
		if len(records) == 1 && records[0].Err == nil && records[0].Record.OrphanDeadlineUnixNano != 0 {
			record = records[0].Record
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the released shim never recorded its orphan deadline: %+v", records)
		}
		time.Sleep(10 * time.Millisecond)
	}

	target, socket := record.SocketPath, filepath.Join(filepath.Dir(record.SocketPath), "drop.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var dials atomic.Int32
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			if dials.Add(1) <= failedDials {
				_ = conn.Close()
				continue
			}
			go func() {
				defer func() { _ = conn.Close() }()
				upstream, dialErr := net.Dial("unix", target)
				if dialErr != nil {
					return
				}
				defer func() { _ = upstream.Close() }()
				go func() { _, _ = io.Copy(upstream, conn) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
	record.SocketPath = socket
	record.SocketDevice, record.SocketInode = socketDeviceInode(t, socket)
	if err := registry.Put(record); err != nil {
		t.Fatalf("repoint the record: %v", err)
	}

	replacement := New(Options{
		SkipRegistration: true,
		SessionShim: SessionShimConfig{
			EnableAdoption: true,
			RegistryDir:    f.registry,
			HostID:         "host-startup-redial",
			OrgID:          record.OrgID,
		},
	})
	t.Cleanup(replacement.ReleaseAdoptedSessionShims)
	if err := replacement.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("startup adoption: %v", err)
	}
	status := replacement.SessionShimDiagnostics()
	if len(status.Adopted) != 1 || len(status.Quarantined) != 0 {
		t.Fatalf("adopted %+v, quarantined %+v; want the live session adopted", status.Adopted, status.Quarantined)
	}
	if got := dials.Load(); got != failedDials+1 {
		t.Fatalf("the shim was dialed %d time(s), want %d", got, failedDials+1)
	}
}
