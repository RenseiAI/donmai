package attachclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
	attachwirev2 "github.com/RenseiAI/donmai/attachwire/v2"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/coder/websocket"
)

func v2TestToken(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	claims := map[string]any{
		"sessionId": "session-v2", "roomId": "session-v2", "role": "host",
		"epoch": 3, "carrier_epoch": 9,
		"handoff_nonce":                    base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		"prepared_correlation_digest":      strings.Repeat("a", 64),
		"proof_schema_version":             "2",
		"store_authority_id":               "store-v2-test",
		"proof_revision":                   "1",
		"proof_digest":                     strings.Repeat("b", 64),
		"carrier_boundary":                 "4",
		"resolved_boundary":                "4",
		"last_host_seq":                    "4",
		"reservation_request_id":           "223e4567-e89b-42d3-a456-426614174000",
		"reservation_request_digest":       strings.Repeat("c", 64),
		"reserved_candidate_carrier_epoch": "9",
		"carrier_epoch_floor":              "9",
		"predecessor_abandonment":          nil,
		"protocol":                         attachwirev2.ProtocolVersion,
		"orgId":                            "org-v2",
		"iat":                              time.Now().Add(-time.Minute).Unix(),
		"exp":                              time.Now().Add(time.Hour).Unix(),
		"aud":                              "relay",
		"jti":                              "123e4567-e89b-42d3-a456-426614174000",
	}
	if mutate != nil {
		mutate(claims)
	}
	header, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 64))
}

func v2TestProofV1Token(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	return v2TestToken(t, func(claims map[string]any) {
		delete(claims, "proof_schema_version")
		delete(claims, "carrier_epoch_floor")
		delete(claims, "predecessor_abandonment")
		if mutate != nil {
			mutate(claims)
		}
	})
}

func v2TokenWithRawPayload(t *testing.T, token string, payload []byte) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal("test token is malformed")
	}
	return parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload) + "." + parts[2]
}

func readV2TestFrame(ctx context.Context, conn *websocket.Conn) (attachwire.Frame, []byte, error) {
	kind, raw, err := conn.Read(ctx)
	if err != nil {
		return attachwire.Frame{}, nil, err
	}
	if kind != websocket.MessageBinary {
		return attachwire.Frame{}, nil, fmt.Errorf("message kind %v is not binary", kind)
	}
	frame, err := attachwire.DecodeFrame(raw)
	return frame, raw, err
}

func v2ControlFromFrame(frame attachwire.Frame) (attachwire.ControlMessage, error) {
	payload, err := attachwire.DecodeControlPayload(frame.Payload)
	if err != nil {
		return nil, err
	}
	return attachwirev2.DecodeControl(payload)
}

func v2ResumeSnapshot(sequence uint64) attachwire.Frame {
	return attachwire.Frame{
		Type: attachwire.TypeSnapshot, Seq: sequence,
		Payload: (attachwire.SnapshotEnvelope{
			AtSeq: sequence - 1, SnapFormat: attachwire.SnapFormatScreen, Snap: []byte{1, 2, 3},
		}).Encode(),
	}
}

