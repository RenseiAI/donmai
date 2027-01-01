package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

func TestMoveTimeout(t *testing.T) {
	root := t.TempDir()
	d, srv, shim, _ := startAndAdoptPTYShim(t, "org", "slow", root, root, []string{"cat"})
	stubMoveCapture(d)
	publish := d.movePublish
	d.movePublish = func(ctx context.Context, root, id string, opts worktree.CreateMoveCheckpointOptions) (*worktree.MoveCheckpointResult, error) {
		wait, cancel := movebudget.Phase(ctx, 4)
		defer cancel()
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-time.After(2 * time.Second):
		}
		return publish(ctx, root, id, opts)
	}
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	shim.SetMovePrepareTimeout(100 * time.Millisecond)
	post := func(limit string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/slow/move-stop", strings.NewReader(`{"moveId":"slow","ptyQuietIntervalMs":20,"timeoutMs":`+limit+`}`))
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, req)
		return rec
	}
	rec := post("1000")
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "move timeout after 1s") {
		t.Fatalf("expected checkpoint timeout, got %d %s", rec.Code, rec.Body)
	}
	if _, err := shim.Session().WriteInput([]byte("alive\n")); err != nil || shim.Session().InputFrozen() {
		t.Fatalf("input after refusal: %v", err)
	}
	if rec := post("10000"); rec.Code != 200 {
		t.Fatalf("extended checkpoint: %d %s", rec.Code, rec.Body)
	}
}

func TestMoveInvalidTimeout(t *testing.T) {
	srv := NewServer(&Daemon{})
	for _, limit := range []string{"-1", "0", "9223372036854775807", "null", "1.5"} {
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/slow/move-stop", strings.NewReader(`{"moveId":"slow","timeoutMs":`+limit+`}`)))
		if rec.Code != 400 {
			t.Errorf("limit %s returned %d", limit, rec.Code)
		}
	}
}

func TestMoveDurationLimits(t *testing.T) {
	d := &Daemon{}
	srv := NewServer(d)
	for _, tc := range []struct {
		field     string
		allowance time.Duration
		set       func(*StopForMoveRequest, time.Duration)
	}{
		{"stopBoundMs", 20 * time.Second, func(r *StopForMoveRequest, v time.Duration) { r.StopBound = v }},
		{"ptyQuietIntervalMs", 0, func(r *StopForMoveRequest, v time.Duration) { r.PTYQuietInterval = v }},
		{"timeoutMs", 0, func(r *StopForMoveRequest, v time.Duration) { r.Timeout = v }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			limit := time.Duration(math.MaxInt64) - tc.allowance
			maxMS := int64(limit / time.Millisecond)
			for _, ms := range []int64{-1, maxMS, maxMS + 1, math.MaxInt64} {
				body := fmt.Sprintf(`{"moveId":"limit","%s":%d}`, tc.field, ms)
				if tc.field != "timeoutMs" {
					body = fmt.Sprintf(`{"moveId":"limit","timeoutMs":%d,"%s":%d}`, math.MaxInt64/int64(time.Millisecond), tc.field, ms)
				}
				rec := httptest.NewRecorder()
				srv.handleSessionMoveStop(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "missing")
				if ms == maxMS {
					if rec.Code != 404 {
						t.Errorf("maximum rejected: %d", rec.Code)
					}
				} else if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request") || !strings.Contains(rec.Body.String(), tc.field) || !strings.Contains(rec.Body.String(), fmt.Sprint(maxMS)) {
					t.Errorf("invalid %d returned %d %s", ms, rec.Code, rec.Body)
				}
			}
			for _, v := range []time.Duration{-1, limit, math.MaxInt64} {
				req := StopForMoveRequest{SessionID: "missing", MoveID: "limit", Timeout: math.MaxInt64}
				tc.set(&req, v)
				_, err := d.StopForMove(t.Context(), req)
				want := runner.MoveRefusalInvalidRequest
				if v == limit {
					want = runner.MoveRefusalSessionNotRunning
				}
				var refusal *runner.MoveStopRefusalError
				if !errors.As(err, &refusal) || refusal.Code != want {
					t.Errorf("duration %s: %v, want %s", v, err, want)
				}
			}
		})
	}
}

func TestMoveStopRejectsPathBeforeDispatch(t *testing.T) {
	for _, id := range []string{"a..b", "a/b"} {
		body := strings.NewReader(`{"moveId":"valid"}`)
		rec := httptest.NewRecorder()
		NewServer(&Daemon{}).handleSessionMoveStop(rec, httptest.NewRequest(http.MethodPost, "/", body), id)
		if rec.Code != http.StatusNotFound || int64(body.Len()) != body.Size() {
			t.Errorf("handler processed invalid id %q, status %d", id, rec.Code)
		}
	}
}
