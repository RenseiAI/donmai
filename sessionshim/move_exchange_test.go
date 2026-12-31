package sessionshim

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestPreparedMoveReadoption(t *testing.T) {
	f := startInProcessV4Fixture(t, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	prepare := shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(20 * time.Millisecond)}
	if reply, err := f.controller.MoveControl(ctx, prepare); err != nil || reply.Status != "prepared" || !f.shim.Session().InputFrozen() {
		t.Fatalf("first prepare = %+v, %v", reply, err)
	}
	result, err := Adopt(ctx, AdoptOptions{
		Registry: f.shim.registry, ControllerID: "replacement", RequireFullHostFrames: true,
		Prepare: func(_ context.Context, e AdoptionPreparation) (PreparedAdoption, error) {
			resume := e.LastHostSeq + 1
			return PreparedAdoption{
				ResumeFrom: &resume,
				Extensions: shimwire.Extensions{
					Values:   map[string]string{shimwire.ExtCarrierEpoch: "42"},
					Required: []string{shimwire.ExtCarrierEpoch},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	if len(result.Adopted) != 1 {
		t.Fatal("replacement failed to adopt prepared terminal")
	}
	c := result.Adopted[0]
	if f.shim.Session().InputFrozen() {
		t.Fatal("replacement left input frozen")
	}
	if reply, err := c.MoveControl(ctx, prepare); err != nil || reply.Status != "refused" {
		t.Fatalf("prepare before snapshot = %+v, %v", reply, err)
	}
	if _, err := c.EmitSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, time.Second, "move release", func() bool {
		f.shim.mu.Lock()
		defer f.shim.mu.Unlock()
		return f.shim.moveOwner == nil
	})
	if reply, err := c.MoveControl(ctx, prepare); err != nil || reply.Status != "prepared" {
		t.Fatalf("next prepare = %+v, %v", reply, err)
	}
	for _, label := range []string{agent.MarkerMoveRefused, agent.MarkerMoveStarting} {
		for {
			select {
			case event, ok := <-c.Events():
				if !ok {
					t.Fatal("closed before markers")
				}
				if event.FrameType != attachwire.TypeMarker {
					continue
				}
				frame, err := attachwire.DecodeFrame(event.FrameBytes)
				if err != nil {
					t.Fatal(err)
				}
				marker, err := attachwire.DecodeMarker(frame.Payload)
				if err != nil || marker.Label != label {
					t.Fatalf("marker = %+v, %v, want %q", marker, err, label)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			break
		}
	}
	if !f.shim.Session().InputFrozen() {
		t.Fatal("old cleanup unfroze new move")
	}
}

func TestMoveControlCancellation(t *testing.T) {
	for _, phase := range []string{"writer", "zero", "partial", "reply"} {
		t.Run(phase, func(t *testing.T) {
			local, peer := net.Pipe()
			t.Cleanup(func() { _ = local.Close() })
			t.Cleanup(func() { _ = peer.Close() })
			if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			c := &Controller{w: shimwire.NewWriter(local), selected: shimwire.V3, gen: 1}
			ordinary := func() { go func() { _ = c.w.Write(shimwire.TypeHeartbeat, []byte("ordinary")) }() }
			header := make([]byte, 5)
			if phase == "writer" {
				ordinary()
				if _, err := io.ReadFull(peer, header); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			done := make(chan struct{})
			var reply shimwire.MoveControl
			var err error
			go func() {
				defer close(done)
				reply, err = c.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare})
			}()
			if phase == "partial" {
				if _, readErr := io.ReadFull(peer, header); readErr != nil {
					t.Fatal(readErr)
				}
			}
			if phase == "reply" {
				if _, readErr := shimwire.NewReader(peer).Read(); readErr != nil {
					t.Fatal(readErr)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("move did not return at its deadline")
			}
			if !errors.Is(err, context.DeadlineExceeded) || (reply.RequestID != 0) != (phase == "reply") {
				t.Fatalf("reply = %+v, %v", reply, err)
			}
			if phase == "partial" {
				if _, err := peer.Read(header); !errors.Is(err, io.EOF) {
					t.Fatalf("partial frame connection not closed: %v", err)
				}
				return
			}
			if phase == "writer" {
				body := make([]byte, len("ordinary"))
				if _, err := io.ReadFull(peer, body); err != nil || string(body) != "ordinary" {
					t.Fatalf("interrupted ordinary writer: %v", err)
				}
			}
			ordinary()
			msg, err := shimwire.NewReader(peer).Read()
			if err != nil || string(msg.Body) != "ordinary" {
				t.Fatalf("subsequent write = %q, %v", msg.Body, err)
			}
		})
	}
}
