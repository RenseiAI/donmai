package daemon

import (
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
)

// updateProvisioningSession publishes a launching session's latest
// provisioning phase and progress timestamp so the daemon's session list and
// session detail endpoints report live provisioning state before the harness
// starts.
func (d *Daemon) updateProvisioningSession(
	id sessionshim.Identity,
	spec SessionSpec,
	project ProjectConfig,
	pid int,
	workarea string,
	workareaRoot string,
	progress sessionshim.ProvisioningProgress,
) {
	if d == nil || d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if d.shims.provisioning == nil {
		d.shims.provisioning = make(map[sessionshim.Identity]SessionHandle)
	}
	if progress.IsComplete() {
		delete(d.shims.provisioning, id)
		return
	}
	existing, exists := d.shims.provisioning[id]
	acceptedAt := existing.AcceptedAt
	if !exists || acceptedAt == "" {
		acceptedAt = d.shimNow().UTC().Format(time.RFC3339)
	}
	d.shims.provisioning[id] = SessionHandle{
		SessionID:  spec.SessionID,
		PID:        pid,
		AcceptedAt: acceptedAt,
		State:      SessionProvisioning,
		Ownership:  afclient.SessionOwnershipShim,
		Provisioning: &SessionProvisioningStatus{
			Phase:          string(progress.Phase),
			LastProgressAt: progress.UpdatedAt().UTC().Format(time.RFC3339Nano),
		},
		WorktreePath:     workarea,
		WorkareaRoot:     workareaRoot,
		ProjectName:      project.ID,
		Repository:       spec.Repository,
		Harness:          spec.Harness,
		AgentCardID:      spec.AgentCardID,
		AgentCardName:    spec.AgentCardName,
		Model:            spec.Model,
		ModelProvider:    sessionDisplaySurface(spec),
		ModelAuthor:      sessionDisplayAxis(spec.ModelAuthor),
		EndpointOperator: sessionDisplayAxis(spec.EndpointOperator),
		Protocol:         sessionDisplayAxis(spec.Protocol),
		WorkType:         spec.WorkType,
		WorkTypeRole:     spec.WorkTypeRole,
	}
}

// clearProvisioningSession removes an in-flight provisioning projection once
// the launch is adopted or ends.
func (d *Daemon) clearProvisioningSession(id sessionshim.Identity) {
	if d == nil || d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	delete(d.shims.provisioning, id)
	d.shims.mu.Unlock()
}

// sessionProvisioningStatus returns a defensive copy of the live provisioning
// status for sessionID when that session is currently provisioning.
func (d *Daemon) sessionProvisioningStatus(sessionID string) (*SessionProvisioningStatus, bool) {
	if d == nil || d.shims == nil || sessionID == "" {
		return nil, false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	for id, handle := range d.shims.provisioning {
		if id.SessionID != sessionID || handle.Provisioning == nil {
			continue
		}
		if _, adopted := d.shims.adopted[id]; adopted {
			continue
		}
		statusCopy := *handle.Provisioning
		return &statusCopy, true
	}
	return nil, false
}
