package sessionshim

// Provenance: adoption-dial-classification-2026-09-03 — grep a build for this
// marker to prove a stalled shim is retried rather than reported as an
// unreachable socket.
//
// THE STRAND THIS UNDOES
//
// classifyAdoptionFailure routed any error the network stack produced to
// socket_unreachable, because its predicate asked only whether the error had a
// Timeout method — which every net.OpError and os.PathError has — and never
// called it. Measured live: a write timeout on an ALREADY-ESTABLISHED unix
// socket, to a shim whose pid had just been proved alive moments earlier, was
// classified socket_unreachable on the first re-adoption attempt.
//
// socket_unreachable is a claim about the ENDPOINT: refused, or gone. A shim
// that is merely slow to come back around its accept loop is neither, and the
// only way to tell a busy peer from an absent one is to ask again.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/shimwire"
)

// The interposer tests give an attempt one of two dial budgets.
//
// adoptionTestDialTimeout is for an attempt the interposer stalls on purpose. The
// attempt only ends when it runs out, so it is short.
//
// healthyTimeout is for an attempt that has to succeed: a real shim
// reached through an interposer, under -race, on a loaded host, including the
// shim's fsync-backed record publication when Welcome commits. It is only a guard
// against a hang. The production cap for a retry, two seconds, was not enough on a
// busy host: the last attempt ran out of time and the lineage was quarantined.
const (
	adoptionTestDialTimeout = adoptionRetryDialTimeout
	healthyTimeout          = time.Minute
)

// healthyRetries gives every retry the healthy budget, except the one attempt that
// the interposer stalls, or none for zero. That one keeps its production budget.
func healthyRetries(stalled int) func(attempt int) time.Duration {
	return func(attempt int) time.Duration {
		if attempt == stalled {
			return 0
		}
		return healthyTimeout
	}
}

// stallingProxy fronts a real shim socket. It holds the FIRST connection open
// without forwarding a byte — the shape of a shim that has accepted but is not
// answering yet — and proxies every connection after that.
type stallingProxy struct {
	path        string
	connections atomic.Int32
}

func startStallingProxy(t *testing.T, path, target string, stall time.Duration) *stallingProxy {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on the interposing socket: %v", err)
	}
	proxy := &stallingProxy{path: path}
	done := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() { close(done) })
		_ = listener.Close()
	})
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			if proxy.connections.Add(1) == 1 {
				// Accepted, never answered. The controller's handshake read hits
				// its dial deadline against a socket that is unambiguously
				// established and a process that is unambiguously alive.
				go func(stalled net.Conn) {
					select {
					case <-time.After(stall):
					case <-done:
					}
					_ = stalled.Close()
				}(conn)
				continue
			}
			go proxyConnection(conn, target)
		}
	}()
	return proxy
}

func proxyConnection(client net.Conn, target string) {
	defer client.Close() //nolint:errcheck
	upstream, err := net.Dial("unix", target)
	if err != nil {
		return
	}
	defer upstream.Close() //nolint:errcheck
	go func() { _, _ = io.Copy(upstream, client) }()
	_, _ = io.Copy(client, upstream)
}

// postHelloStallProxy also fronts a real shim socket, but its stalled
// connection forwards the shim's Hello to the controller and then forwards
// nothing back. Preparation runs INSIDE the handshake, after Hello is
// authenticated and before the Welcome write, so this is the shape that reaches
// preparation and then times out — the shape the measured-live failure had.
type postHelloStallProxy struct {
	connections atomic.Int32

	mu       sync.Mutex
	previous func()
}

func (p *postHelloStallProxy) releasePrevious() {
	p.mu.Lock()
	release := p.previous
	p.previous = nil
	p.mu.Unlock()
	if release != nil {
		release()
	}
}

func (p *postHelloStallProxy) retainPrevious(release func()) {
	p.mu.Lock()
	p.previous = release
	p.mu.Unlock()
}

func startPostHelloStallProxy(t *testing.T, path, target string, stallThrough int32) *postHelloStallProxy {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on the interposing socket: %v", err)
	}
	proxy := &postHelloStallProxy{}
	t.Cleanup(func() {
		_ = listener.Close()
		proxy.releasePrevious()
	})
	go func() {
		for {
			client, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			// Release the stalled pair before the next handshake begins, so the
			// shim is never asked to hold two controller connections at once.
			proxy.releasePrevious()
			if proxy.connections.Add(1) > stallThrough {
				go proxyConnection(client, target)
				continue
			}
			upstream, dialErr := net.Dial("unix", target)
			if dialErr != nil {
				_ = client.Close()
				continue
			}
			// Shim to controller only: Hello arrives and preparation runs; the
			// controller's Welcome is never delivered, so its read of Adopted
			// hits the dial deadline on an established socket.
			go func() { _, _ = io.Copy(client, upstream) }()
			proxy.retainPrevious(func() {
				_ = client.Close()
				_ = upstream.Close()
			})
		}
	}()
	return proxy
}

// postWelcomeAdoptedLossProxy observes a real committed Adopted frame before
// dropping it. The controller receives EOF, not a clock-driven stall. The
// first exchange finishes before the proxy accepts the healthy retry.
type postWelcomeExchange struct {
	Hello   shimwire.Hello
	Welcome shimwire.Welcome
	Adopted shimwire.Adopted
	Dropped bool
}

type postWelcomeAdoptedLossProxy struct {
	connections                 atomic.Int32
	retryHelloPreparedBeforeEOF atomic.Bool
	retryAcceptArmedBeforeEOF   atomic.Bool
	// stallFirstRetry withholds the Hello from the first retry the loop
	// accepts until the controller hangs up on it. It models one scheduling
	// stall between the retry dial's accept and the Hello write that outlasts
	// the attempt's dial budget. The stall ends on the controller's own hangup,
	// not on a timer, so the attempt is abandoned on every run however the
	// machine is loaded. Only the first served retry stalls; recovery attempts
	// are served promptly.
	stallFirstRetry bool
	// stalledRetryAbandoned records that the stalled retry was hung up by the
	// controller before it saw any Hello.
	stalledRetryAbandoned atomic.Bool
	mu                    sync.Mutex
	conns                 []net.Conn
	closed                bool
	exchanges             []postWelcomeExchange
	err                   error
	wg                    sync.WaitGroup
}

