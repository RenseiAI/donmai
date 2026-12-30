package launchd_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/installer/launchd"
)

// ownServiceLaunchd lists one job until it is asked to stop and then once more.
type ownServiceLaunchd struct {
	calls    []string
	stopping bool
	looks    int
	loaded   bool
}

func (l *ownServiceLaunchd) Run(name string, args ...string) ([]byte, error) {
	l.calls = append(l.calls, name+" "+strings.Join(args, " "))
	switch args[0] {
	case "print":
		if l.stopping {
			l.looks++
		}
		if l.looks > 1 {
			return nil, errors.New("exit status 113")
		}
		return []byte("\texit timeout = 20\n"), nil
	case "bootout":
		l.stopping = true
	case "bootstrap":
		l.loaded = true
	}
	return nil, nil
}

// TestReloadServesAProgramWithItsOwnLabel pins the use from outside the
// package: a program that embeds the daemon reloads its own label and plist,
// hears about the wait, and never touches the daemon's own label.
func TestReloadServesAProgramWithItsOwnLabel(t *testing.T) {
	l := &ownServiceLaunchd{}
	var waits []time.Duration
	err := launchd.Reload(launchd.ReloadOptions{
		Label:        "com.example.agent",
		PlistPath:    "/tmp/com.example.agent.plist",
		Runner:       l,
		OnUnloadWait: func(limit time.Duration) { waits = append(waits, limit) },
	})
	if err != nil || !l.loaded {
		t.Fatalf("Reload() = %v, loaded = %v", err, l.loaded)
	}
	if !slices.Equal(waits, []time.Duration{20 * time.Second}) {
		t.Errorf("OnUnloadWait calls = %v, want one with 20s", waits)
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if want := "launchctl bootstrap " + domain + " /tmp/com.example.agent.plist"; l.calls[len(l.calls)-1] != want {
		t.Errorf("last call = %q, want %q", l.calls[len(l.calls)-1], want)
	}
	if !slices.Contains(l.calls, "launchctl bootout "+domain+"/com.example.agent") {
		t.Errorf("the job was not unloaded by its label: %q", l.calls)
	}
	if strings.Contains(strings.Join(l.calls, "\n"), launchd.LaunchdLabel) {
		t.Errorf("the calls name %s: %q", launchd.LaunchdLabel, l.calls)
	}
}

// TestReloadNeedsALabelAndAPlist pins that nothing runs without them: a target
// without a label is the user's whole launchd domain.
func TestReloadNeedsALabelAndAPlist(t *testing.T) {
	for _, opts := range []launchd.ReloadOptions{{PlistPath: "/tmp/x.plist"}, {Label: "com.example.agent"}} {
		l := &ownServiceLaunchd{}
		opts.Runner = l
		if err := launchd.Reload(opts); err == nil || len(l.calls) != 0 {
			t.Errorf("Reload(%+v) = %v after calls %q, want an error and no call", opts, err, l.calls)
		}
	}
}
