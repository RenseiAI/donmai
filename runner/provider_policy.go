package runner

import (
	"context"
	"errors"

	"github.com/RenseiAI/donmai/agent"
)

// refuseBySwitch is the runner's local second line for the provider policy
// block: when the block does not allow sw it logs the refusal, reports it as
// a blocked notice in the session's events (naming the switch), and returns
// false. With no block it always returns true.
func (r *Runner) refuseBySwitch(ctx context.Context, sink activitySink, qw QueuedWork, sw agent.PolicySwitch) bool {
	err := qw.providerPolicy.Check(sw)
	if err == nil {
		return true
	}
	r.reportPolicyRefusal(ctx, sink, qw, err)
	return false
}

func (r *Runner) reportPolicyRefusal(ctx context.Context, sink activitySink, qw QueuedWork, err error) {
	var refusal *agent.PolicyRefusal
	if !errors.As(err, &refusal) {
		return
	}
	r.logger.Warn("provider policy refused an action",
		"sessionId", qw.SessionID, "switch", string(refusal.Switch), "policyDigest", refusal.Digest)
	if sink != nil {
		sink.Send(ctx, refusal.Notice())
	}
}