func (p *postWelcomeAdoptedLossProxy) track(conn net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = conn.Close()
		return
	}
	p.conns = append(p.conns, conn)
}

func (p *postWelcomeAdoptedLossProxy) observe(exchange postWelcomeExchange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchanges = append(p.exchanges, exchange)
}

func (p *postWelcomeAdoptedLossProxy) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		p.err = err
	}
}

func (p *postWelcomeAdoptedLossProxy) observations() ([]postWelcomeExchange, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]postWelcomeExchange(nil), p.exchanges...), p.err
}

func startPostWelcomeAdoptedLossProxy(ctx context.Context, t *testing.T, path, target string, dropFirst bool) *postWelcomeAdoptedLossProxy {
	return startPostWelcomeAdoptedLossProxyWithStall(ctx, t, path, target, dropFirst, false)
}

// startPostWelcomeAdoptedLossProxyWithStall fronts a real shim like
// startPostWelcomeAdoptedLossProxy, and when stallFirstRetry is set withholds
// the retry loop's first Hello until the controller abandons that attempt. A
// stalled first retry expires that attempt's dial budget exactly as a
// scheduling stall under suite contention does; the loop then serves the next
// attempt with a Hello prepared while the stalled one was still waiting, so the
// test can tell an abandoned dial from a lost cause.
func startPostWelcomeAdoptedLossProxyWithStall(ctx context.Context, t *testing.T, path, target string, dropFirst, stallFirstRetry bool) *postWelcomeAdoptedLossProxy {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on interposing socket: %v", err)
	}
	proxy := &postWelcomeAdoptedLossProxy{stallFirstRetry: stallFirstRetry}
	t.Cleanup(func() {
		_ = listener.Close()
		proxy.mu.Lock()
		proxy.closed = true
		for _, conn := range proxy.conns {
			_ = conn.Close()
		}
		proxy.mu.Unlock()
		proxy.wg.Wait()
	})
	dial := func() (net.Conn, error) {
		conn, dialErr := (&net.Dialer{}).DialContext(ctx, "unix", target)
		if dialErr == nil {
			proxy.track(conn)
			if deadline, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(deadline)
			}
		}
		return conn, dialErr
	}
	// Actual Hello is the setup readiness barrier. It is never synthesized or
	// re-encoded, and the tested controller retains its unchanged dial budget.
	firstUpstream, err := dial()
	if err != nil {
		t.Fatalf("connect first real shim: %v", err)
	}
	firstReader := shimwire.NewReader(firstUpstream)
	firstHello, err := firstReader.Read()
	if err != nil || firstHello.Type != shimwire.TypeHello {
		t.Fatalf("first real Hello: type=%s error=%v", firstHello.Type, err)
	}
	firstAcceptArmed := make(chan struct{})
	proxy.wg.Add(1)
	go func() {
		defer proxy.wg.Done()
		close(firstAcceptArmed)
		client, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		proxy.track(client)
		if deadline, ok := ctx.Deadline(); ok {
			_ = client.SetDeadline(deadline)
		}
		number := proxy.connections.Add(1)
		clientReader := shimwire.NewReader(client)
		if exchangeErr := proxy.exchange(client, firstUpstream, clientReader, firstReader, firstHello, number == 1 && dropFirst); exchangeErr != nil {
			proxy.fail(fmt.Errorf("exchange %d: %w", number, exchangeErr))
			_ = client.Close()
			_ = firstUpstream.Close()
			return
		}
		if number == 1 && dropFirst {
			// Prepare the authentic retry Hello before delivering the first
			// controller's EOF. The retry's unchanged dial budget must measure
			// its own handshake, not wait for this interposer to dial the shim.
			readyUpstream, dialErr := dial()
			if dialErr != nil {
				proxy.fail(fmt.Errorf("prepare retry upstream: %w", dialErr))
				_ = firstUpstream.Close()
				_ = client.Close()
				return
			}
			readyReader := shimwire.NewReader(readyUpstream)
			readyHello, dialErr := readyReader.Read()
			if dialErr != nil {
				proxy.fail(fmt.Errorf("prepare retry Hello: %w", dialErr))
				_ = readyUpstream.Close()
				_ = firstUpstream.Close()
				_ = client.Close()
				return
			}
			proxy.retryHelloPreparedBeforeEOF.Store(proxy.connections.Load() == 1)

			// The retry loop below ACCEPTs every connection after the first
			// and serves each with an authentic Hello. It tolerates a retry
			// attempt the controller abandoned mid-exchange — a budget that
			// expired while this loop was stalled reads, to the loop, exactly
			// like the lost Adopted reads to the controller — and serves the
			// next attempt with a freshly prepared Hello instead of poisoning
			// the proxy. A real shim behaves the same way: a dead handshake
			// ends one connection, and the accept loop keeps serving.
			retryAcceptArmed := make(chan struct{})
			proxy.wg.Add(1)
			go func() {
				defer proxy.wg.Done()
				close(retryAcceptArmed)
				upstream, reader, hello := readyUpstream, readyReader, readyHello
				stalled := false
				for {
					retryClient, retryAcceptErr := listener.Accept()
					if retryAcceptErr != nil {
						_ = upstream.Close()
						return
					}
					proxy.track(retryClient)
					if deadline, ok := ctx.Deadline(); ok {
						_ = retryClient.SetDeadline(deadline)
					}
					retryNumber := proxy.connections.Add(1)
					retryClientReader := shimwire.NewReader(retryClient)
					if !stalled && proxy.stallFirstRetry {
						stalled = true
						// This attempt never sees a Hello. Release the parked
						// shim handshake now — it holds the shim's serialized
						// Hello gate — and prepare the next attempt's Hello
						// while the controller is still waiting on this one,
						// so the recovery attempt's budget measures only its
						// own handshake, as the first retry's does.
						_ = upstream.Close()
						fresh, freshReader, freshHello, prepareErr := proxy.prepareRetryHello(t, dial)
						if prepareErr != nil {
							_ = retryClient.Close()
							proxy.fail(prepareErr)
							return
						}
						upstream, reader, hello = fresh, freshReader, freshHello
						// Stall until the controller's own dial budget expires
						// and it hangs up. The controller speaks only after a
						// Hello, so any frame here is a protocol violation.
						if frame, readErr := retryClientReader.Read(); !isAbandonedRetryExchange(readErr) {
							_ = retryClient.Close()
							proxy.fail(fmt.Errorf("stalled retry %d: expected the controller to hang up, got frame %q error %v", retryNumber, frame.Type, readErr))
							return
						}
						_ = retryClient.Close()
						proxy.stalledRetryAbandoned.Store(true)
						continue
					}
					if exchangeErr := proxy.exchange(retryClient, upstream, retryClientReader, reader, hello, false); exchangeErr != nil {
						_ = retryClient.Close()
						_ = upstream.Close()
						if isAbandonedRetryExchange(exchangeErr) {
							// The controller gave up on this attempt and hung
							// up: its dial budget expired while the loop was
							// stalled. Close the parked shim handshake — it
							// still holds the shim's serialized Hello gate —
							// and serve the next attempt with a freshly
							// prepared Hello.
							fresh, freshReader, freshHello, prepareErr := proxy.prepareRetryHello(t, dial)
							if prepareErr != nil {
								proxy.fail(prepareErr)
								return
							}
							upstream, reader, hello = fresh, freshReader, freshHello
							continue
						}
						proxy.fail(fmt.Errorf("exchange %d: %w", retryNumber, exchangeErr))
						return
					}
					defer retryClient.Close() //nolint:errcheck
					defer upstream.Close()    //nolint:errcheck
					copied := make(chan struct{})
					go func() { defer close(copied); forwardObservedShimMessages(upstream, retryClientReader) }()
					forwardObservedShimMessages(retryClient, reader)
					_ = retryClient.Close()
					_ = upstream.Close()
					<-copied
					return
				}
			}()
			<-retryAcceptArmed
			proxy.retryAcceptArmedBeforeEOF.Store(true)
			// EOF is the lost ACK. The retry accept/forward goroutine above is
			// already armed, so proxy scheduling is outside the dial budget.
			_ = firstUpstream.Close()
			_ = client.Close()
			return
		}

		defer client.Close()        //nolint:errcheck
		defer firstUpstream.Close() //nolint:errcheck
		copied := make(chan struct{})
		go func() { defer close(copied); forwardObservedShimMessages(firstUpstream, clientReader) }()
		forwardObservedShimMessages(client, firstReader)
		_ = client.Close()
		_ = firstUpstream.Close()
		<-copied
	}()
	<-firstAcceptArmed
	return proxy
}

