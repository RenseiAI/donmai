package daemon

import (
	"testing"
)

func TestDaemon_RegistrationStatus(t *testing.T) {
	t.Parallel()

	newTestDaemon := func(state State, maxSessions int) *Daemon {
		d := New(Options{
			ConfigPath: "/dev/null",
			HTTPPort:   0,
		})
		cfg := DefaultConfig()
		cfg.Capacity.MaxConcurrentSessions = maxSessions
		d.mu.Lock()
		d.config = cfg
		d.mu.Unlock()
		d.setState(state)
		return d
	}

	tests := []struct {
		name  string
		state State
		want  RegistrationStatus
	}{
		{name: "paused maps to draining", state: StatePaused, want: RegistrationDraining},
		{name: "draining maps to draining", state: StateDraining, want: RegistrationDraining},
		{name: "starting maps to draining", state: StateStarting, want: RegistrationDraining},
		{name: "recovering maps to draining", state: StateRecovering, want: RegistrationDraining},
		{name: "updating maps to draining", state: StateUpdating, want: RegistrationDraining},
		{name: "running with capacity maps to idle", state: StateRunning, want: RegistrationIdle},
		{name: "stopped maps to idle", state: StateStopped, want: RegistrationIdle},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newTestDaemon(tt.state, 4)
			if got := d.RegistrationStatus(); got != tt.want {
				t.Fatalf("RegistrationStatus() in state %q = %q, want %q", tt.state, got, tt.want)
			}
		})
	}

	t.Run("running at capacity maps to busy", func(t *testing.T) {
		t.Parallel()
		d := newTestDaemon(StateRunning, 0)
		if got := d.RegistrationStatus(); got != RegistrationBusy {
			t.Fatalf("RegistrationStatus() at capacity = %q, want %q", got, RegistrationBusy)
		}
	})

	t.Run("Pause transition reports draining until Resume", func(t *testing.T) {
		t.Parallel()
		d := newTestDaemon(StateRunning, 4)
		if got := d.RegistrationStatus(); got != RegistrationIdle {
			t.Fatalf("initial RegistrationStatus() = %q, want %q", got, RegistrationIdle)
		}
		if !d.Pause() {
			t.Fatal("Pause() = false, want true")
		}
		if got := d.RegistrationStatus(); got != RegistrationDraining {
			t.Fatalf("RegistrationStatus() after Pause() = %q, want %q", got, RegistrationDraining)
		}
		if !d.Resume() {
			t.Fatal("Resume() = false, want true")
		}
		if got := d.RegistrationStatus(); got != RegistrationIdle {
			t.Fatalf("RegistrationStatus() after Resume() = %q, want %q", got, RegistrationIdle)
		}
	})
}
