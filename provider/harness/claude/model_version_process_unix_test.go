//go:build unix

package claude

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

func TestModelVersionPSOutputCopyBound(t *testing.T) {
	var output boundedModelVersionPSOutput
	source := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", modelVersionPSOutputMax+1))}
	_, err := io.Copy(&output, source)
	if err == nil || output.Len() > modelVersionPSOutputMax {
		t.Fatalf("copy error=%v retained=%d; want refusal within %d bytes", err, output.Len(), modelVersionPSOutputMax)
	}
}

// TestModelVersionPSTable_SlowListingIsTriedAgain: a process listing slower
// than its first limit is tried again with more time until the check's own
// limit ends. Any other error ends it at once.
func TestModelVersionPSTable_SlowListingIsTriedAgain(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")
	for name, tc := range map[string]struct {
		takes, wantAfter time.Duration
		listErr, wantErr error
	}{
		"fast":        {takes: 100 * time.Millisecond, wantAfter: 100 * time.Millisecond},
		"slow":        {takes: 1500 * time.Millisecond, wantAfter: 3 * time.Second},
		"never":       {takes: time.Hour, wantAfter: 5 * time.Second, wantErr: agent.ErrProbeUnfinished},
		"other error": {takes: 100 * time.Millisecond, wantAfter: 100 * time.Millisecond, listErr: broken, wantErr: broken},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				start := time.Now()
				table, err := modelVersionPSTable(ctx, func(ctx context.Context) (string, error) {
					select {
					case <-time.After(tc.takes):
						return "table", tc.listErr
					case <-ctx.Done():
						return "", ctx.Err()
					}
				})
				if !errors.Is(err, tc.wantErr) || (err == nil) != (table == "table") || time.Since(start) != tc.wantAfter {
					t.Errorf("listing = %q, %v after %v, want error %v after %v", table, err, time.Since(start), tc.wantErr, tc.wantAfter)
				}
			})
		})
	}
}

// TestRunOwnedProbe_SurvivesSlowListings: listings that run out of time at any
// stage of the check, the clean-up included, do not make it fail.
func TestRunOwnedProbe_SurvivesSlowListings(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	calls := 0
	quiescent, err := runOwnedProbe(ctx, exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0"), func(ctx context.Context) (string, error) {
		if calls++; calls%2 == 1 {
			return "", context.DeadlineExceeded
		}
		return listOwnedProcesses(ctx)
	})
	if !quiescent || err != nil {
		t.Errorf("probe = quiescent %v, %v, want a clean end", quiescent, err)
	}
}

// TestRunOwnedProbe_CleansUpAfterItsLimit: a listing that only finishes after
// the check's limit still proves that the child has stopped.
func TestRunOwnedProbe_CleansUpAfterItsLimit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	quiescent, _ := runOwnedProbe(ctx, exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 60"), func(listCtx context.Context) (string, error) {
		switch calls++; calls {
		case 1:
			return "", nil
		case 2:
			cancel() // the limit ends while the child runs
			return "", listCtx.Err()
		case 3:
			return "", context.DeadlineExceeded
		}
		return listOwnedProcesses(listCtx)
	})
	if !quiescent || calls < 4 {
		t.Errorf("quiescent = %v after %d listings, want the child proven stopped", quiescent, calls)
	}
}
