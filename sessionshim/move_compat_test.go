//go:build darwin || linux

package sessionshim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/fakeclock"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

// Frozen strict decoder and heartbeat from v0.73.43. That release
// predates moveControl itself, so also freeze the first move-capable
// heartbeat to check rollback across the introduction of groupExited.
func decodeReleased(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("shimwire: %w: %v", shimwire.ErrMalformed, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("shimwire: %w: trailing document after message body", shimwire.ErrMalformed)
		}
		return fmt.Errorf("shimwire: %w: trailing bytes after message body: %v", shimwire.ErrMalformed, err)
	}
	return nil
}

type releasedHeartbeatMsg struct {
	Generation       shimwire.Generation  `json:"generation,omitempty"`
	AckedSeq         uint64               `json:"ackedSeq,omitempty"`
	Phase            shimwire.Phase       `json:"phase,omitempty"`
	OrphanDeadlineAt int64                `json:"orphanDeadlineAt,omitempty"`
	Hold             *shimwire.OrphanHold `json:"hold,omitempty"`
}
type releasedHello struct {
	Protocol               string                         `json:"protocol"`
	Min                    uint32                         `json:"protocolMin"`
	Max                    uint32                         `json:"protocolMax"`
	OrgID                  string                         `json:"orgId"`
	SessionID              string                         `json:"sessionId"`
	ShimID                 string                         `json:"shimId"`
	ProcessEpoch           uint64                         `json:"processEpoch"`
	PID                    int                            `json:"pid"`
	ProcessStartedAt       int64                          `json:"processStartedAt"`
	ProcessStartTicks      int64                          `json:"processStartTicks,omitempty"`
	ProcessBootID          string                         `json:"processBootId,omitempty"`
	HarnessPID             int                            `json:"harnessPid,omitempty"`
	HarnessStartedAt       int64                          `json:"harnessStartedAt,omitempty"`
	HarnessStartTicks      int64                          `json:"harnessStartTicks,omitempty"`
	HarnessBootID          string                         `json:"harnessBootId,omitempty"`
	WorkareaPath           string                         `json:"workareaPath,omitempty"`
	Phase                  shimwire.Phase                 `json:"phase"`
	Generation             shimwire.Generation            `json:"generation"`
	FirstSeq               uint64                         `json:"firstSeq"`
	LastSeq                uint64                         `json:"lastSeq"`
	OrphanDeadlineUnixNano int64                          `json:"orphanDeadlineAt,omitempty"`
	Extensions             shimwire.Extensions            `json:"extensions,omitempty"`
	Continuation           *shimwire.CheckpointCapability `json:"-"`
	Workload               shimwire.Profile               `json:"-"`
}
type releasedWelcome struct {
	Protocol           string              `json:"protocol"`
	Selected           uint32              `json:"selected"`
	ControllerID       string              `json:"controllerId"`
	ProposedGeneration shimwire.Generation `json:"proposedGeneration"`
	ResumeFrom         uint64              `json:"resumeFrom"`
	Extensions         shimwire.Extensions `json:"extensions,omitempty"`
}
type releasedAdopted struct {
	Generation shimwire.Generation `json:"generation"`
	Extensions shimwire.Extensions `json:"extensions,omitempty"`
	Contiguous bool                `json:"contiguous"`
	ReplayFrom uint64              `json:"replayFrom"`
	ReplayTo   uint64              `json:"replayTo"`
	Phase      shimwire.Phase      `json:"phase"`
}
type legacyMoveControl struct {
	PrepareID              uint64                         `json:"prepareId,omitempty"`
	RequestID              uint64                         `json:"requestId"`
	Action                 shimwire.MoveControlAction     `json:"action"`
	StopBoundNanos         int64                          `json:"stopBound,omitempty"`
	TimeoutNanos           int64                          `json:"timeout,omitempty"`
	QuietIntervalNanos     int64                          `json:"quietInterval,omitempty"`
	Status                 string                         `json:"status,omitempty"`
	RefusalCode            string                         `json:"refusalCode,omitempty"`
	RefusalMessage         string                         `json:"refusalMessage,omitempty"`
	SafePointSource        string                         `json:"safePointSource,omitempty"`
	CleanExitUsed          bool                           `json:"cleanExitUsed,omitempty"`
	EscalatedToSignal      bool                           `json:"escalatedToSignal,omitempty"`
	Interrupted            bool                           `json:"interrupted,omitempty"`
	LostWork               []shimwire.MoveControlLostWork `json:"lostWork,omitempty"`
	TranscriptCompleteness string                         `json:"transcriptCompleteness,omitempty"`
	TranscriptGaps         []string                       `json:"transcriptGaps,omitempty"`
}