// prepareRetryHello dials the real shim and reads one authentic Hello for a
// retry attempt served after an abandoned one. It runs only on the recovery
// path: the first retry's Hello is prepared before the first controller's EOF
// so the healthy retry's budget measures its own handshake.
func (p *postWelcomeAdoptedLossProxy) prepareRetryHello(t *testing.T, dial func() (net.Conn, error)) (net.Conn, *shimwire.Reader, shimwire.Message, error) {
	t.Helper()
	upstream, err := dial()
	if err != nil {
		return nil, nil, shimwire.Message{}, fmt.Errorf("prepare retry upstream: %w", err)
	}
	reader := shimwire.NewReader(upstream)
	hello, err := reader.Read()
	if err != nil {
		_ = upstream.Close()
		return nil, nil, shimwire.Message{}, fmt.Errorf("prepare retry Hello: %w", err)
	}
	if hello.Type != shimwire.TypeHello {
		_ = upstream.Close()
		return nil, nil, shimwire.Message{}, fmt.Errorf("prepare retry Hello: expected Hello, got %s", hello.Type)
	}
	return upstream, reader, hello, nil
}

// isAbandonedRetryExchange reports the errors a retry exchange ends with when
// the controller hung up first: its dial budget expired while the loop was
// stalled, so the loop is writing to, or reading from, a peer that already
// left. Anything else — a wrong frame, a refused generation, a shim-side
// failure — is a protocol violation and still fails the proxy.
func isAbandonedRetryExchange(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed)
}

func (p *postWelcomeAdoptedLossProxy) exchange(client, upstream net.Conn, clientReader, reader *shimwire.Reader, hello shimwire.Message, drop bool) error {
	if hello.Type != shimwire.TypeHello {
		return fmt.Errorf("expected Hello, got %s", hello.Type)
	}
	decodedHello, err := shimwire.DecodeHello(hello.Body)
	if err != nil {
		return fmt.Errorf("decode real Hello: %w", err)
	}
	clientWriter := shimwire.NewWriter(client)
	if err := clientWriter.WriteMessage(hello); err != nil {
		return fmt.Errorf("forward Hello: %w", err)
	}
	welcome, err := clientReader.Read()
	if err != nil {
		return fmt.Errorf("read Welcome after actual Hello generation %d: %w", decodedHello.Generation, err)
	}
	if welcome.Type != shimwire.TypeWelcome {
		return fmt.Errorf("expected Welcome, got %s", welcome.Type)
	}
	decodedWelcome, err := shimwire.DecodeWelcome(welcome.Body)
	if err != nil {
		return fmt.Errorf("decode real Welcome: %w", err)
	}
	if err := shimwire.NewWriter(upstream).WriteMessage(welcome); err != nil {
		return fmt.Errorf("forward Welcome: %w", err)
	}
	adopted, err := reader.Read()
	if err != nil {
		return fmt.Errorf("read committed Adopted: %w", err)
	}
	if adopted.Type != shimwire.TypeAdopted {
		// Preserve the real shim refusal for the controller, including the old
		// candidate's stale-generation negative control.
		_ = clientWriter.WriteMessage(adopted)
		return fmt.Errorf("expected committed Adopted, got %s: %s", adopted.Type, adopted.Body)
	}
	decodedAdopted, err := shimwire.DecodeAdopted(adopted.Body)
	if err != nil {
		return fmt.Errorf("decode committed Adopted: %w", err)
	}
	if decodedAdopted.Generation != decodedWelcome.ProposedGeneration || decodedAdopted.Generation <= decodedHello.Generation {
		return fmt.Errorf("real generation chain did not advance: Hello=%d Welcome=%d Adopted=%d", decodedHello.Generation, decodedWelcome.ProposedGeneration, decodedAdopted.Generation)
	}
	p.observe(postWelcomeExchange{Hello: decodedHello, Welcome: decodedWelcome, Adopted: decodedAdopted, Dropped: drop})
	if !drop {
		if err := clientWriter.WriteMessage(adopted); err != nil {
			return fmt.Errorf("forward Adopted: %w", err)
		}
	}
	return nil
}

