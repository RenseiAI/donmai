package launchd_test

import (
	"testing"
	"time"

	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/installer/launchd"
)

// launchdExitTimeOutCap is the longest exit timeout launchd applies.
const launchdExitTimeOutCap = 60

// TestExitTimeOutCoversTheStop pins that the daemon's stop ends before launchd
// kills the daemon, with a second to spare, and that the plist does not ask for
// a time launchd does not give.
//
// It lives in the external launchd_test package so it can import daemon no
// matter how daemon's own dependencies on the installer packages evolve: an
// in-package test importing daemon would form an import cycle the moment daemon
// imports launchd.
func TestExitTimeOutCoversTheStop(t *testing.T) {
	if launchd.ExitTimeOutSeconds > launchdExitTimeOutCap {
		t.Errorf("ExitTimeOutSeconds = %d, but launchd applies at most %d", launchd.ExitTimeOutSeconds, launchdExitTimeOutCap)
	}
	if window := launchd.ExitTimeOutSeconds * time.Second; daemon.StopTimeout > window-time.Second {
		t.Errorf("StopTimeout = %s, want at least a second less than launchd's %s", daemon.StopTimeout, window)
	}
}