func TestV2CandidateActivationAndDurableAckOrdering(t *testing.T) {
	outputSeen := make(chan struct{})
	allowOutputAck := make(chan struct{})
	retryFirstSeen := make(chan struct{})
	serverErr := make(chan error, 1)
	candidateSnapshot := v2ResumeSnapshot(5)
	output := attachwire.Frame{Type: attachwire.TypeOutput, Seq: 6, Payload: []byte{0, 0xff, '\r', '\n'}}
	recoverySnapshot := attachwire.Frame{Type: attachwire.TypeSnapshot, Seq: 9, Payload: []byte{9, 0, 0xff}}
	retryOutput := attachwire.Frame{Type: attachwire.TypeOutput, Seq: 10, Payload: []byte("retry-exact")}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		frame, _, err := readV2TestFrame(ctx, conn)
		if err != nil {
			serverErr <- err
			return
		}
		message, err := v2ControlFromFrame(frame)
		if err != nil || message.ControlType() != attachwire.CtrlSubscribe {
			serverErr <- fmt.Errorf("first frame = %T/%v", message, err)
			return
		}
		request, _ := attachwirev2.BuildControlFrame(attachwire.SnapshotRequest{Reason: attachwire.ReasonResync})
		if err := conn.Write(ctx, websocket.MessageBinary, request.Encode()); err != nil {
			serverErr <- err
			return
		}
		_, raw, err := readV2TestFrame(ctx, conn)
		if err != nil || string(raw) != string(candidateSnapshot.Encode()) {
			serverErr <- fmt.Errorf("candidate Snapshot raw mismatch: %v", err)
			return
		}
		frame, _, err = readV2TestFrame(ctx, conn)
		message, controlErr := v2ControlFromFrame(frame)
		if err != nil || controlErr != nil || message.ControlType() != attachwirev2.CtrlCarrierActivate {
			serverErr <- fmt.Errorf("activation frame = %T/%v/%v", message, err, controlErr)
			return
		}
		// Keep the first activation in flight long enough for the second caller to
		// join it. An implementation that emits once per caller queues a duplicate
		// here, which the next exact raw-frame assertion rejects.
		time.Sleep(50 * time.Millisecond)
		active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 5})
		if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
			serverErr <- err
			return
		}
		_, raw, err = readV2TestFrame(ctx, conn)
		if err != nil || string(raw) != string(output.Encode()) {
			serverErr <- fmt.Errorf("output raw mismatch: %v", err)
			return
		}
		close(outputSeen)
		<-allowOutputAck
		ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 6})
		if err := conn.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
			serverErr <- err
			return
		}
		frame, _, err = readV2TestFrame(ctx, conn)
		message, controlErr = v2ControlFromFrame(frame)
		gap, gapOK := message.(attachwirev2.HostGap)
		if err != nil || controlErr != nil || !gapOK || gap.FromSeq != 7 || gap.ToSeq != 8 {
			serverErr <- fmt.Errorf("gap frame = %#v/%v/%v", message, err, controlErr)
			return
		}
		_, raw, err = readV2TestFrame(ctx, conn)
		if err != nil || string(raw) != string(recoverySnapshot.Encode()) {
			serverErr <- fmt.Errorf("recovery Snapshot raw mismatch: %v", err)
			return
		}
		gapAck, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 9})
		if err := conn.Write(ctx, websocket.MessageBinary, gapAck.Encode()); err != nil {
			serverErr <- err
			return
		}
		_, raw, err = readV2TestFrame(ctx, conn)
		if err != nil || !bytes.Equal(raw, retryOutput.Encode()) {
			serverErr <- fmt.Errorf("first retry output mismatch: %v", err)
			return
		}
		close(retryFirstSeen)
		_, raw, err = readV2TestFrame(ctx, conn)
		if err != nil || !bytes.Equal(raw, retryOutput.Encode()) {
			serverErr <- fmt.Errorf("exact replay output mismatch: %v", err)
			return
		}
		retryAck, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10})
		if err := conn.Write(ctx, websocket.MessageBinary, retryAck.Encode()); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL:        strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource:      func(context.Context) (string, error) { return v2TestToken(t, nil), nil },
		DurableHighWater: 4,
	})
	if err != nil {
		t.Fatalf("DialV2HostCandidate: %v", err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err != nil {
		t.Fatalf("WaitMandatorySnapshotRequest: %v", err)
	}
	if err := candidate.SendCandidateSnapshot(ctx, candidateSnapshot.Encode()); err != nil {
		t.Fatalf("SendCandidateSnapshot: %v", err)
	}
	if err := candidate.SendRawFrameDurable(ctx, output.Encode()); err == nil {
		t.Fatal("durable event succeeded before carrier_active")
	}
	type activationResult struct {
		ack uint64
		err error
	}
	activationStart := make(chan struct{})
	activationDone := make(chan activationResult, 2)
	for range 2 {
		go func() {
			<-activationStart
			ack, activateErr := candidate.Activate(ctx)
			activationDone <- activationResult{ack: ack, err: activateErr}
		}()
	}
	close(activationStart)
	for range 2 {
		result := <-activationDone
		if result.err != nil || result.ack != 5 {
			t.Fatalf("concurrent Activate = %d, %v; want shared ack 5", result.ack, result.err)
		}
	}
	durableDone := make(chan error, 1)
	go func() { durableDone <- candidate.OnSessionEventDurable(ctx, output.Encode()) }()
	select {
	case <-outputSeen:
	case <-ctx.Done():
		t.Fatal("relay did not receive output")
	}
	select {
	case err := <-durableDone:
		t.Fatalf("durable callback returned before host_ack: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(allowOutputAck)
	if err := <-durableDone; err != nil {
		t.Fatalf("durable callback after host_ack: %v", err)
	}
	if err := candidate.DeclareHostGap(ctx, 8, 9); err == nil {
		t.Fatal("host gap not contiguous with ackSeq+1 was accepted")
	}
	if err := candidate.DeclareHostGap(ctx, 7, 8); err != nil {
		t.Fatalf("DeclareHostGap: %v", err)
	}
	if err := candidate.SendRawFrameDurable(ctx, recoverySnapshot.Encode()); err != nil {
		t.Fatalf("durable recovery Snapshot: %v", err)
	}
	// Relay receipt can precede Write returning. Expire only during the ack wait.
	shortCtx := testlimit.DeadlineOnce(t, "the relay to receive the frame and the sender to record it as pending", func() bool {
		select {
		case <-retryFirstSeen:
			candidate.mu.Lock()
			defer candidate.mu.Unlock()
			return candidate.pendingSeq == retryOutput.Seq
		default:
			return false
		}
	})
	if err := candidate.SendRawFrameDurable(shortCtx, retryOutput.Encode()); !errors.Is(err, context.DeadlineExceeded) || shortCtx.Err() == nil {
		t.Fatalf("unacknowledged send = %v, want deadline", err)
	}
	if err := candidate.DeclareHostGap(ctx, 10, 11); err == nil {
		t.Fatal("host gap overtook an unacknowledged exact frame")
	}
	changedRetry := retryOutput
	changedRetry.Payload = []byte("changed")
	if err := candidate.SendRawFrameDurable(ctx, changedRetry.Encode()); err == nil {
		t.Fatal("changed raw bytes for a pending sequence were accepted")
	}
	if err := candidate.SendRawFrameDurable(ctx, retryOutput.Encode()); err != nil {
		t.Fatalf("exact pending replay: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2HostAckCannotAdvanceBeyondSentContiguousFrames(t *testing.T) {
	candidate := &V2HostCandidate{
		claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9},
		active: true, ackSeq: 6, highestSent: 6, notify: make(chan struct{}), closedCh: make(chan struct{}),
	}
	if err := candidate.acceptHostAck(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 7}); err == nil {
		t.Fatal("future host_ack advanced beyond the exact sent stream")
	}
	if candidate.ackSeq != 6 {
		t.Fatalf("future host_ack mutated cursor to %d", candidate.ackSeq)
	}
}

func TestV2ActiveResumeAcceptsImmediateExactCarrierActiveWithoutSnapshot(t *testing.T) {
	serverErr := make(chan error, 1)
	framesSent := make(chan struct{})
	inputSeen := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		frame, _, err := readV2TestFrame(ctx, conn)
		message, controlErr := v2ControlFromFrame(frame)
		if err != nil || controlErr != nil || message.ControlType() != attachwire.CtrlSubscribe {
			serverErr <- fmt.Errorf("active resume first frame = %T/%v/%v", message, err, controlErr)
			return
		}
		active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
			serverErr <- err
			return
		}
		input := attachwire.Frame{Type: attachwire.TypeInput, Payload: (attachwire.InputPayload{
			InputSeq: 1, UserID: []byte("viewer"), Data: []byte("queued-before-local-publication"),
		}).Encode()}
		if err := conn.Write(ctx, websocket.MessageBinary, input.Encode()); err != nil {
			serverErr <- err
			return
		}
		close(framesSent)
		quietCtx, quietCancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer quietCancel()
		if _, _, err := readV2TestFrame(quietCtx, conn); err == nil {
			serverErr <- errors.New("active resume emitted an unexpected Snapshot or carrier_activate")
			return
		}
		serverErr <- nil
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) { return v2TestToken(t, nil), nil },
		ResumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		},
		OnInput: func(context.Context, attachwire.InputPayload) error {
			inputSeen <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err == nil {
		t.Fatal("active resume waited for a duplicate mandatory Snapshot")
	}
	<-framesSent
	select {
	case <-inputSeen:
		t.Fatal("queued active-resume Input crossed before local publication")
	case <-time.After(50 * time.Millisecond):
	}
	if ack, err := candidate.Activate(ctx); err != nil || ack != 12 {
		t.Fatalf("active resume = %d, %v", ack, err)
	}
	select {
	case <-inputSeen:
	case <-ctx.Done():
		t.Fatal("queued active-resume Input did not drain after local publication")
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ActiveResumeKeepsAuthorityClosedUntilLocalPublication(t *testing.T) {
	var inputCalls, resizeCalls, killCalls atomic.Int64
	candidate := &V2HostCandidate{
		cfg: V2HostConfig{
			OnInput: func(context.Context, attachwire.InputPayload) error {
				inputCalls.Add(1)
				return nil
			},
			OnResize: func(context.Context, attachwire.ResizePayload) error {
				resizeCalls.Add(1)
				return nil
			},
			OnKill: func(context.Context, attachwire.Kill) error {
				killCalls.Add(1)
				return nil
			},
		},
		claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9}, ackSeq: 12, highestSent: 12,
		resumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		},
		notify: make(chan struct{}), closedCh: make(chan struct{}), localActiveCh: make(chan struct{}),
	}
	if err := candidate.acceptCarrierActive(attachwirev2.CarrierActive{
		PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
	}); err != nil {
		t.Fatal(err)
	}
	if !candidate.remoteActive || candidate.active {
		t.Fatalf("remote/local activation = %v/%v, want true/false", candidate.remoteActive, candidate.active)
	}
	ackVersion := candidate.ackVersion
	input := attachwire.Frame{Type: attachwire.TypeInput, Payload: (attachwire.InputPayload{
		InputSeq: 1, UserID: []byte("viewer"), Data: []byte("blocked"),
	}).Encode()}
	resizePayload, err := (attachwire.ResizePayload{Cols: 100, Rows: 40}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	resize := attachwire.Frame{Type: attachwire.TypeResize, Payload: resizePayload}
	stopSignal := "SIGTERM"
	kill := mustFrame(t, attachwire.Kill{Reason: attachwire.KillStopped, Signal: &stopSignal})
	done := []chan error{make(chan error, 1), make(chan error, 1), make(chan error, 1)}
	for i, frame := range []attachwire.Frame{input, resize, kill} {
		go func() { done[i] <- candidate.handleV2Inbound(context.Background(), frame) }()
	}
	for i := range done {
		select {
		case err := <-done[i]:
			t.Fatalf("pre-release callback %d did not wait: %v", i, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if inputCalls.Load() != 0 || resizeCalls.Load() != 0 || killCalls.Load() != 0 || candidate.ackVersion != ackVersion {
		t.Fatalf("pre-publication effects = input:%d resize:%d kill:%d ackVersion:%d->%d",
			inputCalls.Load(), resizeCalls.Load(), killCalls.Load(), ackVersion, candidate.ackVersion)
	}
	if ack, err := candidate.ActivateRemote(context.Background()); err != nil || ack != 12 {
		t.Fatalf("remote activation = %d, %v", ack, err)
	}
	if inputCalls.Load() != 0 || resizeCalls.Load() != 0 || killCalls.Load() != 0 {
		t.Fatalf("remote ACK released local callbacks: input:%d resize:%d kill:%d",
			inputCalls.Load(), resizeCalls.Load(), killCalls.Load())
	}
	candidate.mu.Lock()
	remotelyReleasedLocalAuthority := candidate.active
	candidate.mu.Unlock()
	if remotelyReleasedLocalAuthority {
		t.Fatal("remote ACK marked the candidate locally active")
	}
	if err := candidate.SendRawFrameDurable(context.Background(), (attachwire.Frame{
		Type: attachwire.TypeOutput, Seq: 13, Payload: []byte("blocked-durable"),
	}).Encode()); err == nil {
		t.Fatal("remote ACK released durable ordinary output")
	}
	candidate.ReleaseLocalAuthority()
	for i := range done {
		if err := <-done[i]; err != nil {
			t.Fatalf("post-release callback %d: %v", i, err)
		}
	}
	if inputCalls.Load() != 1 || resizeCalls.Load() != 1 || killCalls.Load() != 1 {
		t.Fatalf("local release callback counts = input:%d resize:%d kill:%d",
			inputCalls.Load(), resizeCalls.Load(), killCalls.Load())
	}
	candidate.ReleaseLocalAuthority()
	if inputCalls.Load() != 1 || resizeCalls.Load() != 1 || killCalls.Load() != 1 {
		t.Fatalf("idempotent local release duplicated callbacks: input:%d resize:%d kill:%d",
			inputCalls.Load(), resizeCalls.Load(), killCalls.Load())
	}
}

func TestV2PartialRemoteActivationLeavesEarlierCarrierLocallyClosed(t *testing.T) {
	newActiveResume := func(onInput func()) *V2HostCandidate {
		return &V2HostCandidate{
			cfg: V2HostConfig{OnInput: func(context.Context, attachwire.InputPayload) error {
				if onInput != nil {
					onInput()
				}
				return nil
			}},
			claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9}, ackSeq: 12, highestSent: 12,
			resumeDisposition: &V2ResumeDisposition{
				ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
				State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
			},
			notify: make(chan struct{}), closedCh: make(chan struct{}), localActiveCh: make(chan struct{}),
		}
	}
	var inputCalls int
	carrierA := newActiveResume(func() { inputCalls++ })
	if err := carrierA.acceptCarrierActive(attachwirev2.CarrierActive{
		PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
	}); err != nil {
		t.Fatal(err)
	}
	if ack, err := carrierA.ActivateRemote(context.Background()); err != nil || ack != 12 {
		t.Fatalf("carrier A remote activation = %d, %v", ack, err)
	}
	carrierB := newActiveResume(nil)
	failedCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := carrierB.ActivateRemote(failedCtx); err == nil {
		t.Fatal("carrier B remote activation unexpectedly succeeded")
	}
	if carrierA.active || inputCalls != 0 {
		t.Fatalf("partial remote set released carrier A: active=%v inputCalls=%d", carrierA.active, inputCalls)
	}
	input := attachwire.Frame{Type: attachwire.TypeInput, Payload: (attachwire.InputPayload{
		InputSeq: 1, UserID: []byte("viewer"), Data: []byte("still-blocked"),
	}).Encode()}
	inputDone := make(chan error, 1)
	go func() { inputDone <- carrierA.handleV2Inbound(context.Background(), input) }()
	select {
	case err := <-inputDone:
		t.Fatalf("carrier A input did not remain blocked after B failure: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	carrierA.ReleaseLocalAuthority()
	if err := <-inputDone; err != nil || inputCalls != 1 {
		t.Fatalf("carrier A release after complete-set recovery = calls:%d err:%v", inputCalls, err)
	}
}

func TestV2LegacyActivateStillReleasesLocalAuthority(t *testing.T) {
	var inputCalls int
	candidate := &V2HostCandidate{
		cfg: V2HostConfig{OnInput: func(context.Context, attachwire.InputPayload) error {
			inputCalls++
			return nil
		}},
		claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9}, ackSeq: 12, highestSent: 12,
		resumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		},
		notify: make(chan struct{}), closedCh: make(chan struct{}), localActiveCh: make(chan struct{}),
	}
	if err := candidate.acceptCarrierActive(attachwirev2.CarrierActive{
		PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
	}); err != nil {
		t.Fatal(err)
	}
	if ack, err := candidate.Activate(context.Background()); err != nil || ack != 12 {
		t.Fatalf("legacy Activate = %d, %v", ack, err)
	}
	input := attachwire.Frame{Type: attachwire.TypeInput, Payload: (attachwire.InputPayload{
		InputSeq: 1, UserID: []byte("viewer"), Data: []byte("legacy-open"),
	}).Encode()}
	if err := candidate.handleV2Inbound(context.Background(), input); err != nil || inputCalls != 1 {
		t.Fatalf("legacy Activate local authority = calls:%d err:%v", inputCalls, err)
	}
}

func TestV2ReceiptStoredResumeActivatesExactPendingSnapshotWithoutResend(t *testing.T) {
	snapshot := v2ResumeSnapshot(12)
	carrierActiveConsumed := make(chan struct{})
	releaseServer := make(chan struct{})
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		frame, _, err := readV2TestFrame(ctx, conn)
		message, controlErr := v2ControlFromFrame(frame)
		if err != nil || controlErr != nil || message.ControlType() != attachwire.CtrlSubscribe {
			serverErr <- fmt.Errorf("pending resume first frame = %T/%v/%v", message, err, controlErr)
			return
		}
		frame, _, err = readV2TestFrame(ctx, conn)
		message, controlErr = v2ControlFromFrame(frame)
		if err != nil || controlErr != nil || message.ControlType() != attachwirev2.CtrlCarrierActivate {
			serverErr <- fmt.Errorf("pending resume emitted duplicate Snapshot before activation: %s/%T/%v/%v", frame.Type, message, err, controlErr)
			return
		}
		active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
			serverErr <- err
			return
		}
		// Keep the leg open until Activate has consumed the exact acknowledgement.
		// Closing immediately after Write races the client's read loop and turns a
		// successful carrier_active into an EOF.
		select {
		case <-carrierActiveConsumed:
		case <-releaseServer:
			serverErr <- errors.New("client did not consume exact carrier_active")
			return
		}
		serverErr <- nil
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(releaseServer) })

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return v2TestToken(t, func(claims map[string]any) {
				claims["carrier_boundary"] = "10"
				claims["resolved_boundary"] = "11"
				claims["last_host_seq"] = "11"
			}), nil
		},
		ResumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10,
			CandidateSnapshotSeq: 12, CandidateSnapshot: snapshot.Encode(),
			GapFromSeq: 11, GapToSeq: 11, GapReason: attachwirev2.GapControllerUnforwarded,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err == nil {
		t.Fatal("receipt-stored resume waited for a duplicate mandatory Snapshot")
	}
	if err := candidate.SendCandidateSnapshot(ctx, snapshot.Encode()); err == nil {
		t.Fatal("receipt-stored resume resent its staged Snapshot")
	}
	ack, err := candidate.Activate(ctx)
	if err != nil {
		t.Fatalf("receipt-stored resume = %d, %v", ack, err)
	}
	close(carrierActiveConsumed)
	if ack != 12 {
		t.Fatalf("receipt-stored resume acknowledgement = %d, want 12", ack)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ReceiptStoredResumeRequiresExactCarrierActive(t *testing.T) {
	snapshot := v2ResumeSnapshot(12)
	for _, test := range []struct {
		name   string
		active *attachwirev2.CarrierActive
	}{
		{name: "omitted"},
		{name: "wrong cursor", active: &attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 11}},
	} {
		t.Run(test.name, func(t *testing.T) {
			carrierActiveRejected := make(chan struct{})
			releaseServer := make(chan struct{})
			serverErr := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
				if err != nil {
					serverErr <- err
					return
				}
				defer conn.CloseNow() //nolint:errcheck
				ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
				defer cancel()
				frame, _, err := readV2TestFrame(ctx, conn)
				message, controlErr := v2ControlFromFrame(frame)
				if err != nil || controlErr != nil || message.ControlType() != attachwire.CtrlSubscribe {
					serverErr <- fmt.Errorf("pending resume first frame = %T/%v/%v", message, err, controlErr)
					return
				}
				frame, _, err = readV2TestFrame(ctx, conn)
				message, controlErr = v2ControlFromFrame(frame)
				if err != nil || controlErr != nil || message.ControlType() != attachwirev2.CtrlCarrierActivate {
					serverErr <- fmt.Errorf("pending resume activation frame = %T/%v/%v", message, err, controlErr)
					return
				}
				if test.active != nil {
					active, err := attachwirev2.BuildControlFrame(*test.active)
					if err != nil {
						serverErr <- err
						return
					}
					if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
						serverErr <- err
						return
					}
					select {
					case <-carrierActiveRejected:
					case <-releaseServer:
						serverErr <- errors.New("client did not reject wrong carrier_active")
						return
					}
				}
				serverErr <- nil
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(releaseServer) })

			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
				AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
				TokenSource: func(context.Context) (string, error) {
					return v2TestToken(t, func(claims map[string]any) {
						claims["carrier_boundary"] = "10"
						claims["resolved_boundary"] = "11"
						claims["last_host_seq"] = "11"
					}), nil
				},
				ResumeDisposition: &V2ResumeDisposition{
					ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
					State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10,
					CandidateSnapshotSeq: 12, CandidateSnapshot: snapshot.Encode(),
					GapFromSeq: 11, GapToSeq: 11, GapReason: attachwirev2.GapControllerUnforwarded,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer candidate.Close() //nolint:errcheck
			ack, err := candidate.Activate(ctx)
			if err == nil {
				t.Fatalf("receipt-stored resume accepted %s carrier_active with acknowledgement %d", test.name, ack)
			}
			if test.active != nil {
				if !strings.Contains(err.Error(), "carrier_active cursor is outside the exact sent stream") {
					t.Fatalf("wrong carrier_active error = %v", err)
				}
				close(carrierActiveRejected)
			}
			if err := <-serverErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestV2ResumeDispositionRejectsMismatchedFrameCarrierAndAck(t *testing.T) {
	snapshot := v2ResumeSnapshot(12)
	base := V2HostConfig{
		AttachURL: "ws://example.invalid/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return "unused", nil
		},
		ResumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10,
			CandidateSnapshotSeq: 12, CandidateSnapshot: snapshot.Encode(),
		},
	}
	for name, mutate := range map[string]func(*V2HostConfig){
		"frame sequence": func(config *V2HostConfig) {
			config.ResumeDisposition.CandidateSnapshotSeq++
		},
		"frame correlation": func(config *V2HostConfig) {
			changed := v2ResumeSnapshot(12)
			envelope, _ := attachwire.DecodeSnapshotEnvelope(changed.Payload)
			envelope.AtSeq--
			changed.Payload = envelope.Encode()
			config.ResumeDisposition.CandidateSnapshot = changed.Encode()
		},
		"ack cursor": func(config *V2HostConfig) { config.DurableHighWater = 9 },
	} {
		config := base
		resume := cloneV2ResumeDisposition(*base.ResumeDisposition)
		config.ResumeDisposition = &resume
		mutate(&config)
		if err := config.withDefaults(); err == nil {
			t.Errorf("%s mismatch was accepted", name)
		}
	}
	wrongCarrier := base
	resume := cloneV2ResumeDisposition(*base.ResumeDisposition)
	resume.PTYEpoch++
	wrongCarrier.ResumeDisposition = &resume
	wrongCarrier.TokenSource = func(context.Context) (string, error) { return v2TestToken(t, nil), nil }
	if _, err := DialV2HostCandidate(context.Background(), wrongCarrier); err == nil {
		t.Fatal("resume disposition from another authenticated PTY/carrier was accepted")
	}

	active := &V2HostCandidate{
		claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9}, ackSeq: 12, highestSent: 12,
		resumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		},
		notify: make(chan struct{}), closedCh: make(chan struct{}),
	}
	if err := active.acceptCarrierActive(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 11}); err == nil || active.active {
		t.Fatal("active resume accepted a changed journal high-water")
	}
	pending := &V2HostCandidate{
		claims: v2HostClaims{Epoch: 3, CarrierEpoch: 9}, ackSeq: 10, highestSent: 12,
		candidateSent: true, pendingSeq: 12, pendingRaw: snapshot.Encode(),
		resumeDisposition: &V2ResumeDisposition{
			ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeSameHandoff,
			State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10, CandidateSnapshotSeq: 12,
		},
		notify: make(chan struct{}), closedCh: make(chan struct{}),
	}
	if err := pending.acceptCarrierActive(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10}); err == nil || pending.active {
		t.Fatal("receipt-stored resume accepted an ack that did not cover its staged Snapshot")
	}
	duplicateRequest, err := attachwirev2.BuildControlFrame(attachwire.SnapshotRequest{Reason: attachwire.ReasonResync})
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.handleV2Inbound(context.Background(), duplicateRequest); err == nil {
		t.Fatal("receipt-stored resume accepted a duplicate mandatory Snapshot request")
	}
}

