// Package servicepriority defines the process-priority modes an installed
// daemon service can run under, and persists the operator's choice (state.go)
// so a later install that does not name a mode keeps it.
//
// It is a leaf package with no dependency on the OS-specific installers, so the
// launchd and systemd installers, the OS-agnostic installer facade and the
// daemon's status self-check can all share one vocabulary.
package servicepriority

import (
	"fmt"
	"strings"
)

// Mode is a daemon service process-priority mode. The zero value means the
// operator expressed no preference.
type Mode string

const (
	// Default leaves the service definition exactly as it is without this
	// feature: no scheduling or I/O keys are emitted. The operating system then
	// decides. On Linux that is the normal priority. On macOS it is not: launchd
	// applies light resource limits to a job without a ProcessType, so the
	// daemon and every process it spawns run at utility priority with throttled
	// disk I/O.
	Default Mode = "default"

	// Interactive runs the daemon, and every process it spawns, at the normal
	// priority of an application, without resource limits. On macOS the launchd
	// plist carries ProcessType=Interactive, which gives the mode its name. On
	// Linux the default unit already has the normal priority, so the mode
	// renders the same unit as Default. It applies to every session the daemon
	// hosts, headless ones included, and never raises a process above normal.
	Interactive Mode = "interactive"

	// Background runs the daemon, and every process it spawns, at the lowest
	// CPU priority with throttled disk I/O. On macOS the launchd plist carries
	// ProcessType=Background plus LowPriorityIO and LowPriorityBackgroundIO;
	// on Linux the systemd unit carries Nice=, CPUSchedulingPolicy= and
	// IOSchedulingClass=. Children inherit both.
	Background Mode = "background"
)

// Modes lists every selectable mode, in the order operators see them.
func Modes() []Mode {
	return []Mode{Default, Interactive, Background}
}

// Parse normalises operator input (surrounding space and case are ignored).
// Empty input returns the zero Mode and no error: it means "no preference".
func Parse(raw string) (Mode, error) {
	mode := Mode(strings.ToLower(strings.TrimSpace(raw)))
	if err := Validate(mode); err != nil {
		return "", err
	}
	return mode, nil
}

// Validate reports whether mode is a selectable mode. The zero Mode is valid
// and means "no preference".
func Validate(mode Mode) error {
	switch mode {
	case "", Default, Interactive, Background:
		return nil
	default:
		return fmt.Errorf("unsupported process priority %q (want default, interactive or background)", string(mode))
	}
}

// Effective returns the mode a renderer should apply: Default for the zero
// Mode, mode itself otherwise.
func Effective(mode Mode) Mode {
	if mode == "" {
		return Default
	}
	return mode
}
