package daemon

import (
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// A quarantined session ends without a SessionEventEnded: that event states an
// exit this daemon observed, and here it saw none. The functions below do what
// the event's listeners do for the daemon itself, once the end is proven another
// way. Without them the daemon keeps the session's detail, with its credential,
// and counts the session as running until it is restarted.

// noteQuarantinedDetailLocked remembers which detail belongs to a lineage that
// is being quarantined, so that its end cannot remove the detail of a later
// session with the same id. d.shims.mu must be held.
func (d *Daemon) noteQuarantinedDetailLocked(key shimIncarnation) {
	if d.sessionDetails == nil {
		return
	}
	lease, ok := d.sessionDetails.leaseOf(key.identity.SessionID)
	if !ok {
		return
	}
	if d.shims.quarantinedDetails == nil {
		d.shims.quarantinedDetails = make(map[shimIncarnation]sessionDetailLease)
	}
	d.shims.quarantinedDetails[key] = lease
}

// endQuarantinedSession forgets the session of a lineage whose tombstone was
// handed over. reapedAt is when its shim reaped the harness. That proof is
// needed: the detail is what refuses a resume while the harness may still run,
// so a lineage whose shim only vanished keeps it. The work includes copying the
// conversation, and callers are heartbeats and status reads, so it does not run
// on their time.
func (d *Daemon) endQuarantinedSession(key shimIncarnation, reapedAt time.Time) {
	id := key.identity.SessionID
	d.shims.mu.Lock()
	lease, ok := d.shims.quarantinedDetails[key]
	delete(d.shims.quarantinedDetails, key)
	if _, adopted := d.shims.adopted[key.identity]; !ok || adopted || d.shims.reconcileStopped {
		d.shims.mu.Unlock()
		return
	}
	d.shims.wg.Add(1)
	d.shims.mu.Unlock()
	go func() {
		defer d.shims.wg.Done()
		// The id cannot be accepted again while its detail is held.
		if current, held := d.sessionDetails.leaseOf(id); !held || current != lease {
			return
		}
		if store := d.conversationStore(); store != nil {
			detail, held := d.SessionDetail(id)
			if rec, found, err := store.Get(id); held && err == nil && found && rec.RunPublishedAt.Equal(detail.RunPublishedAt) {
				d.finalizeJudgedConversation(id, conversation.EndStatusFailed, provenGoneEndReasons[EvidenceShimReaped], reapedAt, &rec)
			}
		}
		// Before Start has made the spawner, its sweep removes the directory: the
		// session is no longer in the quarantine set that the sweep protects.
		if spawner := d.Spawner(); spawner != nil {
			spawner.CleanupSessionTmpDir(id)
		}
		d.forgetSessionDetail(id)
	}()
}
