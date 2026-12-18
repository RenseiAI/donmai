//go:build !darwin && !linux

package afcli

import (
	"errors"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// startHeadlessRunner has no implementation outside darwin and linux: the
// headless shim needs a process group to stop and to prove gone.
func startHeadlessRunner(string, []string, []string, time.Duration) (sessionshim.RunnerProcess, error) {
	return nil, errors.New("session shim: headless shim ownership is unavailable on this platform")
}
