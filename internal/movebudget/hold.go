package movebudget

import (
	"sync"
	"time"
)

// Hold serializes move preparation with runner teardown for one work folder.
// Input can reopen after an uncertain stop without releasing the folder.
type Hold struct {
	mu       sync.Mutex
	pending  chan struct{}
	teardown bool
	keep     bool
}

// PrepareMoveHold refuses a new capture once teardown owns the folder.
func (h *Hold) PrepareMoveHold() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.teardown || h.pending != nil {
		return false
	}
	h.pending = make(chan struct{})
	return true
}

// ResolveMoveHold wakes teardown. A later attempt cannot undo an irreversible stop.
func (h *Hold) ResolveMoveHold(keep bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending != nil {
		h.keep = h.keep || keep
		close(h.pending)
		h.pending = nil
	}
}

// AwaitMoveDecision closes admission and returns whether to retain the folder.
// An unanswered preparation cannot safely authorize removal.
func (h *Hold) AwaitMoveDecision(bound time.Duration) bool {
	h.mu.Lock()
	h.teardown = true
	pending := h.pending
	keep := h.keep
	h.mu.Unlock()
	if pending == nil {
		return keep
	}
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-pending:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.keep
	case <-timer.C:
		return true
	}
}