// Continue with the same buffered readers used for the observed handshake;
// copying the raw sockets here could discard an already-buffered host frame.
func forwardObservedShimMessages(dst net.Conn, src *shimwire.Reader) {
	writer := shimwire.NewWriter(dst)
	for {
		message, err := src.Read()
		if err != nil {
			return
		}
		if err := writer.WriteMessage(message); err != nil {
			return
		}
	}
}

// repointRecordAtSocket republishes id's record against an interposing socket,
// leaving every other field the live shim published exactly as it is.
func repointRecordAtSocket(t *testing.T, reg *Registry, id Identity, socketPath string) {
	t.Helper()
	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	info, err := os.Stat(socketPath)
	if err != nil {
		t.Fatalf("stat the interposing socket: %v", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("socket device/inode identity is unavailable on this platform")
	}
	record.SocketPath = socketPath
	//nolint:gosec,unconvert // Dev/Ino widths are platform-dependent; both are non-negative identifiers
	record.SocketDevice, record.SocketInode = uint64(stat.Dev), uint64(stat.Ino)
	if err := reg.Put(record); err != nil {
		t.Fatalf("republish the record against the interposing socket: %v", err)
	}
}

// TestAdoptionRetriesAStalledShimInsteadOfCallingItUnreachable is the RED/GREEN
// target. A live shim's record is repointed at a socket that accepts and then
// stalls the first connection for 20s — far past the dial timeout — and answers
// normally afterwards. The pass must retry and ADOPT it. Quarantining it, and
// especially quarantining it socket_unreachable, asserts the shim is gone while
// its harness is running and its socket is accepting.
func TestAdoptionRetriesAStalledShimInsteadOfCallingItUnreachable(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-stall", SessionID: "sess-stalled"}
	startInProcessShim(t, reg, dir, id, 1)

	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	// Interpose in front of the shim's own socket. Everything else about the
	// record — pid, start identity, shim id, process epoch, workarea — stays
	// exactly what the live shim published, so the only thing this test changes
	// is how long the first connection takes to answer.
	proxyPath := dir + "/stall.sock"
	proxy := startStallingProxy(t, proxyPath, record.SocketPath, 3*healthyTimeout)
	repointRecordAtSocket(t, reg, id, proxyPath)

	ctx, cancel := context.WithTimeout(context.Background(), 2*healthyTimeout)
	defer cancel()
	result, err := Adopt(ctx, AdoptOptions{
		Registry:     reg,
		ControllerID: "controller-stall",
		Filter:       func(candidate Identity) bool { return candidate == id },
		// The stalled connection fails when this budget expires; the stall
		// itself outlives the whole pass.
		DialTimeout:      adoptionTestDialTimeout,
		retryDialTimeout: healthyRetries(0),
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()

	if len(result.Quarantined) != 0 {
		q := result.Quarantined[0]
		t.Fatalf("a stalled but live shim was quarantined %q: %s", q.Reason, q.Detail)
	}
	if len(result.Adopted) != 1 || result.Adopted[0].Identity() != id {
		t.Fatalf("adopted = %d controller(s), want the retried lineage", len(result.Adopted))
	}
	if got := proxy.connections.Load(); got < 2 {
		t.Fatalf("adoption made %d connection(s), want a retry after the stalled one", got)
	}
}

// TestAdoptionFailureClassificationSeparatesAbsentFromBusy pins the predicate
// itself, in both directions and by shape rather than by message.
func TestAdoptionFailureClassificationSeparatesAbsentFromBusy(t *testing.T) {
	t.Parallel()
	established := &net.OpError{
		Op: "write", Net: "unix",
		Addr: &net.UnixAddr{Name: "/tmp/x.sock", Net: "unix"},
		Err:  os.ErrDeadlineExceeded,
	}
	tests := []struct {
		name          string
		err           error
		wantReason    QuarantineReason
		wantTransient bool
	}{
		{
			name:       "connect refused is the endpoint answering",
			err:        fmt.Errorf("sessionshim: dial adoption socket: %w", syscall.ECONNREFUSED),
			wantReason: QuarantineSocketUnreachable,
		},
		{
			name:       "socket file gone is the endpoint answering",
			err:        fmt.Errorf("sessionshim: stat shim socket: %w", fs.ErrNotExist),
			wantReason: QuarantineSocketUnreachable,
		},
		{
			name:          "write timeout on an established socket is a busy peer",
			err:           fmt.Errorf("shimwire: write Welcome header: %w", established),
			wantReason:    QuarantineAdoptionFailed,
			wantTransient: true,
		},
		{
			name:          "handshake deadline is a busy peer",
			err:           fmt.Errorf("sessionshim: read hello: %w", context.DeadlineExceeded),
			wantReason:    QuarantineAdoptionFailed,
			wantTransient: true,
		},
		{
			name:          "peer hung up mid-handshake is a busy peer",
			err:           fmt.Errorf("sessionshim: read hello: %w", io.ErrUnexpectedEOF),
			wantReason:    QuarantineAdoptionFailed,
			wantTransient: true,
		},
		{
			// The discriminating case. A net.OpError HAS a Timeout method, so a
			// predicate that only asks whether the method exists calls this
			// transient. Its errno says otherwise: the peer reset an established
			// connection. Neither absent nor merely busy — classify it by what
			// it says, not by what interface it happens to satisfy.
			name: "a reset established connection is neither absent nor busy",
			err: fmt.Errorf("sessionshim: read hello: %w", &net.OpError{
				Op: "read", Net: "unix",
				Addr: &net.UnixAddr{Name: "/tmp/x.sock", Net: "unix"},
				Err:  syscall.ECONNRESET,
			}),
			wantReason: QuarantineAdoptionFailed,
		},
		{
			// Same shape, same reasoning, the other way: a refused connect also
			// arrives inside a net.OpError, and its errno is what makes it the
			// endpoint answering rather than a slow one.
			name: "a refused connect inside an OpError is still the endpoint answering",
			err: fmt.Errorf("sessionshim: dial adoption socket: %w", &net.OpError{
				Op: "dial", Net: "unix",
				Addr: &net.UnixAddr{Name: "/tmp/x.sock", Net: "unix"},
				Err:  syscall.ECONNREFUSED,
			}),
			wantReason: QuarantineSocketUnreachable,
		},
		{
			name:       "a refusal is neither, and is never retried",
			err:        fmt.Errorf("%w: shim refused at hello", ErrAdoptionRefused),
			wantReason: QuarantineIdentityMismatch,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reason, detail := classifyAdoptionFailure(test.err)
			if reason != test.wantReason {
				t.Fatalf("reason = %q, want %q", reason, test.wantReason)
			}
			if detail != test.err.Error() {
				t.Fatalf("detail = %q, want the refusal itself", detail)
			}
			if got := isTransientDialFailure(test.err); got != test.wantTransient {
				t.Fatalf("transient = %v, want %v", got, test.wantTransient)
			}
		})
	}
	if isTransientDialFailure(nil) {
		t.Fatal("a nil error was reported as a transient dial failure")
	}
	if !errors.Is(established, os.ErrDeadlineExceeded) {
		t.Fatal("the fixture's established-socket timeout does not unwrap to a deadline")
	}
}

// TestTransientDialRetryDoesNotReprepareTheCandidate pins B4's rule for a
// candidate whose Welcome never reached the shim: a retry re-dials the
// ALREADY-PREPARED candidate.
//
// Preparation runs inside the handshake, after Hello authentication and before
// the Welcome write. The failed attempt therefore cannot have committed its
// candidate. Asking again would mint a second
// control-plane reservation for a lineage whose first one is admitted and
// undisposed — on a path with no drift to repair and no abandonment verb to
// call. The first answer must be retained and replayed.
func TestTransientDialRetryDoesNotReprepareTheCandidate(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-reprepare", SessionID: "sess-prepared-once"}
	startInProcessShim(t, reg, dir, id, 1)

	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	proxyPath := dir + "/hello.sock"
	proxy := startPostHelloStallProxy(t, proxyPath, record.SocketPath, 1)
	repointRecordAtSocket(t, reg, id, proxyPath)

	var (
		prepareMu sync.Mutex
		prepares  int
	)
	ctx, cancel := context.WithTimeout(context.Background(), 2*healthyTimeout)
	defer cancel()
	result, err := Adopt(ctx, AdoptOptions{
		Registry:         reg,
		ControllerID:     "controller-reprepare",
		Filter:           func(candidate Identity) bool { return candidate == id },
		DialTimeout:      adoptionTestDialTimeout,
		retryDialTimeout: healthyRetries(0),
		Prepare: func(context.Context, AdoptionPreparation) (PreparedAdoption, error) {
			prepareMu.Lock()
			defer prepareMu.Unlock()
			prepares++
			return PreparedAdoption{Correlation: []byte("candidate-1")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()

	if len(result.Quarantined) != 0 {
		q := result.Quarantined[0]
		t.Fatalf("a shim that stalled after Hello was quarantined %q: %s", q.Reason, q.Detail)
	}
	if len(result.Adopted) != 1 {
		t.Fatalf("adopted = %d controller(s), want the retried lineage", len(result.Adopted))
	}
	if got := proxy.connections.Load(); got < 2 {
		t.Fatalf("adoption made %d connection(s), want a retry after the post-Hello stall", got)
	}
	prepareMu.Lock()
	defer prepareMu.Unlock()
	if prepares != 1 {
		t.Fatalf("preparations = %d across %d dials, want exactly 1 — a retry must not mint a second reservation",
			prepares, proxy.connections.Load())
	}
}

// TestPostWelcomeTransientRetryRepreparesAgainstAdvancedGeneration proves the
// complementary ambiguity: a Welcome can commit at the real shim while the
// Adopted reply is lost. The retry's authenticated Hello is then the only
// authoritative generation floor. Replaying the first candidate would violate
// the shim fence; the composing authority must prepare a new candidate against
// that higher floor.
func TestPostWelcomeTransientRetryRepreparesAgainstAdvancedGeneration(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*healthyTimeout)
	defer cancel()
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-reprepare", SessionID: "sess-post-welcome-loss"}
	shim := startInProcessShim(t, reg, dir, id, 1)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cleanupCancel()
		if err := shim.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate post-Welcome fixture shim: %v", err)
		}
	})

	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	proxyPath := dir + "/adopted-loss.sock"
	proxy := startPostWelcomeAdoptedLossProxy(ctx, t, proxyPath, record.SocketPath, true)
	repointRecordAtSocket(t, reg, id, proxyPath)

	var (
		prepareMu sync.Mutex
		floors    []shimwire.Generation
	)
	result, err := Adopt(ctx, AdoptOptions{
		Registry:         reg,
		ControllerID:     "controller-post-welcome-loss",
		Filter:           func(candidate Identity) bool { return candidate == id },
		DialTimeout:      healthyTimeout,
		retryDialTimeout: healthyRetries(0),
		Prepare: func(_ context.Context, evidence AdoptionPreparation) (PreparedAdoption, error) {
			prepareMu.Lock()
			defer prepareMu.Unlock()
			floors = append(floors, evidence.CurrentControllerGeneration)
			return PreparedAdoption{
				ControllerGeneration: evidence.CurrentControllerGeneration + 1,
				Correlation:          []byte(fmt.Sprintf("candidate-from-%d", evidence.CurrentControllerGeneration)),
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()

	if !proxy.retryHelloPreparedBeforeEOF.Load() {
		t.Fatal("retry Hello was not prepared before the first controller received EOF")
	}
	if !proxy.retryAcceptArmedBeforeEOF.Load() {
		t.Fatal("retry client accept was not armed before the first controller received EOF")
	}
	exchanges, proxyErr := proxy.observations()
	if proxyErr != nil {
		t.Fatalf("proxy phase failed: %v; exchanges=%+v; quarantined=%+v", proxyErr, exchanges, result.Quarantined)
	}
	if len(exchanges) != 2 || !exchanges[0].Dropped || exchanges[1].Dropped {
		t.Fatalf("expected one observed lost ACK and one delivered ACK: %+v", exchanges)
	}
	if exchanges[1].Hello.Generation != exchanges[0].Adopted.Generation {
		t.Fatalf("retry Hello did not report committed first generation: %+v", exchanges)
	}
	if len(result.Quarantined) != 0 {
		q := result.Quarantined[0]
		t.Fatalf("a shim whose first Welcome committed was quarantined %q: %s", q.Reason, q.Detail)
	}
	if len(result.Adopted) != 1 {
		t.Fatalf("adopted = %d controller(s), want the retried lineage", len(result.Adopted))
	}
	if got := proxy.connections.Load(); got < 2 || got > 3 {
		t.Fatalf("adoption made %d connection(s), want one retry after the observed lost Adopted reply, plus at most one abandoned dial whose budget expired while the interposer was stalled", got)
	}
	prepareMu.Lock()
	gotFloors := append([]shimwire.Generation(nil), floors...)
	prepareMu.Unlock()
	if len(gotFloors) != 2 {
		t.Fatalf("preparation floors = %v, want exactly the first and advanced Hello floors", gotFloors)
	}
	t.Logf("observed lost ACK generation=%d; retry Hello=%d; preparations=%v; final generation=%d", exchanges[0].Adopted.Generation, exchanges[1].Hello.Generation, gotFloors, result.Adopted[0].Generation())
	if gotFloors[0] != exchanges[0].Hello.Generation || gotFloors[1] != exchanges[1].Hello.Generation {
		t.Fatalf("Prepare floors %v disagree with real Hello exchanges %+v", gotFloors, exchanges)
	}
	if gotFloors[1] != gotFloors[0]+1 {
		t.Fatalf("second preparation floor = %d, want the committed first candidate floor %d", gotFloors[1], gotFloors[0]+1)
	}
	if got := result.Adopted[0].Generation(); got != gotFloors[1]+1 {
		t.Fatalf("adopted generation = %d, want a candidate prepared from the second authenticated floor %d", got, gotFloors[1]+1)
	}
}

// TestPostWelcomeStalledRetryIsAbandonedAndServedAgain deterministically
// reproduces the scheduling segment that exhausts a retry attempt's dial
// budget: the interposer accepts the retry dial and then stalls before
// forwarding any Hello. The stall ends when the controller hangs up — the
// read-hello timeout the full suite once reported — never on a timer, so the
// attempt is abandoned on every run. The loop serves the next attempt with a
// Hello prepared while the stalled one waited, so the recovery attempt's
// budget covers only its own handshake. Exactly one Adopted reply is dropped,
// exactly one lineage is adopted, and the abandoned dial leaves no preparation
// behind: it never lived long enough to see a Hello.
func TestPostWelcomeStalledRetryIsAbandonedAndServedAgain(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*healthyTimeout)
	defer cancel()
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-reprepare", SessionID: "sess-post-welcome-stall"}
	shim := startInProcessShim(t, reg, dir, id, 1)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cleanupCancel()
		if err := shim.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate post-Welcome stall fixture shim: %v", err)
		}
	})

	record, err := reg.Get(id)
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}
	proxyPath := dir + "/adopted-loss-stall.sock"
	// The stall lasts exactly as long as the second attempt's budget: the
	// interposer withholds its Hello until the controller hangs up, and the
	// third attempt is served with a Hello prepared before it dialed.
	proxy := startPostWelcomeAdoptedLossProxyWithStall(ctx, t, proxyPath, record.SocketPath, true, true)
	repointRecordAtSocket(t, reg, id, proxyPath)

	var (
		prepareMu sync.Mutex
		floors    []shimwire.Generation
	)
	began := time.Now()
	result, err := Adopt(ctx, AdoptOptions{
		Registry:         reg,
		ControllerID:     "controller-post-welcome-stall",
		Filter:           func(candidate Identity) bool { return candidate == id },
		DialTimeout:      healthyTimeout,
		retryDialTimeout: healthyRetries(2),
		Prepare: func(_ context.Context, evidence AdoptionPreparation) (PreparedAdoption, error) {
			prepareMu.Lock()
			defer prepareMu.Unlock()
			floors = append(floors, evidence.CurrentControllerGeneration)
			return PreparedAdoption{
				ControllerGeneration: evidence.CurrentControllerGeneration + 1,
				Correlation:          []byte(fmt.Sprintf("candidate-from-%d", evidence.CurrentControllerGeneration)),
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	defer result.Close()

	if !proxy.retryHelloPreparedBeforeEOF.Load() {
		t.Fatal("retry Hello was not prepared before the first controller received EOF")
	}
	if !proxy.retryAcceptArmedBeforeEOF.Load() {
		t.Fatal("retry client accept was not armed before the first controller received EOF")
	}
	if !proxy.stalledRetryAbandoned.Load() {
		t.Fatal("the stalled retry was not abandoned by the controller before it saw a Hello")
	}
	if took := time.Since(began); took >= healthyTimeout {
		t.Fatalf("the pass took %s: the stalled retry had the configured dial timeout, not the shorter cap", took)
	}
	exchanges, proxyErr := proxy.observations()
	if proxyErr != nil {
		t.Fatalf("proxy phase failed: %v; exchanges=%+v; quarantined=%+v", proxyErr, exchanges, result.Quarantined)
	}
	if len(exchanges) != 2 || !exchanges[0].Dropped || exchanges[1].Dropped {
		t.Fatalf("expected one observed lost ACK and one delivered ACK: %+v; quarantined=%+v", exchanges, result.Quarantined)
	}
	if exchanges[1].Hello.Generation != exchanges[0].Adopted.Generation {
		t.Fatalf("retry Hello did not report committed first generation: %+v", exchanges)
	}
	if len(result.Quarantined) != 0 {
		q := result.Quarantined[0]
		t.Fatalf("a shim whose first Welcome committed was quarantined %q: %s", q.Reason, q.Detail)
	}
	if len(result.Adopted) != 1 {
		t.Fatalf("adopted = %d controller(s), want the retried lineage", len(result.Adopted))
	}
	// The stalled second attempt hung up without ever seeing a Hello, so the
	// third attempt is the one that completes the single re-adoption.
	if got := proxy.connections.Load(); got != 3 {
		t.Fatalf("adoption made %d connection(s), want the first dial, one abandoned retry, and the retry that completes it", got)
	}
	prepareMu.Lock()
	gotFloors := append([]shimwire.Generation(nil), floors...)
	prepareMu.Unlock()
	if len(gotFloors) != 2 {
		t.Fatalf("preparation floors = %v, want exactly the first and advanced Hello floors", gotFloors)
	}
	t.Logf("observed lost ACK generation=%d; retry Hello=%d; preparations=%v; final generation=%d", exchanges[0].Adopted.Generation, exchanges[1].Hello.Generation, gotFloors, result.Adopted[0].Generation())
	if gotFloors[0] != exchanges[0].Hello.Generation || gotFloors[1] != exchanges[1].Hello.Generation {
		t.Fatalf("Prepare floors %v disagree with real Hello exchanges %+v", gotFloors, exchanges)
	}
	if gotFloors[1] != gotFloors[0]+1 {
		t.Fatalf("second preparation floor = %d, want the committed first candidate floor %d", gotFloors[1], gotFloors[0]+1)
	}
	if got := result.Adopted[0].Generation(); got != gotFloors[1]+1 {
		t.Fatalf("adopted generation = %d, want a candidate prepared from the second authenticated floor %d", got, gotFloors[1]+1)
	}
}

// TestAdoptionRetryDialTimeoutIsCapped pins B3's bound. Adopt walks records in
// one sequential loop, so a hung record's cost is paid by every lineage behind
// it. The first attempt keeps the caller's timeout — a first dial is not
// evidence of anything yet — and every retry is capped, so the worst case for
// one record is bounded at first + 2s + 2s rather than three full timeouts.
func TestAdoptionRetryDialTimeoutIsCapped(t *testing.T) {
	t.Parallel()
	const defaultDialTimeout = 5 * time.Second
	tests := []struct {
		name       string
		configured time.Duration
		attempt    int
		want       time.Duration
	}{
		{name: "first attempt keeps the default", configured: 0, attempt: 1, want: 0},
		{name: "first attempt keeps a configured value", configured: 9 * time.Second, attempt: 1, want: 9 * time.Second},
		{name: "retry caps the default", configured: 0, attempt: 2, want: adoptionRetryDialTimeout},
		{name: "retry caps a longer configured value", configured: 9 * time.Second, attempt: 3, want: adoptionRetryDialTimeout},
		{name: "retry never raises a shorter one", configured: 250 * time.Millisecond, attempt: 2, want: 250 * time.Millisecond},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := adoptionAttemptDialTimeout(test.configured, test.attempt); got != test.want {
				t.Fatalf("dial timeout = %s, want %s", got, test.want)
			}
		})
	}
	// The bound is pinned by value: the worst case one hung record can cost the
	// serialized pass must stay legible next to a shim orphan deadline.
	if adoptionRetryDialTimeout != 2*time.Second {
		t.Fatalf("retry dial timeout = %s, want 2s", adoptionRetryDialTimeout)
	}
	worst := defaultDialTimeout
	for attempt := 2; attempt <= adoptionDialAttempts; attempt++ {
		worst += adoptionAttemptDialTimeout(0, attempt)
	}
	if worst != 9*time.Second {
		t.Fatalf("worst case for one hung record = %s, want 9s (5+2+2)", worst)
	}
}

// TestResolvePreparedAdoptionValidatesEveryAnswerTheSameWay pins the extracted
// resolver both the handshake and a later re-prepare call. A preparation answer
// that reached the wire through these checks and one that reached a durable
// receipt through none is how a raised floor gets silently dropped.
func TestResolvePreparedAdoptionValidatesEveryAnswerTheSameWay(t *testing.T) {
	t.Parallel()
	cursor := func(v uint64) *uint64 { return &v }
	tests := []struct {
		name     string
		prepared PreparedAdoption
		bounds   PreparedAdoptionBounds
		wantErr  string
		want     ResolvedPreparedAdoption
	}{
		{
			name:     "no answer resolves to nothing",
			prepared: PreparedAdoption{},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
		},
		{
			name:     "a raised cursor is accepted",
			prepared: PreparedAdoption{ResumeFrom: cursor(7)},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
			want:     ResolvedPreparedAdoption{ResumeFrom: 7, ResumeProvided: true},
		},
		{
			name:     "the successor of Hello LastSeq is the ceiling",
			prepared: PreparedAdoption{ResumeFrom: cursor(10)},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
			want:     ResolvedPreparedAdoption{ResumeFrom: 10, ResumeProvided: true},
		},
		{
			name:     "a regressed cursor refuses",
			prepared: PreparedAdoption{ResumeFrom: cursor(3)},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
			wantErr:  "regresses local floor",
		},
		{
			name:     "a cursor past Hello LastSeq+1 refuses",
			prepared: PreparedAdoption{ResumeFrom: cursor(11)},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
			wantErr:  "is ahead of Hello LastSeq",
		},
		{
			name:     "an unset Hello cursor bounds nothing, so it refuses",
			prepared: PreparedAdoption{ResumeFrom: cursor(5)},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: ^uint64(0)},
			wantErr:  "is ahead of Hello LastSeq",
		},
		{
			name:     "a prepared cursor against a static one refuses",
			prepared: PreparedAdoption{ResumeFrom: cursor(7)},
			bounds:   PreparedAdoptionBounds{StaticResumeConfigured: true, LocalResumeFrom: 4, HelloLastSeq: 9},
			wantErr:  "both configured",
		},
		{
			name:     "a prepared generation is returned",
			prepared: PreparedAdoption{ControllerGeneration: 12},
			bounds:   PreparedAdoptionBounds{LocalResumeFrom: 4, HelloLastSeq: 9},
			want:     ResolvedPreparedAdoption{ControllerGeneration: 12},
		},
		{
			name:     "a prepared generation against a static one refuses",
			prepared: PreparedAdoption{ControllerGeneration: 12},
			bounds:   PreparedAdoptionBounds{StaticGenerationConfigured: true, LocalResumeFrom: 4, HelloLastSeq: 9},
			wantErr:  "both configured",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolvePreparedAdoption(test.prepared, test.bounds)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, test.wantErr)
				}
				if !errors.Is(err, ErrAdoptionPreparation) {
					t.Fatalf("error %v is not classified as a preparation failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.ControllerGeneration != test.want.ControllerGeneration ||
				got.ResumeFrom != test.want.ResumeFrom || got.ResumeProvided != test.want.ResumeProvided {
				t.Fatalf("resolved = %+v, want %+v", got, test.want)
			}
		})
	}
}

// TestHandshakeWiresTheRealBoundsIntoTheResolver pins the handshake's CALL to
// ResolvePreparedAdoption, not the resolver itself.
//
// The resolver has its own table, but a table proves only that the function
// refuses what it is told to refuse. Nothing there notices a caller that hands
// it `StaticResumeConfigured: false`, `StaticGenerationConfigured: false`, or
// `LocalResumeFrom: 0` regardless of what it actually has — and each of those
// silently disables one whole check. Now that a second caller passes different
// bounds, the wiring is the part that can drift.
//
// Each case configures the real condition and requires the refusal it implies.
func TestHandshakeWiresTheRealBoundsIntoTheResolver(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	cursor := func(v uint64) *uint64 { return &v }
	tests := []struct {
		name    string
		session string
		options func() ControllerOptions
		wantErr string
	}{
		{
			// StaticResumeConfigured: the caller already fixed the cursor, so a
			// prepared one is a second authority rather than the answer.
			name:    "an externally configured resume conflicts with a prepared one",
			session: "sess-static-resume",
			options: func() ControllerOptions {
				return ControllerOptions{
					ControllerID:               "controller-static-resume",
					ResumeFrom:                 1,
					ResumeExternallyConfigured: true,
					PrepareAdoption: func(evidence AdoptionPreparation) (PreparedAdoption, error) {
						return PreparedAdoption{ResumeFrom: cursor(evidence.LastHostSeq + 1)}, nil
					},
				}
			},
			wantErr: "static and proof-resolved resume cursors are both configured",
		},
		{
			// StaticGenerationConfigured: same shape, on the generation axis.
			name:    "a static generation conflicts with a prepared one",
			session: "sess-static-generation",
			options: func() ControllerOptions {
				return ControllerOptions{
					ControllerID:   "controller-static-generation",
					NextGeneration: func(current shimwire.Generation) shimwire.Generation { return current + 1 },
					PrepareAdoption: func(evidence AdoptionPreparation) (PreparedAdoption, error) {
						return PreparedAdoption{
							ControllerGeneration: evidence.CurrentControllerGeneration + 1,
							ResumeFrom:           cursor(evidence.LastHostSeq + 1),
						}, nil
					},
				}
			},
			wantErr: "prepared and static controller generations are both configured",
		},
		{
			// HelloLastSeq: the AUTHENTICATED ceiling. A loosened value handed to
			// the resolver would accept a prepared cursor that skips frames the
			// shim never had.
			name:    "a prepared cursor past the authenticated Hello cursor is refused",
			session: "sess-hello-ceiling",
			options: func() ControllerOptions {
				return ControllerOptions{
					ControllerID: "controller-hello-ceiling",
					PrepareAdoption: func(evidence AdoptionPreparation) (PreparedAdoption, error) {
						// One past the ceiling: LastSeq+1 is the highest legal
						// cursor, so LastSeq+2 asks to resume from a frame the
						// shim has never produced.
						return PreparedAdoption{ResumeFrom: cursor(evidence.LastHostSeq + 2)}, nil
					},
				}
			},
			wantErr: "is ahead of Hello LastSeq",
		},
		{
			// LocalResumeFrom: the floor a prepared cursor may raise and never
			// regress. A zero handed to the resolver disables it outright.
			name:    "a prepared cursor under the local floor is refused",
			session: "sess-local-floor",
			options: func() ControllerOptions {
				return ControllerOptions{
					ControllerID: "controller-local-floor",
					PrepareAdoption: func(AdoptionPreparation) (PreparedAdoption, error) {
						return PreparedAdoption{ResumeFrom: cursor(0)}, nil
					},
				}
			},
			wantErr: "regresses local floor",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			id := Identity{OrgID: "org-bounds", SessionID: test.session}
			startInProcessShim(t, reg, dir, id, 1)
			rec, err := reg.Get(id)
			if err != nil {
				t.Fatalf("read the published record: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			ctrl, dialErr := Dial(ctx, rec, test.options())
			if dialErr == nil {
				_ = ctrl.Close()
				t.Fatal("the handshake accepted a preparation answer its own bounds forbid")
			}
			if !strings.Contains(dialErr.Error(), test.wantErr) {
				t.Fatalf("refusal %v does not contain %q", dialErr, test.wantErr)
			}
			if !errors.Is(dialErr, ErrAdoptionPreparation) {
				t.Fatalf("refusal %v is not classified as a preparation failure", dialErr)
			}
		})
	}
}
