package codesurvival

import (
	"os/exec"

	"github.com/RenseiAI/donmai/worker"
)

// Lane pairs the registration tag with the handler for the claims it enables.
type Lane struct {
	Capability string
	Handler    worker.BatchHandler
}

// NewLane builds the scan lane shared by the daemon and standalone worker.
// Register only a nonempty Capability. Keep the handler for stale claims.
func NewLane(opts Options) Lane {
	lane := Lane{Handler: BatchHandler(NewExecutor(opts))}
	if _, err := exec.LookPath("git"); err == nil || opts.GitRunner != nil {
		lane.Capability = WorkTypeCodeSurvivalScan
	}
	return lane
}