func TestMoveGroupNegotiation(t *testing.T) {
	for _, workload := range []Workload{WorkloadInteractive, WorkloadHeadless} {
		for _, modernShim := range []bool{false, true} {
			for _, modernHost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/shim=%t/host=%t", workload, modernShim, modernHost), func(t *testing.T) {
					testMoveExchange(t, workload, modernShim, modernHost)
				})
			}
		}
	}
}

func testMoveExchange(t *testing.T, workload Workload, modernShim, modernHost bool) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var rec Record
	if workload == WorkloadInteractive {
		reg, s, id, c := startKeepaliveShim(t, fakeclock.New(time.Now()), time.Minute)
		defer func() { _ = c.Close() }()
		s.SetPTYMoveHooks(PTYMoveHooks{CleanExitBytes: []byte{4}})
		var err error
		rec, err = reg.Get(id)
		check(err)
	} else {
		reg, err := NewRegistry(shortTempDir(t))
		check(err)
		proc := NewInProcessRunner(func() {})
		proc.SetMoveHooks(InProcessMoveHooks{
			Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
				return HeadlessMovePrepareResult{}, nil
			},
			Commit: func(context.Context) error { proc.Finish(RunnerExit{}); return nil },
		})
		id := Identity{OrgID: "org", SessionID: "compat"}
		s, err := StartHeadless(HeadlessOptions{Identity: id, Registry: reg, Runner: proc, Orphan: settledOrphanPolicy(), ProcessEpoch: 1})
		check(err)
		defer func() { proc.Finish(RunnerExit{}); _ = s.Close() }()
		rec, err = reg.Get(id)
		check(err)
	}
	conn, err := net.DialTimeout("unix", rec.SocketPath, time.Second)
	check(err)
	defer func() { _ = conn.Close() }()
	check(conn.SetDeadline(time.Now().Add(5 * time.Second)))
	msg, err := shimwire.NewReader(conn).Read()
	check(err)
	var hello releasedHello
	check(decodeReleased(msg.Body, &hello))
	const key = shimwire.ExtMoveGroupExit
	if hello.Extensions.Values[key] != "1" {
		t.Fatal("missing shim offer")
	}
	// Model a pre-proof shim by removing its offer before the host sees Hello.
	if !modernShim {
		delete(hello.Extensions.Values, key)
		msg.Body, err = json.Marshal(hello)
		check(err)
	}
	var offered, accepted bytes.Buffer
	w := shimwire.NewWriter(io.MultiWriter(conn, &offered))
	r := shimwire.NewReader(io.TeeReader(conn, &accepted))
	if modernHost {
		var prefix bytes.Buffer
		check(shimwire.NewWriter(&prefix).WriteMessage(msg))
		r = shimwire.NewReader(io.MultiReader(&prefix, io.TeeReader(conn, &accepted)))
		c := Controller{r: r, w: w}
		values := map[string]string{"other": "keep"}
		check(c.handshake(rec, ControllerOptions{ControllerID: "compat", Workload: workload, Extensions: shimwire.Extensions{Values: values}}))
		if len(values) != 1 || !c.Adoption().Extensions.ExactEqual(shimwire.Extensions{Values: values}) {
			t.Fatal("modified shared options or dropped another extension")
		}
	} else {
		body, err := shimwire.EncodeWelcome(shimwire.Welcome{Protocol: shimwire.ProtocolName, Selected: hello.Max, ControllerID: "compat", ProposedGeneration: hello.Generation + 1})
		check(err)
		check(w.Write(shimwire.TypeWelcome, body))
		_, err = r.Read()
		check(err)
	}
	var welcome releasedWelcome
	var adopted releasedAdopted
	for buf, dst := range map[*bytes.Buffer]any{&offered: &welcome, &accepted: &adopted} {
		frame, err := shimwire.NewReader(buf).Read()
		check(err)
		check(decodeReleased(frame.Body, dst))
	}
	proof := modernHost && modernShim
	if (welcome.Extensions.Values[key] == "1") != proof || !welcome.Extensions.ExactEqual(adopted.Extensions) {
		t.Fatal("wrong proof negotiation")
	}
	// Exercise wire compatibility even when daemon policy requires proof.
	for _, req := range []shimwire.MoveControl{
		{RequestID: 1, Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond)},
		{RequestID: 2, Action: shimwire.MoveControlAbort, PrepareID: 1},
		{RequestID: 3, Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond)},
		{RequestID: 4, Action: shimwire.MoveControlCommit, PrepareID: 3},
	} {
		body, err := shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Generation: adopted.Generation, MoveControl: &req})
		check(err)
		checkMoveFrame(t, body, false)
		check(w.Write(shimwire.TypeHeartbeat, body))
		for {
			frame, err := r.ReadVersion(welcome.Selected)
			check(err)
			if frame.Type != shimwire.TypeHeartbeat {
				continue
			}
			hb, err := shimwire.DecodeHeartbeat(frame.Body)
			check(err)
			if hb.MoveControl == nil {
				continue
			}
			commit := req.Action == shimwire.MoveControlCommit
			checkMoveFrame(t, frame.Body, proof && commit)
			want := map[shimwire.MoveControlAction]string{shimwire.MoveControlPrepare: "prepared", shimwire.MoveControlAbort: "aborted", shimwire.MoveControlCommit: "committed"}
			if hb.MoveControl.RequestID != req.RequestID || hb.MoveControl.Status != want[req.Action] {
				t.Fatalf("unexpected reply %+v", hb.MoveControl)
			}
			break
		}
	}
}