func TestV2ResumeDispositionReleasedV0684CallerNormalizesToRetainedProofV1(t *testing.T) {
	config := V2HostConfig{
		AttachURL:   "ws://example.invalid/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) { return v2TestProofV1Token(t, nil), nil },
		ResumeDisposition: &V2ResumeDisposition{
			State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12,
		},
	}
	if err := config.withDefaults(); err != nil {
		t.Fatalf("released active caller: %v", err)
	}
	if config.ResumeDisposition.ProofSchemaVersion != V2ProofSchemaV1 ||
		config.ResumeDisposition.Authority != V2ResumeSameHandoff {
		t.Fatalf("released active caller normalized to %q/%q",
			config.ResumeDisposition.ProofSchemaVersion, config.ResumeDisposition.Authority)
	}
	claims, err := parseV2HostClaims(v2TestProofV1Token(t, nil), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateV2ProofDisposition(claims, config); err != nil {
		t.Fatalf("released active proof-v1 caller: %v", err)
	}

	snapshot := v2ResumeSnapshot(12)
	pending := V2HostConfig{
		AttachURL:   "ws://example.invalid/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) { return v2TestProofV1Token(t, nil), nil },
		ResumeDisposition: &V2ResumeDisposition{
			State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 10,
			CandidateSnapshotSeq: 12, CandidateSnapshot: snapshot.Encode(),
			GapFromSeq: 11, GapToSeq: 11, GapReason: attachwirev2.GapControllerUnforwarded,
		},
	}
	if err := pending.withDefaults(); err != nil {
		t.Fatalf("released receipt-stored caller: %v", err)
	}
	pendingClaims, err := parseV2HostClaims(v2TestProofV1Token(t, func(claims map[string]any) {
		claims["carrier_boundary"] = "10"
		claims["resolved_boundary"] = "11"
		claims["last_host_seq"] = "11"
	}), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateV2ProofDisposition(pendingClaims, pending); err != nil {
		t.Fatalf("released receipt-stored proof-v1 caller: %v", err)
	}
}

func TestV2ResumeDispositionExplicitPartialAndInvalidNewShapesRefuse(t *testing.T) {
	base := V2ResumeDisposition{State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 12}
	for name, mutate := range map[string]func(*V2ResumeDisposition){
		"schema only":    func(resume *V2ResumeDisposition) { resume.ProofSchemaVersion = V2ProofSchemaV2 },
		"authority only": func(resume *V2ResumeDisposition) { resume.Authority = V2ResumeSameHandoff },
		"unknown schema": func(resume *V2ResumeDisposition) {
			resume.ProofSchemaVersion, resume.Authority = "3", V2ResumeSameHandoff
		},
		"unknown authority": func(resume *V2ResumeDisposition) {
			resume.ProofSchemaVersion, resume.Authority = V2ProofSchemaV2, "unknown"
		},
	} {
		t.Run(name, func(t *testing.T) {
			resume := base
			mutate(&resume)
			if err := resume.Validate(); err == nil {
				t.Fatal("explicit invalid new resume shape was accepted")
			}
		})
	}
}

func TestV2HostClaimsAreExactAndIndependentFromV1(t *testing.T) {
	now := time.Now()
	if _, err := parseV2HostClaims(v2TestToken(t, nil), now); err != nil {
		t.Fatalf("parse exact v2 claims: %v", err)
	}
	cases := []func(map[string]any){
		func(claims map[string]any) { claims["protocol"] = attachwire.ProtocolVersion },
		func(claims map[string]any) { claims["userId"] = "not-host-only" },
		func(claims map[string]any) { delete(claims, "carrier_epoch") },
		func(claims map[string]any) { claims["carrier_epoch"] = 0 },
		func(claims map[string]any) { delete(claims, "proof_digest") },
		func(claims map[string]any) { claims["proof_revision"] = 1 },
		func(claims map[string]any) { claims["proof_revision"] = "0" },
		func(claims map[string]any) { claims["carrier_boundary"] = "5" },
		func(claims map[string]any) { claims["resolved_boundary"] = "5" },
		func(claims map[string]any) { claims["last_host_seq"] = "5" },
		func(claims map[string]any) { claims["reserved_candidate_carrier_epoch"] = "10" },
		func(claims map[string]any) { claims["reservation_request_digest"] = strings.Repeat("A", 64) },
		func(claims map[string]any) { claims["proof_schema_version"] = 2 },
		func(claims map[string]any) { claims["proof_schema_version"] = "02" },
		func(claims map[string]any) { delete(claims, "carrier_epoch_floor") },
		func(claims map[string]any) { claims["carrier_epoch_floor"] = 9 },
		func(claims map[string]any) { claims["carrier_epoch_floor"] = "09" },
		func(claims map[string]any) { claims["carrier_epoch_floor"] = "10" },
		func(claims map[string]any) { delete(claims, "predecessor_abandonment") },
		func(claims map[string]any) { claims["predecessor_abandonment"] = 1 },
	}
	for _, mutate := range cases {
		if _, err := parseV2HostClaims(v2TestToken(t, mutate), now); err == nil {
			t.Fatal("invalid v2 claim set was accepted")
		}
	}
}

func TestV2ProofSchemaAndPredecessorAreStrict(t *testing.T) {
	now := time.Now()
	valid := map[string]any{
		"target_reservation_request_id":     "323e4567-e89b-42d3-a456-426614174000",
		"target_reservation_request_digest": strings.Repeat("d", 64),
		"source_candidate_state":            "receipt_stored",
		"abandonment_request_id":            "423e4567-e89b-42d3-a456-426614174000",
		"abandonment_request_digest":        strings.Repeat("e", 64),
		"abandonment_revision":              "2",
		"abandonment_digest":                strings.Repeat("f", 64),
		"abandoned_candidate_carrier_epoch": "8",
	}
	if claims, err := parseV2HostClaims(v2TestToken(t, func(claims map[string]any) {
		claims["predecessor_abandonment"] = valid
	}), now); err != nil || claims.PredecessorAbandonment == nil || claims.CarrierEpochFloor != 9 {
		t.Fatalf("parse exact proof-v2 predecessor: claims=%+v err=%v", claims, err)
	}

	mutations := map[string]func(map[string]any){
		"unknown":               func(value map[string]any) { value["unknown"] = true },
		"omitted":               func(value map[string]any) { delete(value, "abandonment_digest") },
		"partial":               func(value map[string]any) { delete(value, "target_reservation_request_id") },
		"numeric revision":      func(value map[string]any) { value["abandonment_revision"] = 2 },
		"noncanonical revision": func(value map[string]any) { value["abandonment_revision"] = "02" },
		"unknown state":         func(value map[string]any) { value["source_candidate_state"] = "active" },
		"uppercase digest":      func(value map[string]any) { value["abandonment_digest"] = strings.Repeat("F", 64) },
		"noncanonical uuid":     func(value map[string]any) { value["abandonment_request_id"] = "423E4567-E89B-42D3-A456-426614174000" },
		"non-lower epoch":       func(value map[string]any) { value["abandoned_candidate_carrier_epoch"] = "9" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			predecessor := make(map[string]any, len(valid))
			for key, value := range valid {
				predecessor[key] = value
			}
			mutate(predecessor)
			if _, err := parseV2HostClaims(v2TestToken(t, func(claims map[string]any) {
				claims["predecessor_abandonment"] = predecessor
			}), now); err == nil {
				t.Fatal("invalid proof-v2 predecessor was accepted")
			}
		})
	}
}

func TestV2ProofSchemaRejectsDuplicateTopLevelAndPredecessorMembers(t *testing.T) {
	now := time.Now()
	token := v2TestToken(t, nil)
	parts := strings.Split(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	duplicateTop := bytes.Replace(payload,
		[]byte(`"proof_schema_version":"2"`),
		[]byte(`"proof_schema_version":"2","proof_schema_version":"2"`), 1)
	if _, err := parseV2HostClaims(v2TokenWithRawPayload(t, token, duplicateTop), now); err == nil {
		t.Fatal("duplicate proof_schema_version was accepted")
	}

	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claims["predecessor_abandonment"] = json.RawMessage(`{
		"target_reservation_request_id":"323e4567-e89b-42d3-a456-426614174000",
		"target_reservation_request_digest":"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		"source_candidate_state":"preparing",
		"abandonment_request_id":"423e4567-e89b-42d3-a456-426614174000",
		"abandonment_request_digest":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		"abandonment_revision":"2",
		"abandonment_revision":"2",
		"abandonment_digest":"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		"abandoned_candidate_carrier_epoch":"8"}`)
	duplicateNested, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseV2HostClaims(v2TokenWithRawPayload(t, token, duplicateNested), now); err == nil {
		t.Fatal("duplicate predecessor member was accepted")
	}
}

func TestV2ProofV1IsRetainedSameHandoffOnly(t *testing.T) {
	claims, err := parseV2HostClaims(v2TestProofV1Token(t, nil), time.Now())
	if err != nil || claims.ProofSchemaVersion != V2ProofSchemaV1 {
		t.Fatalf("parse retained proof-v1: claims=%+v err=%v", claims, err)
	}
	if err := validateV2ProofDisposition(claims, V2HostConfig{DurableHighWater: 4}); err == nil {
		t.Fatal("fresh admission accepted frozen proof-v1")
	}
	snapshot := v2ResumeSnapshot(5)
	resume := &V2ResumeDisposition{
		ProofSchemaVersion: V2ProofSchemaV1, Authority: V2ResumeSameHandoff,
		State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 4,
		CandidateSnapshotSeq: 5, CandidateSnapshot: snapshot.Encode(),
	}
	if err := validateV2ResumeDisposition(*resume); err != nil {
		t.Fatalf("retained exact same-handoff proof-v1: %v", err)
	}
	if err := validateV2ProofDisposition(claims, V2HostConfig{ResumeDisposition: resume}); err != nil {
		t.Fatalf("retained proof-v1 disposition: %v", err)
	}
	active := &V2ResumeDisposition{
		ProofSchemaVersion: V2ProofSchemaV1, Authority: V2ResumeSameHandoff,
		State: V2ResumeActive, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 5,
	}
	if err := validateV2ResumeDisposition(*active); err != nil {
		t.Fatalf("retained active proof-v1 drain: %v", err)
	}
	if err := validateV2ProofDisposition(claims, V2HostConfig{ResumeDisposition: active}); err != nil {
		t.Fatalf("retained active proof-v1 disposition: %v", err)
	}
	resume.Authority = V2ResumeAdoptedCandidateRecovery
	if err := validateV2ResumeDisposition(*resume); err == nil {
		t.Fatal("proof-v1 accepted adopted-candidate recovery")
	}
}

func TestV2AdoptedCandidateRecoveryReusesReceiptStoredCandidate(t *testing.T) {
	resume := V2ResumeDisposition{
		ProofSchemaVersion: V2ProofSchemaV2, Authority: V2ResumeAdoptedCandidateRecovery,
		State: V2ResumeReceiptStored, PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 4,
		CandidateSnapshotSeq: 5, CandidateSnapshot: v2ResumeSnapshot(5).Encode(),
	}
	if err := validateV2ResumeDisposition(resume); err != nil {
		t.Fatalf("adopted candidate recovery: %v", err)
	}
	resume.State = V2ResumeActive
	resume.CandidateSnapshotSeq = 0
	resume.CandidateSnapshot = nil
	resume.AckSeq = 5
	if err := validateV2ResumeDisposition(resume); err == nil {
		t.Fatal("changed-controller active carrier reused equal candidate")
	}
}

func TestV2ServerRetainedAdoptedRecoveryActivatesWithoutSnapshotBytes(t *testing.T) {
	ordinaryOutput := attachwire.Frame{Type: attachwire.TypeOutput, Seq: 8, Payload: []byte("after-server-retained")}
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		if _, _, err := readV2TestFrame(ctx, conn); err != nil {
			serverErr <- err
			return
		}
		frame, _, err := readV2TestFrame(ctx, conn)
		message, controlErr := v2ControlFromFrame(frame)
		activate, ok := message.(attachwirev2.CarrierActivate)
		if err != nil || controlErr != nil || !ok || uint64(activate.PTYEpoch) != 3 || uint64(activate.CarrierEpoch) != 9 {
			serverErr <- fmt.Errorf("server-retained activation = %#v/%v/%v", message, err, controlErr)
			return
		}
		active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 7,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
			serverErr <- err
			return
		}
		_, raw, err := readV2TestFrame(ctx, conn)
		if err != nil || !bytes.Equal(raw, ordinaryOutput.Encode()) {
			serverErr <- fmt.Errorf("post-recovery output mismatch: %v", err)
			return
		}
		ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 8,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	resume := V2ResumeDisposition{
		ProofSchemaVersion:   V2ProofSchemaV2,
		Authority:            V2ResumeAdoptedCandidateRecovery,
		State:                V2ResumeServerRetained,
		PTYEpoch:             3,
		CarrierEpoch:         9,
		AckSeq:               4,
		CandidateSnapshotSeq: 7,
		GapFromSeq:           5,
		GapToSeq:             6,
		GapReason:            attachwirev2.GapControllerUnforwarded,
	}
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return v2TestToken(t, func(claims map[string]any) {
				claims["resolved_boundary"] = "6"
				claims["last_host_seq"] = "6"
			}), nil
		},
		ResumeDisposition: &resume,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err == nil {
		t.Fatal("server-retained recovery requested a duplicate mandatory Snapshot")
	}
	ack, err := candidate.Activate(ctx)
	if err != nil || ack != 7 {
		t.Fatalf("server-retained activation = %d, %v", ack, err)
	}
	if err := candidate.SendRawFrameDurable(ctx, ordinaryOutput.Encode()); err != nil {
		t.Fatalf("post-recovery durable output: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ServerRetainedActiveReloadWaitsForExplicitLocalRelease(t *testing.T) {
	ordinaryOutput := attachwire.Frame{Type: attachwire.TypeOutput, Seq: 8, Payload: []byte("after-server-retained")}
	serverErr := make(chan error, 1)
	remoteFramesSent := make(chan struct{})
	inputSeen := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		if _, _, err := readV2TestFrame(ctx, conn); err != nil {
			serverErr <- err
			return
		}
		// Relay active-reload proves the exact already-active retained candidate
		// immediately; the reconnect must not require a second carrier_activate.
		active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 7,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
			serverErr <- err
			return
		}
		input := attachwire.Frame{Type: attachwire.TypeInput, Payload: (attachwire.InputPayload{
			InputSeq: 1, UserID: []byte("viewer"), Data: []byte("queued-before-release"),
		}).Encode()}
		if err := conn.Write(ctx, websocket.MessageBinary, input.Encode()); err != nil {
			serverErr <- err
			return
		}
		close(remoteFramesSent)
		_, raw, err := readV2TestFrame(ctx, conn)
		if err != nil || !bytes.Equal(raw, ordinaryOutput.Encode()) {
			serverErr <- fmt.Errorf("post-recovery output mismatch: %v", err)
			return
		}
		ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 8,
		})
		if err := conn.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	resume := V2ResumeDisposition{
		ProofSchemaVersion:   V2ProofSchemaV2,
		Authority:            V2ResumeAdoptedCandidateRecovery,
		State:                V2ResumeServerRetained,
		PTYEpoch:             3,
		CarrierEpoch:         9,
		AckSeq:               4,
		CandidateSnapshotSeq: 7,
		GapFromSeq:           5,
		GapToSeq:             6,
		GapReason:            attachwirev2.GapControllerUnforwarded,
	}
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return v2TestToken(t, func(claims map[string]any) {
				claims["resolved_boundary"] = "6"
				claims["last_host_seq"] = "6"
			}), nil
		},
		ResumeDisposition: &resume,
		OnInput: func(context.Context, attachwire.InputPayload) error {
			inputSeen <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err == nil {
		t.Fatal("server-retained recovery requested a duplicate mandatory Snapshot")
	}
	<-remoteFramesSent
	remoteDeadline := time.Now().Add(testlimit.Hang)
	for {
		candidate.mu.Lock()
		remoteActive := candidate.remoteActive
		candidate.mu.Unlock()
		if remoteActive {
			break
		}
		if time.Now().After(remoteDeadline) {
			t.Fatal("server-retained carrier_active was not consumed")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-inputSeen:
		t.Fatal("server-retained early carrier_active released Input")
	case <-time.After(50 * time.Millisecond):
	}
	ack, err := candidate.ActivateRemote(ctx)
	if err != nil || ack != 7 {
		t.Fatalf("server-retained remote activation = %d, %v", ack, err)
	}
	select {
	case <-inputSeen:
		t.Fatal("server-retained remote activation released Input")
	case <-time.After(50 * time.Millisecond):
	}
	candidate.ReleaseLocalAuthority()
	select {
	case <-inputSeen:
	case <-ctx.Done():
		t.Fatal("server-retained queued Input did not drain after local release")
	}
	if err := candidate.SendRawFrameDurable(ctx, ordinaryOutput.Encode()); err != nil {
		t.Fatalf("post-recovery durable output: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ServerRetainedAdoptedRecoveryRequiresExactRelayCandidate(t *testing.T) {
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		if _, _, err := readV2TestFrame(ctx, conn); err != nil {
			serverErr <- err
			return
		}
		if _, _, err := readV2TestFrame(ctx, conn); err != nil {
			serverErr <- err
			return
		}
		wrongCandidate, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{
			PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 6,
		})
		serverErr <- conn.Write(ctx, websocket.MessageBinary, wrongCandidate.Encode())
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	resume := V2ResumeDisposition{
		ProofSchemaVersion:   V2ProofSchemaV2,
		Authority:            V2ResumeAdoptedCandidateRecovery,
		State:                V2ResumeServerRetained,
		PTYEpoch:             3,
		CarrierEpoch:         9,
		AckSeq:               4,
		CandidateSnapshotSeq: 7,
		GapFromSeq:           5,
		GapToSeq:             6,
		GapReason:            attachwirev2.GapControllerUnforwarded,
	}
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return v2TestToken(t, func(claims map[string]any) {
				claims["resolved_boundary"] = "6"
				claims["last_host_seq"] = "6"
			}), nil
		},
		ResumeDisposition: &resume,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.Activate(ctx); err == nil || !strings.Contains(err.Error(), "carrier_active cursor is outside the exact sent stream") {
		t.Fatalf("wrong retained candidate activation error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ServerRetainedAdoptedRecoveryIsExplicitAndExact(t *testing.T) {
	base := V2ResumeDisposition{
		ProofSchemaVersion:   V2ProofSchemaV2,
		Authority:            V2ResumeAdoptedCandidateRecovery,
		State:                V2ResumeServerRetained,
		PTYEpoch:             3,
		CarrierEpoch:         9,
		AckSeq:               4,
		CandidateSnapshotSeq: 7,
		GapFromSeq:           5,
		GapToSeq:             6,
		GapReason:            attachwirev2.GapControllerUnforwarded,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("exact server-retained recovery: %v", err)
	}
	invalid := map[string]func(*V2ResumeDisposition){
		"proof v1":     func(value *V2ResumeDisposition) { value.ProofSchemaVersion = V2ProofSchemaV1 },
		"same handoff": func(value *V2ResumeDisposition) { value.Authority = V2ResumeSameHandoff },
		"ack cursor":   func(value *V2ResumeDisposition) { value.AckSeq++ },
		"snapshot seq": func(value *V2ResumeDisposition) { value.CandidateSnapshotSeq++ },
		"raw snapshot": func(value *V2ResumeDisposition) { value.CandidateSnapshot = v2ResumeSnapshot(7).Encode() },
		"gap": func(value *V2ResumeDisposition) {
			value.GapToSeq--
		},
	}
	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			resume := base
			mutate(&resume)
			if err := resume.Validate(); err == nil {
				t.Fatal("non-exact server-retained recovery was accepted")
			}
		})
	}
	legacyMissingRaw := base
	legacyMissingRaw.State = V2ResumeReceiptStored
	if err := legacyMissingRaw.Validate(); err == nil {
		t.Fatal("receipt-stored raw-Snapshot mode treated missing bytes as server-retained")
	}
	configWithDuplicatedCursor := V2HostConfig{
		AttachURL:         "wss://relay.example/v2/rooms/session-v2",
		TokenSource:       func(context.Context) (string, error) { return "unused", nil },
		DurableHighWater:  3,
		ResumeDisposition: &base,
	}
	if err := configWithDuplicatedCursor.withDefaults(); err == nil {
		t.Fatal("server-retained recovery accepted a mismatched durable cursor")
	}
	claims, err := parseV2HostClaims(v2TestToken(t, func(values map[string]any) {
		values["resolved_boundary"] = "6"
		values["last_host_seq"] = "6"
	}), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateV2ProofDisposition(claims, V2HostConfig{ResumeDisposition: &base}); err != nil {
		t.Fatalf("server-retained proof binding: %v", err)
	}
	wrongSignedBoundary := base
	wrongSignedBoundary.AckSeq = 3
	wrongSignedBoundary.GapFromSeq = 4
	if err := wrongSignedBoundary.Validate(); err != nil {
		t.Fatalf("structurally exact alternate boundary: %v", err)
	}
	if err := validateV2ProofDisposition(claims, V2HostConfig{ResumeDisposition: &wrongSignedBoundary}); err == nil {
		t.Fatal("server-retained recovery accepted a structurally valid cursor outside the signed proof")
	}
}

func TestV2RetainedCredentialIsExactCopiedAndRedacted(t *testing.T) {
	original := []byte("exact-original-bearer-never-log")
	credential, err := NewV2RetainedCredential(original)
	if err != nil {
		t.Fatal(err)
	}
	original[0] = 'X'
	token, err := credential.TokenSource()(context.Background())
	if err != nil || token != "exact-original-bearer-never-log" {
		t.Fatalf("retained token changed: token=%q err=%v", token, err)
	}
	for _, rendered := range []string{fmt.Sprint(credential), fmt.Sprintf("%+v", credential), fmt.Sprintf("%#v", credential)} {
		if strings.Contains(rendered, "exact-original") || !strings.Contains(rendered, "redacted") {
			t.Fatalf("credential formatting leaked or omitted redaction: %q", rendered)
		}
	}
	disposition := V2ResumeDisposition{CandidateSnapshot: []byte("retained-snapshot-never-log")}
	if rendered := fmt.Sprintf("%+v", disposition); strings.Contains(rendered, "retained-snapshot") || !strings.Contains(rendered, "redacted") {
		t.Fatalf("resume disposition formatting leaked or omitted redaction: %q", rendered)
	}
}

func TestV2ProofBoundControllerGapPrecedesExactResolvedSnapshot(t *testing.T) {
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		if _, _, err := readV2TestFrame(ctx, conn); err != nil {
			serverErr <- err
			return
		}
		request, _ := attachwirev2.BuildControlFrame(attachwire.SnapshotRequest{Reason: attachwire.ReasonResync})
		if err := conn.Write(ctx, websocket.MessageBinary, request.Encode()); err != nil {
			serverErr <- err
			return
		}
		gapFrame, _, err := readV2TestFrame(ctx, conn)
		gapMessage, gapErr := v2ControlFromFrame(gapFrame)
		gap, ok := gapMessage.(attachwirev2.HostGap)
		if err != nil || gapErr != nil || !ok || gap.FromSeq != 5 || gap.ToSeq != 6 ||
			gap.Reason != attachwirev2.GapControllerUnforwarded {
			serverErr <- fmt.Errorf("proof gap = %#v, %v, %v", gapMessage, err, gapErr)
			return
		}
		_, raw, err := readV2TestFrame(ctx, conn)
		frame, decodeErr := attachwire.DecodeFrame(raw)
		envelope, envelopeErr := attachwire.DecodeSnapshotEnvelope(frame.Payload)
		if err != nil || decodeErr != nil || envelopeErr != nil || frame.Seq != 7 || envelope.AtSeq != 6 {
			serverErr <- fmt.Errorf("proof Snapshot = %+v/%+v, %v/%v/%v", frame, envelope, err, decodeErr, envelopeErr)
			return
		}
		serverErr <- nil
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
		AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) {
			return v2TestToken(t, func(claims map[string]any) {
				claims["resolved_boundary"] = "6"
				claims["last_host_seq"] = "6"
			}), nil
		},
		DurableHighWater: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close() //nolint:errcheck
	if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err != nil {
		t.Fatal(err)
	}
	if err := candidate.DeclareHostGap(ctx, 5, 6); err == nil {
		t.Fatal("pre-active proof recovery accepted ring_evicted in place of controller_unforwarded")
	}
	if err := candidate.DeclareHostGapWithReason(ctx, 5, 6, attachwirev2.GapControllerUnforwarded); err != nil {
		t.Fatal(err)
	}
	if err := candidate.SendCandidateSnapshot(ctx, v2ResumeSnapshot(7).Encode()); err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestV2ClaimsBoundCandidateSnapshotAppliesExactProofDisposition(t *testing.T) {
	tests := []struct {
		name             string
		resolvedBoundary uint64
		wantGap          bool
	}{
		{name: "equal boundary stays contiguous", resolvedBoundary: 4},
		{name: "ahead boundary declares controller gap", resolvedBoundary: 6, wantGap: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverErr := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
				if err != nil {
					serverErr <- err
					return
				}
				defer conn.CloseNow() //nolint:errcheck
				ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
				defer cancel()
				if _, _, err := readV2TestFrame(ctx, conn); err != nil {
					serverErr <- err
					return
				}
				request, _ := attachwirev2.BuildControlFrame(attachwire.SnapshotRequest{Reason: attachwire.ReasonResync})
				if err := conn.Write(ctx, websocket.MessageBinary, request.Encode()); err != nil {
					serverErr <- err
					return
				}
				frame, raw, err := readV2TestFrame(ctx, conn)
				if err != nil {
					serverErr <- err
					return
				}
				if test.wantGap {
					message, controlErr := v2ControlFromFrame(frame)
					gap, ok := message.(attachwirev2.HostGap)
					if controlErr != nil || !ok || uint64(gap.FromSeq) != 5 || uint64(gap.ToSeq) != test.resolvedBoundary ||
						gap.Reason != attachwirev2.GapControllerUnforwarded {
						serverErr <- fmt.Errorf("claims-bound gap = %#v/%v", message, controlErr)
						return
					}
					frame, raw, err = readV2TestFrame(ctx, conn)
					if err != nil {
						serverErr <- err
						return
					}
				}
				wantSnapshot := v2ResumeSnapshot(test.resolvedBoundary + 1).Encode()
				if frame.Type != attachwire.TypeSnapshot || !bytes.Equal(raw, wantSnapshot) {
					serverErr <- fmt.Errorf("claims-bound Snapshot = type:%v raw-equal:%v", frame.Type, bytes.Equal(raw, wantSnapshot))
					return
				}
				serverErr <- nil
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
				AttachURL: strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
				TokenSource: func(context.Context) (string, error) {
					return v2TestToken(t, func(claims map[string]any) {
						boundary := fmt.Sprint(test.resolvedBoundary)
						claims["resolved_boundary"] = boundary
						claims["last_host_seq"] = boundary
					}), nil
				},
				DurableHighWater: 4,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer candidate.Close() //nolint:errcheck
			if _, err := candidate.WaitMandatorySnapshotRequest(ctx); err != nil {
				t.Fatal(err)
			}
			if err := candidate.SendClaimsBoundCandidateSnapshot(ctx, v2ResumeSnapshot(test.resolvedBoundary+1).Encode()); err != nil {
				t.Fatal(err)
			}
			if err := <-serverErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

const (
	v2TestTraceparent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	v2TestTracestate  = "vendor=value"
)

type v2TraceObservation struct {
	authorization string
	parents       []string
	states        []string
}

func serveV2TraceUpgrades(obs chan v2TraceObservation, subs *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obs <- v2TraceObservation{
			authorization: r.Header.Get("Authorization"),
			parents:       append([]string(nil), r.Header.Values("traceparent")...),
			states:        append([]string(nil), r.Header.Values("tracestate")...),
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		frame, _, err := readV2TestFrame(ctx, conn)
		if err != nil {
			return
		}
		message, err := v2ControlFromFrame(frame)
		if err != nil || message.ControlType() != attachwire.CtrlSubscribe {
			return
		}
		subs.Add(1)
		holdCtx, holdCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer holdCancel()
		_, _, _ = readV2TestFrame(holdCtx, conn)
	}))
}

func waitV2TraceSubs(t *testing.T, subs *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for subs.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("subscriptions = %d, want %d", subs.Load(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestV2TraceCorrelationPreservedAcrossRedial(t *testing.T) {
	t.Parallel()
	tokenA := v2TestToken(t, func(claims map[string]any) { claims["jti"] = "223e4567-e89b-42d3-a456-426614174000" })
	tokenB := v2TestToken(t, func(claims map[string]any) { claims["jti"] = "323e4567-e89b-42d3-a456-426614174000" })
	tokens := []string{tokenA, tokenB}
	var calls atomic.Int32
	obs := make(chan v2TraceObservation, 2)
	var subs atomic.Int32
	server := serveV2TraceUpgrades(obs, &subs)
	defer server.Close()
	cfg := V2HostConfig{
		AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		TokenSource: func(context.Context) (string, error) { i := calls.Add(1) - 1; return tokens[i], nil },
		Traceparent: v2TestTraceparent,
		Tracestate:  v2TestTracestate,
		DialTimeout: 5 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	first, err := DialV2HostCandidate(ctx, cfg)
	if err != nil {
		t.Fatalf("first DialV2HostCandidate: %v", err)
	}
	_ = first.Close()
	second, err := DialV2HostCandidate(ctx, cfg)
	if err != nil {
		t.Fatalf("second DialV2HostCandidate: %v", err)
	}
	defer second.Close() //nolint:errcheck
	for i, wantToken := range tokens {
		select {
		case o := <-obs:
			if o.authorization != "Bearer "+wantToken {
				t.Errorf("dial %d Authorization = %q, want bearer for attempt %d", i, o.authorization, i)
			}
			if len(o.parents) != 1 || o.parents[0] != v2TestTraceparent {
				t.Errorf("dial %d traceparent = %q, want exactly [%q]", i, o.parents, v2TestTraceparent)
			}
			if len(o.states) != 1 || o.states[0] != v2TestTracestate {
				t.Errorf("dial %d tracestate = %q, want exactly [%q]", i, o.states, v2TestTracestate)
			}
		case <-ctx.Done():
			t.Fatalf("dial %d upgrade never reached the relay", i)
		}
	}
	waitV2TraceSubs(t, &subs, 2)
}

func TestV2TraceCorrelationValidationOmitsMalformedIndependently(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("s", 513)
	for _, tc := range []struct {
		name, parent, state string
		wantParents         []string
		wantStates          []string
	}{
		{name: "absent"},
		{name: "malformed parent valid state kept", parent: "not-a-traceparent", state: v2TestTracestate, wantStates: []string{v2TestTracestate}},
		{name: "valid parent oversized state dropped", parent: v2TestTraceparent, state: oversized, wantParents: []string{v2TestTraceparent}},
		{name: "both invalid", parent: "bad", state: oversized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			obs := make(chan v2TraceObservation, 1)
			var subs atomic.Int32
			server := serveV2TraceUpgrades(obs, &subs)
			defer server.Close()
			token := v2TestToken(t, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			candidate, err := DialV2HostCandidate(ctx, V2HostConfig{
				AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
				TokenSource: func(context.Context) (string, error) { return token, nil },
				Traceparent: tc.parent,
				Tracestate:  tc.state,
				DialTimeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatalf("DialV2HostCandidate: %v", err)
			}
			defer candidate.Close() //nolint:errcheck
			select {
			case o := <-obs:
				if o.authorization != "Bearer "+token {
					t.Errorf("Authorization = %q, want the attempt bearer", o.authorization)
				}
				if len(o.parents) != len(tc.wantParents) {
					t.Errorf("traceparent = %q, want %q", o.parents, tc.wantParents)
				} else {
					for i := range o.parents {
						if o.parents[i] != tc.wantParents[i] {
							t.Errorf("traceparent[%d] = %q, want %q", i, o.parents[i], tc.wantParents[i])
						}
					}
				}
				if len(o.states) != len(tc.wantStates) {
					t.Errorf("tracestate = %q, want %q", o.states, tc.wantStates)
				} else {
					for i := range o.states {
						if o.states[i] != tc.wantStates[i] {
							t.Errorf("tracestate[%d] = %q, want %q", i, o.states[i], tc.wantStates[i])
						}
					}
				}
			case <-ctx.Done():
				t.Fatal("upgrade never reached the relay")
			}
			waitV2TraceSubs(t, &subs, 1)
		})
	}
}

func TestV2TraceCorrelationDialBoundsAndCredentialBoundary(t *testing.T) {
	t.Parallel()
	blockUpgrade := func(arrived chan struct{}) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}))
	}
	t.Run("dial deadline bounds a hanging upgrade", func(t *testing.T) {
		t.Parallel()
		arrived := make(chan struct{})
		server := blockUpgrade(arrived)
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := DialV2HostCandidate(ctx, V2HostConfig{
			AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
			TokenSource: func(context.Context) (string, error) { return v2TestToken(t, nil), nil },
			Traceparent: v2TestTraceparent,
			Tracestate:  v2TestTracestate,
			DialTimeout: 200 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("hanging upgrade succeeded, want the dial deadline to bound it")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hanging upgrade error = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("hanging upgrade never reached the relay")
		}
	})
	t.Run("caller cancellation interrupts a hanging upgrade", func(t *testing.T) {
		t.Parallel()
		arrived := make(chan struct{})
		server := blockUpgrade(arrived)
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-arrived:
				cancel()
			case <-time.After(5 * time.Second):
			}
		}()
		_, err := DialV2HostCandidate(ctx, V2HostConfig{
			AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
			TokenSource: func(context.Context) (string, error) { return v2TestToken(t, nil), nil },
			Traceparent: v2TestTraceparent,
			Tracestate:  v2TestTracestate,
			DialTimeout: 10 * time.Second,
		})
		if err == nil {
			t.Fatal("cancelled upgrade succeeded, want caller cancellation to interrupt it")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled upgrade error = %v, want context.Canceled", err)
		}
	})
	t.Run("malformed token fails before any request", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := DialV2HostCandidate(ctx, V2HostConfig{
			AttachURL:   strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
			TokenSource: func(context.Context) (string, error) { return "not-a-jwt", nil },
			Traceparent: v2TestTraceparent,
			Tracestate:  v2TestTracestate,
			DialTimeout: 5 * time.Second,
		})
		if err == nil {
			t.Fatal("malformed token dial succeeded, want a credential refusal")
		}
		if hits.Load() != 0 {
			t.Fatalf("malformed token reached the relay %d times, want no request", hits.Load())
		}
	})
}

func TestV2RefusalsDoNotExposeCredentialsOrRawFrames(t *testing.T) {
	const correlationSecret = "fixture-correlation-secret-never-report"
	token := v2TestToken(t, func(claims map[string]any) {
		claims["handoff_nonce"] = correlationSecret
		claims["jti"] = correlationSecret
	})
	_, err := parseV2HostClaims(token, time.Now())
	if err == nil {
		t.Fatal("malformed correlation claims were accepted")
	}
	if strings.Contains(err.Error(), correlationSecret) || strings.Contains(err.Error(), token) {
		t.Fatalf("credential material reached refusal: %v", err)
	}

	const rawSecret = "fixture-raw-output-never-report"
	candidate := &V2HostCandidate{}
	err = candidate.SendRawFrameDurable(context.Background(), (attachwire.Frame{
		Type: attachwire.TypeOutput, Seq: 1, Payload: []byte(rawSecret),
	}).Encode())
	if err == nil || strings.Contains(err.Error(), rawSecret) {
		t.Fatalf("raw frame material reached refusal: %v", err)
	}
}
