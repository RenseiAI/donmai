package codesurvival

import "github.com/RenseiAI/donmai/worker"

// Lane pairs the registration tag with the handler for the claims it enables.
type Lane struct {
	Capability string
	Handler    worker.BatchHandler
}

// NewLane builds the scan lane shared by the daemon and standalone worker.
func NewLane(opts Options) Lane {
	return Lane{
		Capability: WorkTypeCodeSurvivalScan,
		Handler:    BatchHandler(NewExecutor(opts)),
	}
}