func checkMoveFrame(t *testing.T, body []byte, proof bool) {
	t.Helper()
	if err := decodeReleased(body, &releasedHeartbeatMsg{}); err == nil {
		t.Fatal("unexpected move support in released decoder")
	}
	var legacy struct {
		releasedHeartbeatMsg
		MoveControl *legacyMoveControl `json:"moveControl,omitempty"`
	}
	err := decodeReleased(body, &legacy)
	if proof {
		if err == nil || !bytes.Contains(body, []byte(`"groupExited":true`)) {
			t.Fatal("missing negotiated proof")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(legacy)
	if err != nil || !bytes.Equal(body, want) {
		t.Fatalf("legacy frame mismatch: %s vs %s", body, want)
	}
}

func TestMoveAdoptionEvidence(t *testing.T) {
	for _, workload := range []Workload{WorkloadInteractive, WorkloadHeadless} {
		t.Run(string(workload), func(t *testing.T) {
			reg, err := NewRegistry(shortTempDir(t))
			if err != nil {
				t.Fatal(err)
			}
			id := Identity{OrgID: "org", SessionID: "evidence"}
			if workload == WorkloadInteractive {
				s, err := Start(Options{Identity: id, Registry: reg, ProcessEpoch: 1, Spec: ptyhost.Spec{Command: []string{"cat"}}, Orphan: settledOrphanPolicy()})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Terminate(t.Context()) }()
			} else {
				proc := NewInProcessRunner(func() {})
				s, err := StartHeadless(HeadlessOptions{Identity: id, Registry: reg, ProcessEpoch: 1, Runner: proc, Orphan: settledOrphanPolicy()})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { proc.Finish(RunnerExit{}); _ = s.Close() }()
			}
			for _, stage := range []string{"launch", "takeover"} {
				rec, err := reg.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				want := shimwire.Extensions{Values: map[string]string{shimwire.ExtCarrierEpoch: "7"}}
				c, err := Dial(t.Context(), rec, ControllerOptions{ControllerID: stage, Workload: workload, PrepareAdoption: func(in AdoptionPreparation) (PreparedAdoption, error) {
					resume := in.LastHostSeq + 1
					return PreparedAdoption{Extensions: want, ResumeFrom: &resume}, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				if got := c.Adoption().Extensions; !got.ExactEqual(want) || c.Hello().Extensions.Values[shimwire.ExtMoveGroupExit] != "1" {
					t.Errorf("%s evidence = %v, want %v with group exit offered only on the wire", stage, got, want)
				}
			}
		})
	}
}
